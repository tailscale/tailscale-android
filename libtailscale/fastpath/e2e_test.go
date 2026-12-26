// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && !android && amd64 && fastpath_host))

package fastpath

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"go4.org/netipx"
	"golang.org/x/sys/unix"
	"tailscale.com/envknob"
	"tailscale.com/net/packet"
	"tailscale.com/tailcfg"
	"tailscale.com/types/ipproto"
	"tailscale.com/types/logger"
	"tailscale.com/types/views"
	"tailscale.com/wgengine/filter"
)

// These tests run complete engines against each other: tstun, wireguard-go and
// magicsock as in the app, over UDP on the loopback address.

// checkDelivery sends count packets on each flow and wants all of them once.
func checkDelivery(t *testing.T, sinks map[*engine]*sink, count int, flows ...*flow) {
	t.Helper()
	const burst = 16 // the queues on the way hold more
	first := make([]uint64, len(flows))
	for i, f := range flows {
		first[i] = f.sent.Load()
	}
	for sent := 0; sent < count; {
		for range min(burst, count-sent) {
			for _, f := range flows {
				f.send(t, 40+sent%1200)
			}
			sent++
		}
		for i, f := range flows {
			got := 0
			for deadline := time.Now().Add(soon); got < sent; time.Sleep(50 * time.Microsecond) {
				if got = sinks[f.to].countFrom(f, first[i]); time.Now().After(deadline) {
					t.Fatalf("%s->%s proto %d: got %d of %d packets", f.from.name, f.to.name, f.proto, got, sent)
				}
			}
		}
	}
	for _, f := range flows {
		if sf, _ := sinks[f.to].of(f); sf.dup > 0 {
			t.Errorf("%s->%s proto %d: %d duplicates", f.from.name, f.to.name, f.proto, sf.dup)
		}
	}
}

// fastShare returns the share of the data packets since o that Go did not see.
func fastShare(n, o Stats) float64 {
	fast := n.TxFastPkts + n.RxFastPkts - o.TxFastPkts - o.RxFastPkts
	slow := n.TunToGo + n.UDPDataToGo - o.TunToGo - o.UDPDataToGo
	return float64(fast) / float64(fast+slow)
}

func TestE2E(t *testing.T) {
	for _, tt := range []struct {
		name             string
		aNative, bNative bool
	}{{"fast-fast", false, false}, {"fast-go", false, true}, {"go-fast", true, false}} {
		t.Run(tt.name, func(t *testing.T) {
			_, a, b := newPair(t, engineOptions{native: tt.aNative}, engineOptions{native: tt.bNative})
			sinks := map[*engine]*sink{a: newSink(a.app), b: newSink(b.app)}
			udp, tcp := newFlow(a, b, unix.IPPROTO_UDP, 2000), newFlow(a, b, unix.IPPROTO_TCP, 3000)
			flows := []*flow{udp, udp.back(), tcp, tcp.back()}
			for _, f := range flows {
				f.establish(t)
			}
			if a.curAddr(b) == "" || b.curAddr(a) == "" {
				t.Error("no direct path")
			}
			before := map[*engine]Stats{a: a.stats(), b: b.stats()}
			checkDelivery(t, sinks, 3000, flows...)
			for e, o := range before {
				if e.core == nil {
					continue
				}
				n := e.stats()
				share := fastShare(n, o)
				t.Logf("%s: %.2f %% fast, %d of %d", e.name, 100*share, n.TxFastPkts-o.TxFastPkts, n.RxFastPkts-o.RxFastPkts)
				if share < 0.99 {
					t.Errorf("%s: only %.2f %% of the packets were fast: %s", e.name, 100*share, e.core.StatsLine())
				}
			}
		})
	}
	t.Run("derp", func(t *testing.T) {
		envknob.Setenv("TS_DEBUG_NEVER_DIRECT_UDP", "true")
		defer envknob.Setenv("TS_DEBUG_NEVER_DIRECT_UDP", "")
		_, a, b := newPair(t, engineOptions{}, engineOptions{})
		sinks := map[*engine]*sink{a: newSink(a.app), b: newSink(b.app)}
		f := newFlow(a, b, unix.IPPROTO_UDP, 2000)
		waitFor(t, 30*time.Second, "nothing arrives over DERP", func() bool {
			f.send(t, 100)
			time.Sleep(20 * time.Millisecond)
			_, n := sinks[b].of(f)
			return n > 0
		})
		time.Sleep(200 * time.Millisecond) // the packets that waited for the handshake
		checkDelivery(t, sinks, 500, f, f.back())
		for _, e := range []*engine{a, b} {
			if st := e.stats(); st.TxFastPkts+st.RxFastPkts > 0 {
				t.Errorf("%s: %d/%d packets were fast without a direct path", e.name, st.TxFastPkts, st.RxFastPkts)
			}
		}
	})
}

