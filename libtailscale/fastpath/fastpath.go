// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

// Package fastpath binds the Rust fast path (rust/fastpath) to the interfaces of
// tailscale.com/net/fastpath and wireguard-go.
//
// The Rust library exists for android/arm64 and, with the build tag
// fastpath_host, for tests on linux/amd64 and in an x86_64 Android emulator.
// Everywhere else, and with the build tag ts_omit_fastpath, [New] returns
// [ErrUnavailable] and the app runs the upstream path (I21).
package fastpath

import "errors"

// ErrUnavailable is returned by [New] if this build has no Rust library.
var ErrUnavailable = errors.New("fastpath: not available in this build")

// errDisabled is returned once offload has ended for this process.
var errDisabled = errors.New("fastpath: disabled")

// Stats are the cumulative counters of a [Core]. See tsfp_stats in
// rust/fastpath/include/tsfp.h.
type Stats struct {
	Wakeups, CPUNs                                             uint64
	TxFastPkts, TxFastBytes, RxFastPkts, RxFastBytes           uint64
	RxKeepalives                                               uint64
	TunToGo, UDPDataToGo, UDPCtlToGo                           uint64
	SlowBlocked, SlowIneligible, SlowNoFlow, SlowNoSession     uint64
	SlowNoPath, SlowNewSource, SlowRenew                       uint64
	DropReplay, DropAuth, DropPipeData, DropPipeCtl            uint64
	DropTunWrite, DropUDPSend, DropOversize, DropPending       uint64
	Backpressure, FlowInstalls, FlowRefused, Bumps, EventsLost uint64

	// Counted in Go.
	Events        uint64 // events handled
	DisableReason string // of [Core.Disable], empty while running
}
