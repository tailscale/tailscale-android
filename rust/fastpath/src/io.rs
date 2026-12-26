// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! Fd slots, epoll loop, batches and forwarding to Go.

use crate::core::{lk, Core, State, Stats, FAULT_OPEN, FAULT_THREAD};
use crate::flow::{self, Class, Hit, Table};
use crate::session::{take_nonce, Event, Peer, HDR, REJECT_AGE, TAG};
use crate::sys::{self, Res, RxBatch, Sockaddr, MAX_FRAME, NO_EVENT, SEND_MAX};
use libc::{
    EAGAIN, EBADF, EINVAL, EMSGSIZE, ENOBUFS, EPOLLERR, EPOLLHUP, EPOLLIN, EPOLLOUT, ESHUTDOWN,
};
use std::os::fd::OwnedFd;
use std::sync::atomic::{AtomicBool, Ordering::*};
use std::sync::{Arc, RwLock, RwLockReadGuard, RwLockWriteGuard};

/// `tsfp_addr`: also the header of forwarded UDP frames.
#[repr(C)]
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub struct Addr {
    pub family: u8,
    pub zero: u8,
    pub port: u16,
    pub scope: u32,
    pub addr: [u8; 16],
}

pub const ADDR_LEN: usize = size_of::<Addr>();
const _: () = assert!(ADDR_LEN == 24);

impl Addr {
    pub fn to_bytes(self) -> [u8; ADDR_LEN] {
        let mut b = [0; ADDR_LEN];
        b[0] = self.family;
        b[2..4].copy_from_slice(&self.port.to_ne_bytes());
        b[4..8].copy_from_slice(&self.scope.to_ne_bytes());
        b[8..].copy_from_slice(&self.addr);
        b
    }
}

/// Packets per fd before the lock is released for others.
const BATCH: usize = 32;
/// wireguard-go's MaxContentSize on Android.
const MAX_CONTENT: usize = 2160;
/// Receive errors in a row after which a socket is given up.
const MAX_ERRORS: u32 = 16;
/// Asked for on Rust's end of the pairs; the kernel grants less.
pub const PAIR_SNDBUF: libc::c_int = 1 << 20;
/// Datagrams that unparking throws away per socket.
const MAX_DISCARD: usize = 4096;

const IN: u32 = EPOLLIN as u32;
const OUT: u32 = EPOLLOUT as u32;
const BROKEN: u32 = (EPOLLERR | EPOLLHUP) as u32;

// ---- slots ----

pub const SLOTS: usize = 3;
pub const TUN: usize = 0;

/// The slot kind of a UDP socket.
fn udp_kind(family: u8) -> usize {
    if family == 4 {
        1
    } else {
        2
    }
}

/// An fd that Rust owns, and the pair that carries what Go must handle.
pub struct Slot {
    id: u64,
    /// Index into `State::slots`.
    kind: usize,
    started: AtomicBool,
    /// None after the close. Every use of the fds holds this lock for reading, so a close waits for it
    /// and the number cannot be reused under anybody (I11).
    io: RwLock<Option<SlotIo>>,
}

struct SlotIo {
    fd: OwnedFd,
    /// Rust's end; it only writes.
    pair: OwnedFd,
    /// Data is dropped while more than this is unread in the pair.
    data_limit: usize,
}

impl Slot {
    fn read(&self) -> RwLockReadGuard<'_, Option<SlotIo>> {
        self.io.read().unwrap_or_else(|e| e.into_inner())
    }

    fn write(&self) -> RwLockWriteGuard<'_, Option<SlotIo>> {
        self.io.write().unwrap_or_else(|e| e.into_inner())
    }
}

/// A current slot, in the state.
pub struct Attached {
    slot: Arc<Slot>,
    /// What epoll reports for it now; 0 = not in the set.
    events: u32,
    errors: u32,
    /// The errno if the fd is broken. Go has seen EOF and will close it.
    pub failed: Option<i32>,
}

/// Sealed packets that are not sent yet. Nonces are already spent on them, so they are sent as they
/// are or not at all.
pub struct TxBatch {
    bufs: Box<[[u8; HDR + MAX_FRAME + 8]; SEND_MAX]>,
    packets: Vec<Sealed>,
    /// Nothing may be sent at or after this time: the earliest end of a path or session (I2, I10).
    not_after: u64,
}

