// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host))

package fastpath

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/tailscale/wireguard-go/tun"
	"golang.org/x/sys/unix"
	"tailscale.com/types/logger"
)

// tunMTU is defaultMTU of the app.
const tunMTU = 1280

// NewTUN returns a device whose packets run through c. On an error, including
// that offload has ended, the caller still owns fd and uses the native device.
func NewTUN(c *Core, fd int) (tun.Device, error) {
	ifr, err := unix.NewIfreq("")
	if err != nil {
		return nil, err
	}
	if err := unix.IoctlIfreq(fd, unix.TUNGETIFF, ifr); err != nil {
		return nil, os.NewSyscallError("TUNGETIFF", err)
	}
	// Rust expects bare IP packets. The kernel always reports IFF_NO_PI, so a TUN
	// without it cannot be detected here. Android sets it for each VPN.
	const mask = unix.IFF_TUN | unix.IFF_VNET_HDR
	if flags := ifr.Uint16(); flags&mask != unix.IFF_TUN {
		return nil, fmt.Errorf("fastpath: TUN with flags %#x", flags)
	}
	d, err := newTUN(c, fd, ifr.Name(), func(fd int) (tun.Device, error) {
		dev, _, err := tun.CreateUnmonitoredTUNFromFD(fd)
		return dev, err
	})
	if err != nil {
		return nil, err // not d, which would be a typed nil
	}
	return d, nil
}

// tunDev is a TUN that Rust reads. Go gets the packets that Rust did not send.
// After [Core.Disable] it runs on a native device, without its user noticing.
type tunDev struct {
	c    *Core
	logf logger.Logf
	id   uint64
	name string
	pair *os.File

	// openNative makes a device from fd and owns fd, also on an error.
	openNative func(fd int) (tun.Device, error)

	started atomic.Bool
	native  atomic.Pointer[tun.Device] // set once, under mu

	events chan tun.Event // never used
	ready  chan struct{}  // closed when native is set or never will be
	done   chan struct{}  // closed by Close

	// mu is held for all of goNative. So whoever sees an error because the fd
	// left Rust gets mu only when native is there.
	mu     sync.Mutex
	closed bool
	failed bool // there is no native device
}

func newTUN(c *Core, fd int, name string, openNative func(int) (tun.Device, error)) (*tunDev, error) {
	d := &tunDev{
		c:          c,
		logf:       c.logf,
		name:       name,
		openNative: openNative,
		events:     make(chan tun.Event),
		ready:      make(chan struct{}),
		done:       make(chan struct{}),
	}
	err := c.registerTUN(func() (tunBackend, error) {
		id, goFD, err := c.tunOpen(fd)
		if err != nil {
			return nil, err
		}
		d.id = id
		d.pair = os.NewFile(uintptr(goFD), "fastpath-tun")
		return d, nil
	})
	if err != nil {
		return nil, err
	}
	return d, nil
}

// goNative implements [tunBackend].
func (d *tunDev) goNative() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.failed || d.native.Load() != nil {
		return
	}
	// The release closes Rust's end of the pair, which wakes up Read. Read then
	// waits for mu.
	fd, err := d.c.tunRelease(d.id)
	if err == nil {
		var dev tun.Device
		if dev, err = d.openNative(fd); err == nil {
			d.native.Store(&dev)
		}
	}
	if err != nil {
		// Not expected: the fd is a working TUN. An error from Read would shut
		// down the engine. So this TUN is silent until the next one replaces it.
		d.logf("fastpath: no native TUN: %v", err)
		d.failed = true
	}
	close(d.ready)
	d.pair.Close()
}

// afterError is called when Rust returned an error for the TUN. It returns the
// native device to continue with, and otherwise what is left to report: ok is
// false if the TUN is closed or broken.
func (d *tunDev) afterError() (native tun.Device, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if n := d.native.Load(); n != nil && !d.closed {
		return *n, true
	}
	return nil, d.failed && !d.closed
}

// Read implements [tun.Reader]. It must not return an error just because offload
// ended: wireguard-go and then the engine would close themselves (I19).
func (d *tunDev) Read(slab []byte, packets []tun.ReadPacket) (int, error) {
	if n := d.native.Load(); n != nil {
		return (*n).Read(slab, packets)
	}
	err := d.start()
	if err == nil {
		var n int
		n, err = d.pair.Read(slab[tun.ReadPacketSpacing : len(slab)-tun.ReadPacketSpacing])
		if err == nil {
			packets[0].Offset = tun.ReadPacketSpacing
			packets[0].Size = n
			return 1, nil
		}
	}
	if err == syscall.ESHUTDOWN {
		// The core has ended, and Disable is about to call goNative.
		<-d.ready
	}
	native, ok := d.afterError()
	if native != nil {
		return native.Read(slab, packets)
	}
	if ok {
		<-d.done
	}
	return 0, os.ErrClosed
}

// start lets Rust read the TUN, on the first call. That is not done earlier
// because the app opens a new TUN while the old one is still read.
func (d *tunDev) start() error {
	if d.started.Load() {
		return nil
	}
	if err := d.c.tunStart(d.id); err != nil {
		return err
	}
	d.started.Store(true)
	return nil
}

// Write implements [tun.Device].
func (d *tunDev) Write(bufs [][]byte, offset int) (int, error) {
	if n := d.native.Load(); n != nil {
		return (*n).Write(bufs, offset)
	}
	var errs error
	total := 0
	for i, b := range bufs {
		n, err := d.c.tunWrite(d.id, b[offset:])
		switch err {
		case nil:
			total += n
		case syscall.EAGAIN: // the queue of the TUN is full: drop
		case syscall.EBADF, syscall.EBADFD:
			native, ok := d.afterError()
			if native != nil {
				n, err := native.Write(bufs[i:], offset)
				return total + n, errors.Join(errs, err)
			}
			if ok {
				return total, nil // drop
			}
			return total, os.ErrClosed
		default:
			errs = errors.Join(errs, err)
		}
	}
	return total, errs
}

// Close closes the TUN. It is synchronous, so the VPN interface is gone
// afterwards. Further calls do nothing.
func (d *tunDev) Close() error {
	defer d.c.forgetTUN(d) // takes tunMu, so not under mu
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	d.closed = true
	close(d.done)
	if n := d.native.Load(); n != nil {
		return (*n).Close()
	}
	if d.failed {
		return nil
	}
	err := d.c.fdClose(d.id)
	close(d.ready)
	d.pair.Close()
	return err
}

func (d *tunDev) MTU() (int, error)        { return tunMTU, nil }
func (d *tunDev) Name() (string, error)    { return d.name, nil }
func (d *tunDev) File() *os.File           { return nil }
func (d *tunDev) Events() <-chan tun.Event { return d.events }
func (d *tunDev) BatchSize() int           { return 1 }
