// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn.ui.model

import kotlinx.serialization.Serializable

// Status of the experimental simultaneous tailnets integration, served by
// libtailscale/multiprofile.go. Absent fields mean the build does not support it.
class Tailnets {
  @Serializable
  data class Status(
      val available: Boolean = false,
      val enabled: Boolean = false,
      val active: Boolean = false,
      val restartRequired: Boolean = false,
      val composed: Boolean = false,
      val vpn: Vpn = Vpn(),
      val changingPrimary: String = "",
      val primary: String = "",
      val preferred: String = "",
      val profiles: List<Profile> = emptyList(),
      val overlaps: List<Overlap>? = null,
      val logins: List<Login>? = null,
      val gateway: Gateway? = null,
      val dns: Dns? = null,
      val interfaceAddresses: List<String> = emptyList(),
      val destinationDiagnostics: Boolean = false,
      val events: List<Event>? = null,
      val network: Network? = null,
      val saved: Saved? = null,
      val packetsWritten: Long = 0,
      val packetsDropped: Long = 0,
  ) {
    val primaryProfile: Profile?
      get() = profiles.firstOrNull { it.role == ROLE_PRIMARY }

    // Status and events name profiles by ID; names are only resolved here.
    fun nameOf(id: String): String? = profiles.firstOrNull { it.profile.ID == id }?.displayName

    // Ready, not merely an account's engine running: the VPN service holds
    // an interface with the current configuration and the gateway serves it.
    val forwarding: Boolean
      get() = vpn.state == "forwarding" && vpn.ready

    // Ordinary mode uses the primary engine directly, without the composed gateway.
    fun isConnected(profile: Profile): Boolean =
        profile.running &&
            !profile.quarantined &&
            profile.role != ROLE_SAVED &&
            (if (active) forwarding else profile.role == ROLE_PRIMARY)

    fun canMakePrimary(profile: Profile): Boolean =
        active &&
            composed &&
            forwarding &&
            changingPrimary.isEmpty() &&
            profile.role == ROLE_ATTACHED &&
            profile.running &&
            !profile.quarantined &&
            profile.error == null &&
            profile.busy == null

    // Selecting a saved identity is also a recovery action while stopped or
    // degraded. It must not depend on the old account successfully forwarding.
    fun canSwitchAccount(profile: Profile): Boolean =
        active &&
            changingPrimary.isEmpty() &&
            profile.profile.ID != primary &&
            (profile.role == ROLE_SAVED || (!forwarding && profile.role == ROLE_ATTACHED)) &&
            profile.busy == null

    // Saved accounts that the next start tries to restore, with names.
    val restoring: List<Profile>
      get() = profiles.filter { it.savedSelection }
  }

  @Serializable
  data class Vpn(
      // off, stopped, starting, forwarding, degraded or paused.
      val state: String = "off",
      val message: String = "",
      val cause: String? = null,
      val canRetry: Boolean = false,
      val service: Boolean = false,
      val interfaceReady: Boolean = false,
      val applied: Boolean = false,
      val ready: Boolean = false,
  ) {
    val needsAttention: Boolean
      get() = state == "paused" || state == "stopped" || state == "degraded"
  }

  @Serializable
  data class Saved(
      val primary: String = "",
      val preferred: String = "",
      val secondary: List<String>? = null,
  )

  @Serializable
  data class Profile(
      val profile: IpnLocal.LoginProfile,
      val role: String,
      val state: String,
      val busy: String? = null,
      val error: String? = null,
      val quarantined: Boolean = false,
      val addresses: List<String>? = null,
      val magicDNSSuffix: String? = null,
      val tailnet: String? = null,
      val defaultDNS: Boolean = false,
      val preferred: Boolean = false,
      // ready, needs-folder, unavailable or primary.
      val taildrop: String? = null,
      val savedSelection: Boolean = false,
  ) {
    val displayName: String
      get() =
          profile.NetworkProfile?.tailnetNameForDisplay()?.takeIf { it.isNotEmpty() }
              ?: tailnet?.takeIf { it.isNotEmpty() }
              ?: profile.UserProfile.LoginName.ifEmpty { profile.Name }

    val running: Boolean
      get() = state == "Running"
  }

  // Profiles are IDs.
  @Serializable
  data class Overlap(
      val prefix: String,
      val profiles: List<String>,
      val selected: String = "",
  )

  @Serializable
  data class Login(
      val phase: String,
      val profile: String,
      val authURL: String? = null,
      val error: String? = null,
      val name: String? = null,
  ) {
    val finished: Boolean
      get() = phase == "attached" || phase == "failed" || phase == "canceled"
  }

  @Serializable
  data class Gateway(
      val serving: Boolean = false,
      val activeFlows: Long = 0,
      val tcpFlows: Long = 0,
      val udpFlows: Long = 0,
      val dnsFlows: Long = 0,
      val dialFailures: Long = 0,
      val rejectedFlows: Long = 0,
      val limitDrops: Long = 0,
      val writeErrors: Long = 0,
      val readErrors: Long = 0,
      val lastWriteError: String? = null,
      val lastReadError: String? = null,
      val recentFailures: List<FlowFailure>? = null,
  )

  @Serializable
  data class FlowFailure(
      val proto: String,
      val destination: String,
      val error: String,
  )

  @Serializable
  data class Dns(
      val queries: Long = 0,
      val failures: Long = 0,
      val suppressedAnswers: Long = 0,
  )

  @Serializable
  data class Event(
      val at: String,
      val kind: String,
      val level: String,
      val profile: String? = null,
      val message: String,
      val cause: String? = null,
      val repeats: Int = 0,
  )

  @Serializable data class Network(val `interface`: String? = null, val online: Boolean = false)

  companion object {
    const val ROLE_PRIMARY = "primary"
    const val ROLE_ATTACHED = "attached"
    const val ROLE_SAVED = "saved"
  }
}
