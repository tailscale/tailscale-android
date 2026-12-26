// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! Cost per packet of the fast path, in one process:
//!
//!     cargo run --release --example bench [seconds per line]
//!     cargo run --release --features fault --example bench     (also counts system calls)
//!
//! For each traffic pattern the same generator runs against this crate and against "plain", a loop in
//! the way of the first prototype: one epoll, one read, one AEAD call and one write per packet, a fixed
//! peer and address, and no checks. The difference is what the checks and locks cost.
//!
//!     bench -child a|b
//!
//! is one node with fixed keys, for a load generator in another process: the TUN is fd 3, node a
//! listens on 127.0.0.1:50001 and b on 50002, and each line on stdin is answered with user ns, system ns
//! and context switches of the process.

#[path = "../tests/common/mod.rs"]
mod common;

use common::*;
use ring::aead::{Aad, LessSafeKey, Nonce, UnboundKey, CHACHA20_POLY1305};
use std::io::BufRead;
use std::net::{SocketAddr, UdpSocket};
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering::*};
use std::time::{Duration, Instant};
use tsfp::sys;

fn main() {
    let args: Vec<_> = std::env::args().collect();
    if args.get(1).is_some_and(|a| a == "-child") {
        return child(args[2] == "a");
    }
    let secs = args.get(1).and_then(|s| s.parse().ok()).unwrap_or(2.0);
    let dur = Duration::from_secs_f64(secs);
    println!("pattern  impl      packets  us CPU/pkt  wakeups/pkt  csw/pkt  syscalls/pkt  p50 us  p99 us");
    for pattern in ["single", "stream", "acks", "down", "up"] {
        for plain in [true, false] {
            run(pattern, plain, dur);
        }
    }
}

// ---- the prototype's loop ----

#[derive(Default)]
struct PlainStats {
    wakeups: AtomicU64,
    tid: AtomicU64,
    stop: AtomicBool,
}

fn key(b: u8) -> LessSafeKey {
    LessSafeKey::new(UnboundKey::new(&CHACHA20_POLY1305, &[b; 32]).unwrap())
}

fn aead_nonce(c: u64) -> Nonce {
    let mut n = [0; 12];
    n[4..].copy_from_slice(&c.to_le_bytes());
    Nonce::assume_unique_for_key(n)
}

fn plain_loop(tun: OwnedFd, udp: OwnedFd, to: Addr, st: &PlainStats) {
    st.tid.store(unsafe { libc::gettid() } as u64, SeqCst);
    let to = sys::Sockaddr::new(&to).unwrap();
    let (send, recv) = (key(TX_KEY), key(RX_KEY));
    let ep = sys::epoll_create().unwrap();
    for (id, fd) in [(1, &tun), (2, &udp)] {
        sys::epoll_change(&ep, fd, id, 0, libc::EPOLLIN as u32).unwrap();
    }
    let mut evs = [sys::NO_EVENT; 4];
    let mut b = [0u8; 2224];
    let mut counter = 0u64;
    while !st.stop.load(Relaxed) {
        let n = sys::epoll_wait(&ep, &mut evs).unwrap();
        st.wakeups.fetch_add(1, Relaxed);
        for ev in &evs[..n] {
            for _ in 0..64 {
                if ev.u64 == 1 {
                    let Ok(n) = sys::read(&tun, &mut b[16..2200]) else {
                        break;
                    };
                    let end = 16 + n.next_multiple_of(16);
                    b[16 + n..end].fill(0);
                    b[..4].copy_from_slice(&4u32.to_le_bytes());
                    b[4..8].copy_from_slice(&REMOTE.to_le_bytes());
                    b[8..16].copy_from_slice(&counter.to_le_bytes());
                    let nonce = aead_nonce(counter);
                    counter += 1;
                    let tag = send.seal_in_place_separate_tag(nonce, Aad::empty(), &mut b[16..end]);
                    b[end..end + 16].copy_from_slice(tag.unwrap().as_ref());
                    let _ = sys::sendto(&udp, &b[..end + 16], &to);
                } else {
                    let Ok(n) = sys::read(&udp, &mut b) else {
                        break;
                    };
                    if n < 32 {
                        continue;
                    }
                    let c = u64::from_le_bytes(b[8..16].try_into().unwrap());
                    let Ok(p) = recv.open_in_place(aead_nonce(c), Aad::empty(), &mut b[16..n])
                    else {
                        continue;
                    };
                    let len = usize::from(u16::from_be_bytes([p[2], p[3]]));
                    let _ = sys::write(&tun, &p[..len]);
                }
            }
        }
    }
}

// ---- load ----

/// CPU ns and context switches of a thread of this process.
fn thread_cost(tid: u64) -> (u64, u64) {
    let dir = format!("/proc/self/task/{tid}");
    let status = std::fs::read_to_string(format!("{dir}/status")).unwrap();
    let csw = status.lines().filter(|l| l.contains("ctxt_switches"));
    let csw = csw.map(|l| l.split_whitespace().last().unwrap().parse::<u64>().unwrap());
    // Same formula as pthread_getcpuclockid.
    let clock = (!(tid as libc::clockid_t) << 3) | 6;
    (sys::cpu_time(clock), csw.sum())
}

