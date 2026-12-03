// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn.ui.view

import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.luminance

// Small status text must remain readable in either theme. The label carries
// the state too, so color is never the only signal.
internal fun tailnetsConnectedColor(surface: Color): Color =
    if (surface.luminance() < 0.5f) Color(0xFF61D6AA) else Color(0xFF087451)

internal fun tailnetsPausedColor(surface: Color): Color =
    if (surface.luminance() < 0.5f) Color(0xFFF5C782) else Color(0xFF874000)

internal fun tailnetsActionColor(surface: Color): Color =
    if (surface.luminance() < 0.5f) Color(0xFFA9C0FF) else Color(0xFF355BB2)
