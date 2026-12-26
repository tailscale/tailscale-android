// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! Tests of the invariants in DESIGN.md against the C ABI. Those that need another clock, failing sends or injected
//! panics are in faults.rs.

mod common;

use common::*;
use std::net::UdpSocket;
use std::os::fd::{AsRawFd, FromRawFd, IntoRawFd, OwnedFd};
use std::ptr::null_mut;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering::*};
use std::time::{Duration, Instant};

#[test]
fn both_directions() {
    for local in ["127.0.0.1:0", "[::1]:0"] {
        let n = Node::on(local);
        // Nothing learned: everything goes to Go, unchanged.
        write(&n.tun, &out(1));
        assert_eq!(read(&n.tun_go), out(1));
        let m = seal(RX_KEY, LOCAL, 0, &inp(1));
        n.send(&m);
        assert_eq!(n.go_udp(), m);
        assert!(n.session.accept(0));

        n.learn();
        for i in 0..100 {
            write(&n.tun, &out(i));
            let (index, counter, plain) = open(TX_KEY, &n.on_net());
            assert_eq!((index, counter), (REMOTE, i));
            assert_eq!(plain.len(), 48);
            assert_eq!(plain[..36], out(i)[..]);

            n.send(&seal(RX_KEY, LOCAL, 1 + i, &inp(i)));
            assert_eq!(read(&n.tun), inp(i));
            assert!(!n.session.accept(1 + i), "not marked");
        }
        n.assert_quiet();
        assert_eq!(n.nonce.load(SeqCst), 100);

        let s = n.core.stats();
        assert_eq!((s.tx_fast_pkts, s.rx_fast_pkts), (100, 100));
        assert_eq!((s.tx_fast_bytes, s.rx_fast_bytes), (8000, 8000));
        assert_eq!((s.slow_no_flow, s.slow_new_source), (1, 1));
        assert!(s.cpu_ns > 0);
        assert_eq!(n.shared.tx_bytes.swap(0, SeqCst), 100 * (48 + 40));
        assert_eq!(n.shared.rx_bytes.swap(0, SeqCst), 100 * (48 + 32));
        assert_ne!(n.core.shared().last_fast_ns.load(SeqCst), 0);
        let p = n.path.stats();
        assert_eq!(
            (
                p.tx_pkts,
                p.tx_bytes,
                p.rx4_pkts,
                p.rx4_bytes,
                p.rx6_pkts,
                p.rx6_bytes
            ),
            if n.net.local_addr().unwrap().is_ipv4() {
                (100, 8000, 100, 8000, 0, 0)
            } else {
                (100, 8000, 0, 0, 100, 8000)
            }
        );
        assert!(p.tx_age_ns < 5 * SEC && p.rx_age_ns < 5 * SEC);
    }
}

/// I20: what Go's timers see.
#[test]
fn timer_words_and_events() {
    let n = Node::new();
    n.learn();
    n.learn_source(0);
    let sh = n.shared;
    let since = || {
        (
            sh.tx_unanswered_since.load(SeqCst),
            sh.rx_unacked_since.load(SeqCst),
        )
    };

    write(&n.tun, &out(1));
    n.on_net();
    assert_eq!(n.event(5000), Some((1, 0, 0, PEER_COOKIE)));
    let first = since().0;
    assert!(first != 0 && since().1 == 0);
    write(&n.tun, &out(2));
    n.on_net();
    n.sync();
    assert_eq!(since(), (first, 0)); // the oldest one counts
    assert_eq!(n.event(0), None);

    n.send(&seal(RX_KEY, LOCAL, 1, &inp(1)));
    read(&n.tun);
    n.sync();
    assert_eq!(n.event(0), Some((2, 0, 0, PEER_COOKIE)));
    assert!(since().0 == 0 && since().1 != 0);

    // A keepalive answers, but needs no answer.
    write(&n.tun, &out(3));
    n.on_net();
    n.sync();
    assert!(since().0 != 0 && since().1 == 0);
    assert_eq!(n.event(0), None, "hs_armed is still set");
    n.send(&seal(RX_KEY, LOCAL, 2, b""));
    n.sync();
    assert_eq!(since(), (0, 0));
    assert_eq!(n.core.stats().rx_keepalives, 1);
    assert!(!n.session.accept(2));

    // Go's timer has run out: the next packet arms it again.
    sh.hs_armed.store(0, SeqCst);
    write(&n.tun, &out(4));
    n.on_net();
    assert_eq!(n.event(5000), Some((1, 0, 0, PEER_COOKIE)));

    // Nobody reads the events. The arm is undone, so that it is tried again.
    while n.core.stats().events_lost == 0 {
        sh.hs_armed.store(0, SeqCst);
        sh.tx_unanswered_since.store(0, SeqCst);
        write(&n.tun, &out(5));
        n.on_net();
    }
    n.sync();
    assert_eq!((since().0, sh.hs_armed.load(SeqCst)), (0, 0));
}

#[test]
fn hold_gives_packets_to_go() {
    let n = Node::new();
    n.learn();
    n.shared.tx_hold.store(1, SeqCst);
    write(&n.tun, &out(1));
    assert_eq!(read(&n.tun_go), out(1));
    n.shared.tx_hold.store(0, SeqCst);
    write(&n.tun, &out(2));
    assert_eq!(open(TX_KEY, &n.on_net()).1, 0, "a nonce was wasted");
}

#[test]
fn slow_packets_are_not_marked() {
    let n = Node::new();
    n.learn();
    n.learn_source(0);
    let icmp = {
        let mut p = inp(1);
        p[9] = 1;
        p
    };
    let m = seal(RX_KEY, LOCAL, 7, &icmp);
    n.send(&m);
    assert_eq!(n.go_udp(), m);
    assert!(n.session.accept(7));
    assert!(!n.session.accept(7));
    // Now Rust sees it as a replay.
    n.send(&m);
    n.assert_quiet();
    assert_eq!(n.core.stats().drop_replay, 1);
    assert_eq!(n.shared.rx_replays.load(SeqCst), 1);
}