struct Sealed {
    buf: usize,
    len: usize,
    kind: usize,
    to: Sockaddr,
    key: [u8; 32],
}

impl Default for TxBatch {
    fn default() -> Self {
        TxBatch {
            bufs: Box::new([[0; _]; _]),
            packets: Vec::with_capacity(SEND_MAX),
            not_after: u64::MAX,
        }
    }
}

impl TxBatch {
    pub fn clear(&mut self) {
        self.packets.clear();
        self.not_after = u64::MAX;
    }

    fn waits_for(&self, kind: usize) -> bool {
        self.packets.iter().any(|p| p.kind == kind)
    }

    /// Whether the packet of `n` bytes in this buffer is the last one of its connection.
    fn closes(&self, buf: usize, n: usize) -> bool {
        flow::classify(&self.bufs[buf][HDR..HDR + n]).is_some_and(|c| c.closes())
    }

    fn take_first(&mut self, kind: usize) -> Option<Sealed> {
        let i = self.packets.iter().position(|p| p.kind == kind)?;
        Some(self.packets.remove(i))
    }
}

// ---- events for Go ----

pub const EV_ARM_HANDSHAKE: Event = 1;
pub const EV_ARM_KEEPALIVE: Event = 2;
pub const EV_REKEY_TX: Event = 3;
pub const EV_REKEY_RX: Event = 4;
const EV_SEND_ERROR: Event = 5;

fn send_event(
    to: &Option<OwnedFd>,
    stats: &mut Stats,
    kind: Event,
    err: i32,
    token: u32,
    cookie: u64,
) -> bool {
    let mut b = [0; 16];
    b[..2].copy_from_slice(&kind.to_ne_bytes());
    b[2..4].copy_from_slice(&(err as u16).to_ne_bytes());
    b[4..8].copy_from_slice(&token.to_ne_bytes());
    b[8..].copy_from_slice(&cookie.to_ne_bytes());
    let sent = to.as_ref().is_some_and(|fd| sys::send(fd, &b).is_ok());
    if !sent {
        stats.events_lost += 1;
    }
    sent
}

fn peer_events(to: &Option<OwnedFd>, stats: &mut Stats, peer: &Peer, events: [Option<Event>; 2]) {
    for kind in events.into_iter().flatten() {
        if send_event(to, stats, kind, 0, 0, peer.cookie) {
            continue;
        }
        // Go will not arm the timer, so the next packet must try again. `since` comes last:
        // whoever finds it 0 arms, and must not find `armed` still set.
        let sh = &peer.shared;
        let (since, armed) = match kind {
            EV_ARM_HANDSHAKE => (&sh.tx_unanswered_since, &sh.hs_armed),
            EV_ARM_KEEPALIVE => (&sh.rx_unacked_since, &sh.ka_armed),
            _ => continue,
        };
        armed.store(0, SeqCst);
        since.store(0, SeqCst);
    }
}

// ---- classification ----

fn is_data(d: &[u8]) -> bool {
    d.len() >= 32 && d[..4] == [4, 0, 0, 0]
}

/// Data inside a peer relay (Geneve) header. It is not opened here, only dropped first (I15).
fn is_relayed_data(d: &[u8]) -> bool {
    d.len() >= 40
        && d[0] & 0xc0 == 0
        && d[1] & 0x3f == 0
        && d[7] == 0
        && d[2..4] == [0x7a, 0x12]
        && d[8..12] == [4, 0, 0, 0]
}

/// Cuts the padding off a decrypted packet like wireguard-go does. None: invalid.
fn trim(p: &[u8]) -> Option<&[u8]> {
    let be16 = |i: usize| usize::from(u16::from_be_bytes([p[i], p[i + 1]]));
    let len = match p[0] >> 4 {
        4 if p.len() >= 20 => be16(2),
        6 if p.len() >= 40 => 40 + be16(4),
        _ => return None,
    };
    p.get(..len)
}

/// Why a packet is not fast.
enum Slow {
    Blocked,
    Ineligible,
    NoFlow,
    Renew,
    NoSession,
    NoPath,
    NewSource,
}

