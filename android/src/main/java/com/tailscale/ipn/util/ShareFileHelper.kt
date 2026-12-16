// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn.util

import android.content.Context
import android.net.Uri
import android.os.ParcelFileDescriptor
import android.provider.DocumentsContract
import androidx.core.net.toUri
import androidx.documentfile.provider.DocumentFile
import com.tailscale.ipn.ui.notifier.Notifier
import com.tailscale.ipn.ui.notifier.TaildropNotifier
import com.tailscale.ipn.ui.util.InputStreamAdapter
import com.tailscale.ipn.ui.util.OutputStreamAdapter
import java.io.File
import java.io.FileOutputStream
import java.io.IOException
import java.io.OutputStream
import java.util.UUID
import java.util.concurrent.ConcurrentHashMap
import kotlin.time.Duration.Companion.milliseconds
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.map
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeoutOrNull
import libtailscale.Libtailscale
import org.json.JSONObject

object ShareFileHelper : libtailscale.ShareFileHelper {
  // Cap on reading a received file back to decode it for the notification preview.
  private const val MAX_INLINE_SHARE_BYTES = 64 * 1024
  private const val DIRECTORY_WAIT_MS = 60_000L
  private const val DIRECTORY_REQUIRED =
      "Choose a Taildrop directory on the receiving Android device, then retry."

  private var appContext: Context? = null
  // Both the readiness gate and every file op read this, so a transfer can't pass the gate and then
  // resolve against a different root.
  @Volatile private var savedUri: String? = null

  @JvmStatic
  fun init(context: Context, uri: String) {
    appContext = context.applicationContext
    savedUri = uri
    Libtailscale.setShareFileHelper(this)
    TSLog.d("ShareFileHelper", "init ShareFileHelper with savedUri: $savedUri")
  }

  private val directoryLock = Any()
  private var directoryVersion = 0L // Guarded by directoryLock.
  private val directoryReady = MutableStateFlow<CompletableDeferred<Unit>?>(null)
  val taildropDirectoryPending = directoryReady.map { it != null }

  private fun hasValidTaildropDir(root: String?): Boolean {
    val uri = root?.let(Uri::parse) ?: return false

    // Only SAF tree URIs are supported
    if (uri.scheme != "content") {
      TSLog.w("ShareFileHelper", "Invalid URI scheme for taildrop dir: ${uri.scheme}")
      return false
    }

    val context = appContext ?: return false
    val docFile = DocumentFile.fromTreeUri(context, uri)

    if (docFile == null || !docFile.exists() || !docFile.canWrite()) {
      TSLog.w("ShareFileHelper", "Stored taildrop URI is invalid or inaccessible: $uri")
      return false
    }

    return true
  }

  fun cancelDirectoryRequest() {
    val ready =
        synchronized(directoryLock) {
          val pending = directoryReady.value
          directoryReady.value = null
          pending
        }
    ready?.completeExceptionally(IOException(DIRECTORY_REQUIRED))
  }

  private suspend fun waitUntilTaildropDirReady() {
    while (true) {
      val (root, version) = synchronized(directoryLock) { savedUri to directoryVersion }
      val isValid = hasValidTaildropDir(root)

      val ready =
          synchronized(directoryLock) {
            if (version != directoryVersion) return@synchronized null
            if (isValid) return

            directoryReady.value ?: CompletableDeferred<Unit>().also { directoryReady.value = it }
          } ?: continue

      withTimeoutOrNull(DIRECTORY_WAIT_MS.milliseconds) { ready.await() }
          ?: throw IOException(DIRECTORY_REQUIRED)
      return
    }
  }

  @Throws(IOException::class)
  private fun openWriterFD(fileName: String, offset: Long): Pair<String, SeekableOutputStream> {
    val ctx = appContext ?: throw IOException("App context not initialized")
    val dirUri = savedUri ?: throw IOException("No directory URI")
    val dir =
        DocumentFile.fromTreeUri(ctx, dirUri.toUri())
            ?: throw IOException("Invalid tree URI: $dirUri")
    val file =
        dir.findFile(fileName)
            ?: dir.createFile("application/octet-stream", fileName)
            ?: throw IOException("Failed to create file: $fileName")
    val pfd =
        ctx.contentResolver.openFileDescriptor(file.uri, "rw")
            ?: throw IOException("Failed to open file descriptor for ${file.uri}")
    val fos = FileOutputStream(pfd.fileDescriptor)
    if (offset != 0L) fos.channel.position(offset) else fos.channel.truncate(0)
    return file.uri.toString() to SeekableOutputStream(fos, pfd)
  }