/// Replays from other addresses do not push the real one out of the known sources.
#[test]
fn replays_from_other_sources() {
    let n = Node::new();
    n.learn();
    n.learn_source(0);
    let m = seal(RX_KEY, LOCAL, 1, &inp(1));
    n.send(&m);
    assert_eq!(read(&n.tun), inp(1));
    for _ in 0..5 {
        let other = UdpSocket::bind("127.0.0.1:0").unwrap();
        other.send_to(&m, n.at).unwrap();
    }
    n.assert_quiet();
    let s = n.core.stats();
    assert_eq!((s.drop_replay, s.slow_new_source), (5, 1));
    n.send(&seal(RX_KEY, LOCAL, 2, &inp(2)));
    assert_eq!(read(&n.tun), inp(2));

    // Four genuine other sources do.
    for i in 0..4 {
        let other = UdpSocket::bind("127.0.0.1:0").unwrap();
        other
            .send_to(&seal(RX_KEY, LOCAL, 3 + i, b""), n.at)
            .unwrap();
        read(&n.udp_go);
    }
    n.send(&seal(RX_KEY, LOCAL, 7, &inp(7)));
    n.go_udp();
}

/// No changed bit gets a packet delivered.
#[test]
fn bit_flips() {
    let n = Node::new();
    n.learn();
    n.learn_source(0);
    let m = seal(RX_KEY, LOCAL, 1, &inp(1));
    let mut to_go = 0;
    for i in 0..m.len() * 8 {
        let mut bad = m.clone();
        bad[i / 8] ^= 1 << (i % 8);
        n.send(&bad);
        let (_, udp) = n.sync();
        if i < 64 {
            // Another type or receiver: Go's business.
            assert_eq!(udp, [bad]);
            to_go += 1;
        } else {
            assert!(udp.is_empty(), "bit {i}");
        }
    }
    let s = n.core.stats();
    assert_eq!((s.drop_auth, to_go), (m.len() as u64 * 8 - 64, 64));
    assert_eq!(read_within(&n.tun, 0), None);
    // Nothing was marked.
    n.send(&m);
    assert_eq!(read(&n.tun), inp(1));

    for len in 0..m.len() {
        n.send(&seal(RX_KEY, LOCAL, 2, &inp(2))[..len]);
    }
    n.sync();
    assert_eq!(read_within(&n.tun, 0), None);
}

/// The flow belongs to the peer whose key decrypts.
#[test]
fn flow_of_another_peer() {
    let n = Node::new();
    n.learn();
    n.learn_source(0);
    let (b, _) = n.core.peer(0x44, 9);
    let (sb, _) = b.session(0x55, 0x66, 77, 88, false);
    assert_eq!(sb.activate(), 0);
    n.core.path(0x44, 10);
    n.send(&seal(0x66, 77, 0, b""));
    n.go_udp();

    let spoofed = seal(0x66, 77, 1, &inp(1));
    n.send(&spoofed);
    assert_eq!(n.go_udp(), spoofed);
    assert_eq!(n.core.stats().slow_no_flow, 1);
    assert_eq!(read_within(&n.tun, 0), None);
    // Swapped indexes do not decrypt.
    n.send(&seal(0x66, LOCAL, 2, &inp(1)));
    n.assert_quiet();
    assert_eq!(n.core.stats().drop_auth, 1);
}

const ACK: u8 = 0x10;

/// A TCP packet between the two nodes with these flags, sequence number, acknowledgement and data.
fn tcp(out: bool, flags: u8, seq: u32, ack: u32, data: &[u8]) -> Vec<u8> {
    let len = 40 + data.len() as u8;
    let mut p = vec![0x45, 0, 0, len, 0, 0, 0, 0, 64, 6, 0, 0];
    let ends = [[10, 0, 0, 1], [10, 0, 0, 2]];
    let ports = [[0x90, 1], [0, 80]];
    let (a, b) = if out { (0, 1) } else { (1, 0) };
    p.extend([ends[a], ends[b]].concat());
    p.extend([ports[a], ports[b]].concat());
    p.extend([seq.to_be_bytes(), ack.to_be_bytes()].concat());
    p.extend([0x50, flags | ACK, 1, 0, 0, 0, 0, 0]);
    p.extend(data);
    p
}

