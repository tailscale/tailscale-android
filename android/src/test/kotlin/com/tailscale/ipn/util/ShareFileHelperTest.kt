// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.util

import android.content.ContentResolver
import android.content.Context
import android.net.Uri
import android.os.ParcelFileDescriptor
import android.util.Log
import androidx.documentfile.provider.DocumentFile
import java.io.File
import java.io.FileOutputStream
import java.io.IOException
import kotlin.concurrent.thread
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeout
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.Mockito.mockStatic
import org.mockito.kotlin.any
import org.mockito.kotlin.doReturn
import org.mockito.kotlin.mock

class ShareFileHelperTest {
  private val internalDir = "/data/user/0/com.tailscale.ipn/files"
  private val pickedDir = "content://com.android.externalstorage.documents/tree/primary%3ADownload"

  // A transfer that arrives before a folder is picked blocks until setUri. It must resume against
  // the picked folder: setUri has to publish the root before waking it, or the transfer can run
  // first and write to the filesDir fallback.
  @OptIn(ExperimentalCoroutinesApi::class)
  @Test(timeout = 10_000)
  fun transferWaitingForDirectoryUsesPickedDirectory() {
    val file = File.createTempFile("taildrop", ".partial").apply { deleteOnExit() }
    val fileUri = fakeUri("$pickedDir/document/a.partial")
    val fd = FileOutputStream(file).fd
    val pfd = mock<ParcelFileDescriptor> { on { fileDescriptor } doReturn fd }
    val resolver = mock<ContentResolver> { on { openFileDescriptor(fileUri, "rw") } doReturn pfd }
    val ctx = mock<Context> { on { contentResolver } doReturn resolver }
    val partial = mock<DocumentFile> { on { uri } doReturn fileUri }
    val dir =
        mock<DocumentFile> {
          on { exists() } doReturn true
          on { canWrite() } doReturn true
          on { createFile(any(), any()) } doReturn partial
        }

    val logWrapper = TSLog.libtailscaleWrapper
    TSLog.libtailscaleWrapper = mock()

    // State after App.startLibtailscale on a fresh install: no SAF dir, root is filesDir.
    setStatic(ShareFileHelper::class.java, "appContext", ctx)
    setStatic(ShareFileHelper::class.java, "savedUri", internalDir)
    setStatic(ShareFileHelper::class.java, "scope", CoroutineScope(Dispatchers.Default))
    ShareFileHelper.taildropPrompt.resetReplayCache()

    // Static mocks are thread-local, so the transfer runs here and the picker on another thread.
    val logs = mockStatic(Log::class.java)
    val uris = mockStatic(Uri::class.java)
    val docs = mockStatic(DocumentFile::class.java)
    try {
      uris.`when`<Uri> { Uri.parse(any()) }.thenAnswer { fakeUri(it.getArgument(0)) }
      // Mirrors DocumentsContract.getTreeDocumentId, which rejects non-tree URIs.
      docs
          .`when`<DocumentFile> { DocumentFile.fromTreeUri(any(), any()) }
          .thenAnswer {
            val u = it.getArgument<Uri>(1).toString()
            if (u == pickedDir) dir else throw IllegalArgumentException("Invalid URI: $u")
          }

      var rootAtWake: Any? = null
      val picker = thread {
        runBlocking { withTimeout(5_000) { ShareFileHelper.observeTaildropPrompt().first() } }
        // Completion handlers run synchronously inside complete(), so this sees the root exactly
        // when the transfer is released. Waking first loses the race on a busy scheduler.
        (getStatic(ShareFileHelper::class.java, "directoryReady") as Job).invokeOnCompletion {
          rootAtWake = getStatic(ShareFileHelper::class.java, "savedUri")
        }
        // What MainActivity's directoryPickerLauncher callback does once the user picks a folder.
        ShareFileHelper.setUri(pickedDir)
      }

      val result = runCatching { ShareFileHelper.openFileWriter("a.partial", 0).close() }
      picker.join()
      assertEquals(pickedDir, rootAtWake)
      assertTrue("openFileWriter: ${result.exceptionOrNull()}", result.isSuccess)
    } finally {
      docs.close()
      uris.close()
      logs.close()
      TSLog.libtailscaleWrapper = logWrapper
    }
  }

