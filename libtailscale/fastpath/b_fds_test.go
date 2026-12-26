// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host))

package fastpath

import (
	"net/netip"
	"syscall"
	"testing"
)

func TestAddr(t *testing.T) {
	for _, s := range []string{"192.0.2.1:41641", "[2001:db8::1]:1", "[fe80::1%7]:65535"} {
		want := netip.MustParseAddrPort(s)
		b, ok := addrBytes(want)
		if !ok {
			t.Errorf("%s: not converted", s)
			continue
		}
		if got, ok := parseAddr(b); !ok || got != want {
			t.Errorf("%s: got %v, %v", s, got, ok)
		}
	}
	if _, ok := addrBytes(netip.MustParseAddrPort("[fe80::1%wlan0]:1")); ok {
		t.Error("a zone name was accepted")
	}
	if _, ok := parseAddr(make([]byte, addrLen-1)); ok {
		t.Error("a short frame was accepted")
	}
}

// TestLinked calls into the library, so that this package's tests show that the
// Rust library is linked.
func TestLinked(t *testing.T) {
	if err := (&Core{}).fdClose(1); err == nil {
		t.Error("fdClose without a core succeeded")
	} else if _, ok := err.(syscall.Errno); !ok {
		t.Errorf("error is a %T", err)
	}
}