/// The way of a connection whose client closes its side right behind the request, for which gVisor needs all
/// packets in order.
#[test]
fn nothing_overtakes() {
    let n = Node::new();
    n.learn();
    n.learn_source(0);
    let gen = n.core.gen();
    let slow = |p: &[u8]| {
        write(&n.tun, p);
        assert_eq!(read(&n.tun_go), p);
    };
    let fast = |p: &[u8]| {
        write(&n.tun, p);
        assert_eq!(open(TX_KEY, &n.on_net()).2[..p.len()], *p);
    };
    let counter = std::cell::Cell::new(10);
    let back = |p: &[u8]| {
        counter.set(counter.get() + 1);
        n.send(&seal(RX_KEY, LOCAL, counter.get(), p));
        assert_eq!(read(&n.tun), p);
    };
    assert!(n.peer.install(IN, gen, &tcp(false, 0, 1, 1, b"")));

    // Go learns the flow from the end of the handshake. Neither time nor the next packets make it fast.
    let end = tcp(true, 0, 1, 1, b"");
    slow(&end);
    assert!(n.peer.install(OUT, gen, &end));
    std::thread::sleep(Duration::from_millis(100));
    let get = tcp(true, 8, 1, 1, b"GET /");
    slow(&get);
    assert!(n.peer.install(OUT, gen, &get));
    // The answer does. But a FIN still gives the request the time to leave Go, and all others follow it.
    back(&tcp(false, 0, 1, 1, b""));
    fast(&tcp(true, 0, 6, 1, b""));
    slow(&tcp(true, 1, 6, 1, b""));
    back(&tcp(false, 0, 1, 6, b"200"));
    slow(&tcp(true, 0, 7, 4, b""));
    assert!(!n.peer.install(OUT, gen, &tcp(true, 0, 7, 4, b"")));
    n.core.bump();
    let gen = n.core.gen();
    n.learn();
    assert!(n.peer.install(IN, gen, &tcp(false, 0, 1, 1, b"")));
    assert!(!n.peer.install(OUT, gen, &tcp(true, 0, 7, 4, b"")));
    // Until the server has the FIN.
    back(&tcp(false, 0, 4, 7, b"OK"));
    slow(&tcp(true, 0, 7, 6, b""));
    assert!(n.peer.install(OUT, gen, &tcp(true, 0, 7, 6, b"")));
    back(&tcp(false, 0, 6, 7, b"."));
    fast(&tcp(true, 0, 7, 7, b""));

    // The FIN of a connection that was fast for long is fast like the rest, and the flow stays.
    std::thread::sleep(Duration::from_nanos(tsfp::flow::CLOSING_NS));
    fast(&tcp(true, 1, 7, 7, b""));
    fast(&tcp(true, 0, 8, 7, b""));
    back(&tcp(false, 1, 7, 8, b""));

    // An inbound FIN or RST that goes to Go keeps the ones behind it there for a while.
    for (i, flags) in [4, 0].into_iter().enumerate() {
        let m = seal(RX_KEY, LOCAL, 50 + i as u64, &tcp(false, flags, 8, 8, b""));
        n.send(&m);
        assert_eq!(n.go_udp(), m);
    }
    assert!(!n.peer.install(IN, gen, &tcp(false, 0, 8, 8, b"")));
    // Other connections do not notice.
    write(&n.tun, &out(5));
    assert_eq!(open(TX_KEY, &n.on_net()).2[..36], out(5)[..]);

    // Nor does a FIN lose its place that Go got while nothing was fast.
    n.core.block(2, true);
    slow(&tcp(true, 1, 8, 8, b""));
    n.core.block(2, false);
    let gen = n.core.gen();
    assert!(!n.peer.install(OUT, gen, &tcp(true, 0, 9, 8, b"")));
    n.assert_quiet();
}

/// What was read in front of a FIN is on the network before Go gets the FIN.
#[test]
fn a_fin_waits_for_the_batch() {
    let n = Node::new();
    n.learn();
    let data = tcp(true, 0, 1, 1, b"data");
    assert!(n.peer.install(OUT, n.core.gen(), &tcp(true, 0, 1, 1, b"")));
    n.learn_source(0);
    n.send(&seal(RX_KEY, LOCAL, 1, &tcp(false, 0, 1, 1, b"")));
    n.go_udp();
    let mut buf = [0; 2000];
    for i in 0..200 {
        // The thread wakes up for the first one, and finds the FIN behind the others.
        for _ in 0..8 {
            write(&n.tun, &data);
        }
        write(&n.tun, &tcp(true, 1, 5, 1, b""));
        read(&n.tun_go);
        n.net.set_nonblocking(true).unwrap();
        for k in 0..8 {
            assert!(n.net.recv(&mut buf).is_ok(), "round {i}: only {k} packets");
        }
        n.net.set_nonblocking(false).unwrap();
        n.send(&seal(RX_KEY, LOCAL, 2 + i, &tcp(false, 0, 1, 6, b"")));
        n.go_udp();
    }
}

/// The protocol of the policy generation, with learners and a setter that race. A packet that was sent after the
/// policy became "deny" and the generation was bumped is never fast.
#[test]
fn deny_after_bump_storm() {
    let n = Node::new();
    n.learn_source(0);
    let allow = AtomicBool::new(true);
    let done = AtomicBool::new(false);
    let core = n.core;
    let peer = n.peer;
    std::thread::scope(|sc| {
        for _ in 0..3 {
            sc.spawn(|| {
                while !done.load(Relaxed) {
                    let g = core.gen();
                    if allow.load(SeqCst) {
                        std::hint::spin_loop();
                        peer.install(OUT, g, &out(0));
                        peer.install(IN, g, &inp(0));
                    }
                }
            });
        }
        sc.spawn(|| {
            while !done.load(Relaxed) {
                core.block(8, true);
                core.block(8, false);
                std::thread::sleep(Duration::from_micros(300));
            }
        });
        let (mut fast, mut counter) = (0, 1);
        let mut round = |tag: u64, denied: bool| {
            for i in 0..4 {
                write(&n.tun, &out(tag + i));
                n.send(&seal(RX_KEY, LOCAL, counter, &inp(tag + i)));
                counter += 1;
            }
            let (tun, udp) = n.sync();
            let mut on_net = 0;
            while let Some(m) = read_within(&n.net, 0) {
                open(TX_KEY, &m);
                on_net += 1;
            }
            let mut on_tun = 0;
            while read_within(&n.tun, 0).is_some() {
                on_tun += 1;
            }
            assert_eq!((tun.len() + on_net, udp.len() + on_tun), (4, 4));
            assert!(!denied || on_net + on_tun == 0, "fast while denied");
            on_net + on_tun
        };
        let _end = SetOnDrop(&done);
        let end = Instant::now() + Duration::from_secs(4);
        let mut rounds = 0;
        while Instant::now() < end {
            fast += round(rounds * 16, false);
            allow.store(false, SeqCst);
            core.bump();
            round(rounds * 16 + 8, true);
            allow.store(true, SeqCst);
            rounds += 1;
        }
        println!("{rounds} rounds, {fast} fast packets, {:?}", core.stats());
        assert!(fast > 0);
    });
}