impl Stats {
    fn count_slow(&mut self, why: Slow) {
        *match why {
            Slow::Blocked => &mut self.slow_blocked,
            Slow::Ineligible => &mut self.slow_ineligible,
            Slow::NoFlow => &mut self.slow_no_flow,
            Slow::Renew => &mut self.slow_renew,
            Slow::NoSession => &mut self.slow_no_session,
            Slow::NoPath => &mut self.slow_no_path,
            Slow::NewSource => &mut self.slow_new_source,
        } += 1;
    }
}

fn fast_flow(t: &mut Table, owner: u64, c: &Class, now: u64, to_go: u64) -> Result<u64, Slow> {
    if c.is_for_go() {
        return Err(Slow::Ineligible);
    }
    if c.closes() && !t.in_line(owner, c.key, now) {
        return Err(Slow::NoFlow);
    }
    match t.hit(owner, c.key, now, to_go) {
        Hit::Fast(peer) => Ok(peer),
        Hit::Renew => Err(Slow::Renew),
        Hit::Miss => Err(Slow::NoFlow),
    }
}

/// What happened to a data message.
enum Rx {
    /// Go gets the untouched ciphertext, and its counter is not marked (I3, I14).
    Forward(Slow),
    /// Go gets it as well, and then knows the source address for this session.
    Learn(u64),
    /// Finished here: true if it was a data packet for the TUN.
    Done(bool),
}

/// The thread's own buffers.
struct Buffers {
    rx: RxBatch,
    plain: Box<[u8; MAX_FRAME]>,
}

impl Core {
    // ---- the thread ----

    pub fn run(&self) {
        sys::block_signals();
        self.lock_state().cpu_clock = sys::thread_cpu_clock();
        let mut bufs = Buffers {
            rx: RxBatch::new(BATCH),
            plain: Box::new([0; _]),
        };
        let mut evs = [NO_EVENT; SLOTS + 1];
        loop {
            // The only place where this thread waits (I12, I17).
            let n = match sys::epoll_wait(&self.epoll, &mut evs) {
                Ok(n) => n,
                Err(e) => panic!("epoll_wait: errno {e}"),
            };
            for (i, ev) in evs[..n].iter().enumerate() {
                let (id, events) = (ev.u64, ev.events);
                let mut st = self.lock_state();
                st.stats.wakeups += u64::from(i == 0);
                if !st.alive() {
                    return;
                }
                self.fault(FAULT_THREAD);
                self.ready(&mut st, id, events, &mut bufs);
            }
        }
    }

    /// Handles one epoll event. Events of a slot that is gone are ignored.
    fn ready(&self, st: &mut State, id: u64, events: u32, bufs: &mut Buffers) {
        let current = |a: &Option<Attached>| a.as_ref().is_some_and(|a| a.slot.id == id);
        let Some(kind) = st.slots.iter().position(current) else {
            return;
        };
        let now = self.now();
        // The state may have changed since epoll_wait returned.
        let events = events & (st.slots[kind].as_ref().map_or(0, |a| a.events) | BROKEN);
        if events & OUT != 0 {
            if now < st.tx.not_after {
                self.flush(st, now);
            } else {
                self.clear_pending(st);
            }
        }
        if events & (IN | BROKEN) != 0
            && st.slots[kind].as_ref().is_some_and(|a| a.events & IN != 0)
        {
            if kind == TUN {
                self.drain_tun(st, events, now);
            } else {
                self.drain_udp(st, kind, events, now, bufs);
            }
        }
        self.update_poll(st);
    }

    // ---- TUN to network ----

