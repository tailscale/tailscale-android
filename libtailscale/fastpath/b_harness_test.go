// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host))

package fastpath

import (
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tailscale/wireguard-go/conn"
	"github.com/tailscale/wireguard-go/device"
	"github.com/tailscale/wireguard-go/tun"
	"go4.org/mem"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/sys/unix"
	"tailscale.com/net/fastpath"
	"tailscale.com/types/key"
)

const testMTU = 1280

// newTestCore returns a core without any block.
func newTestCore(t testing.TB) *Core {
	t.Helper()
	c, err := New(testMTU, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Disable("the test is over") })
	c.SetBlock(fastpath.NoKey, false)
	return c
}

// testFD is an fd of the core.
type testFD struct {
	id  uint64
	pkt *os.File // what Rust forwards to Go
}

// openTestTUN registers a socket pair as TUN. app is the end of the apps.
func openTestTUN(t testing.TB, c *Core) (f testFD, app *os.File) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_SNDBUF, 1<<20)
	}
	app = os.NewFile(uintptr(fds[1]), "app")
	t.Cleanup(func() { app.Close() })
	id, goFD, err := c.tunOpen(fds[0])
	if err != nil {
		t.Fatal(err)
	}
	f = testFD{id, os.NewFile(uintptr(goFD), "tun-pair")}
	t.Cleanup(func() { c.fdClose(id); f.pkt.Close() })
	return f, app
}

// openTestUDP hands a socket on the loopback address to the core.
func openTestUDP(t testing.TB, c *Core) (f testFD, addr netip.AddrPort) {
	t.Helper()
	uc := listenUDP(t)
	addr = uc.LocalAddr().(*net.UDPAddr).AddrPort()
	fd := dupFD(t, uc)
	uc.Close()
	id, goFD, err := c.udpOpen(fd, 4)
	if err != nil {
		t.Fatal(err)
	}
	f = testFD{id, os.NewFile(uintptr(goFD), "udp-pair")}
	t.Cleanup(func() { c.fdClose(id); f.pkt.Close() })
	return f, addr
}

func listenUDP(t testing.TB) *net.UDPConn {
	t.Helper()
	uc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	uc.SetReadBuffer(1 << 20)
	uc.SetWriteBuffer(1 << 20)
	return uc
}

func dupFD(t testing.TB, uc *net.UDPConn) (fd int) {
	t.Helper()
	rc, err := uc.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	err = errors.Join(err, rc.Control(func(s uintptr) {
		fd, err = unix.FcntlInt(s, unix.F_DUPFD_CLOEXEC, 0)
	}))
	if err != nil {
		t.Fatal(err)
	}
	return fd
}

// recv reads one packet, or returns nil after d.
func recv(t testing.TB, f interface {
	Read([]byte) (int, error)
	SetReadDeadline(time.Time) error
}, d time.Duration) []byte {
	t.Helper()
	f.SetReadDeadline(time.Now().Add(d))
	b := make([]byte, 4096)
	n, err := f.Read(b)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return b[:n]
}

// Time to wait for a packet that must come, and for one that must not.
const (
	soon   = 5 * time.Second
	little = 50 * time.Millisecond
)

// ipPacket returns an IPv4 packet with size bytes. For UDP, data is the start of
// the payload.
func ipPacket(proto byte, src, dst netip.AddrPort, size int, data uint64) []byte {
	p := make([]byte, max(size, 40))
	p[0] = 0x45
	binary.BigEndian.PutUint16(p[2:], uint16(len(p)))
	p[8], p[9] = 64, proto
	s, d := src.Addr().As4(), dst.Addr().As4()
	copy(p[12:], s[:])
	copy(p[16:], d[:])
	if proto == unix.IPPROTO_UDP {
		binary.BigEndian.PutUint16(p[20:], src.Port())
		binary.BigEndian.PutUint16(p[22:], dst.Port())
		binary.BigEndian.PutUint16(p[24:], uint16(len(p)-20))
	}
	binary.BigEndian.PutUint64(p[28:], data)
	for i := 40; i < len(p); i++ {
		p[i] = byte(data) + byte(i)
	}
	return p
}

// remote is the other end of an offloaded session, without a device: it seals
// and opens with the session's keys.
type remote struct {
	peer       *offloadPeer
	s          *offloadSession
	path       fastpath.Path
	seal, open cipher.AEAD // of the remote
	index      uint32      // Rust's local index
	pub        key.NodePublic
}

