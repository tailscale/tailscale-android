// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! The state behind the one lock, block bits, generation, stop and death.
//!
//! Lock order: turnstile, state, slot table, slot fd, session replay window. Never the reverse.
//! Go's locks are always outside of all of these, and nothing here waits for Go (I12).

use crate::flow::{self, Table};
use crate::io::{Attached, Slot, TxBatch, SLOTS, TUN};
use crate::path::PathEntry;
use crate::session::{Live, Peer, PeerEntry};
use crate::sys;
use std::collections::HashMap;
use std::ops::{Deref, DerefMut};
use std::os::fd::OwnedFd;
use std::sync::atomic::{AtomicI64, AtomicU64, Ordering::*};
use std::sync::{Arc, Mutex, MutexGuard, RwLock};
use std::thread::JoinHandle;

/// `tsfp_shared`: written by Rust only, read by Go with atomic operations.
#[repr(C)]
#[derive(Default)]
pub struct Shared {
    pub gen: AtomicU64,
    pub last_fast_ns: AtomicU64,
}

/// `tsfp_stats`.
#[repr(C)]
#[derive(Clone, Copy, Default, Debug)]
pub struct Stats {
    pub wakeups: u64,
    pub cpu_ns: u64,
    pub tx_fast_pkts: u64,
    pub tx_fast_bytes: u64,
    pub rx_fast_pkts: u64,
    pub rx_fast_bytes: u64,
    pub rx_keepalives: u64,
    pub tun_to_go: u64,
    pub udp_data_to_go: u64,
    pub udp_ctl_to_go: u64,
    pub slow_blocked: u64,
    pub slow_ineligible: u64,
    pub slow_no_flow: u64,
    pub slow_no_session: u64,
    pub slow_no_path: u64,
    pub slow_new_source: u64,
    pub slow_renew: u64,
    pub drop_replay: u64,
    pub drop_auth: u64,
    pub drop_pipe_data: u64,
    pub drop_pipe_ctl: u64,
    pub drop_tun_write: u64,
    pub drop_udp_send: u64,
    pub drop_oversize: u64,
    pub drop_pending: u64,
    pub backpressure: u64,
    pub flow_installs: u64,
    pub flow_refused: u64,
    pub bumps: u64,
    pub events_lost: u64,
}

const _: () = assert!(size_of::<Shared>() == 16);
const _: () = assert!(size_of::<Stats>() == 30 * 8);

/// The value of `TSFP_BLOCK_NO_KEY`. Rust does not care what the other bits mean.
pub const BLOCK_NO_KEY: u32 = 1;

// Places where the tests can cause a panic while the state lock is held.
pub const FAULT_THREAD: u32 = 1;
pub const FAULT_BUMP: u32 = 2;
pub const FAULT_PEER_STOP: u32 = 4;
pub const FAULT_SESSION_REVOKE: u32 = 8;
pub const FAULT_PATH_SET: u32 = 16;
pub const FAULT_OPEN: u32 = 32;

/// Everything that decides whether a packet may be fast.
#[derive(Default)]
pub struct State {
    /// Set by a panic, never cleared.
    dead: bool,
    stopped: bool,
    block: u32,
    pub parked: bool,
    /// The real generation. Go sees it only while nothing is blocked.
    gen: u64,
    pub flows_out: Table,
    pub flows_in: Table,
    pub peers: HashMap<u64, PeerEntry>,
    /// All sessions with keys, by id, and the active ones by local index.
    pub sessions: HashMap<u64, Box<Live>>,
    pub by_index: HashMap<u32, u64>,
    pub paths: HashMap<[u8; 32], PathEntry>,
    /// The current TUN, UDP v4 and UDP v6 socket.
    pub slots: [Option<Attached>; SLOTS],
    /// Sealed packets. Between two passes of the thread: those that did not fit into the socket.
    pub tx: TxBatch,
    pub stats: Stats,
    /// Rust's end of the event pair.
    pub events: Option<OwnedFd>,
    pub cpu_clock: Option<libc::clockid_t>,
}

impl State {
    pub fn alive(&self) -> bool {
        !self.dead && !self.stopped
    }

