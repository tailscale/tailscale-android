// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! Peers, session keys, nonce and replay window.

use crate::core::{lk, Core, State};
use crate::io::{Addr, EV_ARM_HANDSHAKE, EV_ARM_KEEPALIVE, EV_REKEY_RX, EV_REKEY_TX};
use crate::sys::{scrub_stack, Secret};
use ring::aead::{Aad, LessSafeKey, Nonce, UnboundKey, CHACHA20_POLY1305};
use std::sync::atomic::{AtomicU32, AtomicU64, Ordering::*};
use std::sync::{Arc, Mutex};

const SEC: u64 = 1_000_000_000;
/// RejectAfterMessages of wireguard-go.
pub const REJECT: u64 = u64::MAX - (1 << 13);
const REKEY_AFTER_MESSAGES: u64 = 1 << 60;
/// Go's limit is 180 s. The last second belongs to Go, so that no packet is sealed too late (I2).
pub const REJECT_AGE: u64 = 179 * SEC;
const REKEY_AGE_TX: u64 = 120 * SEC;
const REKEY_AGE_RX: u64 = 165 * SEC;

/// Transport message header: type (4 bytes), receiver index, counter.
pub const HDR: usize = 16;
pub const TAG: usize = 16;

// ---- replay window ----

const BLOCKS: u64 = 128;
const WINDOW: u64 = (BLOCKS - 1) * 64;

/// Exact port of wireguard-go's replay.Filter with the limit [`REJECT`].
pub struct Filter {
    last: u64,
    ring: [u64; BLOCKS as usize],
}

impl Default for Filter {
    fn default() -> Self {
        Filter {
            last: 0,
            ring: [0; BLOCKS as usize],
        }
    }
}

impl Filter {
    fn slot(counter: u64) -> (usize, u64) {
        ((counter >> 6 & (BLOCKS - 1)) as usize, 1 << (counter & 63))
    }

    /// Whether [`Filter::accept`] would return true, without marking anything.
    pub fn test(&self, counter: u64) -> bool {
        if counter >= REJECT {
            return false;
        }
        if counter > self.last {
            return true;
        }
        let (block, bit) = Self::slot(counter);
        self.last - counter <= WINDOW && self.ring[block] & bit == 0
    }

    /// Checks and marks a counter (I3).
    pub fn accept(&mut self, counter: u64) -> bool {
        if !self.test(counter) {
            return false;
        }
        if counter > self.last {
            let current = self.last >> 6;
            let diff = ((counter >> 6) - current).min(BLOCKS);
            for i in current + 1..=current + diff {
                self.ring[(i & (BLOCKS - 1)) as usize] = 0;
            }
            self.last = counter;
        }
        let (block, bit) = Self::slot(counter);
        self.ring[block] |= bit;
        true
    }
}

// ---- peer ----

/// `tsfp_peer_shared`: used by both sides with atomic operations only.
#[repr(C)]
#[derive(Default)]
pub struct PeerShared {
    pub tx_unanswered_since: AtomicU64,
    pub rx_unacked_since: AtomicU64,
    pub hs_armed: AtomicU32,
    pub ka_armed: AtomicU32,
    pub tx_hold: AtomicU32,
    pub reserved: AtomicU32,
    pub tx_bytes: AtomicU64,
    pub rx_bytes: AtomicU64,
    pub rx_replays: AtomicU64,
    pub reserved2: AtomicU64,
}

const _: () = assert!(size_of::<PeerShared>() == 64);

/// `tsfp_peer`. Plain memory that lives until the handle and all sessions of the peer are gone (I23).
/// What the packet thread needs is in [`PeerEntry`], which exists until the peer is stopped.
pub struct Peer {
    pub core: &'static Core,
    pub id: u64,
    pub key: [u8; 32],
    pub cookie: u64,
    pub shared: Box<PeerShared>,
}

