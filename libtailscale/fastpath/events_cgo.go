// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host))

package fastpath

import (
	"encoding/binary"
	"os"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/tailscale/wireguard-go/device"
)

// Kinds of the event frames. 1 to 4 are device.OffloadEvent.
const eventSendError = 5

// eventLen is the size of an event frame:
// u16 kind; u16 err; u32 token; u64 cookie, in host byte order.
const eventLen = 16

// callbacks maps the cookies in the events to the functions of peers and paths.
// Peers and paths delete their entry in Stop and Close: as long as it exists,
// it may keep them reachable, and then their cleanup never runs.
type callbacks struct {
	mu      sync.Mutex
	last    uint64
	peers   map[uint64]func(device.OffloadEvent)
	paths   map[uint64]func(token uint32, errno syscall.Errno)
	handled atomic.Uint64
}

func (cb *callbacks) addPeer(f func(device.OffloadEvent)) (cookie uint64) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.peers == nil {
		cb.peers = make(map[uint64]func(device.OffloadEvent))
	}
	cb.last++
	cb.peers[cb.last] = f
	return cb.last
}

func (cb *callbacks) addPath(f func(token uint32, errno syscall.Errno)) (cookie uint64) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.paths == nil {
		cb.paths = make(map[uint64]func(uint32, syscall.Errno))
	}
	cb.last++
	cb.paths[cb.last] = f
	return cb.last
}

func (cb *callbacks) remove(cookie uint64) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	delete(cb.peers, cookie)
	delete(cb.paths, cookie)
}

func (cb *callbacks) handle(frame []byte) {
	kind := binary.NativeEndian.Uint16(frame)
	errno := binary.NativeEndian.Uint16(frame[2:])
	token := binary.NativeEndian.Uint32(frame[4:])
	cookie := binary.NativeEndian.Uint64(frame[8:])
	cb.mu.Lock()
	peer, path := cb.peers[cookie], cb.paths[cookie]
	cb.mu.Unlock()
	cb.handled.Add(1)
	switch {
	case kind == eventSendError:
		if path != nil {
			// It may rebind the sockets, which takes long.
			go path(token, syscall.Errno(errno))
		}
	case peer != nil:
		peer(device.OffloadEvent(kind))
	}
}

// readEvents handles the events until the Rust thread ends, which it does after
// a panic too. Then it switches everything to Go (I19).
func (c *Core) readEvents(fd int) {
	// The fd is non-blocking, so the goroutine waits in Go's netpoller and
	// occupies no thread.
	f := os.NewFile(uintptr(fd), "tsfp-events")
	defer f.Close()
	var frame [eventLen]byte
	for {
		n, err := f.Read(frame[:])
		if err != nil {
			break
		}
		if n == eventLen {
			c.events.handle(frame[:])
		}
	}
	c.Disable("the thread has ended")
}