var testIndex atomic.Uint32

func randKeys() (send, recv [32]byte) {
	return key.NewNode().Public().Raw32(), key.NewNode().Public().Raw32()
}

// newRemote returns a peer with an active session and an open path.
func newRemote(t testing.TB, c *Core, notify func(device.OffloadEvent)) *remote {
	t.Helper()
	if notify == nil {
		notify = func(device.OffloadEvent) {}
	}
	r := &remote{pub: key.NewNode().Public()}
	p := c.NewPeer(r.pub.Raw32(), notify)
	if p == nil {
		t.Fatal("no peer")
	}
	r.peer = p.(*offloadPeer)
	r.newSession(t)
	if err := r.s.activate(); err != nil {
		t.Fatal(err)
	}
	r.path = c.OpenPath(r.pub, func(uint32, unix.Errno) {})
	if r.path == nil {
		t.Fatal("no path")
	}
	t.Cleanup(func() { r.path.Close(); r.peer.Stop() })
	return r
}

func (r *remote) newSession(t testing.TB) {
	t.Helper()
	send, recv := randKeys()
	r.index = testIndex.Add(1)
	s := r.peer.NewSession(&send, &recv, r.index, r.index+1<<16, true)
	if s == nil {
		t.Fatal("no session")
	}
	r.s = s.(*offloadSession)
	r.open, _ = chacha20poly1305.New(send[:])
	r.seal, _ = chacha20poly1305.New(recv[:])
}

// datagram seals pkt for Rust.
func (r *remote) datagram(counter uint64, pkt []byte) []byte {
	b := make([]byte, 16, 16+len(pkt)+32)
	b[0] = 4
	binary.LittleEndian.PutUint32(b[4:], r.index)
	binary.LittleEndian.PutUint64(b[8:], counter)
	padded := append([]byte(nil), pkt...)
	for len(padded)%16 != 0 {
		padded = append(padded, 0)
	}
	return r.seal.Seal(b, append([]byte{0, 0, 0, 0}, b[8:16]...), padded, nil)
}

// opened returns the counter and the padded content of a datagram from Rust.
func (r *remote) opened(t testing.TB, b []byte) (counter uint64, pkt []byte) {
	t.Helper()
	pkt, err := r.open.Open(nil, append([]byte{0, 0, 0, 0}, b[8:16]...), b[16:], nil)
	if err != nil {
		t.Fatal(err)
	}
	return binary.LittleEndian.Uint64(b[8:]), pkt
}

// rustTUN is a minimal tun.Device on a TUN of the core. deny is its filter.
type rustTUN struct {
	c      *Core
	fd     testFD
	deny   atomic.Bool
	events chan tun.Event
	once   sync.Once
}

func (d *rustTUN) File() *os.File { return nil }
func (d *rustTUN) Read(slab []byte, packets []tun.ReadPacket) (int, error) {
	n, err := d.fd.pkt.Read(slab[tun.ReadPacketSpacing : len(slab)-tun.ReadPacketSpacing])
	if err != nil {
		return 0, os.ErrClosed
	}
	gen := d.c.Gen()
	if d.deny.Load() {
		return 0, nil
	}
	packets[0] = tun.ReadPacket{Offset: tun.ReadPacketSpacing, Size: n, FlowGen: gen}
	return 1, nil
}
func (d *rustTUN) Write(bufs [][]byte, offset int) (int, error) {
	return d.WriteToVerdict(0, bufs, offset, make([]uint64, len(bufs)))
}
func (d *rustTUN) WriteToVerdict(flow int, bufs [][]byte, offset int, gens []uint64) (int, error) {
	gen := d.c.Gen()
	if d.deny.Load() {
		return 0, nil
	}
	for i, b := range bufs {
		gens[i] = gen
		if _, err := d.c.tunWrite(d.fd.id, b[offset:]); err != nil && err != unix.EAGAIN {
			return i, err
		}
	}
	return len(bufs), nil
}
func (d *rustTUN) MTU() (int, error)        { return testMTU, nil }
func (d *rustTUN) Name() (string, error)    { return "rust", nil }
func (d *rustTUN) Events() <-chan tun.Event { return d.events }
func (d *rustTUN) BatchSize() int           { return 1 }
func (d *rustTUN) Close() error {
	d.once.Do(func() {
		d.c.fdClose(d.fd.id)
		d.fd.pkt.Close()
		close(d.events)
	})
	return nil
}