  private val currentUri = ConcurrentHashMap<String, String>()

  @Throws(IOException::class)
  override fun openFileWriter(fileName: String, offset: Long): libtailscale.OutputStream {
    runBlocking { waitUntilTaildropDirReady() }
    val (uri, stream) = openWriterFD(fileName, offset)
    currentUri[fileName] = uri
    return OutputStreamAdapter(stream)
  }

  @Throws(IOException::class)
  override fun getFileURI(fileName: String): String {
    runBlocking { waitUntilTaildropDirReady() }
    currentUri[fileName]?.let {
      return it
    }
    val ctx = appContext ?: throw IOException("App context not initialized")
    val dirStr = savedUri ?: throw IOException("No saved directory URI")
    val dir =
        DocumentFile.fromTreeUri(ctx, dirStr.toUri())
            ?: throw IOException("Invalid tree URI: $dirStr")
    val file = dir.findFile(fileName) ?: throw IOException("File not found: $fileName")
    val uri = file.uri.toString()
    currentUri[fileName] = uri
    return uri
  }

  @Throws(IOException::class)
  override fun renameFile(oldPath: String, targetName: String): String {
    val ctx = appContext ?: throw IOException("not initialized")
    val dirUri = savedUri ?: throw IOException("directory not set")
    val srcUri = oldPath.toUri()
    val dir =
        DocumentFile.fromTreeUri(ctx, dirUri.toUri())
            ?: throw IOException("cannot open dir $dirUri")

    var finalName = targetName
    dir.findFile(finalName)?.let { existing ->
      if (lengthOfUri(ctx, existing.uri) == 0L) {
        existing.delete()
      } else {
        finalName = generateNewFilename(finalName)
      }
    }

    try {
      DocumentsContract.renameDocument(ctx.contentResolver, srcUri, finalName)?.also { newUri ->
        runCatching { ctx.contentResolver.delete(srcUri, null, null) }
        cleanupPartials(dir, targetName)
        maybeNotifyInlineShare(ctx, newUri.toString(), targetName)
        return newUri.toString()
      }
    } catch (e: Exception) {
      TSLog.w(
          "renameFile",
          "renameDocument fallback triggered for $srcUri -> $finalName: ${e.message}",
      )
    }

    val dest =
        dir.createFile("application/octet-stream", finalName)
            ?: throw IOException("createFile failed for $finalName")

    ctx.contentResolver.openInputStream(srcUri).use { inp ->
      ctx.contentResolver.openOutputStream(dest.uri, "w").use { out ->
        if (inp == null || out == null) {
          dest.delete()
          throw IOException("Unable to open output stream for URI: ${dest.uri}")
        }
        inp.copyTo(out)
      }
    }

    ctx.contentResolver.delete(srcUri, null, null)
    cleanupPartials(dir, targetName)
    maybeNotifyInlineShare(ctx, dest.uri.toString(), targetName)
    return dest.uri.toString()
  }

  // Inline shares are saved like any other Taildrop file; this only adds the notification
  // and inbox entry on top. Anything unreadable or undecodable just stays a plain file.
  private fun maybeNotifyInlineShare(ctx: Context, uri: String, targetName: String) {
    if (!InlineShare.matches(targetName)) return
    val parsed = runCatching { uri.toUri() }.getOrNull() ?: return
    val size = runCatching { lengthOfUri(ctx, parsed) }.getOrDefault(-1L)
    if (size > MAX_INLINE_SHARE_BYTES) {
      TSLog.w("ShareFileHelper", "inline share $targetName too large to decode ($size bytes)")
      return
    }
    val bytes =
        runCatching { ctx.contentResolver.openInputStream(parsed)?.use { it.readBytes() } }
            .onFailure { TSLog.w("ShareFileHelper", "inline share read failed: $it") }
            .getOrNull() ?: return
    val share =
        InlineShare.decode(targetName, bytes)
            ?: run {
              TSLog.w("ShareFileHelper", "inline share decode failed: $targetName, ${bytes.size}B")
              return
            }
    val pending = PendingInlineShare(kind = share.kind, content = share.content, uri = uri)
    Notifier.appendInlineShare(pending)
    TaildropNotifier.notify(ctx, pending)
  }

  private fun lengthOfUri(ctx: Context, uri: Uri): Long =
      ctx.contentResolver.openAssetFileDescriptor(uri, "r").use { it?.length ?: -1 }

