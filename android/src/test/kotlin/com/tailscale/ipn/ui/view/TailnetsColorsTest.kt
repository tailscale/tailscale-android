// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn.ui.view

import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.luminance
import org.junit.Assert.assertTrue
import org.junit.Test

class TailnetsColorsTest {
  @Test
  fun smallStatusTextHasContrastInBothThemes() {
    for (surface in listOf(Color.White, Color(0xFFF7F6F5), Color(0xFF1B1918), Color(0xFF2E2D2D))) {
      for (text in
          listOf(
              tailnetsConnectedColor(surface),
              tailnetsPausedColor(surface),
              tailnetsActionColor(surface),
          )) {
        val hi = maxOf(surface.luminance(), text.luminance())
        val lo = minOf(surface.luminance(), text.luminance())
        val contrast = (hi + 0.05f) / (lo + 0.05f)
        assertTrue("status text contrast $contrast on $surface", contrast >= 4.5f)
      }
    }
  }
}
