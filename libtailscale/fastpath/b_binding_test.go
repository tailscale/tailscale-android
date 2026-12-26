// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host))

package fastpath

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tailscale/wireguard-go/device"
	"golang.org/x/sys/unix"
	"tailscale.com/net/fastpath"
)

var (
	addrA = netip.MustParseAddrPort("100.64.1.1:1000") // our side
	addrB = netip.MustParseAddrPort("100.64.1.2:2000") // the remote
)

func inbound(size int, data uint64) []byte {
	return ipPacket(unix.IPPROTO_UDP, addrB, addrA, size, data)
}
func outbound(size int, data uint64) []byte {
	return ipPacket(unix.IPPROTO_UDP, addrA, addrB, size, data)
}

// sessionTest is a core with one remote whose inbound flow is fast.
type sessionTest struct {
	*remote
	c        *Core
	tun, udp testFD
	app      interface {
		Read([]byte) (int, error)
		Write([]byte) (int, error)
		SetReadDeadline(time.Time) error
	}
	sock *net.UDPConn // of the remote
	addr netip.AddrPort
	next uint64 // counter of the remote
}

func newSessionTest(t *testing.T, notify func(device.OffloadEvent)) *sessionTest {
	st := &sessionTest{c: newTestCore(t)}
	st.tun, st.app = openTestTUN(t, st.c)
	if err := st.c.tunStart(st.tun.id); err != nil {
		t.Fatal(err)
	}
	st.udp, st.addr = openTestUDP(t, st.c)
	st.remote = newRemote(t, st.c, notify)
	st.sock = listenUDP(t)
	t.Cleanup(func() { st.sock.Close() })
	// The first packet of a source goes to Go in any case.
	st.fromRemote(t, st.count(), inbound(100, 0))
	st.wantGo(t)
	st.peer.LearnIn(st.c.Gen(), inbound(100, 0))
	st.peer.LearnOut(st.c.Gen(), outbound(100, 0))
	st.path.Set(st.sock.LocalAddr().(*net.UDPAddr).AddrPort(), 7, time.Hour)
	return st
}

func (st *sessionTest) count() uint64 { st.next++; return st.next }

func (st *sessionTest) fromRemote(t *testing.T, counter uint64, pkt []byte) (datagram []byte) {
	t.Helper()
	b := st.datagram(counter, pkt)
	if _, err := st.sock.WriteToUDPAddrPort(b, st.addr); err != nil {
		t.Fatal(err)
	}
	return b
}

// wantGo returns the next datagram that Rust forwards.
func (st *sessionTest) wantGo(t *testing.T) []byte {
	t.Helper()
	b := recv(t, st.udp.pkt, soon)
	if b == nil {
		t.Fatalf("nothing was forwarded; %s", st.c.StatsLine())
	}
	return b[addrLen:]
}

func (st *sessionTest) wantApp(t *testing.T, want []byte) {
	t.Helper()
	d := soon
	if want == nil {
		d = little
	}
	if got := recv(t, st.app, d); !bytes.Equal(got, want) {
		t.Fatalf("the app got %x, want %x; %s", got, want, st.c.StatsLine())
	}
}

