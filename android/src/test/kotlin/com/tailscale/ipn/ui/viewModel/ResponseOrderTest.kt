// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.viewModel

import org.junit.Assert.assertEquals
import org.junit.Test

class ResponseOrderTest {
  private val order = ResponseOrder()
  private val applied = mutableListOf<String>()

  @Test
  fun lateResponseToOlderRequestIsDropped() {
    val old = order.forNewRequest({ it: String -> applied += it })
    val new = order.forNewRequest({ it: String -> applied += it })
    new("b")
    old("a")
    assertEquals(listOf("b"), applied)
  }

  @Test
  fun olderResponseCountsUntilNewerOneArrives() {
    val old = order.forNewRequest({ it: String -> applied += it })
    val new = order.forNewRequest({ it: String -> applied += it })
    old("a")
    new("b")
    assertEquals(listOf("a", "b"), applied)
  }
}