// TestE2EPolicy changes the policy while a flow is fast. No packet that is sent
// after the change may pass under the old one (I6 to
// I8).
//
// How long a packet is on its way has no limit: one that was sent while the
// policy forbade it, but is judged after the policy allows it again, passes with
// upstream as well. So the policy stays until a later packet, the barrier, shows
// that the forbidden ones have been judged, and only what has happened by then
// counts.
func TestE2EPolicy(t *testing.T) {
	rounds := 200
	if testing.Short() {
		rounds = 20
	}
	_, a, b := newPair(t, engineOptions{}, engineOptions{})
	sinkA, sinkB := newSink(a.app), newSink(b.app)

	allow := filter.NewAllowAllForTest(logger.Discard)
	// The barrier for the filter: pings for the alias of b, all that deny accepts.
	const echoRequest = 0x0800 // type and code
	pings := newFlow(a, b, unix.IPPROTO_ICMP, echoRequest)
	pings.dstIP = b.alias()
	var aliasOnly netipx.IPSetBuilder
	aliasOnly.Add(b.alias())
	local, err := aliasOnly.IPSet()
	if err != nil {
		t.Fatal(err)
	}
	deny := filter.New([]filter.Match{{
		IPProto: views.SliceOf([]ipproto.Proto{ipproto.ICMPv4}),
		Srcs:    []netip.Prefix{netip.PrefixFrom(a.ip.Addr(), 32)},
		Dsts: []filter.NetPortRange{{
			Net:   netip.PrefixFrom(b.alias(), 32),
			Ports: filter.PortRange{First: 0, Last: 65535},
		}},
	}}, nil, local, allIPv4(), nil, logger.Discard)

	for _, tt := range []struct {
		name string
		f    *flow
		sink *sink
		set  func(allowed bool)
		// fastPkts counts what the core of b, whose policy changes, let through.
		fastPkts func() uint64
		// barrier sends packets behind those of f until b has judged one of them.
		// They are never fast.
		barrier func(t *testing.T, round int)
	}{
		{
			// The receiver's filter.
			name: "filter",
			f:    newFlow(a, b, unix.IPPROTO_TCP, 2000),
			sink: sinkB,
			set: func(ok bool) {
				if ok {
					b.eng.SetFilter(allow)
				} else {
					b.eng.SetFilter(deny)
				}
			},
			fastPkts: func() uint64 { return b.stats().RxFastPkts },
			barrier: func(t *testing.T, _ int) {
				first := pings.sent.Load()
				waitFor(t, 10*time.Second, "the barrier does not arrive", func() bool {
					pings.send(t, 100)
					return sinkB.countFrom(pings, first) > 0
				})
			},
		},
		{
			// The sender's routes. LocalBackend bumps after a change of them.
			name: "route",
			f:    newFlow(b, a, unix.IPPROTO_UDP, 3000),
			sink: sinkA,
			set: func(ok bool) {
				b.routed.Store(ok)
				b.tun.BumpFastPath()
			},
			fastPkts: func() uint64 { return b.stats().TxFastPkts },
			barrier: func(t *testing.T, round int) {
				f := newFlow(b, a, unix.IPPROTO_ICMP, echoRequest)
				f.dstIP = netip.AddrFrom4([4]byte{100, 65, byte(round >> 8), byte(round)})
				waitFor(t, 10*time.Second, "the barrier does not arrive", func() bool {
					f.send(t, 100)
					last := b.lastMiss.Load()
					return last != nil && *last == f.dstIP
				})
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.f.establish(t)
			// Another flow keeps all threads busy with learning.
			stop := newFlow(tt.f.from, tt.f.to, unix.IPPROTO_UDP, 5000).stream(t, 200, 2000)
			defer stop()
			for i := range rounds {
				tt.set(false)
				before := tt.fastPkts()
				var seqs []uint64
				for range 5 {
					seqs = append(seqs, tt.f.send(t, 100))
				}
				tt.barrier(t, i)
				// Both checks come before the policy allows the packets again.
				if n := tt.fastPkts() - before; n != 0 {
					t.Fatalf("round %d: %d packets were fast after the change", i, n)
				}
				for _, seq := range seqs {
					if tt.sink.has(tt.f, seq) {
						t.Fatalf("round %d: packet %d passed after the change", i, seq)
					}
				}
				tt.set(true)
				// Learn again.
				first := tt.f.sent.Load()
				waitFor(t, 10*time.Second, "no packet passes after the policy allows it again", func() bool {
					tt.f.send(t, 100)
					return tt.sink.countFrom(tt.f, first) > 0
				})
			}
		})
	}
	t.Logf("%s", b.core.StatsLine())
}