// TestNonceShared is B1 (I1): Go and Rust draw nonces from one counter, the
// session expires in between.
func TestNonceShared(t *testing.T) {
	for start, minFast := range map[uint64]int{0: 100, device.RejectAfterMessages - 10000: 1} {
		st := newSessionTest(t, nil)
		nonce := st.s.Nonce()
		nonce.Store(start)
		var stop atomic.Bool
		var wg sync.WaitGroup
		seen := make(map[uint64]bool)
		note := func(who string, n uint64) {
			if n >= device.RejectAfterMessages {
				t.Errorf("%s used nonce %d", who, n)
			}
			if seen[n] {
				t.Errorf("%s: nonce %d was used twice", who, n)
			}
			seen[n] = true
		}
		var mu sync.Mutex
		wg.Go(func() { // the apps
			pkt := outbound(100, 1)
			for !stop.Load() {
				if _, err := st.app.Write(pkt); err != nil {
					t.Error(err)
					return
				}
			}
		})
		wg.Go(func() { // packets that Rust leaves to Go after the expiry
			b := make([]byte, 4096)
			for {
				st.tun.pkt.SetReadDeadline(time.Now().Add(10 * time.Millisecond))
				if _, err := st.tun.pkt.Read(b); err != nil && stop.Load() {
					return
				}
			}
		})
		fast := 0
		first := make(chan struct{}) // Go's senders could use all nonces before Rust runs
		wg.Go(func() {               // the remote
			b := make([]byte, 4096)
			for {
				st.sock.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
				n, err := st.sock.Read(b)
				if err != nil {
					if stop.Load() {
						return
					}
					continue
				}
				c, _ := st.opened(t, b[:n])
				mu.Lock()
				note("rust", c)
				if fast++; fast == 1 {
					close(first)
				}
				mu.Unlock()
			}
		})
		select {
		case <-first:
		case <-time.After(soon):
			t.Error("Rust sends nothing")
		}
		for range 4 {
			wg.Go(func() { // Go's senders, see Keypair.takeNonce
				var got []uint64
				for i := 0; !stop.Load(); i++ {
					if n := nonce.Add(1) - 1; n < device.RejectAfterMessages {
						got = append(got, n)
					} else {
						nonce.Store(device.RejectAfterMessages)
					}
					if i%64 == 0 {
						time.Sleep(10 * time.Microsecond)
					}
				}
				mu.Lock()
				defer mu.Unlock()
				for _, n := range got {
					note("go", n)
				}
			})
		}
		time.Sleep(300 * time.Millisecond)
		nonce.Store(device.RejectAfterMessages) // ExpireCurrentKeypairs
		st.peer.RevokeSessions()
		sent := st.c.Stats().TxFastPkts
		time.Sleep(50 * time.Millisecond)
		if n := st.c.Stats().TxFastPkts; n != sent {
			t.Errorf("%d packets were sent after the expiry", n-sent)
		}
		stop.Store(true)
		wg.Wait()
		t.Logf("%d nonces used, %d by rust", len(seen), fast)
		if fast < minFast {
			t.Errorf("only %d packets from rust: %s", fast, st.c.StatsLine())
		}
	}
}

// TestReplayShared is B2 (I3): one window, whoever comes first.
func TestReplayShared(t *testing.T) {
	st := newSessionTest(t, nil)

	c := st.count()
	pkt := inbound(200, 1)
	st.fromRemote(t, c, pkt)
	st.wantApp(t, pkt)
	if st.s.Accept(c) {
		t.Error("Go accepted a packet that Rust had delivered")
	}

	c = st.count()
	if !st.s.Accept(c) {
		t.Fatal("Go refused a new counter")
	}
	st.fromRemote(t, c, inbound(200, 2))
	st.wantApp(t, nil)
	if n := st.peer.State().RxReplays.Load(); n != 1 {
		t.Errorf("%d replays, want 1", n)
	}

	// The window survives the end of the keys (I9) and of the thread (I19).
	st.s.Revoke()
	if st.s.Accept(c) || !st.s.Accept(st.count()) {
		t.Error("the window is broken after Revoke")
	}
	c = st.next
	st.c.Disable("test")
	if st.s.Accept(c) || !st.s.Accept(st.count()) {
		t.Error("the window is broken after Disable")
	}
	n := st.s.Nonce().Load()
	if st.s.Nonce().Add(1) != n+1 {
		t.Error("the nonce is broken after Disable")
	}
}

// TestSlowPacket is B3 (I3, I14): an ineligible packet goes to Go untouched and
// unmarked.
func TestSlowPacket(t *testing.T) {
	st := newSessionTest(t, nil)
	c := st.count()
	want := st.fromRemote(t, c, ipPacket(unix.IPPROTO_ICMP, addrB, addrA, 100, 1))
	if got := st.wantGo(t); !bytes.Equal(got, want) {
		t.Error("the forwarded datagram was changed")
	}
	st.wantApp(t, nil)
	if !st.s.Accept(c) {
		t.Error("the forwarded packet was marked")
	}
	if st.s.Accept(c) {
		t.Error("accepted twice")
	}
}

