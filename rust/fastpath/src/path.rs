// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! Trusted direct addresses published by magicsock.

use crate::core::{Core, FAULT_PATH_SET};
use crate::io::Addr;
use crate::sys::Sockaddr;
use std::sync::atomic::{AtomicU64, Ordering::Relaxed};
use std::sync::Arc;

/// `tsfp_path_stats`. Ages are `u64::MAX` for never.
#[repr(C)]
#[derive(Clone, Copy, Debug)]
pub struct PathStats {
    pub tx_age_ns: u64,
    pub rx_age_ns: u64,
    pub tx_pkts: u64,
    pub tx_bytes: u64,
    pub rx4_pkts: u64,
    pub rx4_bytes: u64,
    pub rx6_pkts: u64,
    pub rx6_bytes: u64,
}

const _: () = assert!(size_of::<PathStats>() == 64);

/// Packets of one direction. Only the packet thread writes, so plain loads and stores are enough.
#[derive(Default)]
pub struct Traffic {
    last: AtomicU64,
    pkts: AtomicU64,
    bytes: AtomicU64,
}

impl Traffic {
    pub fn add(&self, bytes: usize, now: u64) {
        self.last.store(now, Relaxed);
        self.pkts.store(self.pkts.load(Relaxed) + 1, Relaxed);
        self.bytes
            .store(self.bytes.load(Relaxed) + bytes as u64, Relaxed);
    }

    fn age(&self, now: u64) -> u64 {
        match self.last.load(Relaxed) {
            0 => u64::MAX,
            t => now.saturating_sub(t),
        }
    }
}

/// `tsfp_path`: the handle and its statistics, which stay readable after a close.
pub struct Path {
    pub core: &'static Core,
    id: u64,
    key: [u8; 32],
    pub cookie: u64,
    pub tx: Traffic,
    /// By address family, which need not be the one of the target.
    pub rx4: Traffic,
    pub rx6: Traffic,
}

impl Drop for Path {
    fn drop(&mut self) {
        self.core.live[2].fetch_sub(1, Relaxed);
    }
}

#[derive(Clone, Copy)]
pub struct Target {
    pub addr: Addr,
    pub sa: Sockaddr,
    pub deadline: u64,
}

/// An open path, in the state. Its existence is the permission to receive for the peer key (I22).
pub struct PathEntry {
    pub path: Arc<Path>,
    /// Where fast TX may send to, until the deadline (I10).
    pub target: Option<Target>,
    pub token: u32,
}

impl Path {
    pub fn open(core: &'static Core, key: [u8; 32], cookie: u64) -> Option<Arc<Path>> {
        core.live[2].fetch_add(1, Relaxed);
        let path = Arc::new(Path {
            core,
            id: core.next_id(),
            key,
            cookie,
            tx: Traffic::default(),
            rx4: Traffic::default(),
            rx6: Traffic::default(),
        });
        let mut st = core.lock_state();
        if !st.alive() {
            return None;
        }
        let entry = PathEntry {
            path: path.clone(),
            target: None,
            token: 0,
        };
        if st.paths.insert(key, entry).is_some() {
            core.clear_pending(&mut st);
        }
        Some(path)
    }

    /// Publishes an address for `valid_ns`, or withdraws with None. Nothing happens if the path is
    /// closed or replaced.
    pub fn set(&self, target: Option<(Addr, Sockaddr, u64)>, token: u32) {
        let mut st = self.core.lock_state();
        self.core.fault(FAULT_PATH_SET);
        let Some(e) = st.paths.get_mut(&self.key).filter(|e| e.path.id == self.id) else {
            return;
        };
        let new = target.map(|(addr, sa, valid_ns)| Target {
            addr,
            sa,
            deadline: self.core.now().saturating_add(valid_ns),
        });
        // Sealed packets may stay only if they would be sent in the same way under the new state (I10).
        let extended = match (&e.target, &new) {
            (Some(old), Some(new)) => old.addr == new.addr && old.deadline <= new.deadline,
            (None, _) => true,
            (Some(_), None) => false,
        };
        e.target = new;
        e.token = token;
        if !extended {
            self.core.clear_pending(&mut st);
        }
    }

    pub fn close(&self) {
        let mut st = self.core.lock_state();
        if st
            .paths
            .get(&self.key)
            .is_some_and(|e| e.path.id == self.id)
        {
            st.paths.remove(&self.key);
            self.core.clear_pending(&mut st);
        }
    }

    pub fn stats(&self) -> PathStats {
        let now = self.core.now();
        PathStats {
            tx_age_ns: self.tx.age(now),
            rx_age_ns: self.rx4.age(now).min(self.rx6.age(now)),
            tx_pkts: self.tx.pkts.load(Relaxed),
            tx_bytes: self.tx.bytes.load(Relaxed),
            rx4_pkts: self.rx4.pkts.load(Relaxed),
            rx4_bytes: self.rx4.bytes.load(Relaxed),
            rx6_pkts: self.rx6.pkts.load(Relaxed),
            rx6_bytes: self.rx6.bytes.load(Relaxed),
        }
    }
}
