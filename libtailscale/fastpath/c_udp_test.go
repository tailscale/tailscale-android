// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host))

package fastpath

import (
	"bytes"
	"errors"
	"net"
	"net/netip"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"tailscale.com/types/nettype"
)

func udpAddrOf(c nettype.PacketConn) netip.AddrPort {
	return c.LocalAddr().(*net.UDPAddr).AddrPort()
}

func countFDs(t testing.TB) int {
	t.Helper()
	es, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(es)
}

func adoptTestUDP(t testing.TB, c *Core, uc *net.UDPConn) *udpConn {
	t.Helper()
	u, ok := c.AdoptUDP("udp4", uc).(*udpConn)
	if !ok {
		t.Fatal("not adopted")
	}
	t.Cleanup(func() { u.Close() })
	return u
}

func TestUDPConn(t *testing.T) {
	c := newTestCore(t)
	uc := listenUDP(t)
	want := uc.LocalAddr().String()
	u := adoptTestUDP(t, c, uc)
	if got := u.LocalAddr().String(); got != want {
		t.Errorf("LocalAddr = %v, want %v", got, want)
	}
	if _, err := uc.Write(nil); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Go still has the original socket: %v", err)
	}

	peer := listenUDP(t)
	defer peer.Close()
	b := make([]byte, 4096)
	for _, size := range []int{1, 100, maxDatagram} {
		msg := bytes.Repeat([]byte{7}, size)
		if _, err := peer.WriteToUDPAddrPort(msg, udpAddrOf(u)); err != nil {
			t.Fatal(err)
		}
		u.SetReadDeadline(time.Now().Add(soon))
		n, from, err := u.ReadFromUDPAddrPort(b)
		if err != nil || !bytes.Equal(b[:n], msg) || from != udpAddrOf(peer) {
			t.Fatalf("size %d: read %d bytes from %v, %v", size, n, from, err)
		}
		if n, err := u.WriteToUDPAddrPort(msg, from); n != size || err != nil {
			t.Fatalf("size %d: write = %d, %v", size, n, err)
		}
		peer.SetReadDeadline(time.Now().Add(soon))
		n, from, err = peer.ReadFromUDPAddrPort(b)
		if err != nil || !bytes.Equal(b[:n], msg) || from != udpAddrOf(u) {
			t.Fatalf("size %d: the peer read %d bytes from %v, %v", size, n, from, err)
		}
	}

	// A shorter buffer truncates, as a real socket does.
	peer.WriteToUDPAddrPort([]byte("abcdef"), udpAddrOf(u))
	if n, _, err := u.ReadFromUDPAddrPort(b[:3]); n != 3 || err != nil {
		t.Errorf("short read = %d, %v", n, err)
	}

	u.SetReadDeadline(time.Now().Add(-time.Second))
	_, _, err := u.ReadFromUDPAddrPort(b)
	var ne net.Error
	if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.As(err, &ne) || !ne.Timeout() {
		t.Errorf("after the deadline: %v", err)
	}
	u.SetDeadline(time.Time{})

	// The errors must look like those of the net package.
	_, err = u.WriteToUDPAddrPort(make([]byte, 1<<16), udpAddrOf(peer))
	var oe *net.OpError
	if !errors.Is(err, syscall.EMSGSIZE) || !errors.As(err, &oe) {
		t.Errorf("too large: %v", err)
	}
}

func TestUDPConnIPv6(t *testing.T) {
	c := newTestCore(t)
	uc, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Skip(err)
	}
	u, ok := c.AdoptUDP("udp6", uc).(*udpConn)
	if !ok {
		t.Fatal("not adopted")
	}
	defer u.Close()
	peer, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if _, err := u.WriteToUDPAddrPort([]byte("ping"), udpAddrOf(peer)); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 100)
	n, from, err := peer.ReadFromUDPAddrPort(b)
	if err != nil || from != udpAddrOf(u) {
		t.Fatalf("from %v, %v", from, err)
	}
	peer.WriteToUDPAddrPort(b[:n], from)
	u.SetReadDeadline(time.Now().Add(soon))
	if n, from, err := u.ReadFromUDPAddrPort(b); err != nil || string(b[:n]) != "ping" || from != udpAddrOf(peer) {
		t.Errorf("read %q from %v, %v", b[:n], from, err)
	}
}

func TestUDPConnClose(t *testing.T) {
	c := newTestCore(t)
	u := adoptTestUDP(t, c, listenUDP(t))
	to := u.LocalAddr().(*net.UDPAddr).AddrPort()
	read := make(chan error)
	go func() {
		_, _, err := u.ReadFromUDPAddrPort(make([]byte, 100))
		read <- err
	}()
	time.Sleep(little)
	if err := u.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if err := <-read; !errors.Is(err, net.ErrClosed) {
		t.Errorf("pending read: %v", err)
	}
	if _, err := u.WriteToUDPAddrPort([]byte("x"), to); !errors.Is(err, net.ErrClosed) {
		t.Errorf("write: %v", err)
	}
	if err := u.Close(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("second Close: %v", err)
	}
	if u.LocalAddr() == nil {
		t.Error("no LocalAddr after Close")
	}
}

