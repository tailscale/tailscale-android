// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! Plays Go, the apps behind the TUN and the remote peer. Everything goes through the C ABI.
//! The TUN is one end of a SEQPACKET pair: one message is one packet, as on a real TUN.
#![allow(dead_code, unused_imports)]

#[path = "../../src/testutil.rs"]
pub mod testutil;

use ring::aead::{Aad, LessSafeKey, Nonce, UnboundKey, CHACHA20_POLY1305};
use std::net::{SocketAddr, UdpSocket};
use std::os::fd::{AsRawFd, FromRawFd, IntoRawFd, OwnedFd};
use std::ptr::null;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering::*};
use std::time::Duration;
pub use testutil::{ipv4_udp, Rng};
pub use tsfp::core::{Core, Shared, Stats};
pub use tsfp::ffi::*;
pub use tsfp::io::Addr;
pub use tsfp::path::{Path, PathStats};
pub use tsfp::session::{Peer, PeerShared, Session};

pub const OUT: i32 = 0;
pub const IN: i32 = 1;
pub const SEC: u64 = 1_000_000_000;
pub const REJECT: u64 = tsfp::session::REJECT;

// ---- fds ----

pub fn pair() -> (OwnedFd, OwnedFd) {
    tsfp::sys::seqpacket_pair().unwrap()
}

/// Reads one message, waiting at most `ms`. None: nothing came. Some(empty): EOF.
pub fn read_within(fd: &impl AsRawFd, ms: i32) -> Option<Vec<u8>> {
    let mut b = vec![0; 65536];
    loop {
        let n = unsafe {
            libc::recv(
                fd.as_raw_fd(),
                b.as_mut_ptr().cast(),
                b.len(),
                libc::MSG_DONTWAIT,
            )
        };
        if n >= 0 {
            b.truncate(n as usize);
            return Some(b);
        }
        let mut p = libc::pollfd {
            fd: fd.as_raw_fd(),
            events: libc::POLLIN,
            revents: 0,
        };
        if unsafe { libc::poll(&mut p, 1, ms) } <= 0 {
            return None;
        }
    }
}

#[track_caller]
pub fn read(fd: &impl AsRawFd) -> Vec<u8> {
    read_within(fd, 5000).expect("no message within 5 s")
}

pub fn try_write(fd: &impl AsRawFd, b: &[u8]) -> bool {
    let flags = libc::MSG_DONTWAIT | libc::MSG_NOSIGNAL;
    let n = unsafe { libc::send(fd.as_raw_fd(), b.as_ptr().cast(), b.len(), flags) };
    n == b.len() as isize
}

/// Waits for room, at most 5 s: under load the packet thread may not run for a while.
#[track_caller]
pub fn write(fd: &impl AsRawFd, b: &[u8]) {
    for _ in 0..5000 {
        if try_write(fd, b) {
            return;
        }
        std::thread::sleep(Duration::from_millis(1));
    }
    panic!("no room within 5 s");
}

pub fn addr(a: SocketAddr) -> Addr {
    let mut r = Addr {
        family: 4,
        zero: 0,
        port: a.port(),
        scope: 0,
        addr: [0; 16],
    };
    match a {
        SocketAddr::V4(a) => r.addr[..4].copy_from_slice(&a.ip().octets()),
        SocketAddr::V6(a) => {
            r.family = 6;
            r.scope = a.scope_id();
            r.addr = a.ip().octets();
        }
    }
    r
}

// ---- WireGuard messages ----

fn crypt(key: u8, counter: u64) -> (LessSafeKey, Nonce) {
    let k = UnboundKey::new(&CHACHA20_POLY1305, &[key; 32]).unwrap();
    let mut n = [0; 12];
    n[4..].copy_from_slice(&counter.to_le_bytes());
    (LessSafeKey::new(k), Nonce::assume_unique_for_key(n))
}

pub fn seal(key: u8, index: u32, counter: u64, plain: &[u8]) -> Vec<u8> {
    let mut body = plain.to_vec();
    body.resize(plain.len().next_multiple_of(16), 0);
    let (k, n) = crypt(key, counter);
    k.seal_in_place_append_tag(n, Aad::empty(), &mut body)
        .unwrap();
    let mut m = vec![4, 0, 0, 0];
    m.extend(index.to_le_bytes());
    m.extend(counter.to_le_bytes());
    m.extend(body);
    m
}