// TestE2EObservers switches packet capture and flow logs on while a flow is fast:
// they must see every packet from then on.
func TestE2EObservers(t *testing.T) {
	_, a, b := newPair(t, engineOptions{}, engineOptions{})
	sinkB := newSink(b.app)
	f := newFlow(a, b, unix.IPPROTO_UDP, 2000)
	f.establish(t)

	var captured atomic.Int64
	for _, e := range []*engine{a, b} {
		captured.Store(0)
		e.eng.InstallCaptureHook(func(_ packet.CapturePath, _ time.Time, pkt []byte, _ packet.CaptureMeta) {
			if len(pkt) >= 24 && pkt[9] == unix.IPPROTO_UDP && pkt[20] == 2000>>8 && pkt[21] == 2000&0xff {
				captured.Add(1)
			}
		})
		for range 20 {
			f.send(t, 100)
		}
		waitFor(t, soon, "the capture misses packets", func() bool { return captured.Load() >= 20 })
		if n := captured.Load(); n != 20 {
			t.Errorf("%s: captured %d packets, want 20", e.name, n)
		}
		e.eng.InstallCaptureHook(nil)
		f.establish(t)
	}

	var counted atomic.Int64
	for _, e := range []*engine{a, b} {
		counted.Store(0)
		e.tun.SetConnectionCounter(func(_ ipproto.Proto, src, dst netip.AddrPort, pkts, _ int, _ bool) {
			if src.Port() == 2000 || dst.Port() == 2000 {
				counted.Add(int64(pkts))
			}
		})
		for range 20 {
			f.send(t, 100)
		}
		waitFor(t, soon, "the flow log misses packets", func() bool { return counted.Load() >= 20 })
		e.tun.SetConnectionCounter(nil)
		f.establish(t)
	}
	if sf, _ := sinkB.of(f); sf.dup > 0 {
		t.Errorf("%d duplicates", sf.dup)
	}
}

