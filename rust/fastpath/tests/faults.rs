// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! Tests that need fault injection: cargo test --features fault

mod common;

use common::*;
use std::net::UdpSocket;
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd};
use std::sync::atomic::{AtomicBool, Ordering::*};
use std::time::Duration;
use tsfp::core::*;
use tsfp::flow::{GRACE_NS, LEASE_NS};

const FOREVER: u32 = u32::MAX;

/// 16 packets are sealed, but the socket takes none.
fn node_with_pending() -> Node {
    let n = Node::new();
    n.learn();
    n.core.fail_sends(libc::EAGAIN, FOREVER);
    for i in 0..16 {
        write(&n.tun, &out(i));
    }
    // The thread may take the packets in several passes: a pass ends with the first failed send, and
    // the TUN is not read again.
    wait_until("backpressure", || n.core.stats().backpressure > 0);
    n
}

/// Whatever withdraws a permission also takes back the sealed packets.
#[test]
fn pending_is_dropped() {
    type Op = fn(&Node);
    let ops: [(&str, Op); 16] = [
        ("bump", |n| n.core.bump()),
        ("block", |n| n.core.block(2, true)),
        ("park", |n| n.core.park(true)),
        ("withdraw", |n| n.path.withdraw()),
        ("other address", |n| {
            n.path.set("127.0.0.1:9".parse().unwrap(), 2, 3600 * SEC)
        }),
        ("shorter validity", |n| {
            n.path.set(n.net.local_addr().unwrap(), 1, SEC)
        }),
        ("path close", |n| n.path.close()),
        ("path replace", |n| _ = n.core.path(PEER_KEY, 5)),
        ("path free", |n| unsafe { tsfp_path_free(n.path.0) }),
        ("session revoke", |n| n.session.revoke()),
        ("revoke all", |n| unsafe {
            tsfp_peer_revoke_sessions(n.peer.0)
        }),
        ("rekey", |n| {
            assert_eq!(n.peer.session(1, 2, 3, 4, true).0.activate(), 0)
        }),
        ("peer stop", |n| n.peer.stop()),
        ("socket close", |n| {
            assert_eq!(n.core.close(n.udp_id), 0);
            let (id, _) = n.core.udp(UdpSocket::bind(n.at).unwrap());
            assert_ne!(id, n.udp_id);
        }),
        ("socket replacement", |n| {
            n.core.udp(UdpSocket::bind("127.0.0.1:0").unwrap());
        }),
        ("path expiry", |n| n.core.advance(3600 * SEC)),
    ];
    for (name, op) in ops {
        let n = node_with_pending();
        op(&n);
        if name == "path expiry" {
            // The next EPOLLOUT finds it.
            wait_until(name, || n.core.stats().drop_pending > 0);
        }
        let s = n.core.stats();
        n.core.fail_sends(0, 0);
        assert!((1..=16).contains(&s.drop_pending), "{name}: {s:?}");
        assert_eq!(s.tx_fast_pkts, 0, "{name}");
        // The TUN is polled again. The packets still in it are handled under the new state.
        let left = 16 - s.drop_pending as usize;
        write(&n.tun, b"marker");
        let mut to_go = 0;
        while read(&n.tun_go) != b"marker" {
            to_go += 1;
        }
        n.core.stats();
        let mut on_net = 0;
        while let Some(m) = read_within(&n.net, 0) {
            // The session of "rekey" has other numbers.
            let key = if m[4..8] == REMOTE.to_le_bytes() {
                TX_KEY
            } else {
                1
            };
            let (_, counter, _) = open(key, &m);
            assert!(
                counter >= s.drop_pending || name == "rekey",
                "{name}: packet {counter} was sealed before"
            );
            on_net += 1;
        }
        let elsewhere = name == "other address";
        assert!(
            elsewhere || to_go + on_net == left,
            "{name}: {to_go}+{on_net} of {left}"
        );
    }
}

/// Go's garbage collector frees sessions and peers long after they ended. That concerns no packet of the
/// others.
#[test]
fn pending_survives_a_late_free() {
    let n = Node::new();
    n.learn();
    let (other, _) = n.core.peer(PEER_KEY + 1, 9);
    let (old, _) = other.session(1, 2, 3, 4, true);
    assert_eq!(old.activate(), 0);
    old.revoke();
    n.core.fail_sends(libc::EAGAIN, FOREVER);
    write(&n.tun, &out(0));
    wait_until("backpressure", || n.core.stats().backpressure > 0);
    old.revoke();
    unsafe {
        tsfp_session_free(old.0);
        tsfp_peer_revoke_sessions(other.0);
        tsfp_peer_free(other.0);
    }
    assert_eq!(n.core.stats().drop_pending, 0);
    n.core.fail_sends(0, 0);
    assert_eq!(open(TX_KEY, &n.on_net()).1, 0);
}

