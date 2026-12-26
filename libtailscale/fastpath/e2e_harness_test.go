// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && !android && amd64 && fastpath_host))

package fastpath

import (
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tailscale/wireguard-go/tun"
	"go4.org/netipx"
	"golang.org/x/sys/unix"
	"tailscale.com/derp/derpserver"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/net/dns"
	"tailscale.com/net/netns"
	"tailscale.com/net/stun"
	"tailscale.com/net/tstun"
	"tailscale.com/tailcfg"
	"tailscale.com/tsd"
	"tailscale.com/types/key"
	"tailscale.com/types/logger"
	"tailscale.com/wgengine"
	"tailscale.com/wgengine/filter"
	"tailscale.com/wgengine/magicsock"
	"tailscale.com/wgengine/router"
	"tailscale.com/wgengine/wgcfg"
)

// testLog keeps the last lines of the engines and shows them if t fails.
type testLog struct {
	mu    sync.Mutex
	start time.Time
	lines []string
}

func newTestLog(t testing.TB) *testLog {
	l := &testLog{start: time.Now()}
	t.Cleanup(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if t.Failed() {
			t.Logf("log:\n%s", strings.Join(l.lines, "\n"))
		}
	})
	return l
}

func (l *testLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.lines) == 400 {
		l.lines = append(l.lines[:0], l.lines[200:]...)
	}
	l.lines = append(l.lines, fmt.Sprintf("%8.3f ", time.Since(l.start).Seconds())+strings.TrimSpace(fmt.Sprintf(format, args...)))
}

// testNet is the outside world of the engines: a DERP and a STUN server.
type testNet struct {
	log       *testLog
	derpMap   *tailcfg.DERPMap
	stunDelay atomic.Int64 // ns
	probes    atomic.Int64 // HTTPS latency probes, which netcheck sends without UDP
}

func newTestNet(t testing.TB) *testNet {
	t.Helper()
	netns.SetEnabled(false)
	t.Cleanup(func() { netns.SetEnabled(true) })
	n := &testNet{log: newTestLog(t)}

	d := derpserver.New(key.NewNode(), logger.Discard)
	derpHandler := derpserver.Handler(d)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "probe") || strings.Contains(r.URL.Path, "latency") {
			n.probes.Add(1)
		}
		derpHandler.ServeHTTP(w, r)
	}))
	srv.Config.ErrorLog = log.New(logger.FuncWriter(logger.Discard), "", 0)
	srv.Config.TLSNextProto = make(map[string]func(*http.Server, *tls.Conn, http.Handler))
	srv.StartTLS()
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		d.Close()
	})

	sc := listenUDP(t)
	t.Cleanup(func() { sc.Close() })
	go func() {
		b := make([]byte, 2048)
		for {
			size, from, err := sc.ReadFromUDPAddrPort(b)
			if err != nil {
				return
			}
			if tx, err := stun.ParseBindingRequest(b[:size]); err == nil {
				res := stun.Response(tx, from)
				time.AfterFunc(time.Duration(n.stunDelay.Load()), func() { sc.WriteToUDPAddrPort(res, from) })
			}
		}
	}()

	n.derpMap = &tailcfg.DERPMap{Regions: map[tailcfg.DERPRegionID]*tailcfg.DERPRegion{
		1: {RegionID: 1, RegionCode: "test", Nodes: []*tailcfg.DERPNode{{
			Name:             "t1",
			RegionID:         1,
			HostName:         "test-node.unused",
			IPv4:             "127.0.0.1",
			IPv6:             "none",
			STUNPort:         sc.LocalAddr().(*net.UDPAddr).Port,
			DERPPort:         srv.Listener.Addr().(*net.TCPAddr).Port,
			InsecureForTests: true,
			STUNTestIP:       "127.0.0.1",
		}}},
	}}
	return n
}

// engine is a complete Tailscale engine with its app side.
type engine struct {
	name string
	net  *testNet
	core *Core // nil: upstream
	eng  wgengine.Engine
	ms   *magicsock.Conn
	tun  *tstun.Wrapper
	app  *os.File
	sk   key.NodePrivate
	id   tailcfg.NodeID
	ip   netip.AddrPort

	routed   atomic.Bool                // whether packets for the peers have a route
	lastMiss atomic.Pointer[netip.Addr] // last address in nowhere that Go looked up
}

// nowhere are addresses that never have a route.
var nowhere = netip.MustParsePrefix("100.65.0.0/16")