/// I8: an install with an older generation is refused, whatever happens in between.
#[test]
fn generations() {
    let n = Node::new();
    let g = n.core.gen();
    assert!(n.peer.install(OUT, g, &out(0)));
    n.core.bump();
    assert_ne!(n.core.gen(), g);
    write(&n.tun, &out(1));
    assert_eq!(read(&n.tun_go), out(1));
    n.learn_source(0);
    assert!(n.peer.install(IN, g + 1, &inp(0)));
    n.core.bump();
    n.core.bump();
    let g = n.core.gen() - 1;
    let m = seal(RX_KEY, LOCAL, 1, &inp(1));
    n.send(&m);
    assert_eq!(n.go_udp(), m);
    for bad in [0, g, g + 2, u64::MAX] {
        assert!(!n.peer.install(OUT, bad, &out(0)));
    }
    n.core.block(4, true);
    n.core.block(16, true);
    assert_eq!(n.core.gen(), 0);
    assert!(!n.peer.install(OUT, g + 1, &out(0)));
    n.core.block(4, false);
    assert_eq!(n.core.gen(), 0);
    n.core.block(16, false);
    let g = n.core.gen();
    assert!(!n.peer.install(OUT, g, b"no packet"));
    assert!(!n.peer.install(2, g, &out(0)));
    assert!(n.peer.install(OUT, g, &out(0)));
    n.peer.stop();
    assert!(!n.peer.install(OUT, g, &out(0)));
}

#[test]
fn paths() {
    let n = Node::new();
    n.learn();
    n.learn_source(0);
    let slow = |why: &str| {
        write(&n.tun, &out(9));
        assert_eq!(read(&n.tun_go), out(9), "{why}");
        n.sync();
        assert_eq!(read_within(&n.net, 0), None, "{why}");
    };
    let fast = || {
        write(&n.tun, &out(1));
        n.on_net();
    };
    let net = n.net.local_addr().unwrap();
    fast();
    n.path.withdraw();
    slow("withdrawn");
    n.path.set(net, 2, 20_000_000);
    std::thread::sleep(Duration::from_millis(30));
    slow("expired");
    // Receiving needs only the open path.
    n.send(&seal(RX_KEY, LOCAL, 1, &inp(1)));
    assert_eq!(read(&n.tun), inp(1));

    n.path.set(net, 3, u64::MAX);
    fast();
    n.path.set("[::1]:9".parse().unwrap(), 4, SEC);
    slow("no socket of that family");
    unsafe {
        let mut a = addr(net);
        a.family = 5;
        tsfp_path_set(n.path.0, &a, 5, SEC);
    }
    slow("bad family");

    // Another address: the new one is used at once.
    let other = UdpSocket::bind("127.0.0.1:0").unwrap();
    n.path.set(other.local_addr().unwrap(), 6, SEC);
    write(&n.tun, &out(2));
    read(&other);

    // Replaced: the old handle has no effect any more.
    let newer = n.core.path(PEER_KEY, 99);
    slow("the new path has no address");
    n.path.set(net, 7, SEC);
    slow("old handle");
    n.path.close();
    newer.set(net, 1, SEC);
    fast();
    assert_eq!(n.path.stats().rx4_pkts, 1);
    assert_eq!(newer.stats().tx_pkts, 1);

    // Closed: also nothing is decrypted.
    newer.close();
    slow("closed");
    let m = seal(RX_KEY, LOCAL, 2, &inp(2));
    let before = n.core.stats().slow_no_path;
    n.send(&m);
    assert_eq!(n.go_udp(), m);
    assert_eq!(n.core.stats().slow_no_path, before + 1);
    let mut forged = m.clone();
    forged[20] ^= 1;
    n.send(&forged);
    assert_eq!(n.go_udp(), forged);
    newer.set(net, 2, SEC);
    slow("set after close");
}

/// I2: only the current session sends; the previous one still receives.
#[test]
fn sessions() {
    let n = Node::new();
    n.learn();
    n.learn_source(0);
    let (next, nonce) = n.peer.session(0x77, 0x78, 500, 600, false);
    // Known but not active: nothing for Rust to do.
    let m = seal(0x78, 500, 0, &inp(1));
    n.send(&m);
    assert_eq!(n.go_udp(), m);
    write(&n.tun, &out(1));
    assert_eq!(open(TX_KEY, &n.on_net()).0, REMOTE);

    assert_eq!(next.activate(), 0);
    write(&n.tun, &out(2));
    let (index, counter, _) = open(0x77, &n.on_net());
    assert_eq!((index, counter), (600, 0));
    n.send(&seal(RX_KEY, LOCAL, 1, &inp(3)));
    assert_eq!(read(&n.tun), inp(3));

    // Out of nonces (or expired by Go): Go starts a handshake.
    unsafe { (*nonce).store(REJECT, SeqCst) };
    write(&n.tun, &out(4));
    assert_eq!(read(&n.tun_go), out(4));
    assert_eq!(unsafe { (*nonce).load(SeqCst) }, REJECT);

    n.session.revoke();
    let m = seal(RX_KEY, LOCAL, 2, &inp(5));
    n.send(&m);
    assert_eq!(n.go_udp(), m);
    assert!(n.session.accept(2) && !n.session.accept(1));
    assert_eq!(n.session.activate(), -libc::EPERM);

    let (late, nonce) = n.peer.session(1, 2, 3, 4, true);
    unsafe { (*nonce).store(REJECT, SeqCst) };
    assert_eq!(late.activate(), -libc::EPERM);
    unsafe { tsfp_peer_revoke_sessions(n.peer.0) };
    assert_eq!(next.activate(), -libc::EPERM);
    // The peer itself goes on.
    let (again, _) = n.peer.session(0x79, 0x7a, 501, 601, true);
    assert_eq!(again.activate(), 0);
    write(&n.tun, &out(6));
    assert_eq!(open(0x79, &n.on_net()).0, 601);
    n.peer.stop();
    assert!(n.peer.session(1, 2, 3, 4, true).0 .0.is_null());
    assert_eq!(again.activate(), -libc::EPERM);
    write(&n.tun, &out(7));
    assert_eq!(read(&n.tun_go), out(7));
}

