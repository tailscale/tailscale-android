// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.viewModel

import com.tailscale.ipn.ui.model.IpnLocal.LoginProfile
import kotlin.time.Duration.Companion.seconds
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.flow.first
import kotlinx.coroutines.launch
import kotlinx.coroutines.withTimeoutOrNull

private const val CONFIRM_ATTEMPTS = 5

internal class AccountSwitch(
    private val scope: CoroutineScope,
    private val loggedInUser: StateFlow<LoginProfile?>,
    private val userReads: ResponseOrder,
    private val reloadUser: () -> Unit,
    private val switchProfile: (LoginProfile, onResult: (Boolean) -> Unit) -> Unit,
) {
  private val _target = MutableStateFlow<LoginProfile?>(null)
  val target: StateFlow<LoginProfile?> = _target.asStateFlow()

  private var busy = false
  private var confirmation: Job? = null

  fun start(profile: LoginProfile, onResult: (Boolean) -> Unit): Boolean {
    val unconfirmed = _target.value
    if (busy || profile.ID == (unconfirmed ?: loggedInUser.value)?.ID) return false
    busy = true
    confirmation?.cancel()
    _target.value = profile
    switchProfile(profile) { success ->
      onResult(success)
      if (!success) _target.value = unconfirmed
      if (_target.value == null) busy = false else confirm()
    }
    return true
  }

  // The backend has already switched, so any read requested from here on is authoritative.
  private fun confirm() {
    val alreadyIssued = userReads.issued
    confirmation = scope.launch {
      var attempts = 0
      do {
        reloadUser()
        val read = withTimeoutOrNull(2.seconds) { userReads.applied.first { it > alreadyIssued } }
      } while (read == null && ++attempts < CONFIRM_ATTEMPTS)
      // The target stays, because loggedInUser is known to be stale until a read succeeds.
      busy = false
      userReads.applied.first { it > alreadyIssued }
      _target.value = null
    }
  }
}