// TestUDPConnGivenUp checks the error that makes magicsock bind again when Rust
// gave up on a socket (magicsock's side is TestFastPathAdopt).
func TestUDPConnGivenUp(t *testing.T) {
	c := newTestCore(t)
	u := adoptTestUDP(t, c, listenUDP(t))
	c.fdClose(u.id)
	_, _, err := u.ReadFromUDPAddrPort(make([]byte, 100))
	if !errors.Is(err, syscall.EBADF) || errors.Is(err, net.ErrClosed) {
		t.Errorf("read: %v", err)
	}
	if _, err := u.WriteToUDPAddrPort([]byte("x"), udpAddrOf(u)); !errors.Is(err, syscall.EBADF) {
		t.Errorf("write: %v", err)
	}
}

func TestAdoptUDPNot(t *testing.T) {
	c := newTestCore(t)
	other := struct{ nettype.PacketConn }{listenUDP(t)}
	defer other.Close()
	if got := c.AdoptUDP("udp4", other); got != nettype.PacketConn(other) {
		t.Errorf("a wrapped conn was adopted: %T", got)
	}
	c.Disable("test")
	uc := listenUDP(t)
	defer uc.Close()
	if got := c.AdoptUDP("udp4", uc); got != nettype.PacketConn(uc) {
		t.Errorf("adopted after Disable: %T", got)
	}

	// Disable between the check and the handover.
	c.off.Store(false)
	addr := udpAddrOf(uc)
	fds := countFDs(t)
	got := c.AdoptUDP("udp4", uc)
	c.off.Store(true)
	if n := countFDs(t); n > fds {
		t.Errorf("%d fds, %d before", n, fds)
	}
	if got != nettype.PacketConn(uc) {
		got.Close()
		t.Fatalf("got %T, want the same conn", got)
	}
	if _, err := got.WriteToUDPAddrPort([]byte("x"), addr); err != nil {
		t.Error(err)
	}
	got.SetReadDeadline(time.Now().Add(soon))
	if n, _, err := got.ReadFromUDPAddrPort(make([]byte, 10)); n != 1 || err != nil {
		t.Errorf("read = %d, %v", n, err)
	}
}

// TestUDPRebindLoop binds the same port again and again under traffic, while
// other goroutines open and close fds: no closed fd number may be used, and no
// fd may leak (I11).
func TestUDPRebindLoop(t *testing.T) {
	rounds := 1000
	if testing.Short() {
		rounds = 100
	}
	c := newTestCore(t)
	uc := listenUDP(t)
	addr := uc.LocalAddr().(*net.UDPAddr)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	defer wg.Wait()
	defer close(stop)
	wg.Go(func() { // the remote side
		peer := listenUDP(t)
		defer peer.Close()
		for {
			select {
			case <-stop:
				return
			default:
				peer.WriteToUDPAddrPort([]byte("remote"), addr.AddrPort()) // refused between two binds
				time.Sleep(20 * time.Microsecond)
			}
		}
	})
	for range 2 {
		wg.Go(func() { // foreign fds
			for {
				select {
				case <-stop:
					return
				default:
				}
				fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
				if err != nil {
					t.Error(err)
					return
				}
				b := make([]byte, 100)
				time.Sleep(50 * time.Microsecond)
				if n, err := unix.Read(fds[0], b); err != unix.EAGAIN {
					t.Errorf("foreign fd got %q, %v", b[:max(n, 0)], err)
				}
				unix.Close(fds[0])
				unix.Close(fds[1])
			}
		})
	}

	var before int
	b := make([]byte, 100)
	for i := range rounds {
		u, ok := c.AdoptUDP("udp4", uc).(*udpConn)
		if !ok {
			t.Fatalf("round %d: not adopted", i)
		}
		wrote := make(chan struct{})
		go func() { // a sender that does not know about the rebind
			defer close(wrote)
			for range 20 {
				u.WriteToUDPAddrPort([]byte("self"), addr.AddrPort())
			}
		}()
		u.SetReadDeadline(time.Now().Add(soon))
		if _, _, err := u.ReadFromUDPAddrPort(b); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		if err := u.Close(); err != nil {
			t.Fatalf("round %d: %v", i, err)
		}
		var err error
		if uc, err = net.ListenUDP("udp4", addr); err != nil {
			t.Fatalf("round %d: the port is still in use: %v", i, err)
		}
		<-wrote
		if i == 10 {
			before = countFDs(t)
		}
	}
	// The other goroutines have up to 4 fds open.
	if after := countFDs(t); after > before+8 {
		t.Errorf("%d fds after round 10, %d at the end", before, after)
	}
	uc.Close()
}