// TestSpoofedPeer is B6 (I5): the flow of one peer is no permission for another.
func TestSpoofedPeer(t *testing.T) {
	st := newSessionTest(t, nil)
	pkt := inbound(200, 1)
	st.fromRemote(t, st.count(), pkt)
	st.wantApp(t, pkt)

	evil := newRemote(t, st.c, nil)
	for i := range uint64(3) {
		if _, err := st.sock.WriteToUDPAddrPort(evil.datagram(i, pkt), st.addr); err != nil {
			t.Fatal(err)
		}
		st.wantGo(t)
	}
	st.wantApp(t, nil)
}

// TestStoppedPeer is B5 (I9): Stop races with BeginSymmetricSession.
func TestStoppedPeer(t *testing.T) {
	c := newTestCore(t)
	rounds := 10000
	if testing.Short() {
		rounds = 1000
	}
	created := 0
	for i := range rounds {
		p := c.NewPeer(device.NoisePublicKey{1}, func(device.OffloadEvent) {}).(*offloadPeer)
		var s device.OffloadSession
		var wg sync.WaitGroup
		var started atomic.Bool
		wg.Go(func() {
			send, recv := [32]byte{1}, [32]byte{2}
			started.Store(true)
			if s = p.NewSession(&send, &recv, 1, 2, true); s != nil {
				s.Activate()
			}
		})
		for !started.Load() {
		}
		for t0 := time.Now(); time.Since(t0) < time.Duration(i%10)*200*time.Nanosecond; {
		}
		p.Stop()
		wg.Wait()
		if s != nil {
			created++
			if err := s.(*offloadSession).activate(); err != syscall.EPERM {
				t.Fatalf("a session of a stopped peer can be activated: %v", err)
			}
		}
		if p.NewSession(&[32]byte{1}, &[32]byte{2}, 1, 2, true) != nil {
			t.Fatal("a stopped peer got a session")
		}
	}
	t.Logf("%d of %d sessions were created before Stop", created, rounds)
}

func TestActivate(t *testing.T) {
	c := newTestCore(t)
	r := newRemote(t, c, nil)
	r.newSession(t)
	r.s.Nonce().Store(device.RejectAfterMessages)
	if err := r.s.activate(); err != syscall.EPERM {
		t.Errorf("an expired session: %v", err)
	}
	r.newSession(t)
	r.s.Revoke()
	if err := r.s.activate(); err != syscall.EPERM {
		t.Errorf("a revoked session: %v", err)
	}
}

// TestTimerState: fast packets keep the state of the timers and send one event
// per timer.
func TestTimerState(t *testing.T) {
	events := make(chan device.OffloadEvent, 100)
	st := newSessionTest(t, func(e device.OffloadEvent) { events <- e })
	s := st.peer.State()
	wait := func(want device.OffloadEvent) {
		t.Helper()
		select {
		case e := <-events:
			if e != want {
				t.Fatalf("event %d, want %d", e, want)
			}
		case <-time.After(soon):
			t.Fatalf("no event %d", want)
		}
	}
	out := func(n int) {
		t.Helper()
		for range n {
			if _, err := st.app.Write(outbound(100, 1)); err != nil {
				t.Fatal(err)
			}
			if recv(t, st.sock, soon) == nil {
				t.Fatalf("nothing was sent; %s", st.c.StatsLine())
			}
		}
	}
	in := func(n int) {
		t.Helper()
		for range n {
			pkt := inbound(100, st.next)
			st.fromRemote(t, st.count(), pkt)
			st.wantApp(t, pkt)
		}
	}

	in(3)
	wait(device.OffloadArmKeepalive)
	rx := s.RxUnackedSince.Load()
	if now := st.peer.Now(); rx == 0 || now < rx || now-rx > uint64(soon) {
		t.Errorf("RxUnackedSince = %d, now %d", rx, now)
	}
	if s.TxUnansweredSince.Load() != 0 {
		t.Error("TxUnansweredSince is set without a packet")
	}
	out(3)
	wait(device.OffloadArmHandshake)
	if s.RxUnackedSince.Load() != 0 || s.TxUnansweredSince.Load() == 0 {
		t.Error("the state is wrong after sending")
	}
	in(1)
	if s.RxUnackedSince.Load() == 0 || s.TxUnansweredSince.Load() != 0 {
		t.Error("the state is wrong after receiving")
	}
	out(1)
	in(1)
	select {
	case e := <-events:
		t.Errorf("event %d while the timers run", e)
	case <-time.After(little):
	}
	if s.HSArmed.Load() != 1 || s.KAArmed.Load() != 1 {
		t.Error("the timers are not armed")
	}
	if d := st.c.IdleFor(); d > soon {
		t.Errorf("IdleFor = %v", d)
	}
	// 100 bytes are padded to 112.
	if tx, rx := s.TxBytes.Load(), s.RxBytes.Load(); tx != 4*(112+40) || rx != 5*(112+32) {
		t.Errorf("bytes: tx %d, rx %d", tx, rx)
	}

	s.TxHold.Store(1)
	pkt := outbound(100, 9)
	st.app.Write(pkt)
	if got := recv(t, st.tun.pkt, soon); !bytes.Equal(got, pkt) {
		t.Error("the packet of a peer on hold did not go to Go")
	}
}