fn find_thread(name: &str) -> u64 {
    // The newest one: cores of earlier lines have ended.
    let tasks = std::fs::read_dir("/proc/self/task").unwrap().flatten();
    let tids = tasks
        .filter(|t| std::fs::read_to_string(t.path().join("comm")).is_ok_and(|c| c.trim() == name));
    let tids = tids.map(|t| t.file_name().to_str().unwrap().parse().unwrap());
    tids.max().expect("no thread")
}

fn packet(inbound: bool, len: usize, stamp: u64) -> Vec<u8> {
    let mut p = if inbound { inp(stamp) } else { out(stamp) };
    p.resize(len, 0);
    p[2..4].copy_from_slice(&(len as u16).to_be_bytes());
    p[24..26].copy_from_slice(&(len as u16 - 20).to_be_bytes());
    p
}

fn run(pattern: &str, plain: bool, dur: Duration) {
    let st: &'static PlainStats = Box::leak(Box::default());
    // Both variants look the same from outside: the apps' end of the TUN, an address, the remote socket.
    let mut node = None;
    let mut thread = None;
    let (tun, at, net) = if plain {
        let (apps, tun) = pair();
        let udp = UdpSocket::bind("127.0.0.1:0").unwrap();
        udp.set_nonblocking(true).unwrap();
        let net = UdpSocket::bind("127.0.0.1:0").unwrap();
        let (at, to) = (udp.local_addr().unwrap(), addr(net.local_addr().unwrap()));
        thread = Some(std::thread::spawn(move || {
            plain_loop(tun, udp.into(), to, st)
        }));
        (apps, at, net)
    } else {
        let n = node.insert(Node::new());
        n.learn();
        n.learn_source(0);
        (n.tun.try_clone().unwrap(), n.at, n.net.try_clone().unwrap())
    };
    std::thread::sleep(Duration::from_millis(50));
    let tid = if plain {
        st.tid.load(SeqCst)
    } else {
        find_thread("tsfp")
    };

    let done = AtomicBool::new(false);
    let arrived = AtomicU64::new(0);
    let base = Instant::now();
    let t = || base.elapsed().as_nanos() as u64;
    let mut lat: Vec<u64> = std::thread::scope(|sc| {
        let sink = |fd: i32, encrypted: bool| {
            let (done, arrived, t) = (&done, &arrived, &t);
            move || {
                let fd = std::mem::ManuallyDrop::new(unsafe { OwnedFd::from_raw_fd(fd) });
                let mut lat = Vec::with_capacity(1 << 20);
                while !done.load(Relaxed) {
                    let Some(p) = read_within(&*fd, 20) else {
                        continue;
                    };
                    arrived.fetch_add(1, Relaxed);
                    let p = if encrypted { open(TX_KEY, &p).2 } else { p };
                    let sent = number(&p);
                    if lat.len() < lat.capacity() && sent != 0 {
                        lat.push(t() - sent);
                    }
                }
                lat
            }
        };
        let a = sc.spawn(sink(tun.as_raw_fd(), false));
        let b = sc.spawn(sink(net.as_raw_fd(), true));
        let (cpu0, csw0) = thread_cost(tid);
        let w0 = wakeups(plain, st, &node);
        let c0 = syscalls();
        let (mut counter, mut sent) = (1, 0);
        let mut rx = |len| {
            let m = seal(RX_KEY, LOCAL, counter, &packet(true, len, t()));
            counter += 1;
            net.send_to(&m, at).is_ok()
        };
        let tx = |len| try_write(&tun, &packet(false, len, t()));
        let start = Instant::now();
        while start.elapsed() < dur {
            let flight = sent - arrived.load(Relaxed);
            let ok = match pattern {
                "single" => {
                    let ok = [tx(100), rx(100)];
                    std::thread::sleep(Duration::from_millis(5));
                    ok.into_iter().filter(|b| *b).count()
                }
                // About 10 Mbit/s in chunks, with an ACK for every second packet.
                "stream" => {
                    let mut ok = (0..10).filter(|_| rx(1280)).count();
                    ok += (0..5).filter(|_| tx(80)).count();
                    std::thread::sleep(Duration::from_millis(10));
                    ok
                }
                "acks" => {
                    let ok = (0..5).filter(|_| tx(80)).count();
                    std::thread::sleep(Duration::from_millis(1));
                    ok
                }
                _ if flight >= 64 => {
                    std::thread::yield_now();
                    0
                }
                "down" => usize::from(rx(1280)),
                _ => usize::from(tx(1280)),
            };
            sent += ok as u64;
        }
        std::thread::sleep(Duration::from_millis(30));
        let (cpu1, csw1) = thread_cost(tid);
        let n = arrived.load(SeqCst).max(1) as f64;
        let w = wakeups(plain, st, &node) - w0;
        let calls = syscalls().zip(c0).map(|(b, a)| (b - a) as f64 / n);
        let calls = calls.map_or("-".into(), |c| format!("{c:.2}"));
        print!(
            "{pattern:8} {:8} {:8}  {:10.2}  {:11.3}  {:7.3}  {calls:>12}",
            if plain { "plain" } else { "tsfp" },
            n,
            (cpu1 - cpu0) as f64 / 1e3 / n,
            w as f64 / n,
            (csw1 - csw0) as f64 / n,
        );
        done.store(true, SeqCst);
        a.join()
            .unwrap()
            .into_iter()
            .chain(b.join().unwrap())
            .collect()
    });
    lat.sort_unstable();
    let pct = |p: f64| {
        lat.get((lat.len() as f64 * p) as usize)
            .map_or(0.0, |n| *n as f64 / 1e3)
    };
    println!("  {:6.0}  {:6.0}", pct(0.5), pct(0.99));
    if let Some(t) = thread {
        st.stop.store(true, SeqCst);
        try_write(&tun, b"stop");
        t.join().unwrap();
    }
    if let Some(n) = &node {
        let s = n.core.stats();
        let slow = s.tun_to_go + s.udp_data_to_go - 1; // the first one taught the source
        assert_eq!(slow, 0, "{s:?}");
    }
}

