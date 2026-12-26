// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host))

package fastpath

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"tailscale.com/types/nettype"
)

// maxDatagram is the largest datagram that Rust forwards.
const maxDatagram = 2200

// AdoptUDP implements [fastpath.Core]. Rust gets a duplicate of the socket, so
// port, options and network binding stay as they are, and pc is closed, which
// takes the socket out of Go's poller: only one side may read it (I11). If Rust
// does not take the socket, which normally means that offload has just ended, pc
// comes back untouched: magicsock would not bind again on its own.
func (c *Core) AdoptUDP(network string, pc nettype.PacketConn) nettype.PacketConn {
	uc, ok := pc.(*net.UDPConn)
	if !ok || c.disabled() {
		return pc
	}
	fd, err := dupConn(uc)
	if err != nil {
		c.logf("fastpath: dup of the %s socket: %v", network, err)
		return pc
	}

	family := 4
	if network == "udp6" {
		family = 6
	}
	id, goFD, err := c.udpOpen(fd, family)
	if err != nil {
		c.logf("fastpath: %s socket not adopted: %v", network, err)
		unix.Close(fd)
		return pc
	}
	laddr := uc.LocalAddr()
	uc.Close() // nobody reads it yet: magicsock gets the socket from us
	return &udpConn{
		c:     c,
		id:    id,
		pair:  os.NewFile(uintptr(goFD), "fastpath-udp"),
		laddr: laddr,
	}
}

func dupConn(uc *net.UDPConn) (fd int, err error) {
	rc, err := uc.SyscallConn()
	if err != nil {
		return -1, err
	}
	cerr := rc.Control(func(s uintptr) {
		fd, err = unix.FcntlInt(s, unix.F_DUPFD_CLOEXEC, 0)
	})
	return fd, errors.Join(cerr, err)
}

// udpConn is a UDP socket that Rust reads. Go gets the datagrams that Rust did
// not handle.
type udpConn struct {
	c      *Core
	id     uint64
	pair   *os.File
	laddr  net.Addr // remains valid after Close
	closed atomic.Bool

	readMu sync.Mutex // protects buf
	buf    [addrLen + maxDatagram]byte
}

var _ nettype.PacketConn = (*udpConn)(nil)

func (u *udpConn) ReadFromUDPAddrPort(b []byte) (int, netip.AddrPort, error) {
	u.readMu.Lock()
	defer u.readMu.Unlock()
	for {
		n, err := u.pair.Read(u.buf[:])
		if err != nil {
			return 0, netip.AddrPort{}, u.readError(err)
		}
		from, ok := parseAddr(u.buf[:n])
		if !ok {
			continue // cannot happen
		}
		return copy(b, u.buf[addrLen:n]), from, nil
	}
}

func (u *udpConn) readError(err error) error {
	switch {
	case u.closed.Load():
		err = net.ErrClosed
	case errors.Is(err, os.ErrDeadlineExceeded):
		err = os.ErrDeadlineExceeded
	default:
		// Rust gave up on the socket. magicsock answers this error
		// with a throttled rebind.
		err = os.NewSyscallError("recvfrom", syscall.EBADF)
	}
	return &net.OpError{Op: "read", Net: "udp", Source: u.laddr, Err: err}
}

// Go's sockets wait until there is space in the send buffer. Here that wait is
// polled, as it is rare and Rust owns the fd.
const (
	sendTries    = 50
	sendInterval = time.Millisecond
)

func (u *udpConn) WriteToUDPAddrPort(b []byte, to netip.AddrPort) (int, error) {
	n, err := u.c.udpSend(u.id, b, to)
	for try := 1; err == syscall.EAGAIN && try < sendTries; try++ {
		time.Sleep(sendInterval)
		n, err = u.c.udpSend(u.id, b, to)
	}
	if err == nil {
		return n, nil
	}
	if err == syscall.EBADF && u.closed.Load() {
		err = net.ErrClosed
	} else {
		err = os.NewSyscallError("sendto", err)
	}
	return 0, &net.OpError{Op: "write", Net: "udp", Source: u.laddr, Addr: net.UDPAddrFromAddrPort(to), Err: err}
}

// Close closes the socket. It is synchronous, so the port is free afterwards.
func (u *udpConn) Close() error {
	if u.closed.Swap(true) {
		return net.ErrClosed
	}
	err := u.c.fdClose(u.id) // first: nothing may write to the pair without a reader
	u.pair.Close()
	return err
}

func (u *udpConn) LocalAddr() net.Addr { return u.laddr }

func (u *udpConn) SetDeadline(t time.Time) error     { return u.SetReadDeadline(t) }
func (u *udpConn) SetReadDeadline(t time.Time) error { return u.pair.SetReadDeadline(t) }

// SetWriteDeadline does nothing: a write takes at most sendTries*sendInterval.
func (u *udpConn) SetWriteDeadline(time.Time) error { return nil }