  // delete any stray “.partial” files for this base name
  private fun cleanupPartials(dir: DocumentFile, base: String) {
    for (child in dir.listFiles()) {
      val n = child.name ?: continue
      if (n.endsWith(".partial") && n.contains(base, ignoreCase = false)) {
        child.delete()
      }
    }
  }

  @Throws(IOException::class)
  override fun deleteFile(uri: String) {
    val parsed = uri.toUri()
    // Cache-dir plain files
    if (parsed.scheme == "file") {
      parsed.path?.let { File(it).delete() }
      return
    }
    runBlocking { waitUntilTaildropDirReady() }
    val ctx = appContext ?: throw IOException("DeleteFile: not initialized")
    val doc =
        DocumentFile.fromSingleUri(ctx, parsed)
            ?: throw IOException("DeleteFile: cannot resolve URI $parsed")
    if (!doc.delete()) {
      throw IOException("DeleteFile: delete() returned false for $parsed")
    }
  }

  @Throws(IOException::class)
  override fun getFileInfo(fileName: String): String {
    val context = appContext ?: throw IOException("app context not initialized")
    val dirUri = savedUri ?: throw IOException("SAF URI not initialized")
    val dir =
        DocumentFile.fromTreeUri(context, dirUri.toUri())
            ?: throw IOException("could not resolve SAF root")
    val file =
        dir.findFile(fileName) ?: throw IOException("file \"$fileName\" not found in SAF directory")
    val name = file.name ?: throw IOException("file name missing for $fileName")
    val size = file.length()
    val modTime = file.lastModified()
    return """{"name":${JSONObject.quote(name)},"size":$size,"modTime":$modTime}"""
  }

  fun generateNewFilename(filename: String): String {
    val dotIndex = filename.lastIndexOf('.')
    val baseName = if (dotIndex != -1) filename.substring(0, dotIndex) else filename
    val extension = if (dotIndex != -1) filename.substring(dotIndex) else ""
    val uuid = UUID.randomUUID()
    return "$baseName-$uuid$extension"
  }

  fun listPartialFiles(suffix: String): Array<String> {
    val context = appContext ?: return emptyArray()
    val rootUri = savedUri ?: return emptyArray()
    val dir = DocumentFile.fromTreeUri(context, rootUri.toUri()) ?: return emptyArray()
    return dir.listFiles()
        .filter { it.name?.endsWith(suffix) == true }
        .mapNotNull { it.name }
        .toTypedArray()
  }

  @Throws(IOException::class)
  override fun listFilesJSON(suffix: String): String {
    val list = listPartialFiles(suffix)
    if (list.isEmpty()) {
      throw IOException("no files found matching suffix \"$suffix\"")
    }
    return list.joinToString(prefix = "[\"", separator = "\",\"", postfix = "\"]")
  }

  @Throws(IOException::class)
  override fun openFileReader(name: String): libtailscale.InputStream {
    val context = appContext ?: throw IOException("app context not initialized")
    val rootUri = savedUri ?: throw IOException("SAF URI not initialized")
    val dir =
        DocumentFile.fromTreeUri(context, rootUri.toUri())
            ?: throw IOException("could not open SAF root")
    val suffix = name.substringAfterLast('.', ".$name")
    val file =
        dir.listFiles().firstOrNull {
          val fname = it.name ?: return@firstOrNull false
          fname.endsWith(suffix, ignoreCase = false)
        } ?: throw IOException("no file ending with \"$suffix\" in SAF directory")
    val inStream =
        context.contentResolver.openInputStream(file.uri)
            ?: throw IOException("openInputStream returned null for ${file.uri}")
    return InputStreamAdapter(inStream)
  }

  // Publishes the root before waking waiters, so a resumed transfer never sees the old one.
  fun setUri(uri: String) {
    val ready =
        synchronized(directoryLock) {
          savedUri = uri
          directoryVersion++
          val pending = directoryReady.value
          directoryReady.value = null
          pending
        }

    ready?.complete(Unit)
  }

  private class SeekableOutputStream(
      private val fos: FileOutputStream,
      private val pfd: ParcelFileDescriptor,
  ) : OutputStream() {
    private var closed = false

    override fun write(b: Int) = fos.write(b)

    override fun write(b: ByteArray) = fos.write(b)

    override fun write(b: ByteArray, off: Int, len: Int) {
      fos.write(b, off, len)
    }

    override fun close() {
      if (!closed) {
        closed = true
        try {
          fos.flush()
          fos.fd.sync() // blocks until data + metadata are durable
        } finally {
          fos.close()
          pfd.close()
        }
      }
    }

    override fun flush() = fos.flush()
  }
}
