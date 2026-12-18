// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package libtailscale

import (
	"testing"

	"tailscale.com/net/netmon"
)

func TestAppliedNetworkDNSConfig(t *testing.T) {
	b := new(backend)
	t.Cleanup(func() {
		netmon.UpdateLastKnownDefaultRouteInterface("")
	})
	first := networkState{
		ifname:        "wlan0",
		networkHandle: 1,
		gateway:       "192.0.2.1",
		dnsConfig:     "192.0.2.53",
	}
	if !b.applyAndroidNetworkChange(first) {
		t.Fatal("initial DNS configuration was not signaled")
	}
	if b.applyAndroidNetworkChange(first) {
		t.Fatal("identical LinkProperties triggered another DNS refresh")
	}
	if got := b.getPlatformDNSConfig(); got != first.dnsConfig {
		t.Fatalf("applied DNS config = %q, want %q", got, first.dnsConfig)
	}

	if b.applyAndroidNetworkChange(networkState{}) { // Offline retains the last DNS config.
		t.Fatal("offline transition changed the retained DNS configuration")
	}
	if got := b.getPlatformDNSConfig(); got != first.dnsConfig {
		t.Fatalf("offline DNS config = %q, want %q", got, first.dnsConfig)
	}

	second := networkState{
		ifname:        "rmnet_data7",
		networkHandle: 2,
		gateway:       "198.51.100.1",
		dnsConfig:     "198.51.100.53",
	}
	if !b.applyAndroidNetworkChange(second) {
		t.Fatal("replacement DNS configuration was not signaled")
	}
	if got := b.getPlatformDNSConfig(); got != second.dnsConfig {
		t.Fatalf("replacement DNS config = %q, want %q", got, second.dnsConfig)
	}

	// A replacement network with the same resolvers still publishes its route
	// and handle, without asking the DNS worker to rebuild an unchanged config.
	third := second
	third.ifname = "wlan0"
	third.networkHandle++
	if b.applyAndroidNetworkChange(third) {
		t.Fatal("same-DNS network replacement triggered a DNS refresh")
	}
	if b.androidNetwork != third {
		t.Fatalf("same-DNS network snapshot = %+v, want %+v", b.androidNetwork, third)
	}

	third.dnsConfig = ""
	if !b.applyAndroidNetworkChange(third) {
		t.Fatal("removing resolvers on an online network was not signaled")
	}
	if got := b.getPlatformDNSConfig(); got != "" {
		t.Fatalf("removed DNS config = %q, want empty", got)
	}
}
