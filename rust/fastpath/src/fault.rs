// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! Fault injection and checks for the tests (feature "fault", include/tsfp_fault.h). Never in the app.
#![allow(clippy::missing_safety_doc)]

use crate::core::Core;
use crate::session::PeerShared;
use std::sync::atomic::{AtomicI32, AtomicU32, AtomicU64, Ordering::*};
use std::sync::Mutex;

/// All calls of module sys, for the benchmark.
pub static SYSCALLS: AtomicU64 = AtomicU64::new(0);

#[derive(Default)]
pub struct Fault {
    /// Added to CLOCK_BOOTTIME.
    pub clock: AtomicU64,
    /// Bits of core::FAULT_*. A bit is cleared when it has fired.
    panics: AtomicU32,
    send_errno: AtomicI32,
    send_count: AtomicU32,
}

impl Fault {
    pub fn hit(&self, point: u32) {
        if self.panics.load(Relaxed) & point != 0 {
            self.panics.fetch_and(!point, Relaxed);
            panic!("injected fault {point}");
        }
    }

    /// What the next sendmmsg must do: fail with an errno, or send only one message (errno 0).
    pub fn send(&self) -> Option<i32> {
        self.send_count
            .try_update(Relaxed, Relaxed, |n| n.checked_sub(1))
            .ok()
            .map(|_| self.send_errno.load(Relaxed))
    }
}

const PATTERN: u64 = 0xdead_f7ee_dead_f7ee;

/// Freed blocks that Go had pointers to. They are never reused, so a late write shows up.
static FREED: Mutex<Vec<&'static [AtomicU64]>> = Mutex::new(Vec::new());

/// Blocks that consist of 64-bit words only.
pub trait Words {}
impl Words for AtomicU64 {}
impl Words for PeerShared {}

pub fn quarantine<T: Words>(b: Box<T>) {
    let p: *const T = Box::leak(b);
    // PeerShared has two 32-bit fields next to each other, everything is atomic and 8-byte aligned.
    let words = unsafe { std::slice::from_raw_parts(p.cast::<AtomicU64>(), size_of::<T>() / 8) };
    for w in words {
        w.store(PATTERN, SeqCst);
    }
    FREED.lock().unwrap_or_else(|e| e.into_inner()).push(words);
}

/// Adds to the core's clock.
#[no_mangle]
pub unsafe extern "C" fn tsfp_fault_clock(c: *const Core, add_ns: u64) {
    (*c).fault.clock.fetch_add(add_ns, SeqCst);
}

/// The next passage of each point panics.
#[no_mangle]
pub unsafe extern "C" fn tsfp_fault_panic(c: *const Core, points: u32) {
    (*c).fault.panics.fetch_or(points, SeqCst);
}

/// The next `count` sendmmsg calls fail with `errno`, or send one message only if it is 0.
#[no_mangle]
pub unsafe extern "C" fn tsfp_fault_send(c: *const Core, errno: i32, count: u32) {
    (*c).fault.send_errno.store(errno, SeqCst);
    (*c).fault.send_count.store(count, SeqCst);
}

/// Peers, sessions and paths that are still in memory.
#[no_mangle]
pub unsafe extern "C" fn tsfp_fault_live(c: *const Core, out: *mut i64) {
    for (i, n) in (*c).live.iter().enumerate() {
        out.add(i).write(n.load(SeqCst));
    }
}

/// Words in freed blocks that somebody changed afterwards.
#[no_mangle]
pub extern "C" fn tsfp_fault_dirty() -> u64 {
    let freed = FREED.lock().unwrap_or_else(|e| e.into_inner());
    let words = freed.iter().flat_map(|b| b.iter());
    words.filter(|w| w.load(SeqCst) != PATTERN).count() as u64
}