    fn drain_tun(&self, st: &mut State, events: u32, now: u64) {
        let Some(slot) = st.slots[TUN].as_ref().map(|a| a.slot.clone()) else {
            return;
        };
        let io = slot.read();
        let Some(io) = &*io else { return };
        let (mut fast, mut full) = (false, false);
        for _ in 0..BATCH {
            // Reading starts only when no packet is left over, so the buffers are used in order.
            let i = st.tx.packets.len();
            let n = match sys::read(&io.fd, &mut st.tx.bufs[i][HDR..]) {
                Err(EAGAIN) if events & BROKEN == 0 => break,
                Ok(0) | Err(_) => {
                    self.fail(st, TUN, libc::EIO);
                    break;
                }
                Ok(n) => n,
            };
            if n > MAX_FRAME {
                st.stats.drop_oversize += 1;
                continue;
            }
            match self.seal(st, n, now) {
                Ok(()) => fast = true,
                Err(why) => {
                    st.stats.count_slow(why);
                    // A FIN overtakes nothing, so what is in the batch leaves first.
                    if !st.tx.packets.is_empty() && st.tx.closes(i, n) {
                        self.flush(st, now);
                        full = !st.tx.packets.is_empty();
                        if full {
                            st.stats.drop_pipe_data += 1; // the client sends it again
                            break;
                        }
                    }
                    // The buffer still holds exactly what was read (I14).
                    match sys::send(&io.pair, &st.tx.bufs[i][HDR..HDR + n]) {
                        Ok(_) => st.stats.tun_to_go += 1,
                        Err(_) => st.stats.drop_pipe_data += 1,
                    }
                }
            }
            if st.tx.packets.len() == SEND_MAX {
                self.flush(st, now);
                full = !st.tx.packets.is_empty();
                if full {
                    break;
                }
            }
        }
        if fast {
            self.shared.last_fast_ns.store(now, Relaxed);
            if !full {
                self.flush(st, now);
            }
        }
    }

    /// Encrypts the packet of `n` bytes in the next free buffer and adds it to the batch. The buffer is
    /// unchanged if the packet has to go to Go.
    fn seal(&self, st: &mut State, n: usize, now: u64) -> Result<(), Slow> {
        let buf = &st.tx.bufs[st.tx.packets.len()];
        let key = Some(&buf[HDR..HDR + n]).filter(|p| p.len() <= MAX_CONTENT);
        let class = key.and_then(flow::classify);
        let sealed = match &class {
            _ if !st.offload() => Err(Slow::Blocked), // I16
            Some(c) => self.seal_class(st, n, c, now),
            None => Err(Slow::Ineligible),
        };
        if let (Err(_), Some(c)) = (&sealed, &class) {
            st.flows_out.note_slow_out(c, now);
        }
        sealed
    }

    fn seal_class(&self, st: &mut State, n: usize, class: &Class, now: u64) -> Result<(), Slow> {
        let to_go = st.to_go();
        let i = st.tx.packets.len();
        let buf = &mut st.tx.bufs[i];
        let id = fast_flow(&mut st.flows_out, 0, class, now, to_go)?; // I6
        let peer = st.peers.get_mut(&id).ok_or(Slow::NoSession)?;
        if peer.peer.shared.tx_hold.load(Acquire) != 0 {
            return Err(Slow::NoSession);
        }
        let live = peer.current.and_then(|s| st.sessions.get(&s)); // I2
        let live = live.filter(|l| l.usable(now)).ok_or(Slow::NoSession)?;
        let path = st.paths.get(&peer.peer.key).ok_or(Slow::NoPath)?;
        let to = path.target.as_ref().filter(|t| now < t.deadline); // I10
        let to = to.ok_or(Slow::NoPath)?;
        let kind = udp_kind(to.addr.family);
        if st.slots[kind].as_ref().is_none_or(|a| a.failed.is_some()) {
            return Err(Slow::NoPath);
        }
        let nonce = take_nonce(&live.s.nonce).ok_or(Slow::NoSession)?; // I1

        let len = live.seal(buf, n, nonce, self.mtu);
        st.tx.packets.push(Sealed {
            buf: i,
            len,
            kind,
            to: to.sa,
            key: peer.peer.key,
        });
        let end = to.deadline.min(live.s.created + REJECT_AGE);
        st.tx.not_after = st.tx.not_after.min(end);

        path.path.tx.add(len, now);
        let tx_bytes = &peer.peer.shared.tx_bytes;
        tx_bytes.fetch_add((len - HDR - TAG) as u64 + 40, Relaxed);
        let events = peer.note_sent(&live.s, nonce, now);
        peer_events(&st.events, &mut st.stats, &peer.peer, events);
        Ok(())
    }

