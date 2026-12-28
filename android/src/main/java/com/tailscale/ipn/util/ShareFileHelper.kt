// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn.util

import android.content.Context
import android.net.Uri
import android.os.ParcelFileDescriptor
import android.provider.DocumentsContract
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
import kotlinx.coroutines.CompletableDeferred
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.flow.Flow
import kotlinx.coroutines.flow.MutableSharedFlow
import kotlinx.coroutines.launch
import kotlinx.coroutines.runBlocking
import libtailscale.Libtailscale
import org.json.JSONObject

data class SafFile(val fd: Int, val uri: String)

object ShareFileHelper : libtailscale.ShareFileHelper, libtailscale.ProfileShareFileHelpers {
  // Cap on reading a received file back to decode it for the notification preview.
  private const val MAX_INLINE_SHARE_BYTES = 64 * 1024
  // Must match taildropDirName in libtailscale/multiprofile.go.
  private const val PROFILE_DIR_PREFIX = "Tailscale "

  private var appContext: Context? = null
  private var app: libtailscale.Application? = null
  // Both the readiness gate and every file op read this, so a transfer can't pass the gate and then
  // resolve against a different root.
  @Volatile private var savedUri: String? = null
  private var scope: CoroutineScope? = null

  @JvmStatic
  fun init(context: Context, app: libtailscale.Application, uri: String, appScope: CoroutineScope) {
    appContext = context.applicationContext
    this.app = app
    savedUri = uri
    scope = appScope
    Libtailscale.setShareFileHelper(this)
    Libtailscale.setProfileShareFileHelpers(this)
    TSLog.d("ShareFileHelper", "init ShareFileHelper with savedUri: $savedUri")
  }

  // A simple data class that holds a SAF OutputStream along with its URI.
  data class SafStream(val uri: String, val stream: OutputStream)

  val taildropPrompt = MutableSharedFlow<Unit>(replay = 1)

  fun observeTaildropPrompt(): Flow<Unit> = taildropPrompt

  @Volatile private var directoryReady: CompletableDeferred<Unit>? = null

  fun hasValidTaildropDir(): Boolean = hasValidTaildropDir(log = true)

  // log is false for status polling, which checks often.
  private fun hasValidTaildropDir(log: Boolean): Boolean {
    val uri = savedUri?.let(Uri::parse) ?: return false

    // Only SAF tree URIs are supported
    if (uri.scheme != "content") {
      if (log) TSLog.w("ShareFileHelper", "Invalid URI scheme for taildrop dir: ${uri.scheme}")
      return false
    }

    val context = appContext ?: return false
    val docFile =
        try {
          DocumentFile.fromTreeUri(context, uri)
        } catch (_: IllegalArgumentException) {
          null
        }

    if (docFile == null || !docFile.exists() || !docFile.canWrite()) {
      if (log) TSLog.w("ShareFileHelper", "Stored taildrop URI is invalid or inaccessible")
      return false
    }

    return true
  }

  private suspend fun waitUntilTaildropDirReady() {
    if (!hasValidTaildropDir()) {
      if (directoryReady?.isActive != true) {
        directoryReady = CompletableDeferred()
        scope?.launch { taildropPrompt.emit(Unit) }
      }
      directoryReady?.await()
    }
  }

  // Resolves the Taildrop root, or a profile's subdirectory of it. Experimental
  // simultaneous-tailnet builds give each secondary profile its own subdirectory,
  // so their received files and partial transfers never mix with the primary's.
  @Throws(IOException::class)
  private fun taildropDir(ctx: Context, subdir: String?): DocumentFile {
    val dirUri = savedUri ?: throw IOException("No directory URI")
    val root =
        DocumentFile.fromTreeUri(ctx, Uri.parse(dirUri))
            ?: throw IOException("Invalid tree URI: $dirUri")
    if (subdir == null) return root
    require(subdir.isNotEmpty() && !subdir.contains('/')) { "invalid profile directory" }
    findProfileDir(root.listFiles().toList(), subdir)?.let {
      return it
    }
    root.findFile(subdir)?.let { throw IOException("profile directory name is taken by a file") }
    return root.createDirectory(subdir) ?: throw IOException("could not create $subdir")
  }

  // Finds a profile's directory: "Tailscale <id>", or the earlier
  // "Tailscale <login> <id>" layout for the same profile ID, so files received
  // before directory names became ID-only stay where they are.
  internal fun findProfileDir(children: List<DocumentFile>, subdir: String): DocumentFile? {
    val id = subdir.removePrefix(PROFILE_DIR_PREFIX)
    val dirs = children.filter { it.isDirectory }
    dirs
        .firstOrNull { it.name == subdir }
        ?.let {
          return it
        }
    if (id == subdir || id.isEmpty() || id.contains(' ')) return null
    return dirs.firstOrNull {
      val n = it.name ?: return@firstOrNull false
      // Legacy login names had spaces replaced, so the ID follows the only
      // space after the login name.
      n.startsWith(PROFILE_DIR_PREFIX) &&
          n.endsWith(" $id") &&
          !n.removePrefix(PROFILE_DIR_PREFIX).removeSuffix(" $id").contains(' ')
    }
  }

