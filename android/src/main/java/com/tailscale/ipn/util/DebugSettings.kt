// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn.util

import android.content.Context
import android.content.pm.ApplicationInfo
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.os.Debug
import android.provider.Settings
import com.tailscale.ipn.BuildConfig
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow

// Debug-only conveniences. Nothing here changes device-wide settings.
object DebugSettings {
  private const val PREFS = "debug_settings"
  private const val KEEP_SCREEN_ON = "keep_screen_on"

  private val _keepScreenOn = MutableStateFlow(false)
  // Applies only while an app window is visible, via View.keepScreenOn. Release
  // builds never enable it.
  val keepScreenOn: StateFlow<Boolean> = _keepScreenOn.asStateFlow()

  val supported: Boolean
    get() = BuildConfig.DEBUG

  fun load(context: Context) {
    _keepScreenOn.value =
        supported &&
            context
                .getSharedPreferences(PREFS, Context.MODE_PRIVATE)
                .getBoolean(KEEP_SCREEN_ON, false)
  }

  fun setKeepScreenOn(context: Context, on: Boolean) {
    if (!supported) return
    context
        .getSharedPreferences(PREFS, Context.MODE_PRIVATE)
        .edit()
        .putBoolean(KEEP_SCREEN_ON, on)
        .apply()
    _keepScreenOn.value = on
  }

  data class Status(
      val appDebuggable: Boolean,
      val adbEnabled: Boolean?,
      val wirelessAdbEnabled: Boolean?,
      val debuggerAttached: Boolean,
      val waitingForDebugger: Boolean,
  )

  // Distinguishes the app's debug build, the device's ADB settings and an
  // attached JVM debugger. Settings may be unreadable on some builds.
  fun status(context: Context): Status {
    fun global(name: String): Boolean? =
        try {
          Settings.Global.getInt(context.contentResolver, name) == 1
        } catch (_: Exception) {
          null
        }
    return Status(
        appDebuggable = (context.applicationInfo.flags and ApplicationInfo.FLAG_DEBUGGABLE) != 0,
        adbEnabled = global(Settings.Global.ADB_ENABLED),
        wirelessAdbEnabled = global("adb_wifi_enabled"),
        debuggerAttached = Debug.isDebuggerConnected(),
        waitingForDebugger = Debug.waitingForDebugger(),
    )
  }

  data class Underlay(val transport: String, val iface: String?, val addresses: List<String>)

  // Physical (non-VPN) networks and their addresses, for local display only.
  // Android tools such as Wireless debugging may show the VPN interface
  // address instead; these are the addresses other devices reach.
  @Suppress("DEPRECATION")
  fun underlayNetworks(context: Context): List<Underlay> {
    val cm = context.getSystemService(ConnectivityManager::class.java) ?: return emptyList()
    return cm.allNetworks.mapNotNull { network ->
      val caps = cm.getNetworkCapabilities(network) ?: return@mapNotNull null
      if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) return@mapNotNull null
      if (!caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)) return@mapNotNull null
      val transport =
          when {
            caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> "Wi-Fi"
            caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> "Mobile data"
            caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) -> "Ethernet"
            else -> "Network"
          }
      val lp = cm.getLinkProperties(network)
      Underlay(
          transport,
          lp?.interfaceName,
          lp?.linkAddresses
              ?.map { it.address }
              ?.filter { !it.isLinkLocalAddress }
              // IPv4 first: that is usually the address to reach on a LAN.
              ?.sortedBy { if (it is java.net.Inet4Address) 0 else 1 }
              ?.mapNotNull { it.hostAddress } ?: emptyList(),
      )
    }
  }
}
