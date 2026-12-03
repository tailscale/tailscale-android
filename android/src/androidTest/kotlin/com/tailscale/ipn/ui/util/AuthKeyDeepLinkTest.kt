// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.util

import android.net.Uri
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Test

class AuthKeyDeepLinkTest {
  private val endpoint = "tailscale://navigate/login/auth-key"
  private val key = "tskey-auth-kExample1234CNTRL-fakeTestKeyWithMixedCase0123456789"

  @Test
  fun acceptsSingleAuthKey() {
    assertEquals(key, authKeyFromDeepLink(Uri.parse("$endpoint?key=$key")))
    assertEquals(key, authKeyFromDeepLink(Uri.parse("$endpoint?key=${key.replace("-", "%2D")}")))
  }

  @Test
  fun rejectsInvalidOrAmbiguousLinks() {
    listOf(
            endpoint,
            "$endpoint?key=",
            "$endpoint?key=tskey-auth-",
            "$endpoint?key=invalid",
            "$endpoint?key=$key%0A",
            "$endpoint?key=$key&key=$key",
            "$endpoint?key=$key&control=https://example.com",
            "$endpoint?key=$key#fragment",
            "$endpoint/extra?key=$key",
            "https://navigate/login/auth-key?key=$key",
            "tailscale://other/login/auth-key?key=$key",
        )
        .forEach { assertNull(authKeyFromDeepLink(Uri.parse(it))) }
  }
}
