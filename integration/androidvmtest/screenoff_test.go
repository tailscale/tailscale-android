// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package androidvmtest

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func disconnectsWhileScreenIsOff(t *testing.T, e *androidEnv) {
	showMainScreen(t, e)
	waitForConnected(t, e)
	t.Cleanup(func() { wakeAndUnlock(t, e) })

	// The setting is off by default, so the VPN stays up.
	turnScreenOff(t, e)
	time.Sleep(5 * time.Second)
	if !e.hasVPNInterface(t) {
		t.Fatal("the VPN went down with the screen although the setting is off")
	}
	wakeAndUnlock(t, e)

	toggleDisconnectWhileScreenOff(t, e, true)
	for range 2 {
		turnScreenOff(t, e)
		e.waitForVPNInterface(t, false)
		wakeAndUnlock(t, e)
		e.waitForVPNInterface(t, true)
		e.waitForProbeBody(t, fmt.Sprintf("http://%s/", e.peerIP), wantBody)
	}
	toggleDisconnectWhileScreenOff(t, e, false)
	showMainScreen(t, e)
	waitForConnected(t, e)
}

func toggleDisconnectWhileScreenOff(t *testing.T, e *androidEnv, on bool) {
	t.Helper()
	openSettings(t, e)
	var sw uiNode
	find := func(s uiScreen) (ok bool) {
		i := slices.IndexFunc(s.nodes, withText(appString(t, strDisconnectScreenOff)))
		if i < 0 {
			return false
		}
		sw, ok = uiScreen{nodes: s.nodes[i:]}.find(func(n uiNode) bool { return n.Checkable })
		return ok
	}
	pollUI(t, e.adb, "the screen off switch", func(s uiScreen) bool {
		if find(s) {
			return true
		}
		swipeUp(t, e.adb)
		return false
	})
	if sw.Checked == on {
		t.Fatalf("the screen off switch is already checked=%v", on)
	}
	tap(t, e.adb, sw)
	pollUI(t, e.adb, fmt.Sprintf("the screen off switch checked=%v", on), func(s uiScreen) bool {
		return find(s) && sw.Checked == on
	})
}

func turnScreenOff(t *testing.T, e *androidEnv) {
	t.Helper()
	e.adb.shell(t, "input", "keyevent", "KEYCODE_SLEEP")
}

func wakeAndUnlock(t *testing.T, e *androidEnv) {
	t.Helper()
	e.adb.shell(t, "input", "keyevent", "KEYCODE_WAKEUP")
	e.adb.shell(t, "wm", "dismiss-keyguard")
}

func (e *androidEnv) hasVPNInterface(t *testing.T) bool {
	t.Helper()
	return strings.Contains(e.adb.shellOutput(t, "ip", "-o", "-4", "addr"), " tun")
}

func (e *androidEnv) waitForVPNInterface(t *testing.T, want bool) {
	t.Helper()
	for deadline := time.Now().Add(*waitTimeout); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if e.hasVPNInterface(t) == want {
			return
		}
	}
	t.Fatalf("timed out after %v waiting for VPN interface up=%v", *waitTimeout, want)
}