// TestE2EPause stops and resumes an engine while its peer goes on sending (test
// C6, I16 and I17).
func TestE2EPause(t *testing.T) {
	tn, a, b := newPair(t, engineOptions{}, engineOptions{})
	sinkA := newSink(a.app)
	f := newFlow(b, a, unix.IPPROTO_UDP, 2000)
	f.establish(t)
	out := f.back()
	stop := f.stream(t, 200, 100)
	defer stop()

	rounds := 5
	if testing.Short() {
		rounds = 2
	}
	for i := range rounds {
		probes := tn.probes.Load()
		if i%2 == 1 {
			// A netcheck is running when the pause begins.
			tn.stunDelay.Store(int64(100 * time.Millisecond))
			a.ms.ReSTUN("test")
			time.Sleep(10 * time.Millisecond)
		}
		a.setKey(t, false)
		if a.core.Gen() != 0 {
			t.Fatal("not blocked")
		}
		time.Sleep(500 * time.Millisecond)
		tn.stunDelay.Store(0)
		_, got := sinkA.of(f)
		before := a.stats()
		port := listenUDP(t)
		for range 100 { // for the socket, whatever the peer does
			port.WriteToUDPAddrPort([]byte("junk"), netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), a.ms.LocalPort()))
			time.Sleep(5 * time.Millisecond)
		}
		port.Close()
		after := a.stats()
		if _, n := sinkA.of(f); n != got {
			t.Errorf("round %d: %d packets were delivered during the pause", i, n-got)
		}
		if n := after.Wakeups - before.Wakeups; n != 0 {
			t.Errorf("round %d: %d wakeups during the pause", i, n)
		}
		if n := tn.probes.Load() - probes; n != 0 {
			t.Errorf("round %d: %d HTTPS probes", i, n)
		}
		if r := a.ms.GetLastNetcheckReport(context.Background()); r != nil && !r.UDP {
			t.Errorf("round %d: the netcheck took UDP for blocked", i)
		}

		a.setKey(t, true)
		resumed := time.Now()
		o := a.stats()
		// With traffic in both directions, the phone starts the handshake. Else the
		// peer does so, but only 15 s after its first packet without an answer.
		both := i%2 == 0
		waitFor(t, 20*time.Second, "not fast after the pause", func() bool {
			if both {
				out.send(t, 100)
			}
			return a.stats().RxFastPkts > o.RxFastPkts
		})
		t.Logf("round %d (both directions: %v): fast again after %v", i, both, time.Since(resumed).Round(time.Millisecond))
	}
	stop()
	if sf, _ := sinkA.of(f); sf.dup > 0 {
		t.Errorf("%d duplicates", sf.dup)
	}
}

// TestE2ENoKey checks that a process that never had a key can find out about its
// network.
func TestE2ENoKey(t *testing.T) {
	tn := newTestNet(t)
	e := tn.newEngine(t, 1, engineOptions{noKey: true})
	waitFor(t, 10*time.Second, "no netcheck report", func() bool {
		return e.ms.GetLastNetcheckReport(context.Background()) != nil
	})
	if r := e.ms.GetLastNetcheckReport(context.Background()); !r.UDP || tn.probes.Load() != 0 {
		t.Errorf("UDP = %v, %d HTTPS probes", r.UDP, tn.probes.Load())
	}
}

// injectPanic makes the packet thread panic. It is nil without fault injection.
var injectPanic func(*Core)

// TestE2EDisable ends the fast path while traffic flows (I19).
func TestE2EDisable(t *testing.T) {
	ways := map[string]func(*Core){
		"disable": func(c *Core) { c.Disable("test") },
	}
	if injectPanic != nil {
		ways["panic"] = injectPanic
	}
	for name, end := range ways {
		for _, both := range []bool{false, true} {
			if both {
				name += "-both"
			}
			t.Run(name, func(t *testing.T) {
				_, a, b := newPair(t, engineOptions{}, engineOptions{})
				sinks := map[*engine]*sink{a: newSink(a.app), b: newSink(b.app)}
				f := newFlow(a, b, unix.IPPROTO_UDP, 2000)
				flows := []*flow{f, f.back()}
				var stops []func()
				for _, f := range flows {
					f.establish(t)
					stops = append(stops, f.stream(t, 1200, 1000))
				}
				time.Sleep(time.Second)
				for _, f := range flows {
					sinks[f.to].reset(f)
				}
				end(a.core)
				if both {
					end(b.core)
				}
				time.Sleep(12 * time.Second)
				for _, f := range flows {
					if sf, _ := sinks[f.to].of(f); sf.maxGap > 10*time.Second || time.Since(sf.last) > 2*time.Second {
						t.Errorf("%s->%s: gap %v, last packet %v ago", f.from.name, f.to.name, sf.maxGap, time.Since(sf.last))
					}
				}
				for _, stop := range stops {
					stop()
				}
				if a.core.Stats().DisableReason == "" || both && b.core.Stats().DisableReason == "" {
					t.Error("the core still runs")
				}
				for _, f := range flows {
					sf, n := sinks[f.to].of(f)
					t.Logf("%s->%s: %d of %d packets, longest gap %v", f.from.name, f.to.name, n, f.sent.Load(), sf.maxGap)
					if sf.dup > 0 {
						t.Errorf("%s->%s: %d duplicates", f.from.name, f.to.name, sf.dup)
					}
				}
				checkDelivery(t, sinks, 500, flows...)
			})
		}
	}
}