/// Calls of module sys. The load generator does not use it.
fn syscalls() -> Option<u64> {
    #[cfg(feature = "fault")]
    return Some(tsfp::fault::SYSCALLS.load(SeqCst));
    #[cfg(not(feature = "fault"))]
    None
}

fn wakeups(plain: bool, st: &PlainStats, node: &Option<Node>) -> u64 {
    match node {
        Some(n) if !plain => n.core.stats().wakeups,
        _ => st.wakeups.load(SeqCst),
    }
}

// ---- child ----

fn child(a: bool) {
    let (core, _events) = H::new();
    core.block(1, false);
    let mut ids = [0; 2];
    let mut go = [-1; 2];
    let port =
        move |own: bool| SocketAddr::from(([127, 0, 0, 1], if a == own { 50001 } else { 50002 }));
    let udp = UdpSocket::bind(port(true)).unwrap();
    unsafe {
        assert_eq!(tsfp_tun_open(core.0, 3, &mut ids[0], &mut go[0]), 0);
        let fd = std::os::fd::IntoRawFd::into_raw_fd(udp);
        assert_eq!(tsfp_udp_open(core.0, fd, 4, &mut ids[1], &mut go[1]), 0);
    }
    assert_eq!(core.tun_start(ids[0]), 0);
    let [tun_go, udp_go] = go.map(|fd| unsafe { OwnedFd::from_raw_fd(fd) });
    let (peer, _) = core.peer(PEER_KEY, 1);
    let (send, recv) = if a {
        (TX_KEY, RX_KEY)
    } else {
        (RX_KEY, TX_KEY)
    };
    let (session, nonce) = peer.session(send, recv, 1, 1, true);
    assert_eq!(session.activate(), 0);
    let nonce = unsafe { &*nonce };
    core.path(PEER_KEY, 2).set(port(false), 1, u64::MAX);

    // Go's part: pass on what Rust does not know yet, and teach it.
    std::thread::spawn(move || loop {
        let Some(p) = read_within(&tun_go, -1) else {
            continue;
        };
        if p.is_empty() {
            return;
        }
        peer.install(OUT, core.gen(), &p);
        core.udp_send(
            ids[1],
            &seal(send, 1, nonce.fetch_add(1, SeqCst), &p),
            port(false),
        );
    });
    std::thread::spawn(move || loop {
        let Some(f) = read_within(&udp_go, -1) else {
            continue;
        };
        if f.is_empty() {
            return;
        }
        let (_, counter, p) = open(recv, &f[24..]);
        if session.accept(counter) && p.len() >= 20 {
            let p = &p[..usize::from(u16::from_be_bytes([p[2], p[3]]))];
            core.tun_write(ids[0], p);
            peer.install(IN, core.gen(), p);
        }
    });
    for _ in std::io::stdin().lock().lines() {
        let mut r: libc::rusage = unsafe { std::mem::zeroed() };
        unsafe { libc::getrusage(libc::RUSAGE_SELF, &mut r) };
        let total = sys::cpu_time(libc::CLOCK_PROCESS_CPUTIME_ID) as i64;
        let user = r.ru_utime.tv_sec * 1_000_000_000 + r.ru_utime.tv_usec * 1000;
        println!("{user} {} {}", total - user, r.ru_nvcsw + r.ru_nivcsw);
    }
    if std::env::var_os("TSFP_STATS").is_some() {
        eprintln!("{:?}", core.stats());
    }
}
