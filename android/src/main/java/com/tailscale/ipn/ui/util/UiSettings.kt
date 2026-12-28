// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.util

import android.content.Context
import android.content.SharedPreferences
import com.tailscale.ipn.UninitializedApp

// Device-local SSH user names.
object UiSettings {
  private const val PREFS_NAME = "ui_settings"
  private const val KEY_SSH_USER_PREFIX = "sshUser:"
  private const val KEY_SSH_USER_LAST = "sshUserLast"

  private val prefs: SharedPreferences by lazy {
    UninitializedApp.get().getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)
  }

  // User name last used to SSH to host, falling back to the last one used for any host.
  fun sshUser(host: String): String =
      prefs.getString(KEY_SSH_USER_PREFIX + host, null) ?: prefs.getString(KEY_SSH_USER_LAST, "")!!

  fun setSshUser(host: String, user: String) {
    prefs
        .edit()
        .putString(KEY_SSH_USER_PREFIX + host, user)
        .putString(KEY_SSH_USER_LAST, user)
        .apply()
  }
}
