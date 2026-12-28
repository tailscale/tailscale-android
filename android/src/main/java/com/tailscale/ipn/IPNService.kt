// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn

import android.app.KeyguardManager
import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.content.pm.PackageManager
import android.net.Network
import android.net.VpnService
import android.os.Build
import android.os.PowerManager
import android.system.OsConstants
import androidx.core.content.ContextCompat
import com.tailscale.ipn.mdm.MDMSettings
import com.tailscale.ipn.ui.model.Ipn
import com.tailscale.ipn.ui.notifier.Notifier
import com.tailscale.ipn.util.TSLog
import java.util.UUID
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch
import libtailscale.Libtailscale

open class IPNService : VpnService(), libtailscale.IPNService {
  private val TAG = "IPNService"
  private val randomID: String = UUID.randomUUID().toString()
  private lateinit var app: App
  val scope = CoroutineScope(Dispatchers.IO)
  private var closed = false

  // False while the service only runs in the foreground for an interactive login.
  private var vpnRequested = false
  private var forceEnabledJob: Job? = null

  private val screenOffDisconnect =
      ScreenOffDisconnect(
          isAllowed = {
            vpnRequested &&
                app.isAbleToStartVPN() &&
                app.isDisconnectWhileScreenOffEnabled() &&
                !MDMSettings.forceEnabled.flow.value.value &&
                !(Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q && isLockdownEnabled)
          },
          isPaused = { app.isPausedByScreenOff() },
          setPaused = { paused ->
            app.setPausedByScreenOff(paused)
            // Stay in the foreground while paused, so that Android keeps the service and it gets
            // the unlock broadcast. An always-on VPN is not started as a foreground service.
            if (paused) showForegroundNotification()
          },
          setWantRunning = { app.setWantRunning(it) },
      )

  private val screenReceiver =
      object : BroadcastReceiver() {
        override fun onReceive(context: Context, intent: Intent) {
          val interactive = isInteractive()
          when (intent.action) {
            Intent.ACTION_SCREEN_OFF -> screenOffDisconnect.onScreenOff(interactive)
            Intent.ACTION_SCREEN_ON ->
                screenOffDisconnect.onScreenOn(interactive, isKeyguardLocked())
            Intent.ACTION_USER_PRESENT -> screenOffDisconnect.onUserPresent(interactive)
          }
        }
      }

  private fun isInteractive() = getSystemService(PowerManager::class.java).isInteractive

  private fun isKeyguardLocked() = getSystemService(KeyguardManager::class.java).isKeyguardLocked

  override fun id(): String {
    return randomID
  }

  override fun updateVpnStatus(status: Boolean) {
    app.getAppScopedViewModel().setVpnActive(status)
  }

  override fun onCreate() {
    super.onCreate()
    // grab app to make sure it initializes
    app = App.get()

    NetworkChangeCallback.setUnderlyingNetworkListener { network ->
      updateUnderlyingNetwork(network)
    }

    // Exported because SystemUI, not the system uid, sends USER_PRESENT. All three are protected
    // broadcasts, so other apps cannot send them.
    ContextCompat.registerReceiver(
        this,
        screenReceiver,
        IntentFilter().apply {
          addAction(Intent.ACTION_SCREEN_OFF)
          addAction(Intent.ACTION_SCREEN_ON)
          addAction(Intent.ACTION_USER_PRESENT)
        },
        ContextCompat.RECEIVER_EXPORTED,
    )
    forceEnabledJob =
        app.applicationScope.launch(Dispatchers.Main) {
          MDMSettings.forceEnabled.flow.collect { if (it.value) screenOffDisconnect.resume() }
        }
  }