// TestPath: the binding of the path. Its rules are tested in Rust.
func TestPath(t *testing.T) {
	st := newSessionTest(t, nil)
	if s := st.path.Stats(); s.TxAge != fastpath.Never {
		t.Errorf("TxAge = %v before the first packet", s.TxAge)
	}
	st.app.Write(outbound(100, 1))
	b := recv(t, st.sock, soon)
	if b == nil {
		t.Fatalf("nothing was sent; %s", st.c.StatsLine())
	}
	if _, pkt := st.opened(t, b); !bytes.Equal(pkt[:100], outbound(100, 1)) {
		t.Error("wrong packet")
	}
	s := st.path.Stats()
	if s.TxAge > soon || s.TxPkts != 1 || s.TxBytes != uint64(len(b)) {
		t.Errorf("stats after one packet: %+v", s)
	}
	pkt := inbound(100, 1)
	st.fromRemote(t, st.count(), pkt)
	st.wantApp(t, pkt)
	if s := st.path.Stats(); s.RxAge > soon || s.Rx4Pkts != 1 || s.Rx4Bytes < 100 || s.Rx6Pkts != 0 || s.Rx6Bytes != 0 {
		t.Errorf("stats after one received packet: %+v", s)
	}

	toGo := func(what string) {
		t.Helper()
		st.app.Write(outbound(100, 2))
		if recv(t, st.tun.pkt, soon) == nil {
			t.Errorf("%s: the packet did not go to Go", what)
		}
	}
	to := st.sock.LocalAddr().(*net.UDPAddr).AddrPort()
	st.path.Withdraw()
	toGo("withdrawn")
	st.path.Set(to, 8, -1)
	toGo("invalid duration")
	st.path.Set(netip.MustParseAddrPort("[fe80::1%wlan0]:1"), 9, time.Hour)
	toGo("invalid address")
	st.path.Set(to, 10, time.Hour)
	st.app.Write(outbound(100, 3))
	if recv(t, st.sock, soon) == nil {
		t.Error("nothing was sent after a new Set")
	}
	st.path.Close()
	toGo("closed")
	c := st.count()
	st.fromRemote(t, c, inbound(100, 3))
	st.wantGo(t)
	if !st.s.Accept(c) {
		t.Error("a packet was marked without a path (I22)")
	}
}

// TestSendError: the callback gets the token of the address that failed.
func TestSendError(t *testing.T) {
	st := newSessionTest(t, nil)
	type sendErr struct {
		token uint32
		errno syscall.Errno
	}
	errs := make(chan sendErr, 10)
	p := st.c.OpenPath(st.pub, func(token uint32, errno syscall.Errno) { errs <- sendErr{token, errno} })
	defer p.Close()
	// The socket is bound to the loopback address.
	p.Set(netip.MustParseAddrPort("192.0.2.1:9"), 42, time.Hour)
	st.app.Write(outbound(100, 1))
	select {
	case e := <-errs:
		if e.token != 42 || e.errno == 0 {
			t.Errorf("got %+v", e)
		}
	case <-time.After(soon):
		t.Skipf("the kernel accepted the packet: %s", st.c.StatsLine())
	}
}