/// The session ends before the path does.
#[test]
fn pending_expires_with_the_session() {
    let n = node_with_pending();
    n.core.advance(179 * SEC);
    wait_until("expiry", || n.core.stats().drop_pending > 0);
    n.core.fail_sends(0, 0);
    n.sync();
    assert_eq!(read_within(&n.net, 0), None);
    assert_eq!(n.core.stats().tx_fast_pkts, 0);
}

/// What stays allowed is sent later, once and in order.
#[test]
fn backpressure_resumes() {
    for errno in [libc::EAGAIN, 0] {
        let n = node_with_pending();
        let first = n.nonce.load(SeqCst);
        n.publish(); // only extends: nothing is dropped
        n.learn();
        n.core.fail_sends(errno, 50);
        let mut sent = 16;
        let mut next = 0;
        while next < 200 {
            while sent < 200 && try_write(&n.tun, &out(sent)) {
                sent += 1;
            }
            let (_, counter, plain) = open(TX_KEY, &n.on_net());
            assert_eq!((counter, number(&plain)), (next, next));
            next += 1;
        }
        let s = n.core.stats();
        assert_eq!((s.tx_fast_pkts, s.drop_pending), (200, 0));
        assert!(first <= 16 && s.backpressure > 0);
        n.assert_quiet();
        let w = n.core.stats().wakeups;
        std::thread::sleep(Duration::from_millis(50));
        assert_eq!(n.core.stats().wakeups, w, "EPOLLOUT is still set");
    }
}

/// Spec 8.2
#[test]
fn send_errors() {
    let n = Node::new();
    n.learn();
    for (i, e) in [libc::ENOBUFS, libc::EMSGSIZE].into_iter().enumerate() {
        n.core.fail_sends(e, 1);
        write(&n.tun, &out(1));
        n.sync();
        write(&n.tun, &out(2));
        assert_eq!(open(TX_KEY, &n.on_net()).1, 2 * i as u64 + 1);
        assert_eq!(n.core.stats().drop_udp_send, i as u64 + 1);
    }
    assert_eq!(n.event(0), Some((1, 0, 0, PEER_COOKIE)));
    assert_eq!(n.event(0), None);

    for e in [libc::EPERM, libc::ENETUNREACH] {
        n.path.set(n.net.local_addr().unwrap(), 42, SEC);
        n.core.fail_sends(e, 1);
        write(&n.tun, &out(3));
        assert_eq!(n.event(5000), Some((5, e as u16, 42, PATH_COOKIE)));
        write(&n.tun, &out(4));
        assert_eq!(read(&n.tun_go), out(4));
        // Receiving is not affected.
        n.assert_quiet();
        n.publish();
        write(&n.tun, &out(5));
        n.on_net();
    }
}

/// A steady UDP flow over three leases. Go answers the forwarded packet after 50 ms.
#[test]
fn lease_renewal() {
    const MS: u64 = 1_000_000;
    let n = Node::new();
    n.learn();
    n.learn_source(0);
    let mut answer_at = [None; 2];
    let mut forwarded = [0; 2];
    // The real clock runs as well, so the end is a time and not a number of steps.
    let now = || unsafe { (*n.core.0).now() };
    let end = now() + 3 * LEASE_NS + LEASE_NS / 2;
    let mut i = 0;
    while now() < end {
        i += 1;
        n.core.advance(MS);
        for dir in [OUT, IN] {
            let p = [out(i), inp(i)];
            let d = dir as usize;
            if answer_at[d] == Some(i) {
                answer_at[d] = None;
                assert!(n.peer.install(dir, n.core.gen(), &p[d]));
            }
            let slow = if dir == OUT {
                write(&n.tun, &p[d]);
                n.core.stats();
                let mut fds = [n.net.as_raw_fd(), n.tun_go.as_raw_fd()];
                either(&mut fds)
            } else {
                n.send(&seal(RX_KEY, LOCAL, i, &p[d]));
                let mut fds = [n.tun.as_raw_fd(), n.udp_go.as_raw_fd()];
                either(&mut fds)
            };
            if slow {
                forwarded[d] += 1;
                assert_eq!(
                    answer_at[d], None,
                    "a second packet of the same renewal, step {i}"
                );
                answer_at[d] = Some(i + 50);
            }
        }
    }
    assert_eq!(forwarded, [3, 3]);
    assert_eq!(n.core.stats().slow_renew, 6);
}

