// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && fastpath_fault && fastpath_host && linux && amd64

package fastpath

import (
	"bytes"
	"net/netip"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tailscale/wireguard-go/device"
)

// waitLive runs the GC until the numbers of live objects are as wanted.
func waitLive(t *testing.T, c *Core, peers, sessions, paths int64) {
	t.Helper()
	for range 200 {
		runtime.GC()
		p, s, a := c.faultLive()
		if p == peers && s == sessions && a == paths {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	p, s, a := c.faultLive()
	t.Errorf("%d peers, %d sessions, %d paths are alive, want %d, %d, %d", p, s, a, peers, sessions, paths)
}

// TestLeak is B11 (I23).
func TestLeak(t *testing.T) {
	c := newTestCore(t)
	notify := func(device.OffloadEvent) {}
	p := c.NewPeer(device.NoisePublicKey{1}, notify)
	var last device.OffloadSession
	for range 10000 {
		last = p.NewSession(&[32]byte{1}, &[32]byte{2}, testIndex.Add(1), 2, true)
		last.Activate()
		last.Revoke()
	}
	waitLive(t, c, 1, 1, 0)
	runtime.KeepAlive(last)
	p.Stop()
	p, last = nil, nil
	waitLive(t, c, 0, 0, 0)

	// The callback refers to the peer, as in device.Peer.
	type owner struct {
		o  device.OffloadPeer
		s  []device.OffloadSession
		ap any
	}
	for i := range 1000 {
		o := new(owner)
		o.o = c.NewPeer(device.NoisePublicKey{byte(i), byte(i >> 8), 1}, func(device.OffloadEvent) { _ = o.o })
		for range 3 {
			s := o.o.NewSession(&[32]byte{1}, &[32]byte{2}, testIndex.Add(1), 2, i%2 == 0)
			s.Activate()
			o.s = append(o.s, s)
		}
		pub := rawPublic(bytes.Repeat([]byte{byte(i), byte(i>>8) + 1}, 16))
		path := c.OpenPath(pub, func(uint32, syscall.Errno) { _ = o.ap })
		o.ap = path
		path.Set(netip.MustParseAddrPort("127.0.0.1:9"), 1, time.Hour)
		path.Close()
		o.o.Stop()
	}
	waitLive(t, c, 0, 0, 0)
	if n := len(c.events.peers) + len(c.events.paths); n != 0 {
		t.Errorf("%d callbacks are left", n)
	}
	if n := faultDirty(); n != 0 {
		t.Errorf("%d words were written after free", n)
	}
}

// TestDeviceLeak: rekeys and removed peers leave nothing.
func TestDeviceLeak(t *testing.T) {
	a, b := newNode(t, true), newNode(t, false)
	for range 3 {
		path := a.addPeer(t, b)
		b.addPeer(t, a)
		a.warmUp(t, b)
		a.dev.RemovePeer(b.pub())
		b.dev.RemovePeer(a.pub())
		path.Close()
	}
	// t.Cleanup still refers to the paths, and pools to the last keypairs.
	for range 200 {
		runtime.GC()
		if p, s, _ := a.c.faultLive(); p == 0 && s == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p, s, _ := a.c.faultLive(); p != 0 || s != 0 {
		t.Errorf("%d peers and %d sessions are alive", p, s)
	}
}

// TestUseAfterFree: no accessor touches shared memory after its free,
// while peers stop and start and the GC runs all the time.
func TestUseAfterFree(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(1))
	a, b := newNode(t, true), newNode(t, false)
	a.addPeer(t, b)
	b.addPeer(t, a)
	a.warmUp(t, b)
	peer, _ := a.dev.LookupActivePeer(b.pub())
	var stop atomic.Bool
	var wg sync.WaitGroup
	loop := func(f func()) {
		wg.Go(func() {
			for !stop.Load() {
				f()
			}
		})
	}
	pub := b.pub()
	loop(func() { a.dev.LookupActivePeer(pub) })                                               // foldOffload
	loop(func() { a.dev.ScheduleHandshakeOnUserSend(pub); time.Sleep(50 * time.Millisecond) }) // setUserSendArmed
	loop(func() { peer.SendKeepalive(); time.Sleep(100 * time.Microsecond) })
	loop(func() { peer.SendHandshakeInitiation(false); time.Sleep(time.Millisecond) })
	loop(func() { peer.ExpireCurrentKeypairs(); time.Sleep(100 * time.Millisecond) })
	loop(func() { a.app.Write(a.packet(b, 100, 1)); time.Sleep(20 * time.Microsecond) })
	loop(func() { b.app.Write(b.packet(a, 100, 1)); time.Sleep(20 * time.Microsecond) })
	loop(func() { recv(t, a.app, 10*time.Millisecond) })
	loop(func() { recv(t, b.app, 10*time.Millisecond) })
	loop(func() { runtime.GC() })
	d := 20 * time.Second
	if testing.Short() {
		d = 3 * time.Second
	}
	enough := func() bool {
		st := a.c.Stats()
		return st.TxFastPkts >= 100 && st.RxFastPkts >= 100
	}
	n := 0
	for t0 := time.Now(); time.Since(t0) < d || !enough() && time.Since(t0) < 3*d; n++ {
		peer.Stop()
		peer.Start()
		time.Sleep(time.Duration(n%40) * time.Millisecond)
		if n%20 == 0 && !enough() { // a busy machine needs longer for a handshake
			time.Sleep(500 * time.Millisecond)
		}
	}
	stop.Store(true)
	wg.Wait()
	runtime.GC()
	if n := faultDirty(); n != 0 {
		t.Errorf("%d words were written after free", n)
	}
	if !enough() {
		t.Error("too few fast packets")
	}
	p, s, _ := a.c.faultLive()
	t.Logf("%d restarts, %d peers and %d sessions alive, %s", n, p, s, a.c.StatsLine())
}

// TestPanic (I19): a panic in Rust ends in Disable, and nonce, replay window and
// fds go on.
func TestPanic(t *testing.T) {
	for name, point := range map[string]uint32{
		"thread": faultThread, "bump": faultBump, "stop": faultPeerStop, "revoke": faultSessionRevoke,
	} {
		t.Run(name, func(t *testing.T) {
			st := newSessionTest(t, nil)
			c := st.count()
			if !st.s.Accept(c) {
				t.Fatal("not accepted")
			}
			n := st.s.Nonce().Load()
			off := make(chan struct{})
			st.c.OnDisable(func() { close(off) })
			st.c.faultPanic(point)
			switch point {
			case faultThread:
				st.app.Write(outbound(100, 1))
			case faultBump:
				st.c.Bump()
			case faultPeerStop:
				st.peer.Stop()
			case faultSessionRevoke:
				st.s.Revoke()
			}
			if point != faultThread && st.c.Gen() != 0 {
				t.Error("the generation is not 0 after the call that panicked")
			}
			select {
			case <-off:
			case <-time.After(soon):
				t.Fatal("offload was not disabled")
			}
			if st.s.Nonce().Load() < n || st.s.Accept(c) || !st.s.Accept(st.count()) {
				t.Error("the session is broken")
			}
			if _, err := st.c.tunWrite(st.tun.id, inbound(100, 1)); err != nil {
				t.Error(err)
			}
			st.wantApp(t, inbound(100, 1))
			if r := st.c.Stats().DisableReason; r != "the thread has ended" {
				t.Errorf("reason %q", r)
			}
		})
	}
}

// TestRekeyEvents (I20): events 3 and 4 for an old session of an initiator.
func TestRekeyEvents(t *testing.T) {
	events := make(chan device.OffloadEvent, 1000)
	st := newSessionTest(t, func(e device.OffloadEvent) { events <- e })
	has := func(want device.OffloadEvent) (n int) {
		for end := time.After(little); ; {
			select {
			case e := <-events:
				if e == want {
					n++
				}
			case <-end:
				return n
			}
		}
	}
	out := func() {
		st.peer.LearnOut(st.c.Gen(), outbound(100, 0)) // the clock ended the lease
		st.path.Set(st.sock.LocalAddr().(interface{ AddrPort() netip.AddrPort }).AddrPort(), 8, time.Hour)
		for range 10 {
			st.app.Write(outbound(100, 1))
		}
	}
	out()
	if n := has(device.OffloadRekeyTX); n != 0 {
		t.Errorf("%d events of a new session", n)
	}
	st.c.faultClock(uint64(121 * time.Second))
	out()
	if n := has(device.OffloadRekeyTX); n != 1 {
		t.Errorf("%d events after 121 s, want 1", n)
	}
	st.c.faultClock(uint64(45 * time.Second))
	st.peer.LearnIn(st.c.Gen(), inbound(100, 0))
	for range 10 {
		st.fromRemote(t, st.count(), inbound(100, 1))
	}
	if n := has(device.OffloadRekeyRX); n != 1 {
		t.Errorf("%d events after 166 s, want 1", n)
	}
	st.c.faultClock(uint64(14 * time.Second)) // 180 s: Go decides
	fast := st.c.Stats()
	out()
	time.Sleep(little)
	if n := st.c.Stats().TxFastPkts - fast.TxFastPkts; n != 0 {
		t.Errorf("%d fast packets of an expired session", n)
	}
}
