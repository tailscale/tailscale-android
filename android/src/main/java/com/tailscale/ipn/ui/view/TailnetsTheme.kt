// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn.ui.view

import androidx.compose.material3.MaterialTheme
import androidx.compose.runtime.Composable
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.luminance

// Keep action text and selected controls legible without changing other pages.
@Composable
internal fun TailnetsTheme(content: @Composable () -> Unit) {
  val colors = MaterialTheme.colorScheme
  MaterialTheme(
      colorScheme =
          colors.copy(
              primary = tailnetsActionColor(colors.surface),
              onPrimary = if (colors.surface.luminance() < 0.5f) Color(0xFF102755) else Color.White,
          ),
      content = content,
  )
}