/// Waits for one message on either fd and reads it. True if it was the second one.
fn either(fds: &mut [i32; 2]) -> bool {
    let mut p = fds.map(|fd| libc::pollfd {
        fd,
        events: libc::POLLIN,
        revents: 0,
    });
    assert!(unsafe { libc::poll(p.as_mut_ptr(), 2, 5000) } > 0, "lost");
    let second = p[1].revents != 0;
    let mut b = [0u8; 4096];
    unsafe { libc::read(fds[usize::from(second)], b.as_mut_ptr().cast(), b.len()) };
    second
}

/// Without an answer from Go.
#[test]
fn lease_without_answer() {
    let n = Node::new();
    let is_fast = |i| {
        write(&n.tun, &out(i));
        !either(&mut [n.net.as_raw_fd(), n.tun_go.as_raw_fd()])
    };
    n.learn();
    n.core.advance(LEASE_NS - GRACE_NS / 2);
    assert!(is_fast(1));
    n.core.advance(GRACE_NS / 2);
    assert!(!is_fast(2));
    assert!(is_fast(3));
    n.core.advance(GRACE_NS);
    assert!(!is_fast(4) && !is_fast(5));

    n.learn();
    assert!(is_fast(6));
    n.core.advance(60 * SEC);
    assert!(
        !is_fast(7) && !is_fast(8),
        "an idle flow has no grace period"
    );
}

/// Rekey events and the last second that belongs to Go.
#[test]
fn session_age() {
    let n = Node::new();
    n.learn_source(0);
    let tx = |i| {
        n.learn();
        write(&n.tun, &out(i));
        !either(&mut [n.net.as_raw_fd(), n.tun_go.as_raw_fd()])
    };
    let rx = |i| {
        n.learn();
        n.send(&seal(RX_KEY, LOCAL, i, &inp(i)));
        !either(&mut [n.tun.as_raw_fd(), n.udp_go.as_raw_fd()])
    };
    let events = || {
        n.core.stats();
        std::iter::from_fn(|| n.event(0))
            .map(|e| e.0)
            .collect::<Vec<_>>()
    };
    assert!(tx(1) && rx(1));
    assert_eq!(events(), [1, 2]);
    n.core.advance(121 * SEC);
    assert!(tx(2) && tx(3) && rx(2));
    assert_eq!(events(), [3], "once a second");
    n.core.advance(SEC);
    assert!(tx(4));
    assert_eq!(events(), [3]);
    n.core.advance(44 * SEC);
    assert!(rx(3) && rx(4));
    assert_eq!(events(), [4]);

    n.core.advance(13 * SEC); // 179 s
    let nonce = n.nonce.load(SeqCst);
    assert!(!tx(5) && !rx(5));
    assert_eq!(n.nonce.load(SeqCst), nonce);
    assert!(n.session.accept(5));

    // A responder does not start handshakes because of the age, but because of the counter.
    let (s, nonce) = n.peer.session(TX_KEY, RX_KEY, LOCAL, REMOTE, false);
    assert_eq!(s.activate(), 0);
    n.core.advance(170 * SEC);
    n.publish();
    assert!(tx(6));
    assert_eq!(events(), []);
    unsafe { (*nonce).store((1 << 60) + 1, SeqCst) };
    assert!(tx(7));
    assert_eq!(events(), [3]);
}