/// Returns receiver index, counter and plaintext with padding.
pub fn open(key: u8, m: &[u8]) -> (u32, u64, Vec<u8>) {
    assert_eq!(m[..4], [4, 0, 0, 0]);
    let index = u32::from_le_bytes(m[4..8].try_into().unwrap());
    let counter = u64::from_le_bytes(m[8..16].try_into().unwrap());
    let (k, n) = crypt(key, counter);
    let mut b = m[16..].to_vec();
    let plain = k.open_in_place(n, Aad::empty(), &mut b).unwrap().to_vec();
    (index, counter, plain)
}

// ---- handles ----

/// A pointer that the storm tests share between threads.
pub struct H<T>(pub *mut T);
unsafe impl<T> Send for H<T> {}
unsafe impl<T> Sync for H<T> {}
impl<T> Clone for H<T> {
    fn clone(&self) -> Self {
        *self
    }
}
impl<T> Copy for H<T> {}

impl H<Core> {
    pub fn new() -> (Self, OwnedFd) {
        let mut ev = -1;
        let c = unsafe { tsfp_new(1280, &mut ev) };
        assert!(!c.is_null());
        (H(c), unsafe { OwnedFd::from_raw_fd(ev) })
    }
    pub fn shared(&self) -> &Shared {
        unsafe { &*tsfp_shared_ptr(self.0) }
    }
    pub fn gen(&self) -> u64 {
        self.shared().gen.load(SeqCst)
    }
    pub fn stats(&self) -> Stats {
        let mut s = Stats::default();
        unsafe { tsfp_get_stats(self.0, &mut s) };
        s
    }
    pub fn bump(&self) {
        unsafe { tsfp_bump(self.0) }
    }
    pub fn block(&self, bit: u32, on: bool) {
        unsafe { tsfp_block(self.0, bit, on.into()) }
    }
    pub fn park(&self, on: bool) {
        unsafe { tsfp_udp_park(self.0, on.into()) }
    }
    pub fn stop(&self) {
        unsafe { tsfp_stop(self.0) }
    }

    /// Registers a TUN: returns the apps' end, the id and Go's end.
    pub fn tun(&self) -> (OwnedFd, u64, OwnedFd) {
        let (apps, tun) = pair();
        let (mut id, mut go) = (0, -1);
        let r = unsafe { tsfp_tun_open(self.0, tun.into_raw_fd(), &mut id, &mut go) };
        assert_eq!(r, 0);
        (apps, id, unsafe { OwnedFd::from_raw_fd(go) })
    }
    pub fn tun_start(&self, id: u64) -> i32 {
        unsafe { tsfp_tun_start(self.0, id) }
    }
    pub fn tun_write(&self, id: u64, b: &[u8]) -> i32 {
        unsafe { tsfp_tun_write(self.0, id, b.as_ptr(), b.len()) }
    }
    /// Hands a socket over.
    pub fn udp(&self, s: UdpSocket) -> (u64, OwnedFd) {
        let family = if s.local_addr().unwrap().is_ipv4() {
            4
        } else {
            6
        };
        let (mut id, mut go) = (0, -1);
        let r = unsafe { tsfp_udp_open(self.0, s.into_raw_fd(), family, &mut id, &mut go) };
        assert_eq!(r, 0);
        (id, unsafe { OwnedFd::from_raw_fd(go) })
    }
    pub fn udp_send(&self, id: u64, b: &[u8], to: SocketAddr) -> i32 {
        unsafe { tsfp_udp_send(self.0, id, b.as_ptr(), b.len(), &addr(to)) }
    }
    pub fn close(&self, id: u64) -> i32 {
        unsafe { tsfp_fd_close(self.0, id) }
    }

    pub fn peer(&self, key: u8, cookie: u64) -> (H<Peer>, &'static PeerShared) {
        let mut sh = std::ptr::null_mut();
        let p = unsafe { tsfp_peer_new(self.0, &[key; 32], cookie, &mut sh) };
        assert!(!p.is_null());
        (H(p), unsafe { &*sh })
    }
    pub fn path(&self, key: u8, cookie: u64) -> H<Path> {
        let p = unsafe { tsfp_path_open(self.0, &[key; 32], cookie) };
        assert!(!p.is_null());
        H(p)
    }

    #[cfg(feature = "fault")]
    pub fn advance(&self, ns: u64) {
        unsafe { tsfp::fault::tsfp_fault_clock(self.0, ns) }
    }
    #[cfg(feature = "fault")]
    pub fn panic_at(&self, points: u32) {
        unsafe { tsfp::fault::tsfp_fault_panic(self.0, points) }
    }
    #[cfg(feature = "fault")]
    pub fn fail_sends(&self, errno: i32, count: u32) {
        unsafe { tsfp::fault::tsfp_fault_send(self.0, errno, count) }
    }
}