// pipeTUN is a TUN without a core.
type pipeTUN struct {
	f      *os.File
	events chan tun.Event
	once   sync.Once
}

func (d *pipeTUN) File() *os.File { return nil }
func (d *pipeTUN) Read(slab []byte, packets []tun.ReadPacket) (int, error) {
	n, err := d.f.Read(slab[tun.ReadPacketSpacing : len(slab)-tun.ReadPacketSpacing])
	if err != nil {
		return 0, os.ErrClosed
	}
	packets[0] = tun.ReadPacket{Offset: tun.ReadPacketSpacing, Size: n}
	return 1, nil
}
func (d *pipeTUN) Write(bufs [][]byte, offset int) (int, error) {
	for i, b := range bufs {
		if _, err := d.f.Write(b[offset:]); err != nil {
			return i, err
		}
	}
	return len(bufs), nil
}
func (d *pipeTUN) MTU() (int, error)        { return testMTU, nil }
func (d *pipeTUN) Name() (string, error)    { return "pipe", nil }
func (d *pipeTUN) Events() <-chan tun.Event { return d.events }
func (d *pipeTUN) BatchSize() int           { return 1 }
func (d *pipeTUN) Close() error {
	d.once.Do(func() { d.f.Close(); close(d.events) })
	return nil
}

type udpEP struct{ netip.AddrPort }

func (udpEP) ClearSrc()             {}
func (udpEP) SrcToString() string   { return "" }
func (e udpEP) DstToString() string { return e.String() }
func (e udpEP) DstToBytes() []byte  { b, _ := e.MarshalBinary(); return b }
func (e udpEP) DstIP() netip.Addr   { return e.Addr() }
func (udpEP) SrcIP() netip.Addr     { return netip.Addr{} }

// testBind is a conn.Bind on one socket, with or without a core.
type testBind struct {
	addr netip.AddrPort
	uc   *net.UDPConn // without a core
	c    *Core
	fd   testFD
	open atomic.Bool // Device.Up closes the bind once before Open

	// Filters, false drops the datagram. onRecv sees only what reaches Go.
	onSend, onRecv atomic.Pointer[func([]byte) bool]
}

func (b *testBind) Open(uint16) ([]conn.ReceiveFunc, uint16, error) {
	b.open.Store(true)
	return []conn.ReceiveFunc{func(slab []byte, packets []conn.ReceivedPacket) (int, error) {
		var pkt []byte
		var from netip.AddrPort
		if b.c == nil {
			n, src, err := b.uc.ReadFromUDPAddrPort(slab)
			if err != nil {
				return 0, net.ErrClosed
			}
			pkt, from = slab[:n], src
		} else {
			frame := make([]byte, 4096)
			n, err := b.fd.pkt.Read(frame)
			if err != nil {
				return 0, net.ErrClosed
			}
			var ok bool
			if from, ok = parseAddr(frame[:n]); !ok {
				return 0, errors.New("bad frame")
			}
			pkt = slab[:copy(slab, frame[addrLen:n])]
		}
		if f := b.onRecv.Load(); f != nil && !(*f)(pkt) {
			return 0, nil
		}
		packets[0] = conn.ReceivedPacket{Size: len(pkt), Endpoint: udpEP{from}}
		return 1, nil
	}}, b.addr.Port(), nil
}

func (b *testBind) Close() error {
	if !b.open.Swap(false) {
		return nil
	}
	if b.c == nil {
		return b.uc.Close()
	}
	b.c.fdClose(b.fd.id)
	return b.fd.pkt.Close()
}
func (b *testBind) SetMark(uint32) error { return nil }
func (b *testBind) BatchSize() int       { return 1 }
func (b *testBind) ParseEndpoint(s string) (conn.Endpoint, error) {
	ap, err := netip.ParseAddrPort(s)
	return udpEP{ap}, err
}
func (b *testBind) Send(bufs [][]byte, ep conn.Endpoint, offset int) (err error) {
	to := ep.(udpEP).AddrPort
	for _, buf := range bufs {
		buf = buf[offset:]
		if f := b.onSend.Load(); f != nil && !(*f)(buf) {
			continue
		}
		if b.c == nil {
			_, err = b.uc.WriteToUDPAddrPort(buf, to)
		} else {
			_, err = b.c.udpSend(b.fd.id, buf, to)
		}
	}
	return err
}