    /// Whether Rust may encrypt and decrypt at all (I16).
    pub fn offload(&self) -> bool {
        self.block == 0
            && !self.parked
            && self.slots[TUN].as_ref().is_some_and(|t| t.failed.is_none())
    }

    /// The packets that went to Go. Each may be a UDP flow that is new for Go's filter.
    pub fn to_go(&self) -> u64 {
        self.stats.tun_to_go + self.stats.udp_data_to_go
    }

    /// Drops everything that was allowed so far. Used at the end of the core.
    fn wipe(&mut self) {
        self.flows_out.clear();
        self.flows_in.clear();
        self.tx.clear();
        self.sessions.clear(); // wipes the keys
        self.by_index.clear();
        self.peers.clear();
        self.paths.clear();
    }
}

/// Takes a lock, also after a panic: Go needs nonces, replay windows and fds until the end, and the
/// state records the panic itself (see [`Guard`]).
pub fn lk<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(|e| e.into_inner())
}

/// The state lock. A panic while it is held marks the core dead before the lock is released, so
/// nobody works with a half-changed state.
pub struct Guard<'a>(MutexGuard<'a, State>);

impl Drop for Guard<'_> {
    fn drop(&mut self) {
        if std::thread::panicking() {
            self.0.dead = true;
        }
    }
}

impl Deref for Guard<'_> {
    type Target = State;
    fn deref(&self) -> &State {
        &self.0
    }
}

impl DerefMut for Guard<'_> {
    fn deref_mut(&mut self) -> &mut State {
        &mut self.0
    }
}

/// `tsfp_core`. Never freed.
pub struct Core {
    turn: Mutex<()>,
    state: Mutex<State>,
    pub slots: RwLock<HashMap<u64, Arc<Slot>>>,
    pub shared: Shared,
    pub mtu: usize,
    pub epoll: OwnedFd,
    /// An eventfd that ends the thread.
    wake: OwnedFd,
    thread: Mutex<Option<JoinHandle<()>>>,
    ids: AtomicU64,
    /// Peers, sessions and paths in memory, for the leak tests.
    pub live: [AtomicI64; 3],
    #[cfg(feature = "fault")]
    pub fault: crate::fault::Fault,
}

impl Core {
    /// Starts the thread. Returns Go's end of the event pair as well.
    pub fn start(mtu: usize) -> sys::Res<(&'static Core, OwnedFd)> {
        let (events, go_events) = sys::seqpacket_pair()?;
        sys::set_sndbuf(&events, crate::io::PAIR_SNDBUF);
        let core = Core {
            turn: Mutex::default(),
            state: Mutex::new(State {
                block: BLOCK_NO_KEY,
                gen: 1,
                events: Some(events),
                ..State::default()
            }),
            slots: RwLock::default(),
            shared: Shared::default(),
            mtu,
            epoll: sys::epoll_create()?,
            wake: sys::eventfd()?,
            thread: Mutex::default(),
            ids: AtomicU64::new(1),
            live: Default::default(),
            #[cfg(feature = "fault")]
            fault: Default::default(),
        };
        sys::epoll_change(
            &core.epoll,
            &core.wake,
            0, // no slot has this id
            0,
            libc::EPOLLIN as u32,
        )?;
        let core: &'static Core = Box::leak(Box::new(core));
        let thread = std::thread::Builder::new()
            .name("tsfp".into())
            .stack_size(512 << 10)
            .spawn(|| core.thread_main())
            .map_err(|e| e.raw_os_error().unwrap_or(libc::EAGAIN))?;
        *lk(&core.thread) = Some(thread);
        Ok((core, go_events))
    }