impl Peer {
    pub fn new(core: &'static Core, key: [u8; 32], cookie: u64) -> Arc<Peer> {
        core.live[0].fetch_add(1, Relaxed);
        Arc::new(Peer {
            core,
            id: core.next_id(),
            key,
            cookie,
            shared: Box::default(),
        })
    }
}

impl Drop for Peer {
    fn drop(&mut self) {
        self.core.live[0].fetch_sub(1, Relaxed);
        #[cfg(feature = "fault")]
        crate::fault::quarantine(std::mem::take(&mut self.shared));
    }
}

/// A peer that is not stopped, in the state.
pub struct PeerEntry {
    pub peer: Arc<Peer>,
    /// Go's keypairs.current. The only session used for sending (I2).
    pub current: Option<u64>,
    /// All sessions that are not revoked.
    sessions: Vec<u64>,
    rekey_tx_at: u64,
    rekey_rx_at: u64,
}

/// An event for Go's peer, see `Core::peer_event`.
pub type Event = u16;

impl PeerEntry {
    pub fn new(peer: Arc<Peer>) -> Self {
        PeerEntry {
            peer,
            current: None,
            sessions: Vec::new(),
            rekey_tx_at: 0,
            rekey_rx_at: 0,
        }
    }

    /// Timer bookkeeping for one data packet that was sent (I20). Returns the events to send.
    pub fn note_sent(&mut self, s: &Session, nonce: u64, now: u64) -> [Option<Event>; 2] {
        let sh = &self.peer.shared;
        // The order of store and swap here, and of the opposite operations in Go's expiry function,
        // guarantees that one side sees the other: no arm is lost.
        clear(&sh.rx_unacked_since);
        let arm = set_since(&sh.tx_unanswered_since, now) && sh.hs_armed.swap(1, SeqCst) == 0;
        let old = s.initiator && now.saturating_sub(s.created) > REKEY_AGE_TX;
        let rekey =
            (old || nonce > REKEY_AFTER_MESSAGES) && once_a_second(&mut self.rekey_tx_at, now);
        [
            arm.then_some(EV_ARM_HANDSHAKE),
            rekey.then_some(EV_REKEY_TX),
        ]
    }

    /// The same for an authenticated packet that Rust consumed; `data` is false for a keepalive.
    pub fn note_received(&mut self, s: &Session, data: bool, now: u64) -> [Option<Event>; 2] {
        let sh = &self.peer.shared;
        clear(&sh.tx_unanswered_since);
        let arm = data && set_since(&sh.rx_unacked_since, now) && sh.ka_armed.swap(1, SeqCst) == 0;
        let old = s.initiator
            && self.current == Some(s.id)
            && now.saturating_sub(s.created) > REKEY_AGE_RX;
        let rekey = old && once_a_second(&mut self.rekey_rx_at, now);
        [
            arm.then_some(EV_ARM_KEEPALIVE),
            rekey.then_some(EV_REKEY_RX),
        ]
    }
}

fn clear(since: &AtomicU64) {
    // Reading first keeps the cache line shared in the common case.
    if since.load(Relaxed) != 0 {
        since.store(0, SeqCst);
    }
}

fn set_since(since: &AtomicU64, now: u64) -> bool {
    let unset = since.load(Relaxed) == 0;
    if unset {
        since.store(now, SeqCst);
    }
    unset
}

fn once_a_second(last: &mut u64, now: u64) -> bool {
    let due = *last == 0 || now >= *last + SEC;
    if due {
        *last = now;
    }
    due
}

// ---- session ----

/// `tsfp_session`: the part of a keypair that both sides use for its whole life, also after the keys
/// are gone.
pub struct Session {
    pub core: &'static Core,
    /// Keeps the peer's memory, so the handles can be freed in any order (I23).
    pub peer: Arc<Peer>,
    pub id: u64,
    pub local_index: u32,
    pub remote_index: u32,
    pub initiator: bool,
    pub created: u64,
    /// The only send counter of the key (I1).
    pub nonce: Box<AtomicU64>,
    /// The only replay window of the key (I3).
    pub replay: Mutex<Filter>,
}

