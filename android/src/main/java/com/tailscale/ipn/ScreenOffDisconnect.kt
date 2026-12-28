// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause
package com.tailscale.ipn

/**
 * Disconnects when the screen turns off and reconnects when the user is back at the unlocked
 * device. It only acts on system broadcasts: no polling, timers or wake locks.
 *
 * [paused] must survive process death. The backend persists WantRunning=false while the screen is
 * off, and only this flag tells that apart from a disconnect by the user.
 */
class ScreenOffDisconnect(
    private val isAllowed: () -> Boolean,
    private val isPaused: () -> Boolean,
    private val setPaused: (Boolean) -> Unit,
    private val setWantRunning: (Boolean) -> Unit,
) {
  fun onScreenOff(interactive: Boolean) {
    // A late broadcast can arrive after the screen is back on.
    if (interactive || isPaused() || !isAllowed()) return
    setPaused(true)
    setWantRunning(false)
  }

  /** A lock screen that lights up for a notification must not reconnect; the unlock does. */
  fun onScreenOn(interactive: Boolean, keyguardLocked: Boolean) {
    if (interactive && !keyguardLocked) resume()
  }

  /**
   * ACTION_USER_PRESENT is enough on its own. KeyguardManager can still report a locked keyguard
   * while it animates away, for example after a fingerprint unlock from the always-on display.
   */
  fun onUserPresent(interactive: Boolean) {
    if (interactive) resume()
  }

  fun resume() {
    if (!isPaused()) return
    setPaused(false)
    setWantRunning(true)
  }

  /** The user or the system connected or disconnected explicitly, which overrides the pause. */
  fun cancel() {
    if (isPaused()) setPaused(false)
  }
}