/// Opening and closing under load hits no foreign fd, and a port is free at once.
#[test]
fn close_never_hits_foreign_fds() {
    let n = Node::new();
    n.learn();
    let done = AtomicBool::new(false);
    let ids = [AtomicU64::new(0), AtomicU64::new(0)];
    let core = n.core;
    std::thread::scope(|sc| {
        // Takes and releases fd numbers as fast as possible. Every pipe must only contain its own bytes.
        for t in 0..2u8 {
            let done = &done;
            sc.spawn(move || {
                let mut rounds = 0;
                while !done.load(Relaxed) {
                    let mut p = [0; 2];
                    assert_eq!(unsafe { libc::pipe2(p.as_mut_ptr(), libc::O_NONBLOCK) }, 0);
                    let (r, w) =
                        unsafe { (OwnedFd::from_raw_fd(p[0]), OwnedFd::from_raw_fd(p[1])) };
                    let mut b = [0u8; 256];
                    std::thread::yield_now();
                    unsafe {
                        assert_eq!(libc::write(w.as_raw_fd(), [t; 3].as_ptr().cast(), 3), 3);
                        assert_eq!(libc::read(r.as_raw_fd(), b.as_mut_ptr().cast(), 256), 3);
                    }
                    assert_eq!(b[..3], [t; 3]);
                    rounds += 1;
                }
                println!("{rounds} pipes");
            });
        }
        // Go's writers, always a little late.
        for _ in 0..2 {
            sc.spawn(|| {
                let to = "127.0.0.1:9".parse().unwrap();
                while !done.load(Relaxed) {
                    let r = core.tun_write(ids[0].load(Relaxed), b"foreign bytes");
                    assert!(
                        r > 0 || r == -libc::EBADF || r == -libc::EAGAIN || r == -libc::EPIPE,
                        "{r}"
                    );
                    let r = core.udp_send(ids[1].load(Relaxed), b"foreign bytes", to);
                    assert!(
                        r > 0
                            || r == -libc::EBADF
                            || r == -libc::EAGAIN
                            || r == -libc::ECONNREFUSED,
                        "{r}"
                    );
                }
            });
        }
        assert_eq!(core.close(n.udp_id), 0);
        let port = n.at;
        let _end = SetOnDrop(&done);
        let end = Instant::now() + Duration::from_secs(3);
        let mut rounds = 0;
        while Instant::now() < end {
            let (tun, tun_id, tun_go) = core.tun();
            let (udp_id, udp_go) =
                core.udp(UdpSocket::bind(port).expect("the port is still in use"));
            n.publish();
            assert_eq!(core.tun_start(tun_id), 0);
            ids[0].store(tun_id, Relaxed);
            ids[1].store(udp_id, Relaxed);
            for i in 0..4 {
                write(&tun, &out(i));
                n.send(b"to Go");
            }
            if rounds % 2 == 0 {
                std::thread::yield_now();
            }
            if rounds % 3 == 0 {
                let fd = unsafe { tsfp_tun_release(core.0, tun_id) };
                assert!(fd >= 0);
                drop(unsafe { OwnedFd::from_raw_fd(fd) });
            } else {
                assert_eq!(core.close(tun_id), 0);
            }
            assert_eq!(core.close(udp_id), 0);
            assert_eq!(core.close(udp_id), -libc::EBADF);
            assert_eq!(core.close(tun_id), -libc::EBADF);
            // Go reads what was forwarded, then EOF.
            while !read(&tun_go).is_empty() {}
            while !read(&udp_go).is_empty() {}
            rounds += 1;
        }
        println!("{rounds} rounds {:?}", core.stats());
        assert!(rounds > 100);
    });
}

#[test]
fn release_gives_the_fd_back() {
    let n = Node::new();
    let (apps, tun) = pair();
    let raw = tun.into_raw_fd();
    let (mut id, mut go) = (0, -1);
    unsafe {
        assert_eq!(tsfp_tun_open(n.core.0, raw, &mut id, &mut go), 0);
        let go = OwnedFd::from_raw_fd(go);
        assert_eq!(n.core.tun_write(id, b"not started"), 11);
        assert_eq!(read(&apps), b"not started");
        assert_eq!(tsfp_tun_release(n.core.0, n.udp_id), -libc::EBADF);
        let tun = tsfp_tun_release(n.core.0, id);
        assert!(tun >= 0);
        assert!(read(&go).is_empty());
        let tun = OwnedFd::from_raw_fd(tun);
        write(&tun, b"native again");
        assert_eq!(read(&apps), b"native again");
    }
    assert_eq!(n.core.tun_start(id), -libc::EBADF);
    // On an error the caller keeps the fd.
    let s = UdpSocket::bind("127.0.0.1:0").unwrap();
    unsafe {
        assert_eq!(
            tsfp_udp_open(n.core.0, s.as_raw_fd(), 5, &mut id, &mut go),
            -libc::EINVAL
        );
        assert_eq!(
            tsfp_udp_open(n.core.0, -1, 4, &mut id, &mut go),
            -libc::EBADF
        );
        assert_eq!(
            tsfp_udp_open(n.core.0, 1 << 20, 4, &mut id, &mut go),
            -libc::EBADF
        );
        // epoll refuses regular files.
        let f = std::fs::File::open("/proc/self/exe").unwrap();
        assert_eq!(
            tsfp_udp_open(n.core.0, f.as_raw_fd(), 6, &mut id, &mut go),
            -libc::EPERM
        );
        f.metadata().expect("still open");
    }
    s.local_addr().expect("still open");
}

