// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host))

package fastpath

// #include "tsfp.h"
import "C"

import (
	"fmt"
	"time"
)

// Stats returns the counters since New.
func (c *Core) Stats() Stats {
	var st C.tsfp_stats
	C.tsfp_get_stats(c.c, &st)
	c.statsMu.Lock()
	reason := c.reason
	c.statsMu.Unlock()
	return Stats{
		Wakeups:        uint64(st.wakeups),
		CPUNs:          uint64(st.cpu_ns),
		TxFastPkts:     uint64(st.tx_fast_pkts),
		TxFastBytes:    uint64(st.tx_fast_bytes),
		RxFastPkts:     uint64(st.rx_fast_pkts),
		RxFastBytes:    uint64(st.rx_fast_bytes),
		RxKeepalives:   uint64(st.rx_keepalives),
		TunToGo:        uint64(st.tun_to_go),
		UDPDataToGo:    uint64(st.udp_data_to_go),
		UDPCtlToGo:     uint64(st.udp_ctl_to_go),
		SlowBlocked:    uint64(st.slow_blocked),
		SlowIneligible: uint64(st.slow_ineligible),
		SlowNoFlow:     uint64(st.slow_no_flow),
		SlowNoSession:  uint64(st.slow_no_session),
		SlowNoPath:     uint64(st.slow_no_path),
		SlowNewSource:  uint64(st.slow_new_source),
		SlowRenew:      uint64(st.slow_renew),
		DropReplay:     uint64(st.drop_replay),
		DropAuth:       uint64(st.drop_auth),
		DropPipeData:   uint64(st.drop_pipe_data),
		DropPipeCtl:    uint64(st.drop_pipe_ctl),
		DropTunWrite:   uint64(st.drop_tun_write),
		DropUDPSend:    uint64(st.drop_udp_send),
		DropOversize:   uint64(st.drop_oversize),
		DropPending:    uint64(st.drop_pending),
		Backpressure:   uint64(st.backpressure),
		FlowInstalls:   uint64(st.flow_installs),
		FlowRefused:    uint64(st.flow_refused),
		Bumps:          uint64(st.bumps),
		EventsLost:     uint64(st.events_lost),
		Events:         c.events.handled.Load(),
		DisableReason:  reason,
	}
}

// statsLog is what StatsLine needs to print differences. Core.statsMu protects
// it.
type statsLog struct {
	last     Stats
	active   time.Duration // with a private key, up to keySince
	keySince time.Time     // zero without a private key
}

// noteKey records whether there is a private key. It reports whether the last
// one was removed, that is, the app was paused.
func (c *Core) noteKey(present bool) (paused bool) {
	c.statsMu.Lock()
	defer c.statsMu.Unlock()
	l := &c.stats
	had := !l.keySince.IsZero()
	switch {
	case present && !had:
		l.keySince = time.Now()
	case !present && had:
		l.active += time.Since(l.keySince)
		l.keySince = time.Time{}
	}
	return had && !present
}

// StatsLine returns one line with the differences since the last call
// . "active" is the time with a private key, that is, without pause.
// Nothing logs it periodically: each line of the log costs an upload.
func (c *Core) StatsLine() string {
	n := c.Stats()
	c.statsMu.Lock()
	defer c.statsMu.Unlock()
	l := &c.stats
	active := l.active
	l.active = 0
	if !l.keySince.IsZero() {
		now := time.Now()
		active += now.Sub(l.keySince)
		l.keySince = now
	}
	o := l.last
	l.last = n
	return fmt.Sprintf("fastpath: active=%ds wake=%d cpu=%.2fs tx fast/go=%d/%d rx fast/go=%d/%d ctl=%d "+
		"slow{blk=%d inel=%d flow=%d sess=%d path=%d src=%d renew=%d} "+
		"drop{replay=%d auth=%d pipe=%d/%d tun=%d udp=%d big=%d pend=%d} "+
		"bump=%d inst=%d ref=%d bp=%d ev=%d/%d",
		int(active.Seconds()), n.Wakeups-o.Wakeups, float64(n.CPUNs-o.CPUNs)/1e9,
		n.TxFastPkts-o.TxFastPkts, n.TunToGo-o.TunToGo,
		n.RxFastPkts-o.RxFastPkts, n.UDPDataToGo-o.UDPDataToGo, n.UDPCtlToGo-o.UDPCtlToGo,
		n.SlowBlocked-o.SlowBlocked, n.SlowIneligible-o.SlowIneligible, n.SlowNoFlow-o.SlowNoFlow,
		n.SlowNoSession-o.SlowNoSession, n.SlowNoPath-o.SlowNoPath, n.SlowNewSource-o.SlowNewSource,
		n.SlowRenew-o.SlowRenew,
		n.DropReplay-o.DropReplay, n.DropAuth-o.DropAuth, n.DropPipeData-o.DropPipeData, n.DropPipeCtl-o.DropPipeCtl,
		n.DropTunWrite-o.DropTunWrite, n.DropUDPSend-o.DropUDPSend, n.DropOversize-o.DropOversize, n.DropPending-o.DropPending,
		n.Bumps-o.Bumps, n.FlowInstalls-o.FlowInstalls, n.FlowRefused-o.FlowRefused, n.Backpressure-o.Backpressure,
		n.Events-o.Events, n.EventsLost-o.EventsLost)
}
