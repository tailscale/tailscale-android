// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host))

package fastpath

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tailscale/wireguard-go/tun"
	"golang.org/x/sys/unix"
)

// fileTUN stands for the native device on a socket pair.
type fileTUN struct{ f *os.File }

func openFileTUN(fd int) (tun.Device, error) {
	return &fileTUN{os.NewFile(uintptr(fd), "native")}, nil
}

func (d *fileTUN) Read(slab []byte, packets []tun.ReadPacket) (int, error) {
	n, err := d.f.Read(slab[tun.ReadPacketSpacing : len(slab)-tun.ReadPacketSpacing])
	if err != nil {
		return 0, err
	}
	packets[0].Offset, packets[0].Size = tun.ReadPacketSpacing, n
	return 1, nil
}

func (d *fileTUN) Write(bufs [][]byte, offset int) (total int, err error) {
	for _, b := range bufs {
		n, err := d.f.Write(b[offset:])
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

func (d *fileTUN) File() *os.File           { return d.f }
func (d *fileTUN) MTU() (int, error)        { return testMTU, nil }
func (d *fileTUN) Name() (string, error)    { return "native", nil }
func (d *fileTUN) Events() <-chan tun.Event { return nil }
func (d *fileTUN) BatchSize() int           { return 1 }
func (d *fileTUN) Close() error             { return d.f.Close() }

func tunPair(t testing.TB) (fd int, app *os.File) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	app = os.NewFile(uintptr(fds[1]), "app")
	t.Cleanup(func() { app.Close() })
	return fds[0], app
}

func newTestTUN(t testing.TB, c *Core) (d *tunDev, app *os.File) {
	t.Helper()
	fd, app := tunPair(t)
	d, err := newTUN(c, fd, "test0", openFileTUN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d, app
}

type readResult struct {
	pkt []byte
	err error
}

// readTUN reads one packet in another goroutine.
func readTUN(d tun.Device) <-chan readResult {
	ch := make(chan readResult, 1)
	go func() {
		slab := make([]byte, 4096)
		packets := make([]tun.ReadPacket, 1)
		n, err := d.Read(slab, packets)
		if n == 0 {
			ch <- readResult{err: err}
			return
		}
		ch <- readResult{slab[packets[0].Offset:][:packets[0].Size], err}
	}()
	return ch
}

func wantRead(t testing.TB, ch <-chan readResult, pkt []byte, want error) {
	t.Helper()
	select {
	case r := <-ch:
		if !bytes.Equal(r.pkt, pkt) || !errors.Is(r.err, want) {
			t.Fatalf("read %q, %v; want %q, %v", r.pkt, r.err, pkt, want)
		}
	case <-time.After(soon):
		t.Fatal("Read still blocks")
	}
}

func wantNoRead(t testing.TB, ch <-chan readResult) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("read %q, %v; want none", r.pkt, r.err)
	case <-time.After(little):
	}
}

func writeTUN(t testing.TB, d tun.Device, pkts ...string) {
	t.Helper()
	const offset = 16
	var bufs [][]byte
	for _, p := range pkts {
		bufs = append(bufs, append(make([]byte, offset), p...))
	}
	if _, err := d.Write(bufs, offset); err != nil {
		t.Fatal(err)
	}
}

func TestTUN(t *testing.T) {
	c := newTestCore(t)
	d, app := newTestTUN(t, c)

	// Before the first Read, the packets stay in the TUN: the app may still be
	// reading the previous one.
	app.Write([]byte("first"))
	time.Sleep(little)
	if n := c.Stats().TunToGo; n != 0 {
		t.Errorf("%d packets were read without a Read", n)
	}
	wantRead(t, readTUN(d), []byte("first"), nil)
	app.Write([]byte("second"))
	wantRead(t, readTUN(d), []byte("second"), nil)

	writeTUN(t, d, "to app 1", "to app 2")
	for _, want := range []string{"to app 1", "to app 2"} {
		if got := recv(t, app, soon); string(got) != want {
			t.Errorf("the app got %q, want %q", got, want)
		}
	}
	if name, _ := d.Name(); name != "test0" || d.BatchSize() != 1 {
		t.Errorf("name %q, batch size %d", name, d.BatchSize())
	}

	ch := readTUN(d)
	time.Sleep(little)
	if err := d.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	wantRead(t, ch, nil, os.ErrClosed)
	if _, err := d.Write([][]byte{{1}}, 0); err != os.ErrClosed {
		t.Errorf("Write after Close: %v", err)
	}
	if _, err := app.Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
		t.Errorf("the TUN is still open after Close: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if len(c.tuns) != 0 {
		t.Error("still registered")
	}
	c.Disable("test") // must not touch the closed TUN
	wantRead(t, readTUN(d), nil, os.ErrClosed)
}

