// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && fastpath_fault && fastpath_host && linux && amd64

package fastpath

// Access to the fault injection of the Rust library for tests. It needs a
// library built with "build.sh <target> --features fault". Test files cannot use
// cgo, hence this file.

// #include "tsfp_fault.h"
import "C"

const (
	faultThread        = C.TSFP_FAULT_THREAD
	faultBump          = C.TSFP_FAULT_BUMP
	faultPeerStop      = C.TSFP_FAULT_PEER_STOP
	faultSessionRevoke = C.TSFP_FAULT_SESSION_REVOKE
)

// faultClock moves Rust's clock forward.
func (c *Core) faultClock(ns uint64) { C.tsfp_fault_clock(c.c, C.uint64_t(ns)) }

// faultPanic makes the next passage of each point panic.
func (c *Core) faultPanic(points uint32) { C.tsfp_fault_panic(c.c, C.uint32_t(points)) }

// PanicForTest makes Rust's packet thread panic at the next packet. The app of
// the emulator tests calls it.
func (c *Core) PanicForTest() { c.faultPanic(faultThread) }

// faultLive returns the number of peers, sessions and paths in Rust's memory.
func (c *Core) faultLive() (peers, sessions, paths int64) {
	var n [3]C.int64_t
	C.tsfp_fault_live(c.c, &n[0])
	return int64(n[0]), int64(n[1]), int64(n[2])
}

// faultDirty returns how many words of freed shared memory were written later.
func faultDirty() uint64 { return uint64(C.tsfp_fault_dirty()) }
