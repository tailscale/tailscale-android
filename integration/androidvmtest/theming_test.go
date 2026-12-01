// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package androidvmtest

import (
	"fmt"
	"image"
	"image/color"
	"strings"
	"testing"
)

type appTheme struct {
	nightMode           string
	background, surface color.NRGBA
}

var (
	lightTheme = appTheme{nightMode: "no", background: rgb(0xF7F5F4), surface: rgb(0xFFFFFF)}
	darkTheme  = appTheme{nightMode: "yes", background: rgb(0x181717), surface: rgb(0x232222)}
)

func rgb(v uint32) color.NRGBA {
	return color.NRGBA{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v), A: 0xFF}
}

func appDisplaysIn(t *testing.T, e *androidEnv, want, other appTheme) {
	showMainScreen(t, e)
	waitForConnected(t, e)
	restoreNightMode(t, e.adb)
	connected, peer := withText(appString(t, strConnected)), withText(peerHostname)
	setNightMode(t, e.adb, other.nightMode)
	waitForThemeColors(t, e, "the main screen", connected, peer, other)
	setNightMode(t, e.adb, want.nightMode)
	waitForThemeColors(t, e, "the main screen", connected, peer, want)
	openSettings(t, e)
	title, dns := withText(appString(t, strSettingsTitle)), withText(appString(t, strDNSSettings))
	waitForThemeColors(t, e, "Settings", title, dns, want)
}

func restoreNightMode(t *testing.T, adb adbRunner) {
	t.Helper()
	was := nightMode(adb.shellOutput(t, "cmd", "uimode", "night"))
	t.Cleanup(func() { adb.runAllowError(t, "shell", "cmd", "uimode", "night", was) })
}

func setNightMode(t *testing.T, adb adbRunner, mode string) {
	t.Helper()
	if got := nightMode(adb.shellOutput(t, "cmd", "uimode", "night", mode)); got != mode {
		t.Fatalf("cmd uimode night %s left night mode %q", mode, got)
	}
}

func nightMode(out string) string {
	return strings.TrimPrefix(strings.TrimSpace(out), "Night mode: ")
}

func waitForThemeColors(t *testing.T, e *androidEnv, what string, onBackground, onSurface func(uiNode) bool, want appTheme) {
	t.Helper()
	var logged string
	label := fmt.Sprintf("%s on %s and %s", what, hexColor(want.background), hexColor(want.surface))
	pollUI(t, e.adb, label, func(s uiScreen) bool {
		if s.pkg() != androidPackage {
			dismissForeignApp(t, e, s.pkg())
			return false
		}
		bg, okBG := s.find(onBackground)
		sf, okSF := s.find(onSurface)
		if !okBG || !okSF {
			return false
		}
		img, err := screenshot(e.adb)
		if err != nil {
			t.Logf("screenshot: %v", err)
			return false
		}
		bgColor, err := colorBehind(img, bg)
		if err != nil {
			t.Logf("%v", err)
			return false
		}
		sfColor, err := colorBehind(img, sf)
		if err != nil {
			t.Logf("%v", err)
			return false
		}
		if got := fmt.Sprintf("%q on %s, %q on %s", bg.Text, hexColor(bgColor), sf.Text, hexColor(sfColor)); got != logged {
			t.Logf("%s shows %s", what, got)
			logged = got
		}
		return bgColor == want.background && sfColor == want.surface
	})
}

func hexColor(c color.NRGBA) string {
	return fmt.Sprintf("#%02X%02X%02X", c.R, c.G, c.B)
}

func colorBehind(img image.Image, n uiNode) (color.NRGBA, error) {
	r, err := n.rect()
	if err != nil {
		return color.NRGBA{}, err
	}
	r = r.Intersect(img.Bounds())
	if r.Empty() {
		return color.NRGBA{}, fmt.Errorf("%q has no pixels on screen at %s", n.Text, n.Bounds)
	}
	counts := map[color.NRGBA]int{}
	var most color.NRGBA
	for y := r.Min.Y; y < r.Max.Y; y++ {
		for x := r.Min.X; x < r.Max.X; x++ {
			c := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
			counts[c]++
			if counts[c] > counts[most] {
				most = c
			}
		}
	}
	return most, nil
}

func TestColorBehind(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 100, 100))
	fill := func(r image.Rectangle, c color.NRGBA) {
		for y := r.Min.Y; y < r.Max.Y; y++ {
			for x := r.Min.X; x < r.Max.X; x++ {
				img.SetNRGBA(x, y, c)
			}
		}
	}
	fill(img.Bounds(), darkTheme.surface)
	fill(image.Rect(0, 0, 100, 20), darkTheme.background)
	fill(image.Rect(10, 6, 30, 14), rgb(0xFAF9F8))
	fill(image.Rect(0, 50, 100, 100), rgb(0x2E2D2D))
	for _, tc := range []struct {
		n    uiNode
		want color.NRGBA
	}{
		{uiNode{Text: "Settings", Bounds: "[5,4][45,16]"}, darkTheme.background},
		{uiNode{Text: "DNS settings", Bounds: "[5,25][95,45]"}, darkTheme.surface},
	} {
		if got, err := colorBehind(img, tc.n); err != nil || got != tc.want {
			t.Errorf("colorBehind(%q) = %s, %v; want %s", tc.n.Text, hexColor(got), err, hexColor(tc.want))
		}
	}
	if _, err := colorBehind(img, uiNode{Bounds: "[1,2][3]"}); err == nil {
		t.Errorf("colorBehind accepted malformed bounds")
	}
	if _, err := colorBehind(img, uiNode{Text: "gone", Bounds: "[200,200][300,300]"}); err == nil {
		t.Errorf("colorBehind accepted a box off the screen")
	}
}
