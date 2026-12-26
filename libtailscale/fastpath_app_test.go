// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package libtailscale

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tailscale.com/version"
)

func TestFastPathCanary(t *testing.T) {
	path := filepath.Join(t.TempDir(), "canary")
	now := time.Now()
	// process returns the canary of a new process.
	process := func(version string) *fastPathCanary {
		c := new(fastPathCanary)
		c.open(path, version)
		return c
	}
	begin := func(c *fastPathCanary, at time.Time) {
		t.Helper()
		if err := c.begin(at); err != nil {
			t.Fatal(err)
		}
	}
	exists := func() bool {
		_, err := os.Stat(path)
		return !errors.Is(err, fs.ErrNotExist)
	}

	// Processes that Android ends while the VPN is paused do not count, however
	// often it ran before.
	for range 2 * canaryLimit {
		c := process("1.0-t1")
		c.end() // without a begin, as for a pause before the first TUN
		for range 2 {
			begin(c, now)
			begin(c, now) // a second TUN
			c.end()
		}
		if exists() {
			t.Fatal("the file is still there after a pause")
		}
	}

	// Bad ends count, also with pauses in between.
	start := now.Add(-time.Hour)
	for i := range canaryLimit {
		c, at := process("1.0-t1"), start.Add(time.Duration(i)*time.Minute)
		begin(c, at) // not before the last one: that would be a clock that was set back
		c.end()
		begin(c, at)
	}
	for range 2 {
		if err := process("1.0-t1").begin(now); err == nil {
			t.Fatal("started again after the limit")
		}
	}
	// A day after the first one there is one more try.
	later := start.Add(canaryTime)
	begin(process("1.0-t1"), later)
	if err := process("1.0-t1").begin(later); err == nil {
		t.Error("a second try after a day")
	}
	c := process("1.0-t1")
	c.reset()
	if exists() {
		t.Error("reset kept the file")
	}

	for range canaryLimit {
		begin(process("1.0-t1"), now)
	}
	begin(process("1.0-t2"), now) // a new version
	if err := os.WriteFile(path, []byte("1.0-t2 x 99999999999 1 "), 0o600); err != nil {
		t.Fatal(err)
	}
	begin(process("1.0-t2"), now) // a damaged file
	c = new(fastPathCanary)
	c.open(filepath.Join(path, "no-dir"), "v")
	if err := c.begin(now); err == nil {
		t.Error("started without being able to count")
	}
}

func TestFastPathState(t *testing.T) {
	dir := t.TempDir()
	canary := filepath.Join(dir, "fastpath-canary")
	badEnd := func() {
		var c fastPathCanary
		c.open(canary, version.Long())
		if err := c.begin(time.Now()); err != nil {
			t.Fatal(err)
		}
	}

	var s fastPathState
	s.setEnabled(false) // before the start there is no path
	badEnd()
	if s.start(dir) != nil {
		t.Fatal("started while switched off")
	}
	if got := s.offReason(); got != "" {
		t.Errorf("reason while switched off: %q", got)
	}
	if _, err := os.Stat(canary); err == nil {
		t.Error("a start while switched off keeps the count")
	}

	s = fastPathState{}
	for range canaryLimit {
		badEnd()
	}
	s.setEnabled(true)
	if s.start(dir) != nil {
		t.Fatal("started after the limit")
	}
	if got := s.offReason(); !strings.Contains(got, "3 times within a day") {
		t.Errorf("reason after the limit: %q", got)
	}
	s.setEnabled(true)
	if _, err := os.Stat(canary); err != nil {
		t.Error("switching on removed the count")
	}
	s.setEnabled(false)
	if _, err := os.Stat(canary); err == nil {
		t.Error("switching off keeps the count")
	}
	s.setEnabled(true)
	if got := s.offReason(); got != whyRestart {
		t.Errorf("reason after switching off and on: %q", got)
	}
}