impl Drop for Session {
    fn drop(&mut self) {
        self.core.live[1].fetch_sub(1, Relaxed);
        #[cfg(feature = "fault")]
        crate::fault::quarantine(std::mem::take(&mut self.nonce));
    }
}

/// Draws a nonce. The limit is part of the atomic step, so concurrent calls and Go's
/// `Add`/`Store(REJECT)` can never produce the same number twice or wrap the counter (I1).
pub fn take_nonce(nonce: &AtomicU64) -> Option<u64> {
    nonce
        .try_update(AcqRel, Acquire, |n| (n < REJECT).then(|| n + 1))
        .ok()
}

/// A session that is not revoked, with its keys, in the state. Always boxed: a move would copy the keys.
/// It sends only as `PeerEntry::current` and receives only if `State::by_index` leads to it; both start
/// with the activation (I2).
pub struct Live {
    pub s: Arc<Session>,
    send: Secret<LessSafeKey>,
    recv: Secret<LessSafeKey>,
    /// Source addresses that Go has already seen for this session.
    sources: [Option<Addr>; 4],
    next_source: usize,
}

fn secret(key: &[u8; 32]) -> Secret<LessSafeKey> {
    let k = UnboundKey::new(&CHACHA20_POLY1305, key).expect("32 bytes are a valid key");
    Secret::new(LessSafeKey::new(k))
}

fn aead_nonce(counter: u64) -> Nonce {
    let mut n = [0; 12];
    n[4..].copy_from_slice(&counter.to_le_bytes());
    Nonce::assume_unique_for_key(n)
}

/// wireguard-go's calculatePaddingSize.
fn padding(len: usize, mtu: usize) -> usize {
    let up = |n: usize| (n + 15) & !15;
    if mtu == 0 {
        return up(len) - len;
    }
    let last = if len > mtu { len % mtu } else { len };
    up(last).min(mtu) - last
}

impl Live {
    pub fn usable(&self, now: u64) -> bool {
        now.saturating_sub(self.s.created) < REJECT_AGE
    }

    /// Turns buf[HDR..HDR+len] into a transport message in place, with a nonce drawn from the session.
    /// Returns the length of the message.
    pub fn seal(&self, buf: &mut [u8], len: usize, counter: u64, mtu: usize) -> usize {
        let end = HDR + len + padding(len, mtu);
        buf[HDR + len..end].fill(0);
        buf[..4].copy_from_slice(&4u32.to_le_bytes());
        buf[4..8].copy_from_slice(&self.s.remote_index.to_le_bytes());
        buf[8..16].copy_from_slice(&counter.to_le_bytes());
        let nonce = aead_nonce(counter);
        let tag = self
            .send
            .get()
            .seal_in_place_separate_tag(nonce, Aad::empty(), &mut buf[HDR..end])
            .expect("the length is far below the limit");
        buf[end..end + TAG].copy_from_slice(tag.as_ref());
        end + TAG
    }

    /// Opens ciphertext and tag in place.
    pub fn open<'a>(&self, counter: u64, msg: &'a mut [u8]) -> Option<&'a mut [u8]> {
        self.recv
            .get()
            .open_in_place(aead_nonce(counter), Aad::empty(), msg)
            .ok()
    }

    pub fn knows_source(&self, a: &Addr) -> bool {
        self.sources.iter().flatten().any(|s| s == a)
    }

    pub fn remember_source(&mut self, a: Addr) {
        self.sources[self.next_source] = Some(a);
        self.next_source = (self.next_source + 1) % self.sources.len();
    }
}

impl Live {
    /// Not inlined, so that the copy of the keys that is moved into the box lies in the
    /// part of the stack that scrub_stack overwrites.
    #[inline(never)]
    fn boxed(s: &Arc<Session>, send_key: &[u8; 32], recv_key: &[u8; 32]) -> Box<Live> {
        Box::new(Live {
            s: s.clone(),
            send: secret(send_key),
            recv: secret(recv_key),
            sources: [None; 4],
            next_source: 0,
        })
    }
}