impl H<Peer> {
    /// Keys are 32 equal bytes. Returns NULL as a null handle.
    pub fn session(
        &self,
        send: u8,
        recv: u8,
        local: u32,
        remote: u32,
        init: bool,
    ) -> (H<Session>, *mut AtomicU64) {
        let mut nonce = std::ptr::null_mut();
        let i = init.into();
        let s = unsafe {
            tsfp_session_new(
                self.0,
                &[send; 32],
                &[recv; 32],
                local,
                remote,
                i,
                &mut nonce,
            )
        };
        (H(s), nonce)
    }
    pub fn install(&self, dir: i32, gen: u64, p: &[u8]) -> bool {
        unsafe { tsfp_flow_install(self.0, dir, gen, p.as_ptr(), p.len()) == 1 }
    }
    pub fn stop(&self) {
        unsafe { tsfp_peer_stop(self.0) }
    }
}

impl H<Session> {
    pub fn activate(&self) -> i32 {
        unsafe { tsfp_session_activate(self.0) }
    }
    pub fn accept(&self, counter: u64) -> bool {
        unsafe { tsfp_session_accept(self.0, counter) == 1 }
    }
    pub fn revoke(&self) {
        unsafe { tsfp_session_revoke(self.0) }
    }
}

impl H<Path> {
    pub fn set(&self, to: SocketAddr, token: u32, valid_ns: u64) {
        unsafe { tsfp_path_set(self.0, &addr(to), token, valid_ns) }
    }
    pub fn withdraw(&self) {
        unsafe { tsfp_path_set(self.0, null(), 0, 0) }
    }
    pub fn close(&self) {
        unsafe { tsfp_path_close(self.0) }
    }
    pub fn stats(&self) -> PathStats {
        let mut s = std::mem::MaybeUninit::uninit();
        unsafe {
            tsfp_path_get_stats(self.0, s.as_mut_ptr());
            s.assume_init()
        }
    }
}

// ---- a complete node ----

/// Keys: the node sends with TX_KEY and receives with RX_KEY.
pub const TX_KEY: u8 = 0x11;
pub const RX_KEY: u8 = 0x22;
pub const PEER_KEY: u8 = 0x33;
pub const LOCAL: u32 = 0x0a0b_0c0d;
pub const REMOTE: u32 = 0x0102_0304;
pub const PEER_COOKIE: u64 = 0x7000_0000_0000_0001;
pub const PATH_COOKIE: u64 = 0x7000_0000_0000_0002;

/// An unblocked core with TUN, UDP socket, one peer with an active session, and an open path to `net`.
pub struct Node {
    pub core: H<Core>,
    pub events: OwnedFd,
    pub tun: OwnedFd,
    pub tun_id: u64,
    pub tun_go: OwnedFd,
    pub udp_id: u64,
    pub udp_go: OwnedFd,
    pub at: SocketAddr,
    pub net: UdpSocket,
    pub peer: H<Peer>,
    pub shared: &'static PeerShared,
    pub session: H<Session>,
    pub nonce: &'static AtomicU64,
    pub path: H<Path>,
}

impl Node {
    pub fn new() -> Self {
        Self::on("127.0.0.1:0")
    }

    pub fn on(local: &str) -> Self {
        let (core, events) = H::new();
        assert_eq!(core.gen(), 0);
        core.block(1, false);
        let (tun, tun_id, tun_go) = core.tun();
        assert_eq!(core.tun_start(tun_id), 0);
        let sock = UdpSocket::bind(local).unwrap();
        let at = sock.local_addr().unwrap();
        let (udp_id, udp_go) = core.udp(sock);
        let net = UdpSocket::bind(local).unwrap();
        net.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
        let (peer, shared) = core.peer(PEER_KEY, PEER_COOKIE);
        let (session, nonce) = peer.session(TX_KEY, RX_KEY, LOCAL, REMOTE, true);
        assert_eq!(session.activate(), 0);
        let path = core.path(PEER_KEY, PATH_COOKIE);
        let node = Node {
            core,
            events,
            tun,
            tun_id,
            tun_go,
            udp_id,
            udp_go,
            at,
            net,
            peer,
            shared,
            session,
            nonce: unsafe { &*nonce },
            path,
        };
        node.publish();
        node
    }

    pub fn publish(&self) {
        self.path.set(self.net.local_addr().unwrap(), 1, 3600 * SEC);
    }