/// The new TUN is not read before its start, then replaces the old one.
#[test]
fn tun_swap() {
    let n = Node::new();
    n.learn();
    n.learn_source(0);
    let (tun, id, go) = n.core.tun();
    write(&tun, &out(1));
    n.sync();
    assert_eq!(read_within(&n.net, 0), None);
    n.send(&seal(RX_KEY, LOCAL, 1, &inp(1)));
    assert_eq!(read(&n.tun), inp(1));
    assert_eq!(n.core.tun_start(id), 0);
    assert_eq!(n.core.tun_start(id), 0);
    n.on_net();
    n.send(&seal(RX_KEY, LOCAL, 2, &inp(2)));
    assert_eq!(read(&tun), inp(2));
    // A late start of the old one changes nothing.
    assert_eq!(n.core.tun_start(n.tun_id), 0);
    n.send(&seal(RX_KEY, LOCAL, 3, &inp(3)));
    assert_eq!(read(&tun), inp(3));
    // The apps' side is gone: Go sees EOF, and the thread does not spin.
    drop(tun);
    while !read(&go).is_empty() {}
    let w = n.core.stats().wakeups;
    std::thread::sleep(Duration::from_millis(100));
    assert_eq!(n.core.stats().wakeups, w);
    let m = seal(RX_KEY, LOCAL, 4, &inp(4));
    n.send(&m);
    assert_eq!(n.go_udp(), m);
    assert_eq!(n.core.close(id), 0);
}

#[test]
fn forwarding_is_exact() {
    let mut r = Rng::new(0x5eed_0010);
    println!("seed {:#x}", r.seed);
    for local in ["127.0.0.1:0", "[::1]:0"] {
        let n = Node::on(local);
        for len in [0, 1, 31, 32, 33, 1280, 2199, 2200] {
            let mut m = vec![0; len];
            r.fill(&mut m);
            n.send(&m);
            let f = read(&n.udp_go);
            assert_eq!(f[..24], addr(n.net.local_addr().unwrap()).to_bytes());
            assert_eq!(f[24..], m);
            if len > 0 {
                write(&n.tun, &m);
                assert_eq!(read(&n.tun_go), m);
            }
        }
        for len in [2201, 9000] {
            n.send(&vec![1; len]);
            write(&n.tun, &vec![1; len]);
        }
        n.assert_quiet();
        assert_eq!(n.core.stats().drop_oversize, 4);

        // Go's own sending.
        let to = n.net.local_addr().unwrap();
        assert_eq!(n.core.udp_send(n.udp_id, b"from Go", to), 7);
        assert_eq!(n.on_net(), b"from Go");
        assert_eq!(n.core.udp_send(n.udp_id, b"", to), 0);
        assert!(n.on_net().is_empty());
        let wrong = if to.is_ipv4() {
            "[::1]:1"
        } else {
            "127.0.0.1:1"
        };
        assert_eq!(
            n.core.udp_send(n.udp_id, b"x", wrong.parse().unwrap()),
            -libc::EINVAL
        );
        assert_eq!(n.core.udp_send(n.tun_id, b"x", to), -libc::EBADF);
        assert_eq!(n.core.tun_write(n.udp_id, b"x"), -libc::EBADF);
    }
}

/// The scope of a link-local source, if this machine has such an address.
#[test]
fn forwarding_keeps_the_scope() {
    let Ok(table) = std::fs::read_to_string("/proc/net/if_inet6") else {
        return;
    };
    let mut tried = 0;
    for l in table.lines().filter(|l| l.starts_with("fe80")) {
        let f: Vec<_> = l.split_whitespace().collect();
        let ip = u128::from_str_radix(f[0], 16).unwrap().into();
        let scope = u32::from_str_radix(f[1], 16).unwrap();
        let bind = || UdpSocket::bind(std::net::SocketAddrV6::new(ip, 0, 0, scope));
        let (Ok(a), Ok(b)) = (bind(), bind()) else {
            continue;
        };
        let (core, _ev) = H::new();
        let (from, to) = (b.local_addr().unwrap(), a.local_addr().unwrap());
        let (id, go) = core.udp(a);
        if b.send_to(b"hi", to).is_err() {
            continue;
        }
        let Some(f) = read_within(&go, 1000) else {
            continue;
        };
        assert_eq!(f[..24], addr(from).to_bytes());
        assert_eq!(f[4..8], scope.to_ne_bytes());
        assert_eq!(core.udp_send(id, b"back", from), 4);
        assert_eq!(read(&b), b"back");
        core.close(id);
        tried += 1;
    }
    println!("{tried} link-local addresses tried");
}

/// Go does not read. Control still gets through, whatever kind of data floods the pair.
#[test]
fn full_pair_keeps_room_for_control() {
    let data = seal(9, 12345, 0, &[0; 1200]);
    let mut relayed = vec![0, 0, 0x7a, 0x12, 1, 2, 3, 0];
    relayed.extend(&data);
    for flood in [data, relayed] {
        let n = Node::new();
        while n.core.stats().drop_pipe_data < 50 {
            for _ in 0..16 {
                n.send(&flood);
            }
        }
        for _ in 0..50 {
            n.send(b"disco");
            std::thread::sleep(Duration::from_millis(1));
        }
        wait_until("control", || n.core.stats().udp_ctl_to_go == 50);
        let s = n.core.stats();
        assert_eq!(s.drop_pipe_ctl, 0);
        let (mut control, mut data) = (0, 0);
        while let Some(f) = read_within(&n.udp_go, 0) {
            if &f[24..] == b"disco" {
                control += 1;
            } else {
                assert_eq!(f[24..], flood);
                data += 1;
            }
        }
        assert_eq!((control, data), (50, s.udp_data_to_go));
        // A real flood of control is dropped at the end, not waited for.
        while n.core.stats().drop_pipe_ctl == 0 {
            n.send(b"disco");
        }
        while n.core.stats().drop_pipe_data < 60 {
            try_write(&n.tun, &[0; 1000]);
            std::thread::yield_now();
        }
    }
}

#[test]
fn blocked_or_without_tun() {
    let n = Node::new();
    n.learn();
    n.learn_source(0);
    let m = seal(RX_KEY, LOCAL, 1, &inp(1));
    for bit in 0..8 {
        n.core.block(1 << bit, true);
        n.send(&m);
        assert_eq!(n.go_udp(), m);
        write(&n.tun, &out(1));
        assert_eq!(read(&n.tun_go), out(1));
        n.core.block(1 << bit, false);
    }
    assert_eq!(n.core.stats().slow_blocked, 16);
    n.learn();
    assert_eq!(n.core.close(n.tun_id), 0);
    n.send(&m);
    assert_eq!(n.go_udp(), m);
    assert_eq!(n.core.stats().slow_blocked, 17);
    assert_eq!(n.nonce.load(SeqCst), 0);
    assert!(n.session.accept(1), "marked");
}