impl Session {
    pub fn create(
        peer: &Arc<Peer>,
        send_key: &[u8; 32],
        recv_key: &[u8; 32],
        local_index: u32,
        remote_index: u32,
        initiator: bool,
    ) -> Option<Arc<Session>> {
        let core = peer.core;
        core.live[1].fetch_add(1, Relaxed);
        let s = Arc::new(Session {
            core,
            peer: peer.clone(),
            id: core.next_id(),
            local_index,
            remote_index,
            initiator,
            created: core.now(),
            nonce: Box::default(),
            replay: Mutex::default(),
        });
        let live = Live::boxed(&s, send_key, recv_key);
        scrub_stack();
        let mut st = core.lock_state();
        // No entry: the peer is stopped, and no session may appear for it any more (I9).
        if !st.alive() {
            return None;
        }
        st.peers.get_mut(&peer.id)?.sessions.push(s.id);
        st.sessions.insert(s.id, live);
        Some(s)
    }

    pub fn activate(&self) -> bool {
        let mut st = self.core.lock_state();
        let st = &mut *st;
        if !st.alive() || self.nonce.load(Acquire) >= REJECT {
            return false;
        }
        let revoked = !st.sessions.contains_key(&self.id);
        let Some(peer) = st.peers.get_mut(&self.peer.id).filter(|_| !revoked) else {
            return false;
        };
        peer.current = Some(self.id);
        st.by_index.insert(self.local_index, self.id);
        self.core.clear_pending(st);
        true
    }

    pub fn revoke(&self) {
        let mut st = self.core.lock_state();
        self.core.fault(crate::core::FAULT_SESSION_REVOKE);
        let st = &mut *st;
        if let Some(p) = st.peers.get_mut(&self.peer.id) {
            p.sessions.retain(|id| *id != self.id);
            if p.current == Some(self.id) {
                p.current = None;
            }
        }
        // Go frees a session long after it was revoked. Its packets are gone since then, and those of
        // other peers must stay.
        if drop_session(st, self.id) {
            self.core.clear_pending(st);
        }
    }

    pub fn accept(&self, counter: u64) -> bool {
        lk(&self.replay).accept(counter)
    }
}

/// Removes a session from the state and wipes its keys (I9). False if it was not there, so nothing can
/// be sealed with it: a current session is always in the state.
#[must_use]
fn drop_session(st: &mut State, id: u64) -> bool {
    let Some(live) = st.sessions.remove(&id) else {
        return false;
    };
    let index = live.s.local_index;
    if st.by_index.get(&index) == Some(&id) {
        st.by_index.remove(&index);
    }
    true
}

impl Peer {
    pub fn register(self: &Arc<Self>) -> bool {
        let mut st = self.core.lock_state();
        let alive = st.alive();
        if alive {
            st.peers.insert(self.id, PeerEntry::new(self.clone()));
        }
        alive
    }

    pub fn revoke_sessions(&self) {
        let mut st = self.core.lock_state();
        self.revoke_locked(&mut st);
    }

    fn revoke_locked(&self, st: &mut State) {
        let mut dropped = false;
        if let Some(p) = st.peers.get_mut(&self.id) {
            p.current = None;
            for id in std::mem::take(&mut p.sessions) {
                dropped |= drop_session(st, id);
            }
        }
        if dropped {
            self.core.clear_pending(st);
        }
    }

