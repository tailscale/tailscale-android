// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! The C ABI of include/tsfp.h. The contract of each function is there; this file only checks pointers
//! and stops panics.
//!
//! Handles are `Arc::into_raw` pointers. Go frees each one once with its `*_free`, and does not use it
//! afterwards. That is the safety condition of every function here.
#![allow(clippy::missing_safety_doc)]

use crate::core::{Core, Shared, Stats};
use crate::io::Addr;
use crate::path::{Path, PathStats};
use crate::session::{Peer, PeerShared, Session};
use crate::sys::{self, Sockaddr};
use libc::{c_int, size_t, EBADF, EINVAL, EIO, EPERM};
use std::os::fd::{IntoRawFd, OwnedFd};
use std::panic::{catch_unwind, AssertUnwindSafe};
use std::ptr::null_mut;
use std::sync::atomic::AtomicU64;
use std::sync::Arc;

/// Runs f. After a panic the core is dead before this returns `failed`, so also a void call has its
/// promised effect: nothing is fast any more (I7, I9, I19).
fn guard<T>(core: &Core, failed: T, f: impl FnOnce() -> T) -> T {
    match catch_unwind(AssertUnwindSafe(f)) {
        Ok(v) => v,
        Err(payload) => {
            std::mem::forget(payload); // its destructor could panic
            let _ = catch_unwind(AssertUnwindSafe(|| core.die()));
            failed
        }
    }
}

/// Nonnegative result or -errno.
fn result(r: sys::Res<usize>) -> c_int {
    match r {
        Ok(n) => n as c_int,
        Err(e) => -e,
    }
}

unsafe fn slice<'a>(p: *const u8, len: usize) -> &'a [u8] {
    if p.is_null() || len == 0 {
        return &[];
    }
    std::slice::from_raw_parts(p, len)
}

// ---- core ----