// TestTUNDisable checks that the user of the TUN does not notice that offload
// ends, whatever it is doing (I19).
func TestTUNDisable(t *testing.T) {
	check := func(t *testing.T, d *tunDev, app *os.File, ch <-chan readResult) {
		t.Helper()
		if d.native.Load() == nil {
			t.Fatal("no native device")
		}
		app.Write([]byte("after"))
		wantRead(t, ch, []byte("after"), nil)
		writeTUN(t, d, "to app")
		if got := recv(t, app, soon); string(got) != "to app" {
			t.Errorf("the app got %q", got)
		}
		ch = readTUN(d)
		time.Sleep(little)
		d.Close()
		wantRead(t, ch, nil, os.ErrClosed)
		if _, err := app.Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
			t.Errorf("the TUN is still open after Close: %v", err)
		}
	}
	t.Run("blocked-read", func(t *testing.T) {
		c := newTestCore(t)
		d, app := newTestTUN(t, c)
		ch := readTUN(d)
		time.Sleep(little)
		c.Disable("test")
		check(t, d, app, ch)
	})
	t.Run("before-first-read", func(t *testing.T) {
		c := newTestCore(t)
		d, app := newTestTUN(t, c)
		c.Disable("test")
		check(t, d, app, readTUN(d))
	})
	t.Run("between-stop-and-release", func(t *testing.T) {
		c := newTestCore(t)
		d, app := newTestTUN(t, c)
		stopWithoutTUNs(c)
		ch := readTUN(d) // tunStart returns ESHUTDOWN
		wantNoRead(t, ch)
		writeTUN(t, d, "still works")
		if got := recv(t, app, soon); string(got) != "still works" {
			t.Errorf("the app got %q", got)
		}
		d.goNative()
		check(t, d, app, ch)
	})
	t.Run("close-between", func(t *testing.T) {
		c := newTestCore(t)
		d, _ := newTestTUN(t, c)
		stopWithoutTUNs(c)
		ch := readTUN(d)
		wantNoRead(t, ch)
		d.Close()
		wantRead(t, ch, nil, os.ErrClosed)
		d.goNative()
		if d.native.Load() != nil {
			t.Error("a closed TUN went native")
		}
	})
	t.Run("no-native", func(t *testing.T) {
		c := newTestCore(t)
		fd, app := tunPair(t)
		d, err := newTUN(c, fd, "", func(fd int) (tun.Device, error) {
			unix.Close(fd)
			return nil, errors.New("test")
		})
		if err != nil {
			t.Fatal(err)
		}
		ch := readTUN(d)
		time.Sleep(little)
		c.Disable("test")
		wantNoRead(t, ch) // an error would shut down the engine
		writeTUN(t, d, "dropped")
		if _, err := app.Write([]byte("x")); !errors.Is(err, syscall.EPIPE) {
			t.Errorf("the fd leaked: %v", err)
		}
		if err := d.Close(); err != nil {
			t.Error(err)
		}
		wantRead(t, ch, nil, os.ErrClosed)
	})
}

// stopWithoutTUNs brings c into the state between tsfp_stop and the first
// goNative of [Core.Disable].
func stopWithoutTUNs(c *Core) {
	c.tunMu.Lock()
	clear(c.tuns)
	c.tunMu.Unlock()
	c.Disable("test")
}