    pub fn stop(&self) {
        let mut st = self.core.lock_state();
        self.core.fault(crate::core::FAULT_PEER_STOP);
        self.revoke_locked(&mut st);
        st.peers.remove(&self.id);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testutil::Rng;
    use std::collections::HashSet;

    /// The vectors of wireguard-go's replay_test.go.
    #[test]
    fn replay_vectors() {
        const LIM: u64 = WINDOW + 1;
        let mut f = Filter::default();
        let steps = [
            (0, true),
            (1, true),
            (1, false),
            (9, true),
            (8, true),
            (7, true),
            (7, false),
            (LIM, true),
            (LIM - 1, true),
            (LIM - 1, false),
            (LIM - 2, true),
            (2, true),
            (2, false),
            (LIM + 16, true),
            (3, false),
            (LIM + 16, false),
            (LIM * 4, true),
            (LIM * 4 - (LIM - 1), true),
            (10, false),
            (LIM * 4 - LIM, false),
            (LIM * 4 - (LIM + 1), false),
            (LIM * 4 - (LIM - 2), true),
            (LIM * 4 + 1 - LIM, false),
            (0, false),
            (REJECT, false),
            (REJECT - 1, true),
            (REJECT, false),
            (REJECT - 1, false),
            (REJECT - 2, true),
            (REJECT + 1, false),
            (REJECT + 2, false),
            (REJECT - 2, false),
            (REJECT - 3, true),
            (0, false),
        ];
        for (i, (n, want)) in steps.into_iter().enumerate() {
            assert_eq!(f.test(n), want, "test {}", i + 1);
            assert_eq!(f.accept(n), want, "accept {}", i + 1);
        }

        fn bulk(ok: impl Iterator<Item = u64>, then: &[(u64, bool)]) {
            let mut f = Filter::default();
            for n in ok {
                assert!(f.accept(n), "{n}");
            }
            for (n, want) in then {
                assert_eq!(f.accept(*n), *want, "{n}");
            }
        }
        bulk(1..=WINDOW, &[(0, true), (0, false)]);
        bulk(2..=WINDOW + 1, &[(1, true), (0, false)]);
        bulk((1..=WINDOW + 1).rev(), &[]);
        bulk((2..=WINDOW + 2).rev(), &[(0, false)]);
        bulk((1..=WINDOW).rev(), &[(WINDOW + 1, true), (0, false)]);
        bulk((1..=WINDOW).rev(), &[(0, true), (WINDOW + 1, true)]);
    }

    /// Against a set of all counters seen.
    #[test]
    fn replay_model() {
        let mut r = Rng::new(0x5eed_0001);
        println!("seed {:#x}", r.seed);
        for start in [0, 1 << 32, REJECT - 200_000] {
            let (mut f, mut seen, mut last) = (Filter::default(), HashSet::new(), 0);
            let mut base: u64 = start;
            for _ in 0..350_000 {
                let step = match r.below(1000) {
                    0 => r.below(20_000) as u64, // a big jump clears some or all blocks
                    1..400 => 1,
                    _ => 0,
                };
                base = base.saturating_add(step);
                let n = match r.below(4) {
                    0 => base,
                    1 => base.saturating_sub(r.below(200) as u64),
                    2 => base.saturating_sub(r.below(WINDOW as usize + 200) as u64),
                    _ => base.saturating_add(r.below(100) as u64),
                };
                let old = n < last && last - n > WINDOW;
                let want = n < REJECT && !old && !seen.contains(&n);
                assert_eq!(f.test(n), want, "test {n} last {last}");
                assert_eq!(f.accept(n), want, "accept {n} last {last}");
                if want {
                    seen.insert(n);
                    last = last.max(n);
                }
            }
        }
    }

    fn core_with_session(key: &[u8; 32], index: u32) -> (&'static Core, Arc<Peer>, Arc<Session>) {
        let (core, _events) = Core::start(1280).unwrap();
        let peer = Peer::new(core, [1; 32], 0);
        assert!(peer.register());
        let s = Session::create(&peer, key, key, 1, index, true).unwrap();
        (core, peer, s)
    }

    #[test]
    fn sealed_like_go() {
        let lines = include_str!("../tests/go_vectors.txt").lines();
        let mut n = 0;
        for line in lines.filter(|l| !l.starts_with('#')) {
            let f: Vec<_> = line.split(' ').collect();
            let (mtu, len) = (f[0].parse().unwrap(), f[1].parse().unwrap());
            let (counter, index) = (f[2].parse().unwrap(), f[3].parse().unwrap());
            let byte = |i| u8::from_str_radix(&f[4][i..i + 2], 16).unwrap();
            let want: Vec<u8> = (0..f[4].len()).step_by(2).map(byte).collect();

            let (core, _peer, s) = core_with_session(&[7; 32], index);
            let mut buf = vec![0xaa; 2224]; // old contents must not leak into the padding
            for i in 0..len {
                buf[HDR + i] = (i * 3) as u8;
            }
            let st = core.lock_state();
            let live = &st.sessions[&s.id];
            let got = live.seal(&mut buf, len, counter, mtu);
            assert_eq!(buf[..got], want, "mtu {mtu} len {len}");

            let plain = live.open(counter, &mut buf[HDR..got]).unwrap();
            assert!((0..len).all(|i| plain[i] == (i * 3) as u8));
            assert!(plain[len..].iter().all(|b| *b == 0));
            drop(st);
            core.stop();
            n += 1;
        }
        assert_eq!(n, 10);
    }

    /// Concurrent takes, with Go's own way to draw nonces mixed in, never give a number twice.
    #[test]
    fn nonce_unique() {
        const THREADS: usize = 8;
        const TAKES: usize = 250_000;
        // Near the limit all threads run into it.
        for start in [0, REJECT - (THREADS * TAKES) as u64 / 2] {
            let nonce = AtomicU64::new(start);
            let expired = AtomicU32::new(0);
            let mut all: Vec<u64> = std::thread::scope(|sc| {
                let threads: Vec<_> = (0..THREADS)
                    .map(|t| {
                        let (nonce, expired) = (&nonce, &expired);
                        sc.spawn(move || {
                            let mut got = Vec::with_capacity(TAKES);
                            for i in 0..TAKES {
                                let n = if t % 2 == 0 {
                                    take_nonce(nonce)
                                } else {
                                    let n = nonce.fetch_add(1, SeqCst);
                                    if n >= REJECT {
                                        nonce.store(REJECT, SeqCst);
                                    }
                                    (n < REJECT).then_some(n)
                                };
                                got.extend(n);
                                if start == 0 && t == 0 && i == TAKES / 2 {
                                    // ExpireCurrentKeypairs
                                    nonce.store(REJECT, SeqCst);
                                    expired.store(1, SeqCst);
                                }
                                assert!(expired.load(SeqCst) == 0 || take_nonce(nonce).is_none());
                            }
                            got
                        })
                    })
                    .collect();
                threads
                    .into_iter()
                    .flat_map(|t| t.join().unwrap())
                    .collect()
            });
            let total = all.len();
            println!("start {start}: {total} nonces");
            assert!(all.iter().all(|n| (start..REJECT).contains(n)));
            all.sort_unstable();
            all.dedup();
            assert_eq!(all.len(), total);
            assert!(nonce.load(SeqCst) >= REJECT);
        }
        assert_eq!(take_nonce(&AtomicU64::new(REJECT - 1)), Some(REJECT - 1));
        assert_eq!(take_nonce(&AtomicU64::new(REJECT)), None);
        assert_eq!(take_nonce(&AtomicU64::new(u64::MAX)), None);
    }

    #[test]
    fn keys_are_wiped() {
        let mut s = std::mem::ManuallyDrop::new(secret(&[0x5a; 32]));
        let bytes = |s: &Secret<LessSafeKey>| unsafe {
            std::slice::from_raw_parts((&raw const *s).cast::<u8>(), size_of_val(s)).to_vec()
        };
        assert!(bytes(&s).windows(32).any(|w| w == [0x5a; 32]));
        unsafe { std::mem::ManuallyDrop::drop(&mut s) };
        assert!(bytes(&s).iter().all(|b| *b == 0));
    }
}
