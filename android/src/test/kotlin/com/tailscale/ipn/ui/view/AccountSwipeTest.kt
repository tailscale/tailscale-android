// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn.ui.view

import androidx.compose.runtime.MonotonicFrameClock
import androidx.compose.ui.MotionDurationScale
import com.tailscale.ipn.ui.model.IpnLocal.LoginProfile
import com.tailscale.ipn.ui.model.Tailcfg
import com.tailscale.ipn.ui.viewModel.AccountSwitch
import com.tailscale.ipn.ui.viewModel.ResponseOrder
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.ExperimentalCoroutinesApi
import kotlinx.coroutines.Job
import kotlinx.coroutines.cancel
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.launch
import kotlinx.coroutines.test.TestScope
import kotlinx.coroutines.test.advanceTimeBy
import kotlinx.coroutines.test.currentTime
import kotlinx.coroutines.test.runTest
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

@OptIn(ExperimentalCoroutinesApi::class)
class AccountSwipeTest {
  private fun profile(id: String) = LoginProfile(id, id, "", Tailcfg.UserProfile(), null, "")

  private val profiles = listOf(profile("a"), profile("b"), profile("c"))

  @Test
  fun ignoresMissingOrSingleAccount() {
    assertNull(emptyList<LoginProfile>().adjacentProfile("a", true))
    assertNull(profiles.take(1).adjacentProfile("a", false))
    assertNull(profiles.adjacentProfile("missing", true))
  }

  @Test
  fun bothDirectionsToggleTwoAccounts() {
    val pair = profiles.take(2)
    for (next in listOf(true, false)) {
      assertEquals("b", pair.adjacentProfile("a", next)?.ID)
      assertEquals("a", pair.adjacentProfile("b", next)?.ID)
    }
  }

  @Test
  fun wrapsInAccountListOrder() {
    assertEquals("a", profiles.adjacentProfile("c", true)?.ID)
    assertEquals("c", profiles.adjacentProfile("a", false)?.ID)
    assertEquals("c", profiles.adjacentProfile("b", true)?.ID)
    assertEquals("a", profiles.adjacentProfile("b", false)?.ID)
  }

  @Test
  fun releaseSelectsAccountOnlyPastThreshold() {
    assertNull(swipeSelection(0f))
    assertNull(swipeSelection(-0.6f))
    assertNull(swipeSelection(0.6f))
    assertEquals(true, swipeSelection(-0.7f))
    assertEquals(false, swipeSelection(0.7f))
  }

  @Test
  fun incomingAvatarEntersFromOppositeSide() {
    assertEquals(0.75f, incomingOffset(-0.25f), 0f)
    assertEquals(-0.75f, incomingOffset(0.25f), 0f)
    assertEquals(0f, incomingOffset(-1f), 0f)
    assertEquals(0f, incomingOffset(1f), 0f)
  }

  @Test
  fun settlesOnTheAccountShown() = runMotionTest {
    val state = AccountSwipeState(profiles[0])
    state.follow(-0.5f)
    assertEquals(-0.5f, state.offset, 0.01f)

    for (shown in listOf(profiles[0], profiles[1], profiles[0])) {
      state.settleOn(shown)
      assertEquals(shown.ID, state.resting.ID)
      assertEquals(0f, state.offset, 0f)
    }
  }

  @Test
  fun failureDuringTransitionTurnsBack() = runMotionTest {
    val state = AccountSwipeState(profiles[0])
    state.setDirection(next = false)
    val swap = launch { state.settleOn(profiles[1]) }
    advanceTimeBy(100)
    val interrupted = state.offset
    assertTrue(interrupted > 0f && interrupted < 1f)
    swap.cancel()

    state.settleOn(profiles[0])
    assertEquals("a", state.resting.ID)
    assertEquals(0f, state.offset, 0f)
  }

  @Test
  fun disabledAnimationsDoNotFollowTheFinger() =
      runMotionTest(scale = 0f) {
        val state = AccountSwipeState(profiles[0])
        state.follow(-0.8f)
        assertEquals(0f, state.offset, 0f)
      }

  @Test
  fun switchFailingBeforeNextFrameReturnsToTheSameAccount() = runMotionTest {
    val state = AccountSwipeState(profiles[0])
    val user = MutableStateFlow<LoginProfile?>(profiles[0])
    val switch = AccountSwitch(this, user, ResponseOrder(), {}) { _, onResult -> onResult(false) }
    val results = mutableListOf<Boolean>()
    val drag =
        AccountSwipeDrag(
            this,
            state,
            { switch.target.value ?: profiles[0] },
            { switch.start(profiles[1], results::add) },
        )
    drag.start()
    drag.by(-1f)
    advanceTimeBy(500)
    assertEquals(-0.8f, state.offset, 0.01f)

    drag.end()
    advanceTimeBy(1_000)
    assertEquals(listOf(false), results)
    assertEquals("a", state.resting.ID)
    assertEquals(0f, state.offset, 0f)
  }

  @Test
  fun dragDoesNotInterruptRunningTransition() = runMotionTest {
    val state = AccountSwipeState(profiles[0])
    val transition = launch { state.settleOn(profiles[1]) }
    advanceTimeBy(100)
    val drag = AccountSwipeDrag(this, state, { profiles[1] }, {})
    drag.start()
    drag.by(0.5f)
    drag.release()
    transition.join()
    assertEquals("b", state.resting.ID)
    assertEquals(0f, state.offset, 0f)
  }

  @Test
  fun dragLosingItsScopeCanBeSettledFromOutside() = runMotionTest {
    val state = AccountSwipeState(profiles[0])
    val gesture = CoroutineScope(coroutineContext + Job())
    val drag = AccountSwipeDrag(gesture, state, { profiles[0] }, {})
    drag.start()
    drag.by(-1f)
    advanceTimeBy(500)
    gesture.cancel()
    drag.release()
    advanceTimeBy(500)
    assertEquals(-0.8f, state.offset, 0.01f)

    state.settleOn(profiles[0])
    assertEquals(0f, state.offset, 0f)
  }

  private fun runMotionTest(scale: Float = 1f, body: suspend TestScope.() -> Unit) {
    lateinit var scope: TestScope
    val clock =
        object : MonotonicFrameClock {
          override suspend fun <R> withFrameNanos(onFrame: (Long) -> R): R {
            delay(FRAME_MILLIS)
            return onFrame(scope.currentTime * 1_000_000)
          }
        }
    val motion =
        object : MotionDurationScale {
          override val scaleFactor = scale
        }
    scope = TestScope(clock + motion)
    scope.runTest { body() }
  }

  private companion object {
    const val FRAME_MILLIS = 16L
  }
}
