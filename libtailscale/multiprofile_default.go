// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
//go:build !ts_android_multi_profile

package libtailscale

import (
	"github.com/tailscale/wireguard-go/tun"
	"tailscale.com/net/tsdial"
	"tailscale.com/wgengine/netstack"
)

func experimentalEnabled(AppContext) bool                             { return false }
func appEngineTUN(b *backend) tun.Device                              { return b.devices }
func initializeExperimental(*backend, *netstack.Impl, *tsdial.Dialer) {}

type androidNetworkSummary struct {
	Interface string
	Online    bool
}