// TestE2ERebind replaces the UDP sockets while traffic flows (I10 and
// I11).
func TestE2ERebind(t *testing.T) {
	rounds := 200
	if testing.Short() {
		rounds = 20
	}
	_, a, b := newPair(t, engineOptions{}, engineOptions{})
	sinks := map[*engine]*sink{a: newSink(a.app), b: newSink(b.app)}
	f := newFlow(a, b, unix.IPPROTO_UDP, 2000)
	back := f.back()
	for _, f := range []*flow{f, back} {
		f.establish(t)
		defer f.stream(t, 500, 1000)()
	}
	port := a.ms.LocalPort()
	fds := countFDs(t)
	for i := range rounds {
		a.ms.Rebind()
		if got := a.ms.LocalPort(); got != port {
			t.Fatalf("round %d: port %d, want %d", i, got, port)
		}
		time.Sleep(time.Duration(rand.Int64N(int64(20 * time.Millisecond))))
	}
	o := a.stats()
	waitFor(t, 20*time.Second, "not fast after the rebinds", func() bool {
		n := a.stats()
		return n.TxFastPkts > o.TxFastPkts+100 && n.RxFastPkts > o.RxFastPkts+100
	})
	if n := countFDs(t); n > fds+4 {
		t.Errorf("%d fds, %d before the rebinds", n, fds)
	}
	for e, s := range sinks {
		g := f
		if e == a {
			g = back
		}
		sf, n := s.of(g)
		t.Logf("%s: got %d of %d, longest gap %v", e.name, n, g.sent.Load(), sf.maxGap)
		if sf.dup > 0 {
			t.Errorf("%s: %d duplicates", e.name, sf.dup)
		}
	}
}

// TestE2EUDPState checks that a fast flow does not lose its entry in the filter's
// table of UDP flows, although Go sees only one packet of it per lease, and how
// many packets a lease renewal delays.
func TestE2EUDPState(t *testing.T) {
	d := 35 * time.Second // two leases
	if testing.Short() {
		d = 18 * time.Second
	}
	_, a, b := newPair(t, engineOptions{}, engineOptions{})
	a.eng.SetFilter(denyInbound())
	sinkA := newSink(a.app)
	out := newFlow(a, b, unix.IPPROTO_UDP, 2000)
	in := out.back()
	sinkB := newSink(b.app)
	out.establish(t)
	in.establish(t) // accepted as a reply only
	_, inBefore := sinkA.of(in)
	inSent := in.sent.Load()
	stopIn, stopOut := in.stream(t, 1200, 5000), out.stream(t, 60, 100)
	// The first handshakes move packets between Go and Rust, which may reorder them.
	time.Sleep(2 * time.Second)
	sinkA.reset(in)
	sinkB.reset(out)
	others := time.NewTicker(d / 1300) // twice as many flows as the table holds, twice
	for start, i := time.Now(), 0; time.Since(start) < d; i++ {
		<-others.C
		newFlow(a, b, unix.IPPROTO_UDP, uint16(10000+2*(i%600))).send(t, 60)
	}
	others.Stop()
	// Now Go judges every packet.
	a.eng.InstallCaptureHook(func(packet.CapturePath, time.Time, []byte, packet.CaptureMeta) {})
	time.Sleep(time.Second)
	stopIn()
	stopOut()
	time.Sleep(200 * time.Millisecond)
	// A lease ends early after 256 packets that went to Go.
	leases := int(d/(15*time.Second)) + 2 + 1300/256
	t.Logf("%s", a.core.StatsLine())
	for _, x := range []struct {
		s    *sink
		f    *flow
		lost int
	}{{sinkA, in, 0}, {sinkB, out, 0}} {
		sf, n := x.s.of(x.f)
		sent := int(x.f.sent.Load())
		t.Logf("%s->%s: %d of %d packets, %d late, longest gap %v", x.f.from.name, x.f.to.name, n, sent, sf.late, sf.maxGap)
		if sf.dup > 0 {
			t.Errorf("%d duplicates", sf.dup)
		}
		// One renewal in the sender, one in the receiver, per lease.
		if sf.late > 2*leases {
			t.Errorf("%d late packets in %d leases", sf.late, leases)
		}
	}
	_, n := sinkA.of(in)
	// The sink may be too slow for the socket pair that stands for the TUN.
	lost := int(in.sent.Load()-inSent) - (n - inBefore) - int(a.stats().DropTunWrite)
	if lost > int(in.sent.Load())/100 {
		t.Errorf("%d of %d inbound packets were lost", lost, in.sent.Load())
	}
	if share := fastShare(a.stats(), Stats{}); share < 0.9 {
		t.Errorf("only %.1f %% were fast: %s", 100*share, a.core.StatsLine())
	}
}

