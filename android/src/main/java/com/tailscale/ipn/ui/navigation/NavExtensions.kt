// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.navigation

import androidx.navigation.NavHostController

// Pops back to the nearest entry of type T. The fallback runs when T isn't on the
// stack — which happens when a destination was reached directly (deep link, or as a
// graph's start destination) rather than through its parent.
inline fun <reified T : Any> NavHostController.backTo(
    noinline fallback: () -> Unit = {},
): () -> Unit = {
  if (!popBackStack<T>(inclusive = false)) fallback()
  Unit
}
