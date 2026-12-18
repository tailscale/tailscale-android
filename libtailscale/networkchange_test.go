// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package libtailscale

import (
	"testing"

	"tailscale.com/net/netmon"
)

func TestAppliedNetworkDNSConfig(t *testing.T) {
	b := new(backend)
	var notified []networkState
	b.experimentalNetworkChanged = func() bool {
		// Notification follows publication, so secondary monitors observe the
		// same applied route/DNS state as the primary, including loss of network.
		b.androidNetworkMu.RLock()
		notified = append(notified, b.androidNetwork)
		b.androidNetworkMu.RUnlock()
		return true
	}
	t.Cleanup(func() {
		netmon.UpdateLastKnownDefaultRouteInterface("")
	})
	first := networkState{
		ifname:        "wlan0",
		networkHandle: 1,
		gateway:       "192.0.2.1",
		dnsConfig:     "192.0.2.53",
	}
	b.applyAndroidNetworkChange(first)
	if got := b.getPlatformDNSConfig(); got != first.dnsConfig {
		t.Fatalf("applied DNS config = %q, want %q", got, first.dnsConfig)
	}

	b.applyAndroidNetworkChange(networkState{}) // Offline retains the last DNS config.
	if got := b.getPlatformDNSConfig(); got != first.dnsConfig {
		t.Fatalf("offline DNS config = %q, want %q", got, first.dnsConfig)
	}

	second := networkState{
		ifname:        "rmnet_data7",
		networkHandle: 2,
		gateway:       "198.51.100.1",
		dnsConfig:     "198.51.100.53",
	}
	b.applyAndroidNetworkChange(second)
	if got := b.getPlatformDNSConfig(); got != second.dnsConfig {
		t.Fatalf("replacement DNS config = %q, want %q", got, second.dnsConfig)
	}
	if len(notified) != 3 || notified[0] != first || notified[1].networkHandle != 0 || notified[2] != second {
		t.Fatalf("composition notifications = %+v; want Wi-Fi, offline, LTE", notified)
	}
}

// A composed rebind already includes the primary. A backend without its own
// engine also proves the primary-only fallback was not called a second time.
func TestCompositionOwnsPrimaryRebind(t *testing.T) {
	b := new(backend)
	calls := 0
	b.experimentalRebind = func() bool { calls++; return true }
	b.rebindTransports()
	if calls != 1 {
		t.Fatalf("composition rebound %d times, want 1", calls)
	}
}