  override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int =
      when (intent?.action) {
        ACTION_STOP_VPN -> {
          screenOffDisconnect.cancel()
          app.setWantRunning(false)
          close()
          START_NOT_STICKY
        }
        ACTION_RESTART_VPN -> {
          app.setWantRunning(false) {
            close()
            app.startVPN()
          }
          START_NOT_STICKY
        }
        ACTION_START_FOREGROUND_ONLY -> {
          // Start the foreground service notification without creating a VPN tunnel.
          // This is used during interactive login so that Android does not freeze the process
          // or restrict network access while the user completes auth in the browser.
          showForegroundNotification()
          START_NOT_STICKY
        }
        ACTION_START_VPN -> {
          vpnRequested = true
          screenOffDisconnect.cancel()
          showForegroundNotification()
          app.setWantRunning(true)
          Libtailscale.requestVPN(this)
          START_STICKY
        }
        "android.net.VpnService" -> {
          // This means we were started by Android due to Always On VPN.
          // We show a non-foreground notification because we weren't
          // started as a foreground service.
          vpnRequested = true
          screenOffDisconnect.cancel()
          scope.launch {
            // Collect the first value of hideDisconnectAction asynchronously.
            val hideDisconnectAction = MDMSettings.forceEnabled.flow.first()
            val exitNodeName =
                UninitializedApp.getExitNodeName(Notifier.prefs.value, Notifier.netmap.value)
            app.notifyStatus(true, hideDisconnectAction.value, exitNodeName)
          }
          app.setWantRunning(true)
          Libtailscale.requestVPN(this)
          START_STICKY
        }
        else -> {
          // This means that we were restarted after the service was killed
          // (potentially due to OOM).
          if (UninitializedApp.get().isAbleToStartVPN()) {
            vpnRequested = true
            showForegroundNotification()
            App.get()
            Libtailscale.requestVPN(this)
            // Killed while paused: reconnect now or, if the screen is off or locked, on unlock.
            screenOffDisconnect.onScreenOn(isInteractive(), isKeyguardLocked())
            START_STICKY
          } else {
            START_NOT_STICKY
          }
        }
      }

  override fun close() {
    if (closed) return
    closed = true
    Notifier.setState(Ipn.State.Stopping)
    disconnectVPN()
    Libtailscale.serviceDisconnect(this)
  }

  override fun disconnectVPN() {
    stopSelf()
  }

  override fun onDestroy() {
    unregisterReceiver(screenReceiver)
    forceEnabledJob?.cancel()
    NetworkChangeCallback.setUnderlyingNetworkListener(null)
    close()
    updateVpnStatus(false)
    super.onDestroy()
  }

  override fun onRevoke() {
    // VPN permission was granted to another app, so tell the Go backend and then set prepared to be
    // false so that when user attempts to connect again, VpnService.prepare() is called
    screenOffDisconnect.cancel()
    app.setWantRunning(false)
    setVpnPrepared(false)
    close()
    updateVpnStatus(false)
    super.onRevoke()
  }

  private fun setVpnPrepared(isPrepared: Boolean) {
    app.getAppScopedViewModel().setVpnPrepared(isPrepared)
  }

  private fun updateUnderlyingNetwork(network: Network?) {
    val networks = network?.let { arrayOf(it) } ?: emptyArray()
    if (!setUnderlyingNetworks(networks)) {
      TSLog.w(TAG, "Failed to set underlying network: $network")
    } else {
      TSLog.d(TAG, "Set underlying network: $network")
    }
  }

  private fun showForegroundNotification(
      hideDisconnectAction: Boolean,
      exitNodeName: String? = null,
  ) {
    try {
      startForeground(
          UninitializedApp.STATUS_NOTIFICATION_ID,
          UninitializedApp.get().buildStatusNotification(true, hideDisconnectAction, exitNodeName),
      )
    } catch (e: Exception) {
      TSLog.e(TAG, "Failed to start foreground service: $e")
    }
  }

  private fun showForegroundNotification() {
    val hideDisconnectAction = MDMSettings.forceEnabled.flow.value.value
    val exitNodeName = UninitializedApp.getExitNodeName(Notifier.prefs.value, Notifier.netmap.value)
    showForegroundNotification(hideDisconnectAction, exitNodeName)
  }

