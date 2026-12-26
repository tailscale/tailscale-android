// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host))

package fastpath

/*
#cgo noescape tsfp_peer_new
#cgo nocallback tsfp_peer_new
#cgo noescape tsfp_session_new
#cgo nocallback tsfp_session_new
#cgo noescape tsfp_flow_install
#cgo nocallback tsfp_flow_install
#include "tsfp.h"
*/
import "C"

import (
	"runtime"
	"sync/atomic"
	"unsafe"

	"github.com/tailscale/wireguard-go/device"
	"golang.org/x/crypto/chacha20poly1305"
)

// offloadPeer implements [device.OffloadPeer]. The cleanup of the Go value is
// the only caller of tsfp_peer_free, and every method keeps the value alive
// until its last use of p. Cleanups run in any order, which the C ABI
// allows (I23).
type offloadPeer struct {
	core   *Core
	p      *C.tsfp_peer
	state  *device.OffloadPeerState // memory of p
	cookie uint64
}

var _ device.OffloadPeer = (*offloadPeer)(nil)

// NewPeer implements [device.Offload].
func (c *Core) NewPeer(pk device.NoisePublicKey, notify func(device.OffloadEvent)) device.OffloadPeer {
	if c.disabled() {
		return nil
	}
	cookie := c.events.addPeer(notify)
	var state *C.tsfp_peer_shared
	p := C.tsfp_peer_new(c.c, bytePtr(pk[:]), C.uint64_t(cookie), &state)
	if p == nil {
		c.events.remove(cookie)
		return nil
	}
	o := &offloadPeer{
		core:   c,
		p:      p,
		state:  (*device.OffloadPeerState)(unsafe.Pointer(state)),
		cookie: cookie,
	}
	runtime.AddCleanup(o, func(p *C.tsfp_peer) { C.tsfp_peer_free(p) }, p)
	return o
}

func (o *offloadPeer) State() *device.OffloadPeerState { return o.state }
func (o *offloadPeer) Now() uint64                     { return bootNow() }

func (o *offloadPeer) NewSession(send, recv *[chacha20poly1305.KeySize]byte, localIndex, remoteIndex uint32, initiator bool) device.OffloadSession {
	var nonce *C.uint64_t
	s := C.tsfp_session_new(o.p, bytePtr(send[:]), bytePtr(recv[:]),
		C.uint32_t(localIndex), C.uint32_t(remoteIndex), cbool(initiator), &nonce)
	runtime.KeepAlive(o)
	if s == nil {
		return nil
	}
	os := &offloadSession{s: s, nonce: (*atomic.Uint64)(unsafe.Pointer(nonce))}
	runtime.AddCleanup(os, func(s *C.tsfp_session) { C.tsfp_session_free(s) }, s)
	return os
}

func (o *offloadPeer) RevokeSessions() {
	C.tsfp_peer_revoke_sessions(o.p)
	runtime.KeepAlive(o)
}

func (o *offloadPeer) learn(dir C.int, gen uint64, pkt []byte) {
	C.tsfp_flow_install(o.p, dir, C.uint64_t(gen), bytePtr(pkt), C.size_t(len(pkt)))
	runtime.KeepAlive(o)
}

func (o *offloadPeer) LearnOut(gen uint64, pkt []byte) { o.learn(C.TSFP_OUT, gen, pkt) }
func (o *offloadPeer) LearnIn(gen uint64, pkt []byte)  { o.learn(C.TSFP_IN, gen, pkt) }

func (o *offloadPeer) Stop() {
	C.tsfp_peer_stop(o.p) // I9
	o.core.events.remove(o.cookie)
	runtime.KeepAlive(o)
}

// offloadSession implements [device.OffloadSession]. For its lifetime see
// [offloadPeer].
type offloadSession struct {
	s     *C.tsfp_session
	nonce *atomic.Uint64 // memory of s
}

var _ device.OffloadSession = (*offloadSession)(nil)

func (o *offloadSession) Nonce() *atomic.Uint64 { return o.nonce }

func (o *offloadSession) Accept(counter uint64) bool {
	ok := C.tsfp_session_accept(o.s, C.uint64_t(counter)) == 1
	runtime.KeepAlive(o)
	return ok
}

// Activate implements [device.OffloadSession]. Rust refuses if the session was
// revoked or expired in the meantime, and then its packets run through Go.
func (o *offloadSession) Activate() { o.activate() }

func (o *offloadSession) activate() error {
	_, err := result(C.tsfp_session_activate(o.s))
	runtime.KeepAlive(o)
	return err
}

func (o *offloadSession) Revoke() {
	C.tsfp_session_revoke(o.s)
	runtime.KeepAlive(o)
}
