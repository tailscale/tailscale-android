// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn

import android.app.Activity
import android.content.Intent
import android.net.VpnService
import android.os.Bundle
import android.widget.Toast
import com.tailscale.ipn.ui.model.Ipn
import com.tailscale.ipn.ui.notifier.Notifier
import com.tailscale.ipn.util.TSLog
import kotlin.time.Duration.Companion.seconds
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.combine
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull

/**
 * AutomationActivity is a transparent, no-UI trampoline that connects or disconnects the VPN and
 * finishes immediately. It backs the launcher long-press shortcuts and the Android TV on/off tile,
 * and can also be invoked from Samsung Modes and Routines or Tasker.
 *
 * It is an activity rather than an extension of [IPNReceiver]'s broadcasts because starting an
 * activity reliably wakes an app that the OS has force-stopped or put into deep sleep, e.g. under
 * Samsung battery management. The brief foreground also lets connect start the VPN service without
 * hitting the Android 12+ restriction on starting a foreground service from the background, which
 * the broadcast path can trip when the app has been idle.
 */
class AutomationActivity : Activity() {

  override fun onCreate(savedInstanceState: Bundle?) {
    super.onCreate(savedInstanceState)

    when (intent?.action) {
      IPNReceiver.INTENT_CONNECT_VPN -> connect()
      IPNReceiver.INTENT_DISCONNECT_VPN -> UninitializedApp.get().stopVPN()
      Intent.ACTION_MAIN -> toggle()
      else -> TSLog.w(TAG, "unknown action: ${intent?.action}")
    }

    // Never show any UI: finish before this activity becomes visible.
    finish()
  }

  /**
   * Backs the Android TV tile. The tile can't show state, so say which way it is going, then which
   * exit node is in use once connected.
   */
  private fun toggle() {
    val app = App.get()
    announcement?.cancel()
    if (QuickToggleService.isVPNRunning()) {
      app.toast(app.getString(R.string.disconnecting))
      app.stopVPN()
    } else if (connect()) {
      app.toast(app.getString(R.string.connecting))
      announcement = app.applicationScope.launch(Dispatchers.Main) { announceConnected(app) }
    }
  }

  /**
   * Starts the VPN directly when it is ready and consent is already granted. Otherwise (not set up,
   * or consent not yet granted) opens the app, which handles login and the consent prompt, and
   * returns false.
   */
  private fun connect(): Boolean {
    val app = UninitializedApp.get()
    if (app.isAbleToStartVPN() && VpnService.prepare(this) == null) {
      app.startVPN()
      return true
    }
    launchMainActivity()
    return false
  }

  private fun launchMainActivity() {
    val intent =
        Intent(this, MainActivity::class.java).apply { addFlags(Intent.FLAG_ACTIVITY_NEW_TASK) }
    try {
      startActivity(intent)
    } catch (e: Exception) {
      TSLog.e(TAG, "Failed to launch MainActivity: $e")
    }
  }

  companion object {
    private const val TAG = "AutomationActivity"
    private val CONNECT_TIMEOUT = 30.seconds

    private var announcement: Job? = null

    private suspend fun announceConnected(app: App) {
      withTimeoutOrNull(CONNECT_TIMEOUT) {
        combine(Notifier.state, Notifier.prefs, Notifier.netmap, ::Triple).first {
            (state, prefs, netmap) ->
          // The netmap, which has the exit node's name, can arrive after the VPN is up.
          state == Ipn.State.Running &&
              prefs != null &&
              (prefs.activeExitNodeID == null ||
                  UninitializedApp.getExitNodeName(prefs, netmap) != null)
        }
      } ?: return
      val exitNodeName =
          UninitializedApp.getExitNodeName(Notifier.prefs.value, Notifier.netmap.value)
      app.toast(
          listOfNotNull(
                  app.getString(R.string.connected),
                  exitNodeName?.let { app.getString(R.string.using_exit_node, it) },
              )
              .joinToString("\n")
      )
    }

    private fun App.toast(message: String) {
      Toast.makeText(this, message, Toast.LENGTH_SHORT).show()
    }
  }
}
