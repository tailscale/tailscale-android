// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host))

package fastpath

/*
#cgo noescape tsfp_path_open
#cgo nocallback tsfp_path_open
#cgo noescape tsfp_path_set
#cgo nocallback tsfp_path_set
#cgo noescape tsfp_path_get_stats
#cgo nocallback tsfp_path_get_stats
#include "tsfp.h"
*/
import "C"

import (
	"math"
	"net/netip"
	"runtime"
	"syscall"
	"time"

	"tailscale.com/net/fastpath"
	"tailscale.com/types/key"
)

// path implements [fastpath.Path]. The cleanup of the Go value is the only
// caller of tsfp_path_free, see [offloadPeer].
type path struct {
	core   *Core
	p      *C.tsfp_path
	cookie uint64
}

var _ fastpath.Path = (*path)(nil)

// OpenPath implements [fastpath.Core].
func (c *Core) OpenPath(k key.NodePublic, sendErr func(token uint32, errno syscall.Errno)) fastpath.Path {
	if c.disabled() {
		return nil
	}
	cookie := c.events.addPath(sendErr)
	raw := k.Raw32()
	p := C.tsfp_path_open(c.c, bytePtr(raw[:]), C.uint64_t(cookie))
	if p == nil {
		c.events.remove(cookie)
		return nil
	}
	o := &path{core: c, p: p, cookie: cookie}
	runtime.AddCleanup(o, func(p *C.tsfp_path) { C.tsfp_path_free(p) }, p)
	return o
}

func (p *path) Set(ap netip.AddrPort, token uint32, valid time.Duration) {
	addr, ok := toAddr(ap)
	if !ok || valid <= 0 {
		p.Withdraw()
		return
	}
	C.tsfp_path_set(p.p, &addr, C.uint32_t(token), C.uint64_t(valid))
	runtime.KeepAlive(p)
}

func (p *path) Withdraw() {
	C.tsfp_path_set(p.p, nil, 0, 0)
	runtime.KeepAlive(p)
}

func (p *path) Stats() fastpath.PathStats {
	var st C.tsfp_path_stats
	C.tsfp_path_get_stats(p.p, &st)
	runtime.KeepAlive(p)
	return fastpath.PathStats{
		TxAge:   age(st.tx_age_ns),
		RxAge:   age(st.rx_age_ns),
		TxPkts:  uint64(st.tx_pkts),
		TxBytes: uint64(st.tx_bytes),

		Rx4Pkts:  uint64(st.rx4_pkts),
		Rx4Bytes: uint64(st.rx4_bytes),
		Rx6Pkts:  uint64(st.rx6_pkts),
		Rx6Bytes: uint64(st.rx6_bytes),
	}
}

// age converts an age of Rust, where UINT64_MAX is [fastpath.Never].
func age(ns C.uint64_t) time.Duration { return time.Duration(min(ns, math.MaxInt64)) }

func (p *path) Close() {
	C.tsfp_path_close(p.p)
	p.core.events.remove(p.cookie)
	runtime.KeepAlive(p)
}
