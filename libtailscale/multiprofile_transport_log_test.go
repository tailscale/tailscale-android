// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
//go:build ts_android_multi_profile

package libtailscale

import (
	"fmt"
	"strings"
	"testing"
)

func TestSecondaryTransportLogger(t *testing.T) {
	var logs []string
	f := secondaryTransportLogger(func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) })
	for _, line := range []string{
		"Rebind; defIf=\"wlan0\", ips=[192.0.2.1/24]",
		"magicsock: SetNetworkUp(true)",
		"derphttp: setup phase=tls ms=121 ok=true canceled=false deadline=false",
		"magicsock: derp-4 connected; connGen=2",
		"magicsock: closing connection to derp-4 (rebind-default-route-change), age 1s",
		"magicsock: disco: node PRIVATE-KEY PRIVATE-DISCO now using 192.0.2.2:1234 mtu=1280",
	} {
		f("[profile %s] %s", "abc123", line)
	}
	if len(logs) != 6 {
		t.Fatalf("events = %v", logs)
	}
	for _, line := range []string{
		"control: login https://login.example.test/secret user@example.test",
		"private auth key tskey-secret",
		"derphttp: setup phase=secret-token ms=1 ok=false canceled=false deadline=false",
		"derphttp: setup phase=tls ms=1 ok=false canceled=false deadline=false secret-token",
		"magicsock: closing connection to derp-4 (secret-token), age 1s",
	} {
		f("[profile %s] %s", "abc123", line)
	}
	f("[profile %s] %s", "user@example.test", "magicsock: SetNetworkUp(true)")
	f("%s", "magicsock: SetNetworkUp(true)")
	if len(logs) != 6 {
		t.Fatalf("unknown event escaped allowlist: %v", logs)
	}
	for _, line := range logs {
		if !strings.HasPrefix(line, "MultiProfile transport: profile=abc123 ") {
			t.Errorf("missing engine ID: %q", line)
		}
		for _, secret := range []string{"192.0.2.", "PRIVATE", "secret", "example.test", "wlan0"} {
			if strings.Contains(line, secret) {
				t.Errorf("private input in event: %q", line)
			}
		}
	}
}