// alias is a second address of e. The others have a route to it.
func (e *engine) alias() netip.Addr {
	return netip.AddrFrom4([4]byte{100, 64, 1, byte(e.id)})
}

type engineOptions struct {
	native bool                                           // without a core
	tun    func(e *engine) (dev tun.Device, app *os.File) // default: a socket pair
	node   func(*tailcfg.Node)                            // changes how the others see it
	noKey  bool                                           // leave it without a private key
}

func (tn *testNet) newEngine(t testing.TB, id tailcfg.NodeID, o engineOptions) *engine {
	t.Helper()
	e := &engine{
		name: fmt.Sprintf("e%d", id),
		net:  tn,
		sk:   key.NewNode(),
		id:   id,
		ip:   netip.AddrPortFrom(netip.AddrFrom4([4]byte{100, 64, 0, byte(id)}), 1000),
	}
	e.routed.Store(true)
	logf := logger.WithPrefix(tn.log.logf, e.name+": ")
	sys := tsd.NewSystem()
	conf := wgengine.Config{
		SetSubsystem:  sys.Set,
		HealthTracker: sys.HealthTracker.Get(),
		Metrics:       sys.UserMetricsRegistry(),
		EventBus:      sys.Bus.Get(),
	}
	if !o.native {
		var err error
		if e.core, err = New(testMTU, logf); err != nil {
			t.Fatal(err)
		}
		conf.FastPath = e.core
	}
	switch {
	case o.tun != nil:
		conf.Tun, e.app = o.tun(e)
	case o.native:
		fd, app := tunPair(t)
		conf.Tun, _ = openFileTUN(fd)
		e.app = app
	default:
		fd, app := tunPair(t)
		d, err := newTUN(e.core, fd, "test0", openFileTUN)
		if err != nil {
			t.Fatal(err)
		}
		conf.Tun, e.app = d, app
	}
	var err error
	if e.eng, err = wgengine.NewUserspaceEngine(logf, conf); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		e.eng.Close()
		if e.core != nil {
			e.core.Disable("closed")
		}
		sys.Bus.Get().Close()
	})
	e.ms, e.tun = sys.MagicSock.Get(), sys.Tun.Get()
	e.eng.SetFilter(filter.NewAllowAllForTest(logger.Discard))
	e.tun.Start()
	e.ms.SetDERPMap(tn.derpMap)
	if !o.noKey {
		e.setKey(t, true)
	}
	return e
}

// setKey pauses (!on) or resumes the engine, as LocalBackend does.
func (e *engine) setKey(t testing.TB, on bool) {
	t.Helper()
	cfg := &wgcfg.Config{}
	if on {
		cfg.PrivateKey = e.sk
		cfg.Addresses = []netip.Prefix{netip.PrefixFrom(e.ip.Addr(), 32)}
	}
	if err := e.eng.Reconfig(cfg, &router.Config{}, &dns.Config{}); err != nil && !errors.Is(err, wgengine.ErrNoChanges) {
		t.Fatal(err)
	}
}

// node is how the other engines see e.
func (e *engine) node() *tailcfg.Node {
	return &tailcfg.Node{
		ID:         e.id,
		StableID:   tailcfg.StableNodeID(e.name),
		Name:       e.name + ".",
		Key:        e.sk.Public(),
		DiscoKey:   e.ms.DiscoPublicKey(),
		Addresses:  []netip.Prefix{netip.PrefixFrom(e.ip.Addr(), 32)},
		AllowedIPs: []netip.Prefix{netip.PrefixFrom(e.ip.Addr(), 32)},
		Endpoints:  []netip.AddrPort{netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), e.ms.LocalPort())},
		HomeDERP:   1,
	}
}

// connect gives e a network map with peers.
func (e *engine) connect(peers ...*engine) {
	var nodes []tailcfg.NodeView
	for _, p := range peers {
		nodes = append(nodes, p.node().View())
	}
	e.connectNodes(peers, nodes)
}

func (e *engine) connectNodes(peers []*engine, nodes []tailcfg.NodeView) {
	self := e.node().View()
	e.eng.SetSelfNode(self)
	e.ms.SetNetworkMap(self, nodes)
	e.eng.SetPeerByIPPacketFunc(func(dst netip.Addr) (key.NodePublic, bool) {
		if nowhere.Contains(dst) {
			e.lastMiss.Store(&dst)
			return key.NodePublic{}, false
		}
		if !e.routed.Load() {
			return key.NodePublic{}, false
		}
		for _, p := range peers {
			if p.ip.Addr() == dst || p.alias() == dst {
				return p.sk.Public(), true
			}
		}
		return key.NodePublic{}, false
	})
	e.eng.SetPeerConfigFunc(func(k key.NodePublic) (wgcfg.PeerConfig, bool) {
		for i, p := range peers {
			if p.sk.Public() == k {
				return wgcfg.PeerConfig{AllowedIPs: nodes[i].AllowedIPs().AsSlice()}, true
			}
		}
		return wgcfg.PeerConfig{}, false
	})
}