    /// Takes the state lock. std's mutex is unfair: without the turnstile the packet thread would take
    /// it again and again while Go waits. A waiter holds the turnstile, so the thread queues behind it.
    pub fn lock_state(&self) -> Guard<'_> {
        let turn = lk(&self.turn);
        let state = lk(&self.state);
        drop(turn);
        Guard(state)
    }

    /// Ids are never reused.
    pub fn next_id(&self) -> u64 {
        self.ids.fetch_add(1, Relaxed)
    }

    pub fn now(&self) -> u64 {
        #[cfg(feature = "fault")]
        return sys::now() + self.fault.clock.load(Relaxed);
        #[cfg(not(feature = "fault"))]
        sys::now()
    }

    /// A place where the tests can cause a panic. Does nothing in the app.
    #[inline(always)]
    pub fn fault(&self, _point: u32) {
        #[cfg(feature = "fault")]
        self.fault.hit(_point);
    }

    /// Shows the generation to Go, or 0 while Go must not learn flows.
    fn publish(&self, st: &State) {
        let gen = if st.alive() && st.block == 0 {
            st.gen
        } else {
            0
        };
        self.shared.gen.store(gen, Release);
    }

    fn bump_locked(&self, st: &mut State) {
        // I8: a learner that sampled the old number can install nothing after this.
        st.gen += 1;
        st.stats.bumps += 1;
        st.flows_out.clear();
        st.flows_in.clear();
        self.clear_pending(st);
        self.publish(st);
    }

    /// When this returns, no packet is sent or delivered because of an older verdict (I7).
    pub fn bump(&self) {
        let mut st = self.lock_state();
        self.fault(FAULT_BUMP);
        self.bump_locked(&mut st);
    }

    pub fn block(&self, bits: u32, on: bool) {
        let mut st = self.lock_state();
        let new = if on {
            st.block | bits
        } else {
            st.block & !bits
        };
        if new != st.block {
            st.block = new;
            self.bump_locked(&mut st);
        }
    }

    pub fn install_flow(&self, peer: &Peer, inbound: bool, gen: u64, pkt: &[u8]) -> bool {
        let class = flow::parse(pkt);
        let mut st = self.lock_state();
        // I8: compared under the lock that bump and block hold while they clear the tables.
        let current = st.alive() && st.block == 0 && gen != 0 && gen == st.gen;
        let ok = current && st.peers.contains_key(&peer.id);
        let Some(class) = class.filter(|_| ok) else {
            st.stats.flow_refused += 1;
            return false;
        };
        let (now, to_go) = (self.now(), st.to_go());
        let ok = if inbound {
            st.flows_in.install(peer.id, class.key, peer.id, now, to_go) // I5
        } else {
            st.flows_out.install_behind(&class, peer.id, now, to_go)
        };
        if ok {
            st.stats.flow_installs += 1;
        } else {
            st.stats.flow_refused += 1;
        }
        ok
    }

    pub fn stats(&self) -> Stats {
        let st = self.lock_state();
        let mut s = st.stats;
        if let Some(c) = st.cpu_clock {
            s.cpu_ns = sys::cpu_time(c);
        }
        s
    }

    /// Ends the thread and offload for good. The slots stay usable for Go.
    pub fn stop(&self) {
        // Held until the thread is joined, so that a second caller waits as well.
        let mut thread = lk(&self.thread);
        self.end(false);
        if let Some(t) = thread.take() {
            let _ = t.join();
        }
    }

    /// Called after a panic, outside of the state lock. When it returns, nothing is fast any more. So
    /// also a call like `tsfp_bump` that panicked has kept its promise (I7, I9, I19).
    pub fn die(&self) {
        self.end(true);
    }

    fn end(&self, dead: bool) {
        let mut st = self.lock_state();
        st.dead |= dead;
        st.stopped |= !dead;
        self.publish(&st);
        st.wipe();
        self.update_poll(&mut st);
        drop(st);
        let _ = sys::write(&self.wake, &1u64.to_ne_bytes());
    }

    fn thread_main(&self) {
        let run = || self.run();
        if std::panic::catch_unwind(std::panic::AssertUnwindSafe(run)).is_err() {
            self.die();
        }
        let mut st = self.lock_state();
        st.stats.cpu_ns = st.cpu_clock.take().map_or(0, sys::cpu_time);
        // Go sees EOF and calls Disable. The packet pairs stay open: EOF there would mean "TUN closed"
        // and make wireguard-go close the device.
        st.events = None;
    }
}
