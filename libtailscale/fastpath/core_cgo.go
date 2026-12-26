// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host))

package fastpath

/*
#cgo CFLAGS: -I${SRCDIR}/../../rust/fastpath/include
#cgo android,arm64 LDFLAGS: ${SRCDIR}/../../rust/fastpath/lib/android-arm64/libtsfp.a -ldl -llog -lunwind -lm
#cgo android,amd64 LDFLAGS: ${SRCDIR}/../../rust/fastpath/lib/android-amd64/libtsfp.a -ldl -llog -lunwind -lm
#cgo linux,!android,amd64 LDFLAGS: ${SRCDIR}/../../rust/fastpath/lib/linux-amd64/libtsfp.a -lgcc_s -lutil -lrt -lpthread -lm -ldl
#include "tsfp.h"
*/
import "C"

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/tailscale/wireguard-go/device"
	"golang.org/x/sys/unix"
	"tailscale.com/net/fastpath"
	"tailscale.com/types/logger"
)

// Available reports whether this build has the Rust library.
const Available = true

// rustLibHash is set by the generated zz_libhash.go. Its only purpose is to make
// Go's build cache notice a new libtsfp.a.
var rustLibHash string

// Core owns the Rust thread and its fds. It implements [fastpath.Core].
//
// No method calls into Rust with a lock of Core held, except registerTUN, and
// Rust never calls back or waits for Go (I12, I13).
type Core struct {
	c      *C.tsfp_core // never freed, usable after Disable
	shared *shared
	logf   logger.Logf

	events callbacks

	disableOnce sync.Once
	off         atomic.Bool // set under tunMu

	tunMu     sync.Mutex
	tuns      map[tunBackend]struct{}
	onDisable []func()

	statsMu sync.Mutex
	stats   statsLog
	reason  string // of Disable
}

// shared is tsfp_shared, which lives as long as the process.
type shared struct {
	gen        atomic.Uint64
	lastFastNs atomic.Uint64
}

var _ fastpath.Core = (*Core)(nil)

// New starts the fast path. It is blocked with NoKey, and mtu is used for
// padding only. On an error the caller must leave the fastpath.Core interfaces
// nil: a nil *Core in them is not a usable value.
func New(mtu int, logf logger.Logf) (*Core, error) {
	var eventFD C.int
	c := C.tsfp_new(C.uint32_t(mtu), &eventFD)
	if c == nil {
		return nil, errors.New("fastpath: tsfp_new failed")
	}
	core := &Core{
		c:      c,
		shared: (*shared)(unsafe.Pointer(C.tsfp_shared_ptr(c))),
		logf:   logf,
		tuns:   make(map[tunBackend]struct{}),
	}
	go core.readEvents(int(eventFD))
	return core, nil
}

// bootNow returns CLOCK_BOOTTIME in nanoseconds, the clock of the Rust core. It
// goes on while the device sleeps, which Go's monotonic clock does not.
func bootNow() uint64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		panic(err)
	}
	return uint64(ts.Nano())
}

// Gen implements [device.Offload].
func (c *Core) Gen() uint64 { return c.shared.gen.Load() }

// Bump implements [device.Offload].
func (c *Core) Bump() { C.tsfp_bump(c.c) }

// SetBlock implements [fastpath.Core].
func (c *Core) SetBlock(b fastpath.Block, on bool) {
	C.tsfp_block(c.c, C.uint32_t(b), cbool(on))
	if b == fastpath.NoKey && c.noteKey(!on) {
		c.logf("%s", c.StatsLine())
	}
}

// ParkUDP implements [fastpath.Core].
func (c *Core) ParkUDP(on bool) { C.tsfp_udp_park(c.c, cbool(on)) }

// IdleFor implements [fastpath.Core].
func (c *Core) IdleFor() time.Duration {
	last := c.shared.lastFastNs.Load()
	if last == 0 {
		return fastpath.Never
	}
	return max(0, time.Duration(bootNow()-last))
}

// OnDisable implements [fastpath.Core].
func (c *Core) OnDisable(f func()) {
	c.tunMu.Lock()
	defer c.tunMu.Unlock()
	if c.off.Load() {
		go f()
		return
	}
	c.onDisable = append(c.onDisable, f)
}

