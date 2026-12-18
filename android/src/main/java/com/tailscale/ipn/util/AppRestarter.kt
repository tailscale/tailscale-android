// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn.util

import android.app.Activity
import android.content.Context
import android.content.Intent
import com.tailscale.ipn.MainActivity
import com.tailscale.ipn.UninitializedApp

// Restarts the app process to change the experimental VPN engine mode, which
// is chosen when the backend is created. The VPN reconnects automatically if
// it was running, and the app reopens on the Tailnets screen.
object AppRestarter {
  private const val PREFS = "multitailnet_restart"
  private const val RESUME_VPN = "resume_vpn"
  const val EXTRA_OPEN_TAILNETS = "open_tailnets"

  fun restart(activity: Activity, vpnWasRunning: Boolean) {
    activity
        .getSharedPreferences(PREFS, Context.MODE_PRIVATE)
        .edit()
        .putBoolean(RESUME_VPN, vpnWasRunning)
        .commit()
    val intent =
        Intent.makeRestartActivityTask(Intent(activity, MainActivity::class.java).component)
            .putExtra(EXTRA_OPEN_TAILNETS, true)
    activity.startActivity(intent)
    TSLog.d("AppRestarter", "restarting process to apply simultaneous tailnets mode")
    Runtime.getRuntime().exit(0)
  }

  // Called from the foreground activity after a restart. Returns whether the
  // VPN should be started again; clears the request either way.
  fun consumeResumeVPN(context: Context): Boolean {
    val prefs = context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
    val resume = prefs.getBoolean(RESUME_VPN, false)
    if (resume) prefs.edit().remove(RESUME_VPN).apply()
    return resume && UninitializedApp.get().isAbleToStartVPN()
  }
}