    /// The source address of the remote becomes known. Uses up one counter.
    pub fn learn_source(&self, counter: u64) {
        self.send(&seal(RX_KEY, LOCAL, counter, b""));
        assert_eq!(self.go_udp().len(), 32);
        assert!(self.session.accept(counter));
    }

    /// Installs both directions of the default flow.
    pub fn learn(&self) {
        let g = self.core.gen();
        assert!(self.peer.install(OUT, g, &out(0)));
        assert!(self.peer.install(IN, g, &inp(0)));
    }

    pub fn send(&self, m: &[u8]) {
        assert_eq!(self.net.send_to(m, self.at).unwrap(), m.len());
    }

    /// The next message on the network.
    #[track_caller]
    pub fn on_net(&self) -> Vec<u8> {
        read(&self.net)
    }

    /// The next datagram that Go gets, without the address.
    #[track_caller]
    pub fn go_udp(&self) -> Vec<u8> {
        let f = read(&self.udp_go);
        assert_eq!(f[..24], addr(self.net.local_addr().unwrap()).to_bytes());
        f[24..].to_vec()
    }

    /// Waits until the thread has handled everything written to the TUN and the socket so far.
    /// `seen` gets what Go received before.
    #[track_caller]
    pub fn sync(&self) -> (Vec<Vec<u8>>, Vec<Vec<u8>>) {
        static N: AtomicU64 = AtomicU64::new(0);
        let mark = format!("sync marker {}", N.fetch_add(1, SeqCst)).into_bytes();
        self.sync_with(&mark)
    }

    #[track_caller]
    fn sync_with(&self, mark: &[u8]) -> (Vec<Vec<u8>>, Vec<Vec<u8>>) {
        write(&self.tun, mark);
        self.send(mark);
        let (mut tun, mut udp) = (vec![], vec![]);
        loop {
            let p = read(&self.tun_go);
            if p == mark {
                break;
            }
            tun.push(p);
        }
        loop {
            let p = read(&self.udp_go);
            if &p[24..] == mark {
                break;
            }
            udp.push(p[24..].to_vec());
        }
        // The marker overtakes packets that are sealed in the same pass. Those are sent before the
        // thread releases the state lock, so take it once.
        self.core.stats();
        (tun, udp)
    }

    #[track_caller]
    pub fn assert_quiet(&self) {
        let (tun, udp) = self.sync();
        assert!(tun.is_empty() && udp.is_empty(), "Go got {tun:?} {udp:?}");
        assert_eq!(read_within(&self.net, 0), None, "network");
        assert_eq!(read_within(&self.tun, 0), None, "TUN");
    }

    pub fn event(&self, ms: i32) -> Option<(u16, u16, u32, u64)> {
        let b = read_within(&self.events, ms).filter(|b| !b.is_empty())?;
        assert_eq!(b.len(), 16);
        Some((
            u16::from_ne_bytes([b[0], b[1]]),
            u16::from_ne_bytes([b[2], b[3]]),
            u32::from_ne_bytes(b[4..8].try_into().unwrap()),
            u64::from_ne_bytes(b[8..].try_into().unwrap()),
        ))
    }
}

impl Drop for Node {
    fn drop(&mut self) {
        // The core itself is never freed.
        unsafe {
            tsfp_stop(self.core.0);
            tsfp_fd_close(self.core.0, self.tun_id);
            tsfp_fd_close(self.core.0, self.udp_id);
        }
    }
}

const HERE: [u8; 4] = [100, 64, 0, 1];
const THERE: [u8; 4] = [100, 64, 0, 2];

/// A packet of the default flow, from the apps or from the remote. The payload carries `n`.
pub fn out(n: u64) -> Vec<u8> {
    ipv4_udp(HERE, THERE, 5000, 6000, &n.to_be_bytes())
}
pub fn inp(n: u64) -> Vec<u8> {
    ipv4_udp(THERE, HERE, 6000, 5000, &n.to_be_bytes())
}
/// The number in a packet or in a padded plaintext.
pub fn number(p: &[u8]) -> u64 {
    u64::from_be_bytes(p[28..36].try_into().unwrap())
}

pub fn wait_until(what: &str, mut f: impl FnMut() -> bool) {
    for _ in 0..5000 {
        if f() {
            return;
        }
        std::thread::sleep(Duration::from_millis(1));
    }
    panic!("timeout: {what}");
}

/// Sets the flag when dropped, so that a failed assertion also ends the other threads of a scope.
pub struct SetOnDrop<'a>(pub &'a AtomicBool);
impl Drop for SetOnDrop<'_> {
    fn drop(&mut self) {
        self.0.store(true, SeqCst);
    }
}