type fakeTUNBackend struct{ native atomic.Int32 }

func (f *fakeTUNBackend) goNative() { f.native.Add(1) }

// TestDisable: after Disable everything goes on in Go (I19).
func TestDisable(t *testing.T) {
	st := newSessionTest(t, nil)
	c := st.c
	kept, closed := new(fakeTUNBackend), new(fakeTUNBackend)
	for _, b := range []*fakeTUNBackend{kept, closed} {
		if err := c.registerTUN(func() (tunBackend, error) { return b, nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.registerTUN(func() (tunBackend, error) { return nil, syscall.EBADF }); err != syscall.EBADF {
		t.Errorf("registerTUN: %v", err)
	}
	c.forgetTUN(closed)
	called := make(chan string, 10)
	c.OnDisable(func() {
		if !c.disabled() || kept.native.Load() != 1 {
			called <- "too early"
			return
		}
		called <- "before"
	})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { c.Disable("first") })
	}
	wg.Wait()
	c.Disable("second")
	c.OnDisable(func() { called <- "after" })
	for range 2 {
		select {
		case s := <-called:
			if s == "too early" {
				t.Error("OnDisable was called before the TUNs were native")
			}
		case <-time.After(soon):
			t.Fatal("OnDisable was not called")
		}
	}
	if kept.native.Load() != 1 || closed.native.Load() != 0 {
		t.Errorf("goNative: %d, %d calls", kept.native.Load(), closed.native.Load())
	}
	if c.Gen() != 0 {
		t.Error("the generation is not 0")
	}
	if err := c.registerTUN(func() (tunBackend, error) { t.Error("open was called"); return kept, nil }); err != errDisabled {
		t.Errorf("registerTUN: %v", err)
	}
	if p := c.NewPeer(device.NoisePublicKey{2}, nil); p != nil {
		t.Error("got a peer")
	}
	if p := c.OpenPath(st.pub, nil); p != nil {
		t.Error("got a path")
	}
	if s := st.peer.NewSession(&[32]byte{1}, &[32]byte{2}, 1, 2, true); s != nil {
		t.Error("got a session")
	}
	if r := c.Stats().DisableReason; r != "first" {
		t.Errorf("reason %q", r)
	}
	// Go goes on with the fds.
	pkt := inbound(100, 5)
	if _, err := c.tunWrite(st.tun.id, pkt); err != nil {
		t.Errorf("tunWrite: %v", err)
	}
	st.wantApp(t, pkt)
	if _, err := c.udpSend(st.udp.id, pkt, st.sock.LocalAddr().(*net.UDPAddr).AddrPort()); err != nil {
		t.Errorf("udpSend: %v", err)
	}
}

// TestResponderRekey is B4 (I2): the new session of a responder is not used
// before the initiator has confirmed it.
func TestResponderRekey(t *testing.T) {
	a, b := newNode(t, true), newNode(t, false)
	a.addPeer(t, b)
	b.addPeer(t, a)
	b.app.Write(b.packet(a, 100, 0)) // b is the initiator
	recv(t, a.app, soon)
	a.warmUp(t, b)

	var newIndex atomic.Uint32 // of b, sent in its initiation
	var blocked atomic.Bool
	var early, late atomic.Int32
	blocked.Store(true)
	onSend := func(pkt []byte) bool {
		switch pkt[0] {
		case device.MessageInitiationType:
			newIndex.Store(binary.LittleEndian.Uint32(pkt[4:]))
		case device.MessageTransportType:
			// b confirms with data or a keepalive on the new session. b's data
			// on the old session comes before the initiation.
			return newIndex.Load() == 0 || !blocked.Load()
		}
		return true
	}
	onRecv := func(pkt []byte) bool {
		if pkt[0] == device.MessageTransportType {
			if i := newIndex.Load(); i != 0 && binary.LittleEndian.Uint32(pkt[4:]) == i {
				if blocked.Load() {
					early.Add(1)
				} else {
					late.Add(1)
				}
			}
		}
		return true
	}
	b.bind.onSend.Store(&onSend)
	b.bind.onRecv.Store(&onRecv)
	time.Sleep(device.RekeyTimeout) // since the last handshake
	b.dev.ScheduleHandshakeOnUserSend(a.pub())
	b.app.Write(b.packet(a, 100, 1))

	before := a.c.Stats().TxFastPkts
	for i := range uint64(100) {
		a.app.Write(a.packet(b, 100, i))
		time.Sleep(2 * time.Millisecond)
	}
	if newIndex.Load() == 0 {
		t.Fatal("no new handshake")
	}
	if n := early.Load(); n != 0 {
		t.Errorf("%d packets were sent on the unconfirmed session", n)
	}
	if n := a.c.Stats().TxFastPkts - before; n < 90 {
		t.Errorf("only %d packets were fast on the old session", n)
	}
	blocked.Store(false)
	b.app.Write(b.packet(a, 100, 2))
	time.Sleep(little)
	for i := range uint64(20) {
		a.app.Write(a.packet(b, 100, i))
		time.Sleep(2 * time.Millisecond)
	}
	if late.Load() < 15 {
		t.Errorf("only %d packets on the confirmed session", late.Load())
	}
}

// TestInterop: random packets between a device with Rust and one without,
// in both directions and across forced rekeys.
func TestInterop(t *testing.T) {
	total, pause := uint64(100000), 15*time.Millisecond // both directions, at least 15 s
	if testing.Short() {
		total, pause = 10000, 5*time.Millisecond
	}
	a, b := newNode(t, true), newNode(t, false)
	a.addPeer(t, b)
	b.addPeer(t, a)
	a.warmUp(t, b)
	before := a.c.Stats()

	size := func(i uint64) int { return 40 + int(i*2654435761>>7%(testMTU-39)) }
	each := total / 2
	run := func(wg *sync.WaitGroup, from, to *node) {
		var got atomic.Uint64
		var sent atomic.Uint64
		wg.Go(func() {
			seen := make([]bool, each)
			for n := uint64(0); n < each; {
				p := recv(t, to.app, 2*time.Second)
				if p == nil {
					if sent.Load() == each {
						break
					}
					continue
				}
				if p[9] != unix.IPPROTO_UDP {
					continue
				}
				i := binary.BigEndian.Uint64(p[28:])
				if i >= each || seen[i] {
					t.Errorf("packet %d came twice or is unknown", i)
					return
				}
				if !bytes.Equal(p, from.packet(to, size(i), i)) {
					t.Errorf("packet %d is damaged", i)
					return
				}
				seen[i] = true
				n++
				got.Store(i)
			}
			lost := 0
			for _, ok := range seen {
				if !ok {
					lost++
				}
			}
			t.Logf("%v -> %v: %d of %d lost", from.ip, to.ip, lost, each)
			if uint64(lost) > each/100 {
				t.Errorf("too many losses")
			}
		})
		wg.Go(func() {
			for i := range each {
				for t0 := time.Now(); i > got.Load()+64 && time.Since(t0) < 20*time.Millisecond; {
					time.Sleep(50 * time.Microsecond)
				}
				if i%50 == 0 {
					time.Sleep(pause)
				}
				if _, err := from.app.Write(from.packet(to, size(i), i)); err != nil {
					t.Error(err)
					return
				}
				sent.Store(i + 1)
			}
		})
	}
	var initiations atomic.Int32
	count := func(pkt []byte) bool {
		if pkt[0] == device.MessageInitiationType {
			initiations.Add(1)
		}
		return true
	}
	a.bind.onSend.Store(&count)
	b.bind.onSend.Store(&count)
	time.Sleep(device.RekeyTimeout) // since the last handshake
	var wg sync.WaitGroup
	run(&wg, a, b)
	run(&wg, b, a)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	next := time.After(100 * time.Millisecond)
	for i := 0; ; i++ {
		select {
		case <-done:
			st := a.c.Stats()
			fast := st.TxFastPkts + st.RxFastPkts - before.TxFastPkts - before.RxFastPkts
			t.Logf("%d fast of %d, %d handshakes; %s", fast, total, initiations.Load(), a.c.StatsLine())
			if fast < total*8/10 {
				t.Errorf("only %d of %d packets were fast", fast, total)
			}
			if n := initiations.Load(); n == 0 || !testing.Short() && n < 3 {
				t.Errorf("only %d rekeys", n)
			}
			return
		case <-next:
			next = time.After(device.RekeyTimeout + 100*time.Millisecond)
			if i%2 == 0 {
				a.dev.ScheduleHandshakeOnUserSend(b.pub())
			} else {
				b.dev.ScheduleHandshakeOnUserSend(a.pub())
			}
		}
	}
}

// TestDeviceICMP: ICMP is never fast and comes exactly once.
func TestDeviceICMP(t *testing.T) {
	a, b := newNode(t, true), newNode(t, false)
	a.addPeer(t, b)
	b.addPeer(t, a)
	a.warmUp(t, b)
	for i := range uint64(20) {
		for _, x := range [][2]*node{{a, b}, {b, a}} {
			pkt := ipPacket(unix.IPPROTO_ICMP, x[0].ip, x[1].ip, 100, i)
			x[0].app.Write(pkt)
			if got := recv(t, x[1].app, soon); !bytes.Equal(got, pkt) {
				t.Fatalf("packet %d: got %x", i, got)
			}
			if got := recv(t, x[1].app, time.Millisecond); got != nil {
				t.Fatalf("packet %d came twice", i)
			}
		}
	}
}

// TestDevicePolicy: after the filter has changed and the core was bumped,
// nothing passes any more.
func TestDevicePolicy(t *testing.T) {
	a, b := newNode(t, true), newNode(t, false)
	a.addPeer(t, b)
	b.addPeer(t, a)
	a.warmUp(t, b)
	a.tun.deny.Store(true)
	a.c.Bump()
	a.app.Write(a.packet(b, 100, 1))
	b.app.Write(b.packet(a, 100, 1))
	if recv(t, a.app, little) != nil || recv(t, b.app, little) != nil {
		t.Error("a denied packet passed")
	}
	a.tun.deny.Store(false)
	a.c.Bump()
	a.warmUp(t, b)

	// SetAllowedIPs bumps by itself (I8).
	b.app.Write(b.packet(a, 100, 2))
	recv(t, a.app, soon)
	p, _ := a.dev.LookupActivePeer(b.pub())
	p.SetAllowedIPs([]netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")})
	b.app.Write(b.packet(a, 100, 3))
	if recv(t, a.app, little) != nil {
		t.Error("a packet from a disallowed source passed")
	}
}

// TestDeviceRemove: a removed peer is out, and so is a paused device (I9).
func TestDeviceRemove(t *testing.T) {
	a, b := newNode(t, true), newNode(t, false)
	a.addPeer(t, b)
	b.addPeer(t, a)
	a.warmUp(t, b)

	// pause: the private key is removed, the peer stays
	if err := a.dev.SetPrivateKey(device.NoisePrivateKey{}); err != nil {
		t.Fatal(err)
	}
	fast := a.c.Stats()
	for i := range uint64(10) {
		a.app.Write(a.packet(b, 100, i))
		b.app.Write(b.packet(a, 100, i))
	}
	if recv(t, b.app, little) != nil {
		t.Error("a paused device sent a packet")
	}
	time.Sleep(little)
	if st := a.c.Stats(); st.TxFastPkts != fast.TxFastPkts || st.RxFastPkts != fast.RxFastPkts {
		t.Error("a paused device has fast packets")
	}
	a.dev.RemovePeer(b.pub())
	if st := a.c.Stats(); st.TxFastPkts != fast.TxFastPkts || st.RxFastPkts != fast.RxFastPkts {
		t.Error("a removed peer has fast packets")
	}
}

// TestDeviceDisable (I19): the tunnel goes on in Go with the same sessions.
func TestDeviceDisable(t *testing.T) {
	a, b := newNode(t, true), newNode(t, false)
	a.addPeer(t, b)
	b.addPeer(t, a)
	a.warmUp(t, b)
	var handshakes atomic.Int32
	count := func(pkt []byte) bool {
		if pkt[0] == device.MessageInitiationType {
			handshakes.Add(1)
		}
		return true
	}
	a.bind.onSend.Store(&count)
	b.bind.onSend.Store(&count)
	a.c.Disable("test")
	// The core reads neither the TUN nor the socket any more: play their Go side.
	ap, _ := a.dev.LookupActivePeer(b.pub())
	ap.SendKeepalive()
	time.Sleep(little)
	if handshakes.Load() != 0 {
		t.Error("the session was lost")
	}
}

// TestDeviceTimers is B7 with the real library in real time (I20).
func TestDeviceTimers(t *testing.T) {
	if testing.Short() {
		t.Skip("takes 45 seconds")
	}
	t.Parallel()
	for _, dir := range []string{"out", "in", "in-out", "out-in"} {
		t.Run(dir, func(t *testing.T) {
			t.Parallel()
			a, b := newNode(t, true), newNode(t, false)
			a.addPeer(t, b)
			b.addPeer(t, a)
			a.warmUp(t, b)
			time.Sleep(20 * time.Second) // everything is answered
			var keepalives, initiations [2]atomic.Int32
			for i, n := range []*node{a, b} {
				tap := func(pkt []byte) bool {
					switch {
					case pkt[0] == device.MessageInitiationType:
						initiations[i].Add(1)
					case len(pkt) == device.MessageKeepaliveSize:
						keepalives[i].Add(1)
					}
					return true
				}
				n.bind.onSend.Store(&tap)
			}
			fast := a.c.Stats()
			burst := func(from, to *node) {
				for i := range uint64(50) {
					from.app.Write(from.packet(to, 200, i))
					if recv(t, to.app, soon) == nil {
						t.Fatal("packet lost")
					}
				}
			}
			want := [2]int32{0, 1} // the receiver of the last burst sends it
			switch dir {
			case "out":
				burst(a, b)
			case "in":
				burst(b, a)
				want = [2]int32{1, 0}
			case "in-out":
				burst(b, a)
				burst(a, b)
			case "out-in":
				burst(a, b)
				burst(b, a)
				want = [2]int32{1, 0}
			}
			if st := a.c.Stats(); st.TxFastPkts+st.RxFastPkts < fast.TxFastPkts+fast.RxFastPkts+45 {
				t.Errorf("not fast: %s", a.c.StatsLine())
			}
			time.Sleep(22 * time.Second)
			for i := range want {
				got := keepalives[i].Load()
				if i == 1 && got == 2 {
					got = 1 // upstream often sends another one after 10 s
				}
				if got != want[i] {
					t.Errorf("node %d sent %d keepalives, want %d", i, got, want[i])
				}
				if got := initiations[i].Load(); got != 0 {
					t.Errorf("node %d started %d handshakes", i, got)
				}
			}
		})
	}
}

// TestStatsLine: differences, and one line when the key is removed.
func TestStatsLine(t *testing.T) {
	var lines atomic.Int32
	c, err := New(testMTU, func(string, ...any) { lines.Add(1) })
	if err != nil {
		t.Fatal(err)
	}
	defer c.Disable("test")
	c.SetBlock(fastpath.NoKey, true)
	if lines.Load() != 0 {
		t.Error("a line without a pause")
	}
	c.SetBlock(fastpath.NoKey, false)
	for range rand.N(5) + 1 {
		c.Bump()
	}
	c.SetBlock(fastpath.NoKey, true)
	c.SetBlock(fastpath.NoKey, true)
	if lines.Load() != 1 {
		t.Errorf("%d lines for one pause", lines.Load())
	}
	if s := c.StatsLine(); !bytes.Contains([]byte(s), []byte(" bump=0 ")) {
		t.Errorf("not a difference: %s", s)
	}
}