  private fun configIntent(): PendingIntent {
    return PendingIntent.getActivity(
        this,
        0,
        Intent(this, MainActivity::class.java),
        PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
    )
  }

  private fun allowApp(b: Builder, name: String) {
    try {
      b.addAllowedApplication(name)
    } catch (e: PackageManager.NameNotFoundException) {
      TSLog.e(TAG, "Failed to add allowed application: $e")
    }
  }

  private fun disallowApp(b: Builder, name: String) {
    try {
      b.addDisallowedApplication(name)
    } catch (e: PackageManager.NameNotFoundException) {
      TSLog.e(TAG, "Failed to add disallowed application: $e")
    }
  }

  override fun newBuilder(): VPNServiceBuilder {
    val b: Builder =
        Builder()
            .setConfigureIntent(configIntent())
            .allowFamily(OsConstants.AF_INET)
            .allowFamily(OsConstants.AF_INET6)
    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
      b.setMetered(false) // Inherit the metered status from the underlying networks.
    }

    val underlyingNetwork = NetworkChangeCallback.cachedDefaultNetwork
    b.setUnderlyingNetworks(underlyingNetwork?.let { arrayOf(it) } ?: emptyArray())

    val mdmAllowed =
        MDMSettings.includedPackages.flow.value.value?.split(",")?.map { it.trim() } ?: emptyList()
    val mdmDisallowed =
        MDMSettings.excludedPackages.flow.value.value?.split(",")?.map { it.trim() } ?: emptyList()

    var packagesList: List<String>
    var allowPackages: Boolean
    if (mdmAllowed.isNotEmpty()) {
      // An admin defined a list of packages that are exclusively allowed to be used via
      // Tailscale, so only allow those.
      packagesList = mdmAllowed
      allowPackages = true
      TSLog.d(TAG, "Included application packages were set via MDM: $mdmAllowed")
    } else if (mdmDisallowed.isNotEmpty()) {
      // An admin defined a list of packages that are excluded from accessing Tailscale,
      // so ignore user definitions and only exclude those
      packagesList = mdmDisallowed
      allowPackages = false
      TSLog.d(TAG, "Excluded application packages were set via MDM: $mdmDisallowed")
    } else {
      // Otherwise, prevent user manually disallowed apps from getting their traffic + DNS routed
      // via Tailscale
      packagesList = UninitializedApp.get().selectedPackageNames()
      allowPackages = UninitializedApp.get().allowSelectedPackages()
      TSLog.d(TAG, "Application packages were set by user: $packagesList")
    }

    packagesList =
        packagesForVpnBuilder(
            packagesList = packagesList,
            allowPackages = allowPackages,
            tailscalePackageName = UninitializedApp.get().packageName,
            builtInDisallowedPackages = UninitializedApp.get().builtInDisallowedPackageNames,
        )

    if (allowPackages) {
      for (packageName in packagesList) {
        TSLog.d(TAG, "Including app: $packageName")
        allowApp(b, packageName)
      }
    } else {
      for (packageName in packagesList) {
        TSLog.d(TAG, "Disallowing app: $packageName")
        disallowApp(b, packageName)
      }
    }

    return VPNServiceBuilder(b)
  }

  companion object {
    const val ACTION_START_VPN = "com.tailscale.ipn.START_VPN"
    const val ACTION_STOP_VPN = "com.tailscale.ipn.STOP_VPN"
    const val ACTION_RESTART_VPN = "com.tailscale.ipn.RESTART_VPN"
    const val ACTION_START_FOREGROUND_ONLY = "com.tailscale.ipn.START_FOREGROUND_ONLY"
  }
}

internal fun packagesForVpnBuilder(
    packagesList: List<String>,
    allowPackages: Boolean,
    tailscalePackageName: String,
    builtInDisallowedPackages: List<String>,
): List<String> =
    if (allowPackages) {
      if (packagesList.isEmpty()) {
        emptyList()
      } else {
        (packagesList + tailscalePackageName).distinct()
      }
    } else {
      (packagesList + builtInDisallowedPackages).distinct()
    }