// Disable ends offload for this process and switches everything to the upstream
// path (I19). Sessions go on in Go with the same nonce counter and
// replay window. It must be called without locks. A second call waits for the
// first one.
func (c *Core) Disable(reason string) {
	c.disableOnce.Do(func() {
		c.statsMu.Lock()
		c.reason = reason
		c.statsMu.Unlock()
		c.logf("fastpath: disabled: %s; %s", reason, c.StatsLine())

		// From here on registerTUN and AdoptUDP refuse, so the list is complete.
		c.tunMu.Lock()
		c.off.Store(true)
		tuns := make([]tunBackend, 0, len(c.tuns))
		for t := range c.tuns {
			tuns = append(tuns, t)
		}
		funcs := c.onDisable
		c.onDisable = nil
		c.tunMu.Unlock()

		C.tsfp_stop(c.c)
		for _, t := range tuns {
			t.goNative()
		}
		for _, f := range funcs {
			go f()
		}
	})
}

// disabled reports whether Disable has been called.
func (c *Core) disabled() bool { return c.off.Load() }

// tunBackend is a TUN whose packets run through Rust.
type tunBackend interface {
	// goNative continues on a native Go device, because offload has ended.
	// Disable calls it without tunMu.
	goNative()
}

// registerTUN runs open and registers the result, both under tunMu, so that
// Disable misses no TUN. It returns errDisabled if offload has ended.
func (c *Core) registerTUN(open func() (tunBackend, error)) error {
	c.tunMu.Lock()
	defer c.tunMu.Unlock()
	if c.off.Load() {
		return errDisabled
	}
	t, err := open()
	if err != nil {
		return err
	}
	c.tuns[t] = struct{}{}
	return nil
}

// forgetTUN undoes registerTUN. It is called when t is closed.
func (c *Core) forgetTUN(t tunBackend) {
	c.tunMu.Lock()
	defer c.tunMu.Unlock()
	delete(c.tuns, t)
}

func cbool(b bool) C.int {
	if b {
		return 1
	}
	return 0
}

// The Go and C views of the shared memory and of the block bits must agree. An
// index other than 0 does not compile.
var (
	_ = [1]struct{}{}[unsafe.Sizeof(C.tsfp_peer_shared{})-unsafe.Sizeof(device.OffloadPeerState{})]
	_ = [1]struct{}{}[unsafe.Offsetof(C.tsfp_peer_shared{}.tx_hold)-unsafe.Offsetof(device.OffloadPeerState{}.TxHold)]
	_ = [1]struct{}{}[unsafe.Offsetof(C.tsfp_peer_shared{}.rx_replays)-unsafe.Offsetof(device.OffloadPeerState{}.RxReplays)]
	_ = [1]struct{}{}[unsafe.Sizeof(C.tsfp_shared{})-unsafe.Sizeof(shared{})]
	_ = [1]struct{}{}[unsafe.Offsetof(C.tsfp_shared{}.last_fast_ns)-unsafe.Offsetof(shared{}.lastFastNs)]
	_ = [1]struct{}{}[unsafe.Sizeof(C.tsfp_addr{})-addrLen]
	_ = [1]struct{}{}[C.TSFP_BLOCK_NO_KEY-fastpath.NoKey]
	_ = [1]struct{}{}[C.TSFP_BLOCK_NET_DOWN-fastpath.NetDown]
	_ = [1]struct{}{}[C.TSFP_BLOCK_CLOSING-fastpath.Closing]
	_ = [1]struct{}{}[C.TSFP_BLOCK_CAPTURE_TUN-fastpath.CaptureTUN]
	_ = [1]struct{}{}[C.TSFP_BLOCK_CAPTURE_SOCK-fastpath.CaptureSock]
	_ = [1]struct{}{}[C.TSFP_BLOCK_NETLOG_TUN-fastpath.NetlogTUN]
	_ = [1]struct{}{}[C.TSFP_BLOCK_NETLOG_SOCK-fastpath.NetlogSock]
	_ = [1]struct{}{}[C.TSFP_BLOCK_CONN25-fastpath.Conn25]
)