// node is a WireGuard device with its app side.
type node struct {
	c    *Core // nil: pure Go
	dev  *device.Device
	bind *testBind
	tun  *rustTUN // nil without a core
	app  *os.File
	sk   key.NodePrivate
	ip   netip.AddrPort // inner address and port
}

var nodeIPs atomic.Uint32

func newNode(t testing.TB, fast bool, opts ...device.Option) *node {
	t.Helper()
	n := &node{sk: key.NewNode()}
	n.ip = netip.AddrPortFrom(netip.AddrFrom4([4]byte{100, 64, 0, byte(nodeIPs.Add(1))}), 1000)
	name := "go"
	var dev tun.Device
	if fast {
		name = "rust"
		n.c = newTestCore(t)
		fd, app := openTestTUN(t, n.c)
		if err := n.c.tunStart(fd.id); err != nil {
			t.Fatal(err)
		}
		n.app = app
		n.tun = &rustTUN{c: n.c, fd: fd, events: make(chan tun.Event)}
		dev = n.tun
		ufd, addr := openTestUDP(t, n.c)
		n.bind = &testBind{c: n.c, fd: ufd, addr: addr}
		opts = append(opts, device.WithOffload(n.c))
	} else {
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		n.app = os.NewFile(uintptr(fds[1]), "app")
		t.Cleanup(func() { n.app.Close() })
		dev = &pipeTUN{f: os.NewFile(uintptr(fds[0]), "tun"), events: make(chan tun.Event)}
		uc := listenUDP(t)
		n.bind = &testBind{uc: uc, addr: uc.LocalAddr().(*net.UDPAddr).AddrPort()}
	}
	n.dev = device.NewDevice(dev, n.bind, device.NewLogger(device.LogLevelError, name+": "), opts...)
	t.Cleanup(n.dev.Close)
	if err := n.dev.IpcSet("private_key=" + n.sk.UntypedHexString() + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := n.dev.Up(); err != nil {
		t.Fatal(err)
	}
	return n
}

func (n *node) pub() device.NoisePublicKey { return n.sk.Public().Raw32() }

// addPeer makes m a peer of n, with a trusted direct path if n has a core.
func (n *node) addPeer(t testing.TB, m *node) fastpath.Path {
	t.Helper()
	err := n.dev.IpcSet(fmt.Sprintf("public_key=%s\nprotocol_version=1\nreplace_allowed_ips=true\nallowed_ip=%s/32\nendpoint=%s\n",
		m.sk.Public().UntypedHexString(), m.ip.Addr(), m.bind.addr))
	if err != nil {
		t.Fatal(err)
	}
	if n.c == nil {
		return nil
	}
	p := n.c.OpenPath(m.sk.Public(), func(token uint32, errno unix.Errno) { t.Errorf("send error %v", errno) })
	if p == nil {
		t.Fatal("no path")
	}
	t.Cleanup(p.Close)
	p.Set(m.bind.addr, 1, time.Hour)
	return p
}

func (n *node) packet(to *node, size int, data uint64) []byte {
	return ipPacket(unix.IPPROTO_UDP, n.ip, to.ip, size, data)
}

// warmUp exchanges packets until both directions of n are fast.
func (n *node) warmUp(t testing.TB, m *node) {
	t.Helper()
	deadline := time.Now().Add(soon)
	for i := uint64(0); time.Now().Before(deadline); i++ {
		before := n.c.Stats()
		for _, x := range [][2]*node{{n, m}, {m, n}} {
			if _, err := x[0].app.Write(x[0].packet(x[1], 100, i)); err != nil {
				t.Fatal(err)
			}
			for recv(t, x[1].app, little) != nil {
			}
		}
		after := n.c.Stats()
		if after.TxFastPkts > before.TxFastPkts && after.RxFastPkts > before.RxFastPkts {
			return
		}
	}
	t.Fatalf("nothing is fast: %s", n.c.StatsLine())
}

func rawPublic(b []byte) key.NodePublic { return key.NodePublicFromRaw32(mem.B(b)) }