  // Requires uri to name a file directly inside dir, so a profile's
  // operations cannot rename or delete another profile's or the primary's
  // files.
  @Throws(IOException::class)
  internal fun requireChild(dir: DocumentFile, uri: Uri) {
    val target = uri.toString()
    if (dir.listFiles().none { it.isFile && it.uri.toString() == target }) {
      throw IOException("file is outside this account's Taildrop folder")
    }
  }

  // Secondary accounts never wait for a folder: without one, their transfers
  // fail now and the Tailnets screen asks for a folder.
  @Throws(IOException::class)
  private fun requireFolder() {
    if (!hasValidTaildropDir()) throw IOException("Taildrop folder unavailable")
  }

  override fun folderAvailable(): Boolean = hasValidTaildropDir(log = false)

  private fun cacheKey(subdir: String?, fileName: String) =
      if (subdir == null) fileName else "$subdir/$fileName"

  override fun forProfile(directoryName: String): libtailscale.ShareFileHelper =
      ProfileHelper(directoryName)

  // Taildrop storage for one secondary profile. Secondary accounts only
  // receive files; sending uses the primary account.
  private class ProfileHelper(private val subdir: String) : libtailscale.ShareFileHelper {
    override fun openFileWriter(fileName: String, offset: Long): libtailscale.OutputStream {
      requireFolder()
      return openFileWriterIn(subdir, fileName, offset)
    }

    override fun getFileURI(fileName: String): String {
      requireFolder()
      return getFileURIIn(subdir, fileName)
    }

    override fun renameFile(oldPath: String, targetName: String): String {
      requireFolder()
      return renameFileIn(subdir, oldPath, targetName)
    }

    override fun listFilesJSON(suffix: String) = listFilesJSONIn(subdir, suffix)

    override fun openFileReader(name: String): libtailscale.InputStream {
      requireFolder()
      return openFileReaderIn(subdir, name)
    }

    override fun deleteFile(uri: String) {
      requireFolder()
      deleteFileIn(subdir, uri)
    }

    override fun getFileInfo(fileName: String) = getFileInfoIn(subdir, fileName)
  }

  // A helper function that opens or creates a SafStream for a given file.
  private fun openSafFileOutputStream(fileName: String): Pair<String, OutputStream?> {
    val context = appContext ?: return "" to null
    val dirUri = savedUri ?: return "" to null
    val dir = DocumentFile.fromTreeUri(context, Uri.parse(dirUri)) ?: return "" to null
    val file =
        dir.findFile(fileName)
            ?: dir.createFile("application/octet-stream", fileName)
            ?: return "" to null
    val os = context.contentResolver.openOutputStream(file.uri, "rw")
    return file.uri.toString() to os
  }

