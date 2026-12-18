// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn

import android.content.SharedPreferences
import android.net.Uri
import androidx.core.content.edit
import androidx.core.net.toUri
import com.tailscale.ipn.util.TSLog
import java.io.IOException
import java.security.GeneralSecurityException
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow

class TaildropDirectoryStore(private val prefs: SharedPreferences) {
  // Key to store the SAF URI in EncryptedSharedPreferences.
  private val PREF_KEY_SAF_URI = "saf_directory_uri"

  private val _currentDir = MutableStateFlow(persisted()?.toString())
  val currentDir: StateFlow<String?> = _currentDir

  @Throws(IOException::class, GeneralSecurityException::class)
  fun save(directoryUri: Uri) {
    prefs.edit(commit = true) { putString(PREF_KEY_SAF_URI, directoryUri.toString()) }
    _currentDir.value = directoryUri.toString()
  }

  @Throws(IOException::class, GeneralSecurityException::class)
  fun persisted(): Uri? {
    val uriString = prefs.getString(PREF_KEY_SAF_URI, null) ?: return null

    return try {
      uriString.toUri()
    } catch (e: Exception) {
      // Malformed URI in prefs — log and wipe the bad value
      TSLog.w("TaildropDirectoryStore", "persisted: invalid URI in prefs: $uriString; clearing")
      prefs.edit { remove(PREF_KEY_SAF_URI) }
      null
    }
  }
}