/// After a panic nothing is fast, Go learns about it, and what Go needs still works. Traffic
/// is queued all the time, so the thread is waiting for the lock when the call panics.
#[test]
fn panics() {
    type Op = fn(&Node);
    let ops: [(u32, Op); 5] = [
        (FAULT_THREAD, |n| {
            wait_until("death", || n.core.gen() == 0);
            n.core.bump(); // waits for the thread's handler
        }),
        (FAULT_BUMP, |n| n.core.bump()),
        (FAULT_PEER_STOP, |n| n.peer.stop()),
        (FAULT_SESSION_REVOKE, |n| n.session.revoke()),
        (FAULT_PATH_SET, |n| n.path.withdraw()),
    ];
    for (point, op) in ops {
        for _ in 0..20 {
            let n = Node::new();
            n.learn();
            n.learn_source(0);
            let done = AtomicBool::new(false);
            std::thread::scope(|sc| {
                let _end = SetOnDrop(&done);
                sc.spawn(|| {
                    while !done.load(Relaxed) {
                        try_write(&n.tun, &out(1));
                    }
                });
                sc.spawn(|| {
                    let mut c = 1;
                    while !done.load(Relaxed) {
                        let _ = n.net.send_to(&seal(RX_KEY, LOCAL, c, &inp(1)), n.at);
                        c += 1;
                    }
                });
                wait_until("traffic", || n.core.stats().rx_fast_pkts > 10);
                n.core.panic_at(point);
                op(&n);
                assert_eq!(n.core.gen(), 0);
                let s = n.core.stats();
                let nonce = n.nonce.load(SeqCst);
                std::thread::sleep(Duration::from_millis(5));
                let t = n.core.stats();
                let handled = |s: &Stats| {
                    [
                        s.tx_fast_pkts,
                        s.rx_fast_pkts,
                        s.tun_to_go,
                        s.udp_data_to_go,
                        s.slow_no_flow,
                    ]
                };
                assert_eq!(handled(&s), handled(&t), "point {point}");
                assert_eq!(n.nonce.load(SeqCst), nonce);
            });
            loop {
                match read_within(&n.events, 5000) {
                    Some(e) if e.is_empty() => break,
                    Some(_) => {}
                    None => panic!("no EOF on the event pair"),
                }
            }
            // No EOF on the packet pairs.
            while let Some(p) = read_within(&n.tun_go, 0) {
                assert!(!p.is_empty());
            }
            // Go's own path.
            let used = 1 << 40;
            assert!(n.session.accept(used) && !n.session.accept(used));
            assert!(!n.session.accept(0), "the window was lost");
            assert_eq!(n.session.activate(), -libc::EPERM);
            assert_eq!(n.core.tun_start(n.tun_id), -libc::ESHUTDOWN);
            while read_within(&n.net, 0).is_some() {}
            let to = n.net.local_addr().unwrap();
            assert_eq!(n.core.udp_send(n.udp_id, b"Go", to), 2);
            assert_eq!(n.on_net(), b"Go");
            while read_within(&n.tun, 0).is_some() {}
            assert_eq!(n.core.tun_write(n.tun_id, b"Go"), 2);
            assert_eq!(read(&n.tun), b"Go");
            n.core.stop();
            let fd = unsafe { tsfp_tun_release(n.core.0, n.tun_id) };
            let tun = unsafe { OwnedFd::from_raw_fd(fd) };
            write(&tun, b"native");
            assert_eq!(read(&n.tun), b"native");
        }
    }
}

/// After a panic in the open functions the caller's fd is open and has no other owner.
#[test]
fn open_panics() {
    for udp in [false, true] {
        let n = Node::new();
        let s = UdpSocket::bind("127.0.0.1:0").unwrap();
        let (_apps, tun) = pair();
        let (mut id, mut go) = (0, -1);
        n.core.panic_at(FAULT_OPEN);
        let r = unsafe {
            if udp {
                tsfp_udp_open(n.core.0, s.as_raw_fd(), 4, &mut id, &mut go)
            } else {
                tsfp_tun_open(n.core.0, tun.as_raw_fd(), &mut id, &mut go)
            }
        };
        assert_eq!((r, id, go), (-libc::EIO, 0, -1));
        assert_eq!(n.core.gen(), 0);
        write(&tun, b"still open");
        // Another owner would keep the port.
        let at = s.local_addr().unwrap();
        drop(s);
        UdpSocket::bind(at).unwrap();
    }
}

/// Nobody writes to a freed shared block.
#[test]
fn freed_blocks_stay_untouched() {
    let n = Node::new();
    n.learn_source(0);
    for i in 0..2000 {
        let (p, _) = n.core.peer(PEER_KEY, 1);
        let (s, _) = p.session(TX_KEY, RX_KEY, i, REMOTE, true);
        assert_eq!(s.activate(), 0);
        let g = n.core.gen();
        p.install(OUT, g, &out(0));
        p.install(IN, g, &inp(0));
        for c in 0..4 {
            write(&n.tun, &out(c));
            n.send(&seal(RX_KEY, i, c, &inp(c)));
        }
        unsafe {
            if i % 2 == 0 {
                tsfp_peer_free(p.0);
                tsfp_session_free(s.0);
            } else {
                tsfp_session_free(s.0);
                tsfp_peer_free(p.0);
            }
        }
        while read_within(&n.udp_go, 0).is_some() || read_within(&n.tun_go, 0).is_some() {}
        while read_within(&n.net, 0).is_some() || read_within(&n.tun, 0).is_some() {}
    }
    let s = n.core.stats();
    println!("{s:?}");
    assert!(s.tx_fast_pkts > 0);
    assert_eq!(tsfp::fault::tsfp_fault_dirty(), 0);
    let mut live = [0; 3];
    unsafe { tsfp::fault::tsfp_fault_live(n.core.0, live.as_mut_ptr()) };
    assert_eq!(live, [1, 1, 1]);
}