// curAddr returns the direct address that e uses for p, if any.
func (e *engine) curAddr(p *engine) string {
	sb := &ipnstate.StatusBuilder{WantPeers: true}
	e.ms.UpdateStatus(sb)
	if ps := sb.Status().Peer[p.sk.Public()]; ps != nil {
		return ps.CurAddr
	}
	return ""
}

func (e *engine) stats() Stats {
	if e.core == nil {
		return Stats{}
	}
	return e.core.Stats()
}

// newPair returns two connected engines with a direct path.
func newPair(t testing.TB, oa, ob engineOptions) (tn *testNet, a, b *engine) {
	t.Helper()
	tn = newTestNet(t)
	a, b = tn.newEngine(t, 1, oa), tn.newEngine(t, 2, ob)
	a.connect(b)
	b.connect(a)
	return tn, a, b
}

// flow is a stream of numbered packets between two engines.
type flow struct {
	from, to *engine
	src, dst uint16
	proto    byte
	dstIP    netip.Addr // the address of to

	sent atomic.Uint64
	pkt  sync.Mutex // serializes send
}

func newFlow(from, to *engine, proto byte, port uint16) *flow {
	return &flow{from: from, to: to, proto: proto, src: port, dst: port + 1, dstIP: to.ip.Addr()}
}

// back is the opposite direction of f.
func (f *flow) back() *flow {
	return &flow{from: f.to, to: f.from, proto: f.proto, src: f.dst, dst: f.src, dstIP: f.from.ip.Addr()}
}

// packetOf returns packet number seq (from 0) of f.
func (f *flow) packetOf(seq uint64, size int) []byte {
	src, dst := netip.AddrPortFrom(f.from.ip.Addr(), f.src), netip.AddrPortFrom(f.dstIP, f.dst)
	if f.proto == unix.IPPROTO_UDP {
		return ipPacket(f.proto, src, dst, size, seq)
	}
	if f.proto == unix.IPPROTO_ICMP { // type and code instead of src, any checksum
		p := ipPacket(f.proto, src, dst, size, seq)
		binary.BigEndian.PutUint16(p[20:], f.src)
		binary.BigEndian.PutUint16(p[22:], f.dst)
		return p
	}
	p := f.tcpPacket(max(size, tcpHeaders+8))
	binary.BigEndian.PutUint64(p[tcpHeaders:], seq)
	return p
}

const tcpHeaders = 40

// tcpPacket returns a packet of f that acknowledges everything the other side
// has sent. All packets have the same numbers.
func (f *flow) tcpPacket(size int) []byte {
	src, dst := netip.AddrPortFrom(f.from.ip.Addr(), f.src), netip.AddrPortFrom(f.dstIP, f.dst)
	p := ipPacket(unix.IPPROTO_TCP, src, dst, size, 0)
	binary.BigEndian.PutUint16(p[20:], f.src)
	binary.BigEndian.PutUint16(p[22:], f.dst)
	binary.BigEndian.PutUint32(p[24:], 1)
	binary.BigEndian.PutUint32(p[28:], 1<<20)
	p[32], p[33] = 0x50, 0x10 // no options, ACK
	return p
}

func (f *flow) send(t testing.TB, size int) (seq uint64) {
	f.pkt.Lock()
	defer f.pkt.Unlock()
	seq = f.sent.Add(1) - 1
	if _, err := f.from.app.Write(f.packetOf(seq, size)); err != nil {
		t.Errorf("%s: app write: %v", f.from.name, err)
	}
	if f.proto == unix.IPPROTO_TCP {
		// A TCP connection has no direction without an answer, and it is fast only after one.
		if _, err := f.to.app.Write(f.back().tcpPacket(tcpHeaders)); err != nil {
			t.Errorf("%s: app write: %v", f.to.name, err)
		}
	}
	return seq
}