    /// Sends the batch. What does not fit into a socket stays, and [`Core::update_poll`] then waits for
    /// that socket instead of the TUN.
    fn flush(&self, st: &mut State, now: u64) {
        debug_assert!(now < st.tx.not_after || st.tx.packets.is_empty());
        for kind in TUN + 1..SLOTS {
            if !st.tx.waits_for(kind) {
                continue;
            }
            let slot = st.slots[kind].as_ref().map(|a| a.slot.clone());
            let io = slot.as_ref().map(|s| s.read());
            let Some(io) = io.as_ref().and_then(|io| io.as_ref()) else {
                // Not expected: a close clears the batch.
                return self.clear_pending(st);
            };
            while st.tx.waits_for(kind) {
                let tx = &mut st.tx;
                let of_kind = tx.packets.iter().filter(|p| p.kind == kind);
                let msgs = of_kind.map(|p| (&tx.bufs[p.buf][..p.len], &p.to));
                match self.send_batch(&io.fd, msgs) {
                    Ok(0) | Err(EAGAIN) => {
                        st.stats.backpressure += 1;
                        break;
                    }
                    Ok(n) => {
                        for _ in 0..n {
                            let len = tx.take_first(kind).map_or(0, |p| p.len);
                            st.stats.tx_fast_pkts += 1;
                            st.stats.tx_fast_bytes += len as u64;
                        }
                    }
                    Err(e) => {
                        st.stats.drop_udp_send += 1;
                        let packet = tx.take_first(kind);
                        // The socket may stay writable after ENOBUFS, so waiting would spin.
                        if let Some(p) = packet.filter(|_| e != ENOBUFS && e != EMSGSIZE) {
                            return self.send_error(st, &p.key, e);
                        }
                    }
                }
            }
        }
        if st.tx.packets.is_empty() {
            st.tx.clear();
        }
    }

