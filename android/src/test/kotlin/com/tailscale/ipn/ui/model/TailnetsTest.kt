// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn.ui.model

import kotlinx.serialization.json.Json
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

// Decodes status in the shape libtailscale/multiprofile.go serves. Names are
// synthetic.
class TailnetsTest {
  private val json = Json { ignoreUnknownKeys = true }

  private fun profile(id: String, role: String, state: String, extra: String = "") =
      """{"profile":{"ID":"$id","Name":"$id@example.test","Key":"k","LocalUserID":"",
        "UserProfile":{"ID":1,"LoginName":"$id@example.test","DisplayName":"$id"}},
        "role":"$role","state":"$state","defaultDNS":false,"preferred":false$extra}"""

  private fun status(vpn: String, profiles: String, extra: String = "") =
      json.decodeFromString<Tailnets.Status>(
          """{"available":true,"enabled":true,"active":true,"vpn":$vpn,"primary":"home",
            "profiles":[$profiles],"overlaps":[],"logins":[],"events":[]$extra}"""
      )

  // A running account with the gateway not ready is not forwarding.
  @Test
  fun forwardingRequiresReadiness() {
    val running = profile("home", "primary", "Running")
    val notReady = status("""{"state":"forwarding","message":"","ready":false}""", running)
    assertFalse(notReady.forwarding)
    val ready = status("""{"state":"forwarding","message":"","ready":true}""", running)
    assertTrue(ready.forwarding)
    val degraded = status("""{"state":"degraded","message":"","canRetry":true}""", running)
    assertTrue(degraded.vpn.needsAttention)
  }

  @Test
  fun ordinaryConnectionDoesNotRequireExperimentalGateway() {
    val s =
        status("""{"state":"off"}""", profile("home", "primary", "Running"))
            .copy(active = false, enabled = false)
    val home = s.primaryProfile!!
    assertTrue(s.isConnected(home))
    assertFalse(s.isConnected(home.copy(state = "Stopped")))
    assertFalse(s.isConnected(home.copy(role = "saved")))
    assertFalse(s.isConnected(home.copy(role = "attached")))
    assertFalse(s.isConnected(home.copy(quarantined = true)))
    assertFalse(s.copy(active = true).isConnected(home))
    assertFalse(s.copy(active = true, vpn = Tailnets.Vpn(state = "degraded")).isConnected(home))
    assertFalse(
        s.copy(active = true, vpn = Tailnets.Vpn(state = "forwarding", ready = false))
            .isConnected(home)
    )
    assertTrue(
        s.copy(active = true, vpn = Tailnets.Vpn(state = "forwarding", ready = true))
            .isConnected(home)
    )
  }

  @Test
  fun promotionRequiresAHealthyConnectedSecondaryAndNoTransition() {
    val s =
        status(
            """{"state":"forwarding","ready":true}""",
            profile("work", "attached", "Running"),
            """, "composed":true""",
        )
    val work = s.profiles.single()
    assertTrue(s.canMakePrimary(work))
    assertFalse(s.copy(changingPrimary = "work").canMakePrimary(work))
    assertFalse(s.copy(composed = false).canMakePrimary(work))
    assertFalse(s.copy(active = false).canMakePrimary(work))
    assertFalse(s.canMakePrimary(work.copy(role = "primary")))
    assertFalse(s.canMakePrimary(work.copy(role = "saved")))
    assertFalse(s.canMakePrimary(work.copy(quarantined = true)))
    assertFalse(s.canMakePrimary(work.copy(state = "NeedsLogin")))
    assertFalse(s.canMakePrimary(work.copy(error = "unavailable")))
    assertFalse(s.canMakePrimary(work.copy(busy = "connecting")))
  }

  // Overlaps and events name profiles by ID; failed restores list the saved
  // selection for removal.
  @Test
  fun idsAndSavedSelection() {
    val s =
        status(
            """{"state":"stopped","message":"","canRetry":true}""",
            profile("home", "primary", "Running") +
                "," +
                profile("work", "saved", "Disconnected", ""","savedSelection":true"""),
            ""","composed":false,"saved":{"primary":"home","preferred":"home","secondary":["work"]},
              "overlaps":[{"prefix":"10.0.0.0/8","profiles":["home","work"],"selected":"work"}]""",
        )
    assertEquals(listOf("work"), s.restoring.map { it.profile.ID })
    assertEquals(listOf("home", "work"), s.overlaps!!.single().profiles)
    assertEquals("work@example.test", s.nameOf("work"))
    assertNull(s.nameOf("gone"))
    assertEquals(listOf("work"), s.saved!!.secondary)
  }
}