// TestTUNDisableRace replaces the TUN in a loop, as the app does, and disables at
// a random moment. Neither may a TUN be forgotten nor may Read fail.
func TestTUNDisableRace(t *testing.T) {
	rounds := 200
	if testing.Short() {
		rounds = 20
	}
	for range rounds {
		c := newTestCore(t)
		var wg sync.WaitGroup
		wg.Go(func() {
			time.Sleep(time.Duration(rand.Int64N(int64(2 * time.Millisecond))))
			c.Disable("test")
		})
		for range 10 {
			fd, app := tunPair(t)
			var d tun.Device
			fast, err := newTUN(c, fd, "", openFileTUN)
			if err == nil {
				d = fast
			} else if d, err = openFileTUN(fd); err != nil {
				t.Fatal(err)
			}
			// A packet that Rust has read but Go has not is lost when offload ends, so
			// send until one arrives. A Read that hangs never gets any.
			up := readTUN(d)
			sent := 0
			for start := time.Now(); len(up) == 0 && time.Since(start) < soon; sent++ {
				app.Write([]byte("up"))
				time.Sleep(200 * time.Microsecond)
			}
			wantRead(t, up, []byte("up"), nil)
			writeTUN(t, d, "down")
			if got := recv(t, app, soon); string(got) != "down" {
				t.Fatalf("the app got %q", got)
			}
			ch := readTUN(d)
			if err := d.Close(); err != nil {
				t.Fatal(err)
			}
			for { // more than one may have arrived
				var r readResult
				select {
				case r = <-ch:
				case <-time.After(soon):
					t.Fatal("Read still blocks")
				}
				if r.err == nil && string(r.pkt) == "up" && sent > 1 {
					sent--
					ch = readTUN(d)
					continue
				}
				if !errors.Is(r.err, os.ErrClosed) {
					t.Fatalf("read %q, %v after Close", r.pkt, r.err)
				}
				break
			}
			app.Close()
		}
		wg.Wait()
		if len(c.tuns) != 0 {
			t.Fatal("a closed TUN is still registered")
		}
	}
}

// TestNewTUNRefused checks that the caller can go on with the fd.
func TestNewTUNRefused(t *testing.T) {
	c := newTestCore(t)
	fd, _ := tunPair(t)
	defer unix.Close(fd)
	if d, err := NewTUN(c, fd); d != nil || !errors.Is(err, unix.ENOTTY) && !errors.Is(err, unix.EINVAL) {
		t.Errorf("a socket as TUN: %v, %v", d, err)
	}
	c.Disable("test")
	if d, err := newTUN(c, fd, "", openFileTUN); d != nil || !errors.Is(err, errDisabled) {
		t.Errorf("after Disable: %v, %v", d, err)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err != nil {
		t.Errorf("fd: %v", err)
	}
}

// TestRealTUN needs CAP_NET_ADMIN, for example "unshare -rn".
func TestRealTUN(t *testing.T) {
	open := func(flags uint16) int {
		fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Skip(err)
		}
		ifr, _ := unix.NewIfreq("")
		ifr.SetUint16(flags)
		if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, ifr); err != nil {
			unix.Close(fd)
			t.Skip(err)
		}
		return fd
	}
	c := newTestCore(t)
	for _, flags := range []uint16{unix.IFF_TAP | unix.IFF_NO_PI, unix.IFF_TUN | unix.IFF_NO_PI | unix.IFF_VNET_HDR} {
		fd := open(flags)
		if d, err := NewTUN(c, fd); d != nil || err == nil {
			t.Errorf("flags %#x: accepted", flags)
		}
		unix.Close(fd)
	}
	d, err := NewTUN(c, open(unix.IFF_TUN|unix.IFF_NO_PI))
	if err != nil {
		t.Fatal(err)
	}
	name, _ := d.Name()
	if name == "" {
		t.Error("no name")
	}
	ch := readTUN(d)
	time.Sleep(little)
	c.Disable("test")
	if n := d.(*tunDev).native.Load(); n == nil {
		t.Error("no native device")
	} else if got, _ := (*n).Name(); got != name {
		t.Errorf("native name %q, want %q", got, name)
	}
	d.Close()
	wantRead(t, ch, nil, os.ErrClosed)
	if _, err := os.Stat("/sys/class/net/" + name); err == nil {
		t.Error("the interface still exists")
	}
}
