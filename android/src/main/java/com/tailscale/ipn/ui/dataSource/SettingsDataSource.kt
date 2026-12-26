// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.dataSource

import com.tailscale.ipn.App
import com.tailscale.ipn.ui.localapi.Client
import com.tailscale.ipn.ui.model.Ipn
import com.tailscale.ipn.ui.model.IpnState
import com.tailscale.ipn.ui.model.Netmap
import com.tailscale.ipn.ui.notifier.Notifier
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import libtailscale.Libtailscale

interface SettingsDataSource {
  val netmap: StateFlow<Netmap.NetworkMap?>
  val prefs: StateFlow<Ipn.Prefs?>

  fun tailnetLockStatus(
      scope: CoroutineScope,
      callback: (Result<IpnState.NetworkLockStatus>) -> Unit,
  )

  fun isClientLoggingEnabled(): Boolean

  fun setClientLoggingEnabled(enabled: Boolean)

  /** Whether this build has the fast path. */
  fun isFastPathAvailable(): Boolean

  fun isFastPathEnabled(): Boolean

  /** Returns a job that ends once the setting has been applied. */
  fun setFastPathEnabled(enabled: Boolean): Job

  /** Why the fast path does not run although it is enabled, or an empty string. */
  suspend fun fastPathOffReason(): String
}

class SettingsDataSourceImpl : SettingsDataSource {
  override val netmap = Notifier.netmap
  override val prefs = Notifier.prefs

  override fun tailnetLockStatus(
      scope: CoroutineScope,
      callback: (Result<IpnState.NetworkLockStatus>) -> Unit,
  ) {
    Client(scope).tailnetLockStatus(callback)
  }

  override fun isClientLoggingEnabled() = App.get().isClientLoggingEnabled

  override fun setClientLoggingEnabled(enabled: Boolean) {
    App.get().updateIsClientLoggingEnabled(enabled)
  }

  override fun isFastPathAvailable() = Libtailscale.fastPathAvailable()

  override fun isFastPathEnabled() = App.get().isFastPathEnabled()

  override fun setFastPathEnabled(enabled: Boolean): Job {
    val app = App.get()
    app.updateFastPathEnabled(enabled)
    // Switching off waits for the native thread. The setting is read there, so that the last of
    // several quick changes wins.
    return app.applicationScope.launch(Dispatchers.IO) {
      Libtailscale.setFastPathEnabled(app.isFastPathEnabled())
    }
  }

  override suspend fun fastPathOffReason(): String =
      withContext(Dispatchers.IO) { Libtailscale.fastPathOffReason() }
}
