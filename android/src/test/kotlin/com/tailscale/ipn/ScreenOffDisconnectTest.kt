// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package com.tailscale.ipn

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class ScreenOffDisconnectTest {
  private var allowed = true
  private var paused = false
  private val edits = mutableListOf<Boolean>()
  private val subject = newInstance()

  private fun newInstance() =
      ScreenOffDisconnect(
          isAllowed = { allowed },
          isPaused = { paused },
          setPaused = { paused = it },
          setWantRunning = { edits.add(it) },
      )

  @Test
  fun disconnectsWhenScreenTurnsOffAndReconnectsOnUnlock() {
    subject.onScreenOff(interactive = false)
    assertTrue(paused)
    subject.onScreenOn(interactive = true, keyguardLocked = true)
    assertEquals(listOf(false), edits)
    subject.onUserPresent(interactive = true)
    assertFalse(paused)
    assertEquals(listOf(false, true), edits)
  }

  @Test
  fun reconnectsOnScreenOnWithoutLockScreen() {
    subject.onScreenOff(interactive = false)
    subject.onScreenOn(interactive = true, keyguardLocked = false)
    assertEquals(listOf(false, true), edits)
  }

  @Test
  fun lockScreenThatLightsUpStaysDisconnected() {
    subject.onScreenOff(interactive = false)
    repeat(3) {
      subject.onScreenOn(interactive = true, keyguardLocked = true)
      subject.onScreenOff(interactive = false)
    }
    assertEquals(listOf(false), edits)
  }

  @Test
  fun lateBroadcastsAreIgnored() {
    subject.onScreenOff(interactive = true)
    assertEquals(emptyList<Boolean>(), edits)
    subject.onScreenOff(interactive = false)
    subject.onUserPresent(interactive = false)
    assertEquals(listOf(false), edits)
  }

  @Test
  fun doesNothingWhenNotAllowed() {
    allowed = false
    subject.onScreenOff(interactive = false)
    subject.onScreenOn(interactive = true, keyguardLocked = false)
    subject.onUserPresent(interactive = true)
    assertFalse(paused)
    assertEquals(emptyList<Boolean>(), edits)
  }

  @Test
  fun reconnectsEvenIfNoLongerAllowed() {
    subject.onScreenOff(interactive = false)
    allowed = false
    subject.onUserPresent(interactive = true)
    assertEquals(listOf(false, true), edits)
  }

  @Test
  fun manualDisconnectWhilePausedIsNotUndoneByUnlock() {
    subject.onScreenOff(interactive = false)
    subject.cancel()
    subject.onUserPresent(interactive = true)
    assertEquals(listOf(false), edits)
  }

  @Test
  fun pauseSurvivesProcessDeath() {
    subject.onScreenOff(interactive = false)
    newInstance().onUserPresent(interactive = true)
    assertEquals(listOf(false, true), edits)
  }
}