// TestE2EUDPStateManyFlows checks that other UDP flows, more than the filter's table
// holds, do not push out a flow that is fast in both directions, and what it costs.
func TestE2EUDPStateManyFlows(t *testing.T) {
	_, a, b := newPair(t, engineOptions{}, engineOptions{})
	a.eng.SetFilter(denyInbound())
	sinkA := newSink(a.app)
	newSink(b.app)
	out := newFlow(a, b, unix.IPPROTO_UDP, 2000)
	in := out.back()
	out.establish(t)
	defer out.stream(t, 100, 100)()
	// Without early renewals the inbound lease would now end 5 s after the outbound
	// one, when the filter has seen 800 other flows since the last outbound packet.
	time.Sleep(5 * time.Second)
	in.establish(t)
	time.Sleep(time.Second)
	_, inBefore := sinkA.of(in)
	inSent, before := in.sent.Load(), a.stats()
	stopIn := in.stream(t, 100, 100)
	const others, d = 3500, 22 * time.Second // the core's own table holds 4096 flows
	start := time.Now()
	for i := range others {
		time.Sleep(time.Until(start.Add(d * time.Duration(i) / others)))
		newFlow(a, b, unix.IPPROTO_UDP, uint16(10000+2*i)).send(t, 60)
	}
	stopIn()
	time.Sleep(200 * time.Millisecond)
	st := a.stats()
	_, n := sinkA.of(in)
	sent, renewals := int(in.sent.Load()-inSent), int(st.SlowRenew-before.SlowRenew)
	lost := sent - (n - inBefore) - int(st.DropTunWrite-before.DropTunWrite)
	t.Logf("%d of %d inbound packets lost, %d renewals in %v: %s", lost, sent, renewals, time.Since(start), a.core.StatsLine())
	if lost > sent/100 {
		t.Errorf("%d of %d inbound packets were lost", lost, sent)
	}
	// At most one per second and direction.
	if limit := 2 * int(time.Since(start)/time.Second+1); renewals > limit {
		t.Errorf("%d renewals, want at most %d", renewals, limit)
	}
}

