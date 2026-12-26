// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host))

package fastpath

/*
#cgo noescape tsfp_tun_open
#cgo nocallback tsfp_tun_open
#cgo noescape tsfp_tun_write
#cgo nocallback tsfp_tun_write
#cgo noescape tsfp_udp_open
#cgo nocallback tsfp_udp_open
#cgo noescape tsfp_udp_send
#cgo nocallback tsfp_udp_send
#include "tsfp.h"
*/
import "C"

import (
	"encoding/binary"
	"net/netip"
	"strconv"
	"syscall"
	"unsafe"
)

// These are the typed forms of the fd functions of tsfp.h. All errors are plain
// [syscall.Errno] values.

// tunOpen registers a TUN fd. On success the core owns fd and the caller owns
// goFD, which yields the packets for Go. On an error the caller still owns fd.
func (c *Core) tunOpen(fd int) (id uint64, goFD int, err error) {
	var cid C.uint64_t
	var cfd C.int
	if _, err := result(C.tsfp_tun_open(c.c, C.int(fd), &cid, &cfd)); err != nil {
		return 0, -1, err
	}
	return uint64(cid), int(cfd), nil
}

// tunStart begins reading the TUN. ESHUTDOWN: the core has ended.
func (c *Core) tunStart(id uint64) error {
	_, err := result(C.tsfp_tun_start(c.c, C.uint64_t(id)))
	return err
}

// tunWrite writes one packet. EBADF: closed or released.
func (c *Core) tunWrite(id uint64, pkt []byte) (int, error) {
	return result(C.tsfp_tun_write(c.c, C.uint64_t(id), bytePtr(pkt), C.size_t(len(pkt))))
}

// tunRelease takes the TUN fd back from the core.
func (c *Core) tunRelease(id uint64) (fd int, err error) {
	fd, err = result(C.tsfp_tun_release(c.c, C.uint64_t(id)))
	if err != nil {
		return -1, err
	}
	return fd, nil
}

// udpOpen registers a bound UDP socket of family 4 or 6. For the ownership of
// the fds see tunOpen. goFD yields frames of [parseAddr] and the datagram.
func (c *Core) udpOpen(fd, family int) (id uint64, goFD int, err error) {
	var cid C.uint64_t
	var cfd C.int
	if _, err := result(C.tsfp_udp_open(c.c, C.int(fd), C.int(family), &cid, &cfd)); err != nil {
		return 0, -1, err
	}
	return uint64(cid), int(cfd), nil
}

// udpSend sends one datagram. EAGAIN is possible.
func (c *Core) udpSend(id uint64, b []byte, to netip.AddrPort) (int, error) {
	addr, ok := toAddr(to)
	if !ok {
		return 0, syscall.EINVAL
	}
	return result(C.tsfp_udp_send(c.c, C.uint64_t(id), bytePtr(b), C.size_t(len(b)), &addr))
}

// fdClose detaches and closes a TUN or UDP fd. When it returns, nothing uses
// the fd any more (I11).
func (c *Core) fdClose(id uint64) error {
	_, err := result(C.tsfp_fd_close(c.c, C.uint64_t(id)))
	return err
}

func result(r C.int) (int, error) {
	if r < 0 {
		return 0, syscall.Errno(-r)
	}
	return int(r), nil
}

func bytePtr(b []byte) *C.uint8_t { return (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(b))) }

// addrLen is the size of tsfp_addr.
const addrLen = 24

// toAddr converts ap to a tsfp_addr. An IPv6 zone must be a decimal scope id.
func toAddr(ap netip.AddrPort) (a C.tsfp_addr, ok bool) {
	ip := ap.Addr().Unmap()
	a.port = C.uint16_t(ap.Port())
	dst := (*[16]byte)(unsafe.Pointer(&a.addr))
	switch {
	case ip.Is4():
		a.family = 4
		ip4 := ip.As4()
		copy(dst[:], ip4[:])
	case ip.Is6():
		a.family = 6
		*dst = ip.As16()
		if z := ip.Zone(); z != "" {
			scope, err := strconv.ParseUint(z, 10, 32)
			if err != nil {
				return C.tsfp_addr{}, false
			}
			a.scope = C.uint32_t(scope)
		}
	default:
		return C.tsfp_addr{}, false
	}
	return a, true
}

// parseAddr reads the tsfp_addr at the start of a forwarded UDP frame.
func parseAddr(b []byte) (ap netip.AddrPort, ok bool) {
	if len(b) < addrLen {
		return netip.AddrPort{}, false
	}
	port := binary.NativeEndian.Uint16(b[2:])
	switch b[0] {
	case 4:
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte(b[8:12])), port), true
	case 6:
		ip := netip.AddrFrom16([16]byte(b[8:24]))
		if scope := binary.NativeEndian.Uint32(b[4:]); scope != 0 {
			ip = ip.WithZone(strconv.FormatUint(uint64(scope), 10))
		}
		return netip.AddrPortFrom(ip, port), true
	}
	return netip.AddrPort{}, false
}

// addrBytes returns the memory of a, for tests: test files cannot use cgo.
func addrBytes(ap netip.AddrPort) ([]byte, bool) {
	a, ok := toAddr(ap)
	b := *(*[addrLen]byte)(unsafe.Pointer(&a))
	return b[:], ok
}