  private fun doc(name: String, dir: Boolean = false, children: List<DocumentFile> = emptyList()) =
      mock<DocumentFile> {
        val u = fakeUri("$pickedDir/document/$name")
        on { this.name } doReturn name
        on { isDirectory } doReturn dir
        on { isFile } doReturn !dir
        on { uri } doReturn u
        on { exists() } doReturn true
        on { canWrite() } doReturn true
        on { listFiles() } doReturn children.toTypedArray()
      }

  // Taildrop resumes by hashing one exact partial file. A suffix match could
  // return another sender's partial transfer.
  @Test
  fun readerUsesExactFileName() {
    val dir =
        doc("root", dir = true, listOf(doc("b.txt.peer2.partial"), doc("a.txt.peer1.partial")))
    assertEquals(
        "a.txt.peer1.partial",
        ShareFileHelper.findExactFile(dir, "a.txt.peer1.partial")?.name,
    )
    assertNull(ShareFileHelper.findExactFile(dir, "c.txt.peer3.partial"))
  }

  // Profile directories are keyed by profile ID; the older layout that
  // included the login name is reused for the same ID only.
  @Test
  fun profileDirectoryStableAndLegacyReuse() {
    val current = doc("Tailscale ab12", dir = true)
    val legacy = doc("Tailscale alice-example.com ab12", dir = true)
    val other = doc("Tailscale bob-example.com b12", dir = true)
    val spaced = doc("Tailscale x y ab12", dir = true)
    val file = doc("Tailscale cd34")
    assertEquals(current, ShareFileHelper.findProfileDir(listOf(legacy, current), "Tailscale ab12"))
    assertEquals(legacy, ShareFileHelper.findProfileDir(listOf(other, legacy), "Tailscale ab12"))
    assertNull(ShareFileHelper.findProfileDir(listOf(other, spaced), "Tailscale ab12"))
    assertNull(ShareFileHelper.findProfileDir(listOf(file), "Tailscale cd34"))
  }

  // Rename and delete only act on files directly inside the scoped folder.
  @Test
  fun renameAndDeleteStayInScopedFolder() {
    val own = doc("own.txt")
    val nested = doc("Tailscale ab12", dir = true, listOf(doc("theirs.txt")))
    val root = doc("root", dir = true, listOf(own, nested))
    ShareFileHelper.requireChild(root, fakeUri("$pickedDir/document/own.txt"))
    for (u in listOf("$pickedDir/document/theirs.txt", "$pickedDir/document/Tailscale ab12")) {
      val e = runCatching { ShareFileHelper.requireChild(root, fakeUri(u)) }.exceptionOrNull()
      assertTrue("accepted $u", e is IOException)
    }
  }

  // Secondary accounts fail at once without a folder instead of waiting for
  // the picker, which only the primary prompts for.
  @Test(timeout = 5_000)
  fun profileTransferFailsPromptlyWithoutFolder() {
    setStatic(ShareFileHelper::class.java, "savedUri", null)
    val helper = ShareFileHelper.forProfile("Tailscale ab12")
    for (op in
        listOf<() -> Unit>(
            { helper.openFileWriter("a.partial", 0) },
            { helper.getFileURI("a.partial") },
            { helper.deleteFile("$pickedDir/document/a") },
            { helper.renameFile("$pickedDir/document/a", "a") },
            { helper.openFileReader("a.partial") },
        )) {
      val e = runCatching(op).exceptionOrNull()
      assertTrue("got $e", e is IOException && e.message == "Taildrop folder unavailable")
    }
    assertEquals(false, ShareFileHelper.folderAvailable())
  }

  private fun fakeUri(s: String): Uri = mock {
    on { scheme } doReturn s.substringBefore("://", "")
    on { toString() } doReturn s
  }

  private fun getStatic(owner: Class<*>, name: String): Any? =
      owner.getDeclaredField(name).apply { isAccessible = true }.get(null)

  private fun setStatic(owner: Class<*>, name: String, value: Any?) {
    owner.getDeclaredField(name).apply { isAccessible = true }.set(null, value)
  }
}