// TestE2ENoPathPeers checks that Go sees all packets of the peers whose address it
// trusts because of received data (I22).
func TestE2ENoPathPeers(t *testing.T) {
	// Shorter than the minute after which e2 may look for a faster address.
	d := 50 * time.Second
	if testing.Short() {
		d = 10 * time.Second
	}
	t.Run("silent-disco", func(t *testing.T) {
		_, a, b := newPair(t, engineOptions{}, engineOptions{native: true})
		sinkA, sinkB := newSink(a.app), newSink(b.app)
		f := newFlow(b, a, unix.IPPROTO_UDP, 3000)
		start := time.Now()
		waitFor(t, 30*time.Second, "never fast", func() bool {
			_, n := sinkA.of(f)
			sendPair(t, f, f.back(), n > 0, start)
			time.Sleep(10 * time.Millisecond)
			return a.stats().RxFastPkts > 0
		})
		a.ms.SetSilentDisco(true) // closes the open path
		checkGoOnly(t, a, b, sinkA, sinkB, d)
	})
	t.Run("wireguard-only", func(t *testing.T) {
		a := newTestNet(t).newEngine(t, 100, engineOptions{})
		wg := newNode(t, false) // plain WireGuard
		b := &engine{name: "wg", sk: wg.sk, ip: wg.ip, app: wg.app}
		dead, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
		if err != nil {
			t.Skip(err)
		}
		defer dead.Close()
		addrs := []netip.Prefix{netip.PrefixFrom(b.ip.Addr(), 32)}
		a.connectNodes([]*engine{b}, []tailcfg.NodeView{(&tailcfg.Node{
			ID:              200,
			Key:             b.sk.Public(),
			Addresses:       addrs,
			AllowedIPs:      addrs,
			Endpoints:       []netip.AddrPort{wg.bind.addr, dead.LocalAddr().(*net.UDPAddr).AddrPort()},
			IsWireGuardOnly: true,
		}).View()})
		err = wg.dev.IpcSet(fmt.Sprintf("public_key=%s\nprotocol_version=1\nreplace_allowed_ips=true\nallowed_ip=%s/32\nendpoint=127.0.0.1:%d\n",
			a.sk.Public().UntypedHexString(), a.ip.Addr(), a.ms.LocalPort()))
		if err != nil {
			t.Fatal(err)
		}
		checkGoOnly(t, a, b, newSink(a.app), newSink(b.app), d)
	})
}

// sendPair sends a packet of f and, as a rule, one of back. Before
// anything has arrived it leaves the latter out in every other 5 seconds since start.
// Else two peers on one host may start their handshakes in the same millisecond each
// time. Then each side's initiation makes the other's response invalid.
func sendPair(t *testing.T, f, back *flow, arrived bool, start time.Time) {
	t.Helper()
	if arrived || int(time.Since(start)/(5*time.Second))%2 == 0 {
		back.send(t, 100)
	}
	f.send(t, 100)
}

// checkGoOnly streams from b to a for d. b's app side must be read as well: with a
// full TUN b stops receiving, also the pongs, and then sends from other addresses.
func checkGoOnly(t *testing.T, a, b *engine, sinkA, sinkB *sink, d time.Duration) {
	t.Helper()
	fast := a.stats().RxFastPkts
	f := newFlow(b, a, unix.IPPROTO_UDP, 2000)
	back := f.back()
	// a trusts its address for b only if b's packets come from it. On one host they
	// come from the IP that b sends to, which need not be the one that a has chosen.
	var want string
	var since time.Time
	start := time.Now()
	waitFor(t, 60*time.Second, "no common direct path", func() bool {
		_, n := sinkA.of(f)
		sendPair(t, f, back, n > 0, start)
		time.Sleep(50 * time.Millisecond)
		got := a.curAddr(b)
		ap, _ := netip.ParseAddrPort(got)
		ok := ap.IsValid()
		if b.ms == nil {
			ok = ok && ap.Addr().Is4() // the other endpoint is dead
		} else {
			peer, _ := netip.ParseAddrPort(b.curAddr(a))
			ok = ok && ap.Addr() == peer.Addr()
		}
		if !ok || n == 0 || got != want {
			want, since = got, time.Now()
			return false
		}
		return time.Since(since) > time.Second
	})
	// Go may drop packets while two crossed handshakes are sorted out.
	first, firstBack := f.sent.Load(), back.sent.Load()
	sinkA.reset(f)
	sinkB.reset(back)
	stop := f.stream(t, 500, 200)
	defer stop()
	var pause time.Duration // of this loop, to tell a machine that stood still
	for start, last := time.Now(), time.Now(); time.Since(start) < d; time.Sleep(100 * time.Millisecond) {
		pause, last = max(pause, time.Since(last)), time.Now()
		back.send(t, 60)
		if got := a.curAddr(b); got != want {
			sf, n := sinkA.of(f)
			t.Fatalf("after %v: the address changed from %q to %q; %d of %d packets, longest gap %v, longest pause of the test %v, %s",
				time.Since(start), want, got, n, f.sent.Load(), sf.maxGap, pause, a.core.StatsLine())
		}
	}
	stop()
	time.Sleep(100 * time.Millisecond)
	for _, x := range []struct {
		s     *sink
		f     *flow
		first uint64
	}{{sinkA, f, first}, {sinkB, back, firstBack}} {
		sf, _ := x.s.of(x.f)
		n, sent := x.s.countFrom(x.f, x.first), int(x.f.sent.Load()-x.first)
		t.Logf("%s->%s: %d of %d packets, longest gap %v, %d before the measurement", x.f.from.name, x.f.to.name, n, sent, sf.maxGap, x.first)
		if n+20 < sent || sf.dup > 0 {
			t.Errorf("%s->%s: %d of %d packets, %d duplicates", x.f.from.name, x.f.to.name, n, sent, sf.dup)
		}
	}
	if n := a.stats().RxFastPkts - fast; n != 0 {
		t.Errorf("%d packets were hidden from Go", n)
	}
}