#[no_mangle]
pub unsafe extern "C" fn tsfp_new(mtu: u32, event_fd: *mut c_int) -> *mut Core {
    if event_fd.is_null() {
        return null_mut();
    }
    match catch_unwind(|| Core::start(mtu as usize)) {
        Ok(Ok((core, events))) => {
            event_fd.write(events.into_raw_fd());
            (core as *const Core).cast_mut()
        }
        _ => null_mut(),
    }
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_stop(c: *mut Core) {
    if let Some(c) = c.as_ref() {
        guard(c, (), || c.stop());
    }
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_shared_ptr(c: *mut Core) -> *mut Shared {
    c.as_ref()
        .map_or(null_mut(), |c| (&raw const c.shared).cast_mut())
}

// ---- policy ----

#[no_mangle]
pub unsafe extern "C" fn tsfp_bump(c: *mut Core) {
    if let Some(c) = c.as_ref() {
        guard(c, (), || c.bump());
    }
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_block(c: *mut Core, bit: u32, on: c_int) {
    if let Some(c) = c.as_ref() {
        guard(c, (), || c.block(bit, on != 0));
    }
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_udp_park(c: *mut Core, on: c_int) {
    if let Some(c) = c.as_ref() {
        guard(c, (), || c.park(on != 0));
    }
}

// ---- fds ----

unsafe fn open(
    c: *mut Core,
    fd: c_int,
    id: *mut u64,
    go_fd: *mut c_int,
    f: impl FnOnce(&Core, OwnedFd) -> sys::Res<(u64, OwnedFd)>,
) -> c_int {
    let Some(c) = c.as_ref().filter(|_| !id.is_null() && !go_fd.is_null()) else {
        return -EINVAL;
    };
    if fd < 0 {
        return -EBADF;
    }
    if let Err(e) = sys::set_nonblock(fd) {
        return -e;
    }
    // The core gets a duplicate. So the caller's fd has one owner on every way out, also after a panic,
    // when nobody knows how far the core got with its own.
    let dup = match sys::dup(fd) {
        Ok(d) => d,
        Err(e) => return -e,
    };
    match guard(c, Err(EIO), || f(c, dup)) {
        Ok((new_id, go)) => {
            drop(sys::adopt(fd));
            id.write(new_id);
            go_fd.write(go.into_raw_fd());
            0
        }
        Err(e) => -e,
    }
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_tun_open(
    c: *mut Core,
    fd: c_int,
    id: *mut u64,
    go_fd: *mut c_int,
) -> c_int {
    open(c, fd, id, go_fd, |c, fd| c.open_tun(fd))
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_tun_start(c: *mut Core, id: u64) -> c_int {
    let Some(c) = c.as_ref() else { return -EINVAL };
    guard(c, -EIO, || result(c.start_tun(id).map(|()| 0)))
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_tun_write(
    c: *mut Core,
    id: u64,
    pkt: *const u8,
    len: size_t,
) -> c_int {
    let Some(c) = c.as_ref() else { return -EINVAL };
    guard(c, -EIO, || result(c.write_tun(id, slice(pkt, len))))
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_tun_release(c: *mut Core, id: u64) -> c_int {
    let Some(c) = c.as_ref() else { return -EINVAL };
    guard(c, -EIO, || {
        c.remove(id, true)
            .map_or_else(|e| -e, |fd| fd.into_raw_fd())
    })
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_udp_open(
    c: *mut Core,
    fd: c_int,
    family: c_int,
    id: *mut u64,
    go_fd: *mut c_int,
) -> c_int {
    if family != 4 && family != 6 {
        return -EINVAL;
    }
    open(c, fd, id, go_fd, |c, fd| c.open_udp(fd, family as u8))
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_udp_send(
    c: *mut Core,
    id: u64,
    buf: *const u8,
    len: size_t,
    to: *const Addr,
) -> c_int {
    let (Some(c), Some(to)) = (c.as_ref(), to.as_ref()) else {
        return -EINVAL;
    };
    guard(c, -EIO, || result(c.send_udp(id, slice(buf, len), to)))
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_fd_close(c: *mut Core, id: u64) -> c_int {
    let Some(c) = c.as_ref() else { return -EINVAL };
    guard(c, -EIO, || {
        result(c.remove(id, false).map(|_closed_here| 0))
    })
}

// ---- peers and sessions ----

/// Leaks one reference as the handle.
fn handle<T>(a: Option<Arc<T>>) -> *mut T {
    a.map_or(null_mut(), |a| Arc::into_raw(a).cast_mut())
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_peer_new(
    c: *mut Core,
    key: *const [u8; 32],
    cookie: u64,
    shared: *mut *mut PeerShared,
) -> *mut Peer {
    let (Some(c), Some(key)) = (c.as_ref(), key.as_ref()) else {
        return null_mut();
    };
    if shared.is_null() {
        return null_mut();
    }
    let peer = guard(c, None, || {
        let peer = Peer::new(c, *key, cookie);
        peer.register().then_some(peer)
    });
    if let Some(p) = &peer {
        shared.write((&raw const *p.shared).cast_mut());
    }
    handle(peer)
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_peer_stop(p: *mut Peer) {
    if let Some(p) = p.as_ref() {
        guard(p.core, (), || p.stop());
    }
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_peer_revoke_sessions(p: *mut Peer) {
    if let Some(p) = p.as_ref() {
        guard(p.core, (), || p.revoke_sessions());
    }
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_peer_free(p: *mut Peer) {
    if !p.is_null() {
        let p = Arc::from_raw(p);
        guard(p.core, (), || p.stop());
    }
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_session_new(
    p: *mut Peer,
    send_key: *const [u8; 32],
    recv_key: *const [u8; 32],
    local_index: u32,
    remote_index: u32,
    is_initiator: c_int,
    nonce: *mut *mut AtomicU64,
) -> *mut Session {
    let (Some(send), Some(recv)) = (send_key.as_ref(), recv_key.as_ref()) else {
        return null_mut();
    };
    if p.is_null() || nonce.is_null() {
        return null_mut();
    }
    // One more reference for the session, next to the one of the handle.
    Arc::increment_strong_count(p);
    let peer = Arc::from_raw(p);
    let initiator = is_initiator != 0;
    let s = guard(peer.core, None, || {
        Session::create(&peer, send, recv, local_index, remote_index, initiator)
    });
    if let Some(s) = &s {
        nonce.write((&raw const *s.nonce).cast_mut());
    }
    handle(s)
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_session_activate(s: *mut Session) -> c_int {
    let Some(s) = s.as_ref() else { return -EINVAL };
    guard(s.core, -EIO, || if s.activate() { 0 } else { -EPERM })
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_session_revoke(s: *mut Session) {
    if let Some(s) = s.as_ref() {
        guard(s.core, (), || s.revoke());
    }
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_session_accept(s: *mut Session, counter: u64) -> c_int {
    let Some(s) = s.as_ref() else { return 0 };
    guard(s.core, 0, || c_int::from(s.accept(counter)))
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_session_free(s: *mut Session) {
    if !s.is_null() {
        let s = Arc::from_raw(s);
        guard(s.core, (), || s.revoke());
    }
}

// ---- flows ----

#[no_mangle]
pub unsafe extern "C" fn tsfp_flow_install(
    p: *mut Peer,
    dir: c_int,
    gen: u64,
    pkt: *const u8,
    len: size_t,
) -> c_int {
    let Some(p) = p.as_ref() else { return 0 };
    let inbound = match dir {
        0 => false,
        1 => true,
        _ => return 0,
    };
    guard(p.core, 0, || {
        c_int::from(p.core.install_flow(p, inbound, gen, slice(pkt, len)))
    })
}

// ---- paths ----

#[no_mangle]
pub unsafe extern "C" fn tsfp_path_open(
    c: *mut Core,
    key: *const [u8; 32],
    cookie: u64,
) -> *mut Path {
    let (Some(c), Some(key)) = (c.as_ref(), key.as_ref()) else {
        return null_mut();
    };
    handle(guard(c, None, || Path::open(c, *key, cookie)))
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_path_set(p: *mut Path, addr: *const Addr, token: u32, valid_ns: u64) {
    let Some(p) = p.as_ref() else { return };
    // An address of an unknown family is a withdrawal, like NULL.
    let to = addr.as_ref().filter(|_| valid_ns != 0);
    let to = to.and_then(|a| Some((*a, Sockaddr::new(a)?, valid_ns)));
    guard(p.core, (), || p.set(to, token));
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_path_get_stats(p: *mut Path, out: *mut PathStats) {
    if let (Some(p), false) = (p.as_ref(), out.is_null()) {
        out.write(p.stats());
    }
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_path_close(p: *mut Path) {
    if let Some(p) = p.as_ref() {
        guard(p.core, (), || p.close());
    }
}

#[no_mangle]
pub unsafe extern "C" fn tsfp_path_free(p: *mut Path) {
    if !p.is_null() {
        let p = Arc::from_raw(p);
        guard(p.core, (), || p.close());
    }
}

// ---- metrics ----

#[no_mangle]
pub unsafe extern "C" fn tsfp_get_stats(c: *mut Core, out: *mut Stats) {
    if let (Some(c), false) = (c.as_ref(), out.is_null()) {
        out.write(guard(c, Stats::default(), || c.stats()));
    }
}