#[test]
fn idle_and_parked() {
    let n = Node::new();
    n.learn();
    n.learn_source(0);
    write(&n.tun, &out(1));
    n.on_net();
    n.sync();
    let sleeps = |ms, what: &str| {
        let w = n.core.stats().wakeups;
        std::thread::sleep(Duration::from_millis(ms));
        assert_eq!(n.core.stats().wakeups, w, "{what}");
    };
    sleeps(2000, "idle");

    // Blocked but not parked: a netcheck still gets its answers.
    n.core.block(1, true);
    n.send(b"STUN");
    assert_eq!(n.go_udp(), b"STUN");

    n.core.park(true);
    n.core.park(true);
    let w = n.core.stats().wakeups;
    for _ in 0..200 {
        n.send(&seal(RX_KEY, LOCAL, 5, &inp(5)));
    }
    std::thread::sleep(Duration::from_millis(200));
    assert_eq!(n.core.stats().wakeups, w, "parked");
    // A socket that comes now is parked too, and Go can still send.
    let (id, go) = n.core.udp(UdpSocket::bind("[::1]:0").unwrap());
    let to = n.net.local_addr().unwrap();
    assert_eq!(n.core.udp_send(n.udp_id, b"x", to), 1);
    n.on_net();

    n.core.park(false);
    n.core.block(1, false);
    n.assert_quiet(); // the old ones are gone
    n.learn();
    n.send(&seal(RX_KEY, LOCAL, 6, &inp(6)));
    assert_eq!(read(&n.tun), inp(6));
    let six = UdpSocket::bind("[::1]:0").unwrap();
    six.connect(six.local_addr().unwrap()).unwrap();
    assert_eq!(n.core.close(id), 0);
    assert!(read(&go).is_empty());
}

/// Every order of frees is allowed, and nothing is left over.
#[test]
fn free_in_any_order() {
    let (core, _ev) = H::new();
    core.block(1, false);
    let g = core.gen();
    let live = || {
        let live = unsafe { &(*core.0).live };
        [
            live[0].load(SeqCst),
            live[1].load(SeqCst),
            live[2].load(SeqCst),
        ]
    };

    let (p, sh) = core.peer(1, 1);
    let (s, nonce) = p.session(1, 2, 3, 4, true);
    assert_eq!(s.activate(), 0);
    sh.tx_bytes.store(1, SeqCst);
    unsafe { tsfp_peer_free(p.0) };
    assert!(s.accept(5) && !s.accept(5));
    assert_eq!(s.activate(), -libc::EPERM);
    unsafe {
        assert_eq!((*nonce).fetch_add(1, SeqCst), 0);
        tsfp_session_revoke(s.0);
        tsfp_session_free(s.0);
    }
    assert_eq!(live(), [0; 3]);

    for order in 0..24 {
        let (p, _) = core.peer(1, 1);
        let (a, _) = p.session(1, 2, 3, 4, true);
        let (b, _) = p.session(5, 6, 3, 8, true); // the same index: the newer one counts
        assert_eq!((a.activate(), b.activate()), (0, 0));
        assert!(p.install(OUT, g, &out(0)));
        let path = core.path(1, 1);
        path.set("127.0.0.1:1".parse().unwrap(), 1, SEC);
        assert_eq!(live(), [1, 2, 1]);
        let mut left = vec![0, 1, 2, 3];
        let mut k = order;
        for n in (1..=4).rev() {
            let i = left.remove(k % n);
            k /= n;
            unsafe {
                match i {
                    0 => tsfp_peer_free(p.0),
                    1 => tsfp_session_free(a.0),
                    2 => tsfp_session_free(b.0),
                    _ => tsfp_path_free(path.0),
                }
            }
        }
        assert_eq!(live(), [0; 3], "order {order}");
    }
    // NULL is allowed everywhere.
    unsafe {
        tsfp_peer_stop(null_mut());
        tsfp_peer_free(null_mut());
        tsfp_session_revoke(null_mut());
        tsfp_session_free(null_mut());
        tsfp_path_close(null_mut());
        tsfp_path_free(null_mut());
    }
    core.stop();
}

/// Also after the core has stopped, handles and fds keep the promises of the header.
#[test]
fn stop() {
    let n = Node::new();
    n.learn();
    n.core.stop();
    n.core.stop();
    assert!(read(&n.events).is_empty());
    assert_eq!(n.core.gen(), 0);
    n.core.bump();
    n.core.block(2, true);
    n.core.block(2, false);
    n.core.park(true);
    n.core.park(false);
    assert_eq!(n.core.gen(), 0);

    assert!(n.session.accept(1) && !n.session.accept(1));
    assert_eq!(n.session.activate(), -libc::EPERM);
    assert!(n.peer.session(1, 2, 3, 4, true).0 .0.is_null());
    let to = n.net.local_addr().unwrap();
    assert_eq!(n.core.udp_send(n.udp_id, b"Go", to), 2);
    assert_eq!(n.on_net(), b"Go");
    assert_eq!(n.core.tun_write(n.tun_id, b"Go"), 2);
    assert_eq!(read(&n.tun), b"Go");
    assert_eq!(n.core.tun_start(n.tun_id), -libc::ESHUTDOWN);
    let s = UdpSocket::bind("127.0.0.1:0").unwrap();
    let (mut id, mut go) = (0, -1);
    unsafe {
        let r = tsfp_udp_open(n.core.0, s.as_raw_fd(), 4, &mut id, &mut go);
        assert_eq!(r, -libc::ESHUTDOWN);
        assert!(tsfp_path_open(n.core.0, &[1; 32], 1).is_null());
        let mut sh = null_mut();
        assert!(tsfp_peer_new(n.core.0, &[1; 32], 1, &mut sh).is_null());
    }
    s.local_addr().expect("still open");
    // The pairs show no EOF before the close.
    assert_eq!(read_within(&n.tun_go, 0), None);
    let cpu = n.core.stats().cpu_ns;
    assert!(cpu > 0 && cpu == n.core.stats().cpu_ns);
    let fd = unsafe { tsfp_tun_release(n.core.0, n.tun_id) };
    assert!(fd >= 0);
    drop(unsafe { OwnedFd::from_raw_fd(fd) });
    assert!(read(&n.tun_go).is_empty());
}

