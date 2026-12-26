// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package androidvmtest

import (
	"slices"
	"strings"
	"testing"
)

// fastPathCanBeEnabled switches the Rust data plane on and restarts the app, so
// that all following tests run with it. It skips if the build doesn't have it.
//
// It must run before the login: the test's control server wants the auth key again
// after a restart.
func fastPathCanBeEnabled(t *testing.T, e *androidEnv) {
	openSettings(t, e)
	defer showMainScreen(t, e)
	sw, _, ok := findFastPathSwitch(t, e)
	if !ok {
		t.Skip("this build has no fast path")
	}
	if sw.Checked {
		t.Fatal("the fast path is on by default")
	}
	tap(t, e.adb, sw)
	pollUI(t, e.adb, "the fast path switch on", func(uiScreen) bool {
		sw, _, ok = findFastPathSwitch(t, e)
		return ok && sw.Checked
	})

	// Android writes the setting when the app leaves the screen, at the latest.
	e.adb.shell(t, "input", "keyevent", "KEYCODE_HOME")
	pollUI(t, e.adb, "the home screen", func(s uiScreen) bool { return s.pkg() != androidPackage })
	e.adb.shell(t, "am", "force-stop", androidPackage)
	launchApp(t, e)

	openSettings(t, e)
	sw, text, ok := findFastPathSwitch(t, e)
	if !ok || !sw.Checked {
		t.Fatalf("the fast path switch after a restart: found=%v checked=%v", ok, sw.Checked)
	}
	if off, _, _ := strings.Cut(appString(t, strFastPathOff), "%"); strings.Contains(text, off) {
		t.Fatalf("the fast path does not run: %q", text)
	}
}

// findFastPathSwitch scrolls through the settings. text is what the screen shows
// from the title of the switch on.
func findFastPathSwitch(t *testing.T, e *androidEnv) (sw uiNode, text string, ok bool) {
	t.Helper()
	pollUI(t, e.adb, "the end of the settings", func(s uiScreen) bool {
		if i := slices.IndexFunc(s.nodes, withText(appString(t, strFastPathEnabled))); i >= 0 {
			rest := uiScreen{nodes: s.nodes[i:]}
			if sw, ok = rest.find(func(n uiNode) bool { return n.Checkable }); ok {
				for _, n := range rest.nodes {
					text += n.Text + "\n"
				}
				return true
			}
		} else if s.has(withText(appString(t, strClientLogging))) {
			return true // is below the switch
		}
		swipeUp(t, e.adb)
		return false
	})
	return sw, text, ok
}
