// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.navigation

import kotlinx.serialization.Serializable

@Serializable data object MainRoute

@Serializable data object SettingsRoute

@Serializable data object ExitNodesRoute

@Serializable data object SearchRoute

@Serializable data object HealthRoute

@Serializable data class PeerDetailsRoute(val nodeId: String)

@Serializable data object IntroRoute

@Serializable data object LoginWithAuthKeyRoute