/// Everything at once from many threads. The invariants that can be checked from outside: all messages on
/// the network decrypt with a key that was current, no nonce is used twice, and no call takes long.
#[test]
fn lock_storm() {
    let n = Node::new();
    let done = AtomicBool::new(false);
    let slowest = AtomicU64::new(0);
    let core = n.core;
    let timed = |f: &mut dyn FnMut()| {
        let t = Instant::now();
        f();
        slowest.fetch_max(t.elapsed().as_micros() as u64, Relaxed);
    };
    let running = || !done.load(Relaxed);
    let mut seen = std::collections::HashSet::new();
    std::thread::scope(|sc| {
        // Apps and remote.
        sc.spawn(|| {
            while running() {
                try_write(&n.tun, &out(1));
            }
        });
        sc.spawn(|| {
            let mut c = 0;
            while running() {
                let _ = n.net.send_to(&seal(RX_KEY, LOCAL, c, &inp(1)), n.at);
                c += 1;
            }
        });
        // Go's readers and learners.
        sc.spawn(|| {
            while running() {
                read_within(&n.tun_go, 1);
                let g = core.gen();
                timed(&mut || _ = n.peer.install(OUT, g, &out(0)));
            }
        });
        sc.spawn(|| {
            while running() {
                read_within(&n.udp_go, 1);
                let g = core.gen();
                timed(&mut || _ = n.peer.install(IN, g, &inp(0)));
                read_within(&n.events, 0);
                while read_within(&n.tun, 0).is_some() {}
            }
        });
        // Policy.
        sc.spawn(|| {
            for i in 0.. {
                if !running() {
                    break;
                }
                timed(&mut || core.bump());
                timed(&mut || core.block(1 << (i % 8), i % 16 < 8));
                if i % 64 == 63 {
                    core.block(255, false);
                    std::thread::sleep(Duration::from_millis(2));
                }
            }
            core.block(255, false);
        });
        // Paths and parking.
        sc.spawn(|| {
            for i in 0.. {
                if !running() {
                    break;
                }
                let p = core.path(PEER_KEY, i);
                p.set(n.net.local_addr().unwrap(), 1, SEC);
                std::thread::sleep(Duration::from_micros(500));
                timed(&mut || p.withdraw());
                timed(&mut || core.park(i % 8 == 0));
                timed(&mut || unsafe { tsfp_path_free(p.0) });
            }
            core.park(false);
        });
        // Rekeys. Every session has its own send key and remote index.
        sc.spawn(|| {
            for i in 0u32.. {
                if !running() {
                    break;
                }
                let (s, _) = n.peer.session(i as u8, RX_KEY, LOCAL, i, true);
                timed(&mut || assert_eq!(s.activate(), 0));
                std::thread::sleep(Duration::from_micros(500));
                match i % 3 {
                    0 => timed(&mut || s.revoke()),
                    1 => timed(&mut || unsafe { tsfp_peer_revoke_sessions(n.peer.0) }),
                    _ => {}
                }
                timed(&mut || unsafe { tsfp_session_free(s.0) });
            }
        });
        // Other peers come and go.
        sc.spawn(|| {
            while running() {
                let (p, _) = core.peer(9, 9);
                let (s, _) = p.session(1, 2, 3, 4, false);
                s.activate();
                timed(&mut || p.stop());
                unsafe {
                    tsfp_peer_free(p.0);
                    tsfp_session_free(s.0);
                }
            }
        });
        let _end = SetOnDrop(&done);
        let end = Instant::now() + Duration::from_secs(8);
        while Instant::now() < end {
            let Some(m) = read_within(&n.net, 10) else {
                continue;
            };
            let index = u32::from_le_bytes(m[4..8].try_into().unwrap());
            let key = if index == REMOTE { TX_KEY } else { index as u8 };
            let (_, counter, _) = open(key, &m);
            assert!(seen.insert((index, counter)), "nonce used twice");
        }
    });
    let s = core.stats();
    println!(
        "{} messages, slowest call {} us, {s:?}",
        seen.len(),
        slowest.load(Relaxed)
    );
    assert!(s.tx_fast_pkts > 0 && s.rx_fast_pkts > 0);
    assert!(slowest.load(Relaxed) < 1_000_000);
    // The readers ended first, so the pairs may be full. After that the thread must still work.
    for go in [&n.tun_go, &n.udp_go] {
        while let Some(p) = read_within(go, 100) {
            assert!(!p.is_empty(), "the core gave up an fd");
        }
    }
    n.sync();
    let live = unsafe { &(*core.0).live };
    assert_eq!(
        [
            live[0].load(SeqCst),
            live[1].load(SeqCst),
            live[2].load(SeqCst)
        ],
        [1, 1, 1]
    );
}

/// The age of a key includes the time that the device slept. The two clocks differ only on a machine that
/// has slept; `unshare -rT --boottime 1000 cargo test` shows a wrong one everywhere.
#[test]
fn clock_counts_sleep() {
    let boot = || {
        let mut ts: libc::timespec = unsafe { std::mem::zeroed() };
        let r = unsafe { libc::clock_gettime(libc::CLOCK_BOOTTIME, &mut ts) };
        assert_eq!(r, 0);
        ts.tv_sec as u64 * SEC + ts.tv_nsec as u64
    };
    let (before, now, after) = (boot(), tsfp::sys::now(), boot());
    assert!((before..=after).contains(&now), "{before} {now} {after}");
}