// TestE2ELong runs one-way and two-way traffic through several rekeys.
// It takes FASTPATH_LONG, for example 10m, and is skipped without it.
func TestE2ELong(t *testing.T) {
	d, err := time.ParseDuration(os.Getenv("FASTPATH_LONG"))
	if err != nil {
		t.Skip("FASTPATH_LONG is not set")
	}
	for _, twoWay := range []bool{false, true} {
		name := "one-way"
		if twoWay {
			name = "two-way"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, a, b := newPair(t, engineOptions{}, engineOptions{})
			sinks := map[*engine]*sink{a: newSink(a.app), b: newSink(b.app)}
			f := newFlow(a, b, unix.IPPROTO_UDP, 2000)
			f.establish(t)
			flows := []*flow{f}
			if twoWay {
				back := f.back() // once: each call counts from 0
				back.establish(t)
				flows = append(flows, back)
			}
			var stops []func()
			// Packets from before the first handshake do not count: WireGuard keeps only
			// some of them, and a lost initiation is repeated after 5 s.
			first := make([]uint64, len(flows))
			for i, f := range flows {
				first[i] = f.sent.Load()
				stops = append(stops, f.stream(t, 1000, 200))
			}
			want := a.curAddr(b)
			o := [2]Stats{a.stats(), b.stats()}
			// The peer has two addresses on this machine. Under load magicsock may
			// find the other one faster, but it must not go back and forth.
			changes := 0
			for start := time.Now(); time.Since(start) < d; time.Sleep(time.Second) {
				if got := a.curAddr(b); got != want {
					t.Logf("after %v: the address changed from %q to %q", time.Since(start), want, got)
					want = got
					changes++
				}
			}
			if changes > 3 {
				t.Errorf("the address changed %d times", changes)
			}
			for _, stop := range stops {
				stop()
			}
			time.Sleep(200 * time.Millisecond)
			for i, e := range []*engine{a, b} {
				t.Logf("%s: %.2f %% fast; %s", e.name, 100*fastShare(e.stats(), o[i]), e.core.StatsLine())
				if share := fastShare(e.stats(), o[i]); share < 0.99 {
					t.Errorf("%s: only %.2f %% were fast", e.name, 100*share)
				}
			}
			for i, f := range flows {
				sf, _ := sinks[f.to].of(f)
				n, sent := sinks[f.to].countFrom(f, first[i]), int(f.sent.Load()-first[i])
				t.Logf("%s->%s: %d of %d, %d late, %d duplicates, longest gap %v, %d before the measurement", f.from.name, f.to.name, n, sent, sf.late, sf.dup, sf.maxGap, first[i])
				if n+sent/1000 < sent || sf.dup > 0 || sf.maxGap > 2*time.Second {
					t.Error("packets were lost, duplicated or held back")
				}
			}
		})
	}
}