    fn send_batch<'a>(
        &self,
        fd: &OwnedFd,
        msgs: impl Iterator<Item = (&'a [u8], &'a Sockaddr)>,
    ) -> Res<usize> {
        #[cfg(feature = "fault")]
        match self.fault.send() {
            Some(0) => return sys::sendmmsg(fd, msgs.take(1)),
            Some(e) => return Err(e),
            None => {}
        }
        sys::sendmmsg(fd, msgs)
    }

    /// The network refused the address: Go decides what that means, and sends until it publishes again.
    fn send_error(&self, st: &mut State, key: &[u8; 32], errno: i32) {
        if let Some(e) = st.paths.get_mut(key) {
            e.target = None;
            let (stats, cookie) = (&mut st.stats, e.path.cookie);
            send_event(&st.events, stats, EV_SEND_ERROR, errno, e.token, cookie);
        }
        self.clear_pending(st);
    }

    /// Drops all sealed packets. Everything that withdraws a permission calls this under the state lock,
    /// so none of them is sent afterwards (I7, I9, I10). The whole queue goes: this is rare, and it saves
    /// tracking why each packet was allowed.
    pub fn clear_pending(&self, st: &mut State) {
        st.stats.drop_pending += st.tx.packets.len() as u64;
        st.tx.clear();
        self.update_poll(st);
    }

    // ---- network to TUN ----

    fn drain_udp(&self, st: &mut State, kind: usize, events: u32, now: u64, bufs: &mut Buffers) {
        let slot = |st: &State, k: usize| st.slots[k].as_ref().map(|a| a.slot.clone());
        let (udp, tun) = (slot(st, kind), slot(st, TUN));
        let io = udp.as_ref().map(|s| s.read());
        let Some(io) = io.as_ref().and_then(|io| io.as_ref()) else {
            return;
        };
        let tun = tun.as_ref().map(|s| s.read());
        let tun = tun.as_ref().and_then(|io| io.as_ref()).map(|io| &io.fd);

        let received = bufs.rx.recv(&io.fd);
        let Some(a) = &mut st.slots[kind] else { return };
        let n = match received {
            Ok(n) => n,
            Err(EAGAIN) if events & BROKEN == 0 => return,
            Err(e) => {
                a.errors += 1;
                if a.errors >= MAX_ERRORS {
                    self.fail(st, kind, e);
                }
                return;
            }
        };
        a.errors = 0;
        let mut fast = false;
        for i in 0..n {
            let d = bufs.rx.datagram(i);
            if d.truncated {
                st.stats.drop_oversize += 1;
                continue;
            }
            let msg = &d.frame[ADDR_LEN..];
            let (data, learn) = if is_data(msg) {
                match self.receive(st, msg, &d.from, tun, &mut bufs.plain[..], now) {
                    Rx::Done(delivered) => {
                        fast |= delivered;
                        continue;
                    }
                    Rx::Forward(why) => {
                        st.stats.count_slow(why);
                        (true, None)
                    }
                    Rx::Learn(session) => {
                        st.stats.count_slow(Slow::NewSource);
                        (true, Some(session))
                    }
                }
            } else {
                (is_relayed_data(msg), None)
            };
            let forwarded = forward(io, &mut st.stats, d.frame, data);
            let learn = learn.filter(|_| forwarded);
            if let Some(live) = learn.and_then(|id| st.sessions.get_mut(&id)) {
                live.remember_source(d.from);
            }
        }
        if fast {
            self.shared.last_fast_ns.store(now, Relaxed);
        }
    }

    /// Handles one transport message: decrypts a copy, and delivers it if Go would accept it.
    fn receive(
        &self,
        st: &mut State,
        msg: &[u8],
        from: &Addr,
        tun: Option<&OwnedFd>,
        plain: &mut [u8],
        now: u64,
    ) -> Rx {
        let (true, Some(tun)) = (st.offload(), tun) else {
            return Rx::Forward(Slow::Blocked); // I16
        };
        let to_go = st.to_go();
        let index = u32::from_le_bytes([msg[4], msg[5], msg[6], msg[7]]);
        let counter = u64::from_le_bytes(std::array::from_fn(|i| msg[8 + i]));
        let live = st.by_index.get(&index).and_then(|id| st.sessions.get(id));
        let Some(live) = live.filter(|l| l.usable(now)) else {
            return Rx::Forward(Slow::NoSession);
        };
        let Some(peer) = st.peers.get_mut(&live.s.peer.id) else {
            return Rx::Forward(Slow::NoSession);
        };
        let Some(path) = st.paths.get(&peer.peer.key) else {
            return Rx::Forward(Slow::NoPath); // I22
        };

        let body = &mut plain[..msg.len() - HDR];
        body.copy_from_slice(&msg[HDR..]);
        let Some(text) = live.open(counter, body) else {
            st.stats.drop_auth += 1; // I4
            return Rx::Done(false);
        };
        let shared = &peer.peer.shared;
        // Not marked yet: Go may still get this packet (I3). But a replay ends here, or else copies sent
        // from other addresses would push the real one out of the known sources.
        if !lk(&live.s.replay).test(counter) {
            st.stats.drop_replay += 1;
            shared.rx_replays.fetch_add(1, Relaxed);
            return Rx::Done(false);
        }
        if !live.knows_source(from) {
            return Rx::Learn(live.s.id); // Go maps the address to the peer
        }
        let mut packet = None;
        if !text.is_empty() {
            let Some((p, class)) = trim(text).and_then(|p| Some((p, flow::classify(p)?))) else {
                return Rx::Forward(Slow::Ineligible);
            };
            st.flows_out.answered(&class);
            // I5: the owner of the key that decrypted the packet is part of the lookup. I6.
            if let Err(why) = fast_flow(&mut st.flows_in, peer.peer.id, &class, now, to_go) {
                st.flows_in.note_slow(peer.peer.id, &class, now);
                return Rx::Forward(why);
            }
            packet = Some(p);
        }
        if !live.s.accept(counter) {
            // Go accepted a copy in the meantime.
            st.stats.drop_replay += 1;
            shared.rx_replays.fetch_add(1, Relaxed);
            return Rx::Done(false);
        }

        shared.rx_bytes.fetch_add(text.len() as u64 + 32, Relaxed);
        let path = &path.path;
        let rx = if from.family == 4 {
            &path.rx4
        } else {
            &path.rx6
        };
        rx.add(msg.len(), now);
        let events = peer.note_received(&live.s, packet.is_some(), now);
        peer_events(&st.events, &mut st.stats, &peer.peer, events);
        let Some(p) = packet else {
            st.stats.rx_keepalives += 1;
            return Rx::Done(false);
        };
        match sys::write(tun, p) {
            Ok(_) => {
                st.stats.rx_fast_pkts += 1;
                st.stats.rx_fast_bytes += msg.len() as u64;
            }
            Err(_) => st.stats.drop_tun_write += 1,
        }
        Rx::Done(true)
    }

    // ---- polling ----

    /// The one place that decides what epoll watches. Called after every change of what it depends on.
    /// Without packets to send, a TUN and an open socket, the thread sleeps forever (I17).
    pub fn update_poll(&self, st: &mut State) {
        let alive = st.alive();
        for kind in 0..SLOTS {
            let Some(a) = &mut st.slots[kind] else {
                continue;
            };
            let want = match kind {
                _ if !alive || a.failed.is_some() => 0,
                TUN if st.tx.packets.is_empty() => IN,
                TUN => 0,
                _ if st.parked => 0,
                _ if st.tx.waits_for(kind) => IN | OUT,
                _ => IN,
            };
            if want != a.events {
                a.poll(&self.epoll, want);
            }
        }
    }

    /// Gives up on an fd, so that epoll does not report it again and again. Go reads EOF from the pair.
    fn fail(&self, st: &mut State, kind: usize, errno: i32) {
        if let Some(a) = &mut st.slots[kind] {
            a.fail(errno);
        }
        self.clear_pending(st);
    }

    /// Stops using a current slot.
    fn detach(&self, st: &mut State, kind: usize) {
        if let Some(mut a) = st.slots[kind].take() {
            a.poll(&self.epoll, 0);
        }
        if kind != TUN {
            // The addresses were trusted on that socket (I10).
            for p in st.paths.values_mut() {
                p.target = p.target.filter(|t| udp_kind(t.addr.family) != kind);
            }
            self.clear_pending(st);
        }
    }

    /// Stops polling the UDP sockets, or throws away what has arrived meanwhile and polls again.
    pub fn park(&self, on: bool) {
        let mut st = self.lock_state();
        if on == st.parked {
            return;
        }
        if !on {
            // Up to MAX_DISCARD calls: not under the state lock. Nobody else reads the sockets now.
            let udp = st.slots[TUN + 1..].iter().flatten();
            let udp: Vec<_> = udp.map(|a| a.slot.clone()).collect();
            drop(st);
            for slot in udp {
                if let Some(io) = &*slot.read() {
                    sys::discard(&io.fd, MAX_DISCARD);
                }
            }
            st = self.lock_state();
        }
        st.parked = on;
        self.clear_pending(&mut st);
    }

    // ---- slots, for the FFI ----

    /// Puts an fd into the slot table and returns Go's end of its pair.
    fn new_slot(&self, fd: OwnedFd, kind: usize) -> Res<(Arc<Slot>, OwnedFd)> {
        self.fault(FAULT_OPEN);
        let (pair, go) = sys::seqpacket_pair()?;
        let data_limit = sys::set_sndbuf(&pair, PAIR_SNDBUF) / 4 * 3;
        let slot = Arc::new(Slot {
            id: self.next_id(),
            kind,
            started: AtomicBool::new(false),
            io: RwLock::new(Some(SlotIo {
                fd,
                pair,
                data_limit,
            })),
        });
        let mut table = self.slots.write().unwrap_or_else(|e| e.into_inner());
        table.insert(slot.id, slot.clone());
        Ok((slot, go))
    }

    fn slot(&self, id: u64) -> Res<Arc<Slot>> {
        let table = self.slots.read().unwrap_or_else(|e| e.into_inner());
        table.get(&id).cloned().ok_or(EBADF)
    }

    /// Returns the slot's id and Go's end of the pair.
    pub fn open_tun(&self, fd: OwnedFd) -> Res<(u64, OwnedFd)> {
        let st = self.lock_state();
        if !st.alive() {
            return Err(ESHUTDOWN);
        }
        let (slot, go) = self.new_slot(fd, TUN)?;
        Ok((slot.id, go))
    }

    pub fn start_tun(&self, id: u64) -> Res<()> {
        let mut st = self.lock_state();
        if !st.alive() {
            return Err(ESHUTDOWN);
        }
        let slot = self.slot(id)?;
        if slot.kind != TUN {
            return Err(EBADF);
        }
        if slot.started.swap(true, Relaxed) {
            return Ok(());
        }
        self.attach(&mut st, slot)
    }

    pub fn open_udp(&self, fd: OwnedFd, family: u8) -> Res<(u64, OwnedFd)> {
        let mut st = self.lock_state();
        if !st.alive() {
            return Err(ESHUTDOWN);
        }
        let (slot, go) = self.new_slot(fd, udp_kind(family))?;
        match self.attach(&mut st, slot.clone()) {
            Ok(()) => Ok((slot.id, go)),
            Err(e) => {
                drop(st);
                let _ = self.remove(slot.id, false); // closes the core's duplicate
                Err(e)
            }
        }
    }

    /// Makes a slot the current one of its kind.
    fn attach(&self, st: &mut State, slot: Arc<Slot>) -> Res<()> {
        let kind = slot.kind;
        self.detach(st, kind);
        st.slots[kind] = Some(Attached {
            slot,
            events: 0,
            errors: 0,
            failed: None,
        });
        self.update_poll(st);
        st.slots[kind]
            .as_ref()
            .and_then(|a| a.failed)
            .map_or(Ok(()), Err)
    }

    /// Takes a slot out of use and returns its fd. When this returns, no thread uses it, and Go reads EOF
    /// from the pair (I11).
    pub fn remove(&self, id: u64, only_tun: bool) -> Res<OwnedFd> {
        let slot = {
            let mut st = self.lock_state();
            let slot = self.slot(id)?;
            if only_tun && slot.kind != TUN {
                return Err(EBADF);
            }
            let mut table = self.slots.write().unwrap_or_else(|e| e.into_inner());
            table.remove(&id);
            drop(table);
            if st.slots[slot.kind]
                .as_ref()
                .is_some_and(|a| a.slot.id == id)
            {
                self.detach(&mut st, slot.kind);
            }
            slot
        };
        // Waits for a write of Go that is still running; those do not take the state lock.
        let io = slot.write().take().ok_or(EBADF)?;
        Ok(io.fd)
    }

    pub fn write_tun(&self, id: u64, pkt: &[u8]) -> Res<usize> {
        let slot = self.slot(id)?;
        let io = slot.read();
        let io = io.as_ref().filter(|_| slot.kind == TUN).ok_or(EBADF)?;
        sys::write(&io.fd, pkt)
    }

    pub fn send_udp(&self, id: u64, b: &[u8], to: &Addr) -> Res<usize> {
        let slot = self.slot(id)?;
        let io = slot.read();
        let io = io.as_ref().filter(|_| slot.kind != TUN).ok_or(EBADF)?;
        let sa = Sockaddr::new(to).filter(|_| udp_kind(to.family) == slot.kind);
        sys::sendto(&io.fd, b, &sa.ok_or(EINVAL)?)
    }
}