// stream sends pps packets per second until the returned function is called.
func (f *flow) stream(t testing.TB, size, pps int) (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		start := time.Now()
		for n := 0; ; {
			// At most a few in a row, so that a slow machine delays stop but little.
			due := int(time.Since(start).Seconds() * float64(pps))
			for n = max(n, due-50); n < due; n++ {
				f.send(t, size)
			}
			select {
			case <-done:
				return
			case <-time.After(time.Millisecond):
			}
		}
	})
	return sync.OnceFunc(func() { close(done); wg.Wait() })
}

// sink reads the app side of an engine and counts the packets per flow.
type sink struct {
	mu    sync.Mutex
	flows map[sinkKey]*sinkFlow
}

type sinkKey struct {
	proto  byte
	src    netip.Addr
	sp, dp uint16
}

type sinkFlow struct {
	got       map[uint64]int
	next      uint64 // highest number + 1
	dup, late int    // late: a higher number came first
	last      time.Time
	maxGap    time.Duration
}

func newSink(app *os.File) *sink {
	s := &sink{flows: make(map[sinkKey]*sinkFlow)}
	go s.read(app)
	return s
}

func (s *sink) read(app *os.File) {
	b := make([]byte, 4096)
	for {
		n, err := app.Read(b)
		if err != nil || n == 0 {
			return // closed, or EOF after the TUN was closed
		}
		if n >= 36 {
			s.note(b[:n])
		}
	}
}

func (s *sink) note(b []byte) {
	k := sinkKey{b[9], netip.AddrFrom4([4]byte(b[12:16])), binary.BigEndian.Uint16(b[20:]), binary.BigEndian.Uint16(b[22:])}
	at := 28
	if k.proto == unix.IPPROTO_TCP {
		if at = tcpHeaders; len(b) == tcpHeaders {
			return // an ACK
		}
	}
	seq := binary.BigEndian.Uint64(b[at:])
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.flows[k]
	if f == nil {
		f = &sinkFlow{got: make(map[uint64]int), last: now}
		s.flows[k] = f
	}
	f.maxGap = max(f.maxGap, now.Sub(f.last))
	f.last = now
	if f.got[seq]++; f.got[seq] > 1 {
		f.dup++
	} else if seq < f.next {
		f.late++
	}
	f.next = max(f.next, seq+1)
}

// of returns a copy of the counters of f.
func (s *sink) of(f *flow) (sf sinkFlow, count int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.flows[sinkKey{f.proto, f.from.ip.Addr(), f.src, f.dst}]; p != nil {
		sf = *p
		sf.got = nil
		return sf, len(p.got)
	}
	return
}

// countFrom returns how many different packets of f from seq on have arrived.
func (s *sink) countFrom(f *flow, seq uint64) (n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.flows[sinkKey{f.proto, f.from.ip.Addr(), f.src, f.dst}]; p != nil {
		for ; seq < p.next; seq++ {
			if p.got[seq] > 0 {
				n++
			}
		}
	}
	return n
}

func (s *sink) has(f *flow, seq uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.flows[sinkKey{f.proto, f.from.ip.Addr(), f.src, f.dst}]
	return p != nil && p.got[seq] > 0
}

// reset starts a new measurement of maxGap and late.
func (s *sink) reset(f *flow) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.flows[sinkKey{f.proto, f.from.ip.Addr(), f.src, f.dst}]; p != nil {
		p.maxGap, p.late = 0, 0
	}
}

func waitFor(t testing.TB, d time.Duration, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout after %v: %s", d, what)
		}
	}
}

// establish sends packets on f until every core on its way handles it.
func (f *flow) establish(t testing.TB) {
	t.Helper()
	a, b := f.from.stats(), f.to.stats()
	waitFor(t, 30*time.Second, fmt.Sprintf("%s->%s is not fast", f.from.name, f.to.name), func() bool {
		f.send(t, 100)
		time.Sleep(20 * time.Millisecond)
		return (f.from.core == nil || f.from.stats().TxFastPkts > a.TxFastPkts) &&
			(f.to.core == nil || f.to.stats().RxFastPkts > b.RxFastPkts)
	})
}

// allIPv4 returns a set with all IPv4 addresses.
func allIPv4() *netipx.IPSet {
	var b netipx.IPSetBuilder
	b.AddPrefix(netip.MustParsePrefix("0.0.0.0/0"))
	s, _ := b.IPSet()
	return s
}

// denyInbound returns a filter that accepts only replies.
func denyInbound() *filter.Filter {
	return filter.New(nil, nil, allIPv4(), allIPv4(), nil, logger.Discard)
}