  @Throws(IOException::class)
  private fun openWriterFD(
      subdir: String?,
      fileName: String,
      offset: Long,
  ): Pair<String, SeekableOutputStream> {
    val ctx = appContext ?: throw IOException("App context not initialized")
    val dir = taildropDir(ctx, subdir)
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
  override fun openFileWriter(fileName: String, offset: Long): libtailscale.OutputStream =
      openFileWriterIn(null, fileName, offset)

  @Throws(IOException::class)
  private fun openFileWriterIn(
      subdir: String?,
      fileName: String,
      offset: Long,
  ): libtailscale.OutputStream {
    runBlocking { waitUntilTaildropDirReady() }
    val (uri, stream) = openWriterFD(subdir, fileName, offset)
    currentUri[cacheKey(subdir, fileName)] = uri
    return OutputStreamAdapter(stream)
  }

  @Throws(IOException::class)
  override fun getFileURI(fileName: String): String = getFileURIIn(null, fileName)

  @Throws(IOException::class)
  private fun getFileURIIn(subdir: String?, fileName: String): String {
    runBlocking { waitUntilTaildropDirReady() }
    currentUri[cacheKey(subdir, fileName)]?.let {
      return it
    }
    val ctx = appContext ?: throw IOException("App context not initialized")
    val dir = taildropDir(ctx, subdir)
    val file = dir.findFile(fileName) ?: throw IOException("File not found: $fileName")
    val uri = file.uri.toString()
    currentUri[cacheKey(subdir, fileName)] = uri
    return uri
  }

  @Throws(IOException::class)
  override fun renameFile(oldPath: String, targetName: String): String =
      renameFileIn(null, oldPath, targetName)

  @Throws(IOException::class)
  private fun renameFileIn(subdir: String?, oldPath: String, targetName: String): String {
    val ctx = appContext ?: throw IOException("not initialized")
    val srcUri = Uri.parse(oldPath)
    val dir = taildropDir(ctx, subdir)
    requireChild(dir, srcUri)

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
    val parsed = runCatching { Uri.parse(uri) }.getOrNull() ?: return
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

  @Throws(IOException::class) override fun deleteFile(uri: String) = deleteFileIn(null, uri)

  @Throws(IOException::class)
  private fun deleteFileIn(subdir: String?, uri: String) {
    val parsed = Uri.parse(uri)
    // Cache-dir plain files; SAF can't resolve them. Profiles never use them.
    if (subdir == null && parsed.scheme == "file") {
      parsed.path?.let { File(it).delete() }
      return
    }
    if (subdir == null) runBlocking { waitUntilTaildropDirReady() }
    val ctx = appContext ?: throw IOException("DeleteFile: not initialized")
    requireChild(taildropDir(ctx, subdir), parsed)
    val doc =
        DocumentFile.fromSingleUri(ctx, parsed)
            ?: throw IOException("DeleteFile: cannot resolve URI $parsed")
    if (!doc.delete()) {
      throw IOException("DeleteFile: delete() returned false for $parsed")
    }
  }

  @Throws(IOException::class)
  override fun getFileInfo(fileName: String): String = getFileInfoIn(null, fileName)

  @Throws(IOException::class)
  private fun getFileInfoIn(subdir: String?, fileName: String): String {
    val context = appContext ?: throw IOException("app context not initialized")
    val dir = taildropDir(context, subdir)
    val file =
        dir.findFile(fileName) ?: throw IOException("file \"$fileName\" not found in SAF directory")
    val name = file.name ?: throw IOException("file name missing for $fileName")
    val size = file.length()
    val modTime = file.lastModified()
    return """{"name":${JSONObject.quote(name)},"size":$size,"modTime":$modTime}"""
  }

  private fun jsonEscape(s: String): String {
    return JSONObject.quote(s)
  }

  fun generateNewFilename(filename: String): String {
    val dotIndex = filename.lastIndexOf('.')
    val baseName = if (dotIndex != -1) filename.substring(0, dotIndex) else filename
    val extension = if (dotIndex != -1) filename.substring(dotIndex) else ""
    val uuid = UUID.randomUUID()
    return "$baseName-$uuid$extension"
  }

  fun listPartialFiles(suffix: String): Array<String> = listPartialFilesIn(null, suffix)

  private fun listPartialFilesIn(subdir: String?, suffix: String): Array<String> {
    val context = appContext ?: return emptyArray()
    val dir =
        try {
          taildropDir(context, subdir)
        } catch (_: Exception) {
          return emptyArray()
        }
    return dir.listFiles()
        // Profile subdirectories are not files of the primary.
        .filter { it.isFile && it.name?.endsWith(suffix) == true }
        .mapNotNull { it.name }
        .toTypedArray()
  }

  @Throws(IOException::class)
  override fun listFilesJSON(suffix: String): String = listFilesJSONIn(null, suffix)

  @Throws(IOException::class)
  private fun listFilesJSONIn(subdir: String?, suffix: String): String {
    val list = listPartialFilesIn(subdir, suffix)
    if (list.isEmpty()) {
      throw IOException("no files found matching suffix \"$suffix\"")
    }
    return list.joinToString(prefix = "[\"", separator = "\",\"", postfix = "\"]")
  }

  @Throws(IOException::class)
  override fun openFileReader(name: String): libtailscale.InputStream = openFileReaderIn(null, name)

  @Throws(IOException::class)
  private fun openFileReaderIn(subdir: String?, name: String): libtailscale.InputStream {
    val context = appContext ?: throw IOException("app context not initialized")
    val dir = taildropDir(context, subdir)
    // Exact name: Taildrop reads back a specific partial file to resume it,
    // and another sender's partial must never be hashed in its place.
    val file = findExactFile(dir, name) ?: throw IOException("file \"$name\" not found")
    val inStream =
        context.contentResolver.openInputStream(file.uri)
            ?: throw IOException("openInputStream returned null for ${file.uri}")
    return InputStreamAdapter(inStream)
  }

  internal fun findExactFile(dir: DocumentFile, name: String): DocumentFile? =
      dir.listFiles().firstOrNull { it.isFile && it.name == name }

  // Publishes the root before waking waiters, so a resumed transfer never sees the old one.
  fun setUri(uri: String) {
    savedUri = uri
    directoryReady?.takeIf { !it.isCompleted }?.complete(Unit)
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