impl Attached {
    fn poll(&mut self, epoll: &OwnedFd, want: u32) {
        let io = self.slot.read();
        let Some(io) = &*io else { return };
        let r = sys::epoll_change(epoll, &io.fd, self.slot.id, self.events, want);
        self.events = want;
        if let Err(e) = r {
            self.events = 0;
            self.failed.get_or_insert(e);
            sys::shutdown(&io.pair);
        }
    }

    fn fail(&mut self, errno: i32) {
        self.failed = Some(errno);
        if let Some(io) = &*self.slot.read() {
            sys::shutdown(&io.pair);
        }
    }
}

/// Hands a frame to Go. Never waits: when the pair is full, the packet is lost.
fn forward(io: &SlotIo, stats: &mut Stats, frame: &[u8], data: bool) -> bool {
    // I15: the last quarter of the pair is for disco, STUN and handshakes. Without permission for the
    // ioctl there is no such reserve.
    let full = data && sys::unread(&io.pair).is_some_and(|n| n > io.data_limit);
    let sent = !full && sys::send(&io.pair, frame).is_ok();
    *match (sent, data) {
        (true, true) => &mut stats.udp_data_to_go,
        (true, false) => &mut stats.udp_ctl_to_go,
        (false, true) => &mut stats.drop_pipe_data,
        (false, false) => &mut stats.drop_pipe_ctl,
    } += 1;
    sent
}
