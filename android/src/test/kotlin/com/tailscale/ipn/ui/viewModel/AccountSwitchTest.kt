// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.viewModel

import com.tailscale.ipn.ui.model.IpnLocal.LoginProfile
import com.tailscale.ipn.ui.model.Tailcfg
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.test.TestScope
import kotlinx.coroutines.test.advanceTimeBy
import kotlinx.coroutines.test.runCurrent
import kotlinx.coroutines.test.runTest
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

@OptIn(ExperimentalCoroutinesApi::class)
class AccountSwitchTest {
  private fun profile(id: String) = LoginProfile(id, id, "", Tailcfg.UserProfile(), null, "")

  private val a = profile("a")
  private val b = profile("b")
  private val user = MutableStateFlow<LoginProfile?>(a)
  private val c = profile("c")
  private val requests = ArrayDeque<(Boolean) -> Unit>()
  private val reads = ResponseOrder()
  private val pendingReads = ArrayDeque<(LoginProfile) -> Unit>()
  private var reloads = 0
  private val results = mutableListOf<Boolean>()

  private fun requestRead() = pendingReads.addLast(reads.forNewRequest { user.value = it })

  private fun TestScope.accountSwitch() =
      AccountSwitch(
          backgroundScope,
          user,
          reads,
          {
            reloads++
            requestRead()
          },
      ) { _, onResult ->
        requests.addLast(onResult)
      }

  private fun TestScope.exhaustedSwitch(): AccountSwitch {
    val switch = accountSwitch()
    switch.start(b, results::add)
    requests.removeFirst()(true)
    advanceTimeBy(60_000)
    return switch
  }

  @Test
  fun holdsTargetUntilUserIsReloaded() = runTest {
    val switch = accountSwitch()
    assertTrue(switch.start(b, results::add))
    requests.removeFirst()(true)
    runCurrent()
    assertEquals(listOf(true), results)
    assertEquals(b, switch.target.value)

    pendingReads.removeFirst()(b)
    runCurrent()
    assertNull(switch.target.value)
    advanceTimeBy(60_000)
    assertEquals(1, reloads)
  }

  @Test
  fun readRequestedBeforeSwitchDoesNotReleaseTarget() = runTest {
    val switch = accountSwitch()
    requestRead()
    switch.start(b, results::add)
    requests.removeFirst()(true)
    runCurrent()
    pendingReads.removeFirst()(a)
    runCurrent()
    assertEquals(b, switch.target.value)
  }

  @Test
  fun parallelReadReleasesTargetAndStopsRetries() = runTest {
    val switch = accountSwitch()
    switch.start(b, results::add)
    requests.removeFirst()(true)
    runCurrent()
    requestRead()
    pendingReads.removeLast()(c)
    runCurrent()
    assertNull(switch.target.value)
    assertEquals(c, user.value)
    advanceTimeBy(60_000)
    assertEquals(1, reloads)
    assertTrue(switch.start(a, results::add))
  }

  @Test
  fun persistentReadFailureStopsRetryingAndUnlocks() = runTest {
    val switch = exhaustedSwitch()
    assertEquals(5, reloads)
    assertEquals(b, switch.target.value)
    assertFalse(switch.start(b, results::add))
    assertTrue(switch.start(a, results::add))
    assertEquals(a, switch.target.value)
  }

  @Test
  fun nextReadRecoversAfterRetriesRunOut() = runTest {
    val switch = exhaustedSwitch()
    requestRead()
    pendingReads.removeLast()(b)
    runCurrent()
    assertNull(switch.target.value)
    assertEquals(b, user.value)
  }

  @Test
  fun failureAfterUnconfirmedSwitchReturnsToThatAccount() = runTest {
    val switch = exhaustedSwitch()
    switch.start(c, results::add)
    requests.removeFirst()(false)
    runCurrent()
    assertEquals(b, switch.target.value)
    assertEquals(6, reloads)
    pendingReads.removeLast()(b)
    runCurrent()
    assertNull(switch.target.value)
  }

  @Test
  fun failureReleasesTarget() = runTest {
    val switch = accountSwitch()
    switch.start(b, results::add)
    requests.removeFirst()(false)
    assertEquals(listOf(false), results)
    assertNull(switch.target.value)
    assertTrue(switch.start(b, results::add))
  }

  @Test
  fun rejectsCurrentAccountAndConcurrentSwitches() = runTest {
    val switch = accountSwitch()
    assertFalse(switch.start(a, results::add))
    assertTrue(switch.start(b, results::add))
    assertFalse(switch.start(c, results::add))
    assertEquals(1, requests.size)
  }
}
