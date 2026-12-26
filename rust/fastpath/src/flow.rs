// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! Packet parser and flow table.

use std::collections::HashMap;

/// How long Go's verdict on a UDP flow is used before one packet asks Go again.
pub const LEASE_NS: u64 = 15_000_000_000;
/// How long the other packets of the flow stay fast while Go answers.
pub const GRACE_NS: u64 = 1_000_000_000;
/// Go's filter remembers the 512 UDP flows it saw last and drops the inbound packets of the others. Go
/// refreshes a flow with each packet it sees, so a fast flow asks again after this many packets that
/// went to Go, each of which may be another flow. The rest of the 512 is for packets still on the way.
pub const REFRESH_PKTS: u64 = 256;
/// But not more often than this, which bounds the cost for each flow and direction.
pub const REFRESH_NS: u64 = 1_000_000_000;
/// How long a packet may be on its way through Go. Up to 124 ms were measured. A FIN is fast only if no packet
/// of its flow went to Go for so long, and what is behind an inbound FIN that went to Go follows it for as
/// long. For what is behind outbound packets see [`Follow`].
pub const CLOSING_NS: u64 = 500_000_000;
/// After this time the answer to an outbound packet is not expected any more. The value only bounds how long
/// dead connections are remembered.
pub const ANSWER_NS: u64 = 60_000_000_000;
/// Flows per direction. A table that is full starts over.
pub const CAPACITY: usize = 4096;

const TCP: u8 = 6;
const UDP: u8 = 17;
const FIN: u8 = 0x01;
const SYN: u8 = 0x02;
const RST: u8 = 0x04;
/// "TS" and four more bytes, see tailscale.com/disco.
const DISCO_MAGIC: [u8; 6] = [0x54, 0x53, 0xf0, 0x9f, 0x92, 0xac];

/// IP version, protocol, addresses and ports of a packet.
#[derive(Clone, Copy, PartialEq, Eq, Hash, Debug)]
pub struct Key5([u64; 5]);

fn be16(p: &[u8], i: usize) -> usize {
    usize::from(u16::from_be_bytes([p[i], p[i + 1]]))
}

fn word(p: &[u8]) -> u64 {
    p.iter().fold(0, |w, b| w << 8 | u64::from(*b))
}

/// The flow of a packet and, for TCP, which of FIN, SYN and RST it has.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub struct Class {
    pub key: Key5,
    pub tcp_flags: u8,
    /// For TCP the sequence number behind the packet, which is what the other side acknowledges.
    pub end: u32,
    /// For TCP the acknowledgement in the packet.
    pub ack: u32,
}

impl Class {
    /// Whether Go must see this packet of a known flow: its filter judges SYNs, and it tracks connections
    /// that do not open, which a SYN starts and a RST ends. A FIN means nothing to it.
    pub fn is_for_go(&self) -> bool {
        self.tcp_flags & (SYN | RST) != 0
    }

    /// Whether this is the last packet of its connection in this direction, except for ACKs and repetitions.
    pub fn closes(&self) -> bool {
        self.tcp_flags & (FIN | RST) != 0
    }
}

/// Returns the flow of a complete IP packet that Go may judge once for all packets of the flow, or None:
/// see [`classify`]. TCP packets that open or end a connection are not such packets either: no flow is
/// learned from them. But the FIN of a known flow is fast, see [`Class::is_for_go`].
pub fn parse(p: &[u8]) -> Option<Class> {
    classify(p).filter(|c| c.tcp_flags == 0)
}

/// Returns None if the packet must always take the slow path: fragments, IP options, extension headers,
/// other protocols, disco packets and everything malformed.
pub fn classify(p: &[u8]) -> Option<Class> {
    let (proto, hdr_len, src, dst) = match p.first()? >> 4 {
        4 => {
            let more_fragments_or_offset = 0x3fff;
            if p.len() < 20
                || p[0] != 0x45
                || be16(p, 2) != p.len()
                || be16(p, 6) & more_fragments_or_offset != 0
            {
                return None;
            }
            (p[9], 20, &p[12..16], &p[16..20])
        }
        6 => {
            if p.len() < 40 || be16(p, 4) + 40 != p.len() {
                return None;
            }
            (p[6], 40, &p[8..24], &p[24..40])
        }
        _ => return None,
    };
    let l4 = &p[hdr_len..];
    let (mut tcp_flags, mut end, mut ack) = (0, 0, 0);
    match proto {
        TCP => {
            if l4.len() < 20 {
                return None;
            }
            tcp_flags = l4[13] & (FIN | SYN | RST);
            let data = usize::from(l4[12] >> 4) * 4;
            if data < 20 || data > l4.len() {
                return None;
            }
            // SYN and FIN take one number each.
            let flags = u32::from(tcp_flags & SYN != 0) + u32::from(tcp_flags & FIN != 0);
            end = (word(&l4[4..8]) as u32).wrapping_add((l4.len() - data) as u32 + flags);
            ack = word(&l4[8..12]) as u32;
        }
        UDP => {
            if l4.len() < 8 || be16(l4, 4) != l4.len() || l4[8..].starts_with(&DISCO_MAGIC) {
                return None;
            }
        }
        _ => return None,
    }
    let half = src.len() / 2;
    let meta = word(&l4[..4]) << 16 | u64::from(proto) << 8 | u64::from(p[0] >> 4);
    let key = Key5([
        word(&src[..half]),
        word(&src[half..]),
        word(&dst[..half]),
        word(&dst[half..]),
        meta,
    ]);
    Some(Class {
        key,
        tcp_flags,
        end,
        ack,
    })
}

impl Key5 {
    fn is_udp(&self) -> bool {
        (self.0[4] >> 8) as u8 == UDP
    }

    /// The same connection as the other side sees it.
    fn reversed(&self) -> Key5 {
        let [s0, s1, d0, d1, meta] = self.0;
        let (sport, dport) = (meta >> 32 & 0xffff, meta >> 16 & 0xffff);
        Key5([d0, d1, s0, s1, dport << 32 | sport << 16 | meta & 0xffff])
    }
}

struct Flow {
    peer: u64,
    /// When Go's verdict must be renewed. Never for TCP: Go's filter accepts such segments without state.
    expires: u64,
    /// The packets that had gone to Go when it gave the verdict, see [`REFRESH_PKTS`].
    to_go: u64,
    /// When a packet of the flow may last have gone to Go.
    slow_at: u64,
    renewing: bool,
}

#[derive(PartialEq, Eq, Debug)]
pub enum Hit {
    /// The flow belongs to this peer id.
    Fast(u64),
    /// Known, but this packet has to ask Go again.
    Renew,
    Miss,
}

/// A connection whose packets have to go to Go, because they would overtake one that is still there. That
/// matters twice, both times because of gVisor, the TCP of Tailscale nodes in userspace. It forgets a FIN that
/// arrives before the data in front of it, and later answers the sequence number behind it with a RST.
/// - Data or ACKs must not overtake a FIN.
/// - The first data must not overtake the ACK that ends the handshake. A listener accepts the connection with
///   them too, but puts them back at the end of its queue. A FIN that is already there is then in front.
struct Follow {
    /// An acknowledgement of this sequence number proves that nothing is left to overtake. Only for
    /// outbound packets: the kernel, which gets the inbound ones, forgives any order.
    end: Option<u32>,
    until: u64,
    closes: bool,
}

/// The flows of one direction. The key contains the peer id for inbound flows (I5) and 0 for outbound
/// ones, where the packet determines the peer.
#[derive(Default)]
pub struct Table {
    flows: HashMap<(u64, Key5), Flow>,
    follow: HashMap<(u64, Key5), Follow>,
}

impl Table {
    /// Returns false if the flow is one that ends. `to_go` counts the packets that went to Go so far.
    pub fn install(&mut self, owner: u64, key: Key5, peer: u64, now: u64, to_go: u64) -> bool {
        let k = (owner, key);
        if self.must_follow(owner, key, now) && self.follow[&k].closes {
            return false;
        }
        if self.flows.len() >= CAPACITY && !self.flows.contains_key(&k) {
            self.flows.clear();
        }
        let expires = if key.is_udp() {
            now + LEASE_NS
        } else {
            u64::MAX
        };
        self.flows.insert(
            k,
            Flow {
                peer,
                expires,
                to_go,
                slow_at: now,
                renewing: false,
            },
        );
        true
    }

    /// The same for a flow that Go teaches from an outbound packet which it still has to send. If the flow
    /// is new, the packets behind that one follow it until the other side has answered.
    pub fn install_behind(&mut self, c: &Class, peer: u64, now: u64, to_go: u64) -> bool {
        let new = !self.flows.contains_key(&(0, c.key));
        let ok = self.install(0, c.key, peer, now, to_go);
        if ok && new && !c.key.is_udp() && !self.must_follow(0, c.key, now) {
            self.add_follow(0, c, Some(c.end), now + ANSWER_NS, now);
        }
        ok
    }

    fn add_follow(&mut self, owner: u64, c: &Class, end: Option<u32>, until: u64, now: u64) {
        if self.follow.len() >= CAPACITY {
            self.follow.retain(|_, f| now < f.until);
            if self.follow.len() >= CAPACITY {
                self.follow.clear();
            }
        }
        let closes = c.closes();
        self.follow
            .insert((owner, c.key), Follow { end, until, closes });
    }

    /// Whether a packet of this flow would overtake one that is still in Go, see [`Follow`].
    pub fn must_follow(&mut self, owner: u64, key: Key5, now: u64) -> bool {
        if self.follow.is_empty() {
            return false;
        }
        let Some(f) = self.follow.get(&(owner, key)) else {
            return false;
        };
        let follows = now < f.until;
        if !follows {
            self.follow.remove(&(owner, key));
        }
        follows
    }

    /// Notes an inbound packet, which may acknowledge what the outbound ones of this table wait for.
    pub fn answered(&mut self, c: &Class) {
        // A SYN with an ACK is the answer to the SYN, not to what Go sends behind it.
        if self.follow.is_empty() || c.key.is_udp() || c.tcp_flags & SYN != 0 {
            return;
        }
        let k = (0, c.key.reversed());
        let end = self.follow.get(&k).and_then(|f| f.end);
        if end.is_some_and(|end| c.ack.wrapping_sub(end) as i32 >= 0) {
            self.follow.remove(&k);
        }
    }

    /// Whether a FIN of this flow would overtake no packet that is still in Go.
    pub fn in_line(&self, owner: u64, key: Key5, now: u64) -> bool {
        let f = self.flows.get(&(owner, key));
        f.is_some_and(|f| now >= f.slow_at + CLOSING_NS)
    }

    /// Notes that an inbound packet goes to Go. If it ends its connection, the ones behind it follow it.
    pub fn note_slow(&mut self, owner: u64, c: &Class, now: u64) {
        if let Some(f) = self.flows.get_mut(&(owner, c.key)) {
            f.slow_at = now;
        }
        if c.closes() {
            self.add_follow(owner, c, None, now + CLOSING_NS, now);
        }
    }

    /// The same for an outbound packet.
    pub fn note_slow_out(&mut self, c: &Class, now: u64) {
        self.note_slow(0, c, now);
        if c.tcp_flags & SYN != 0 {
            self.follow.remove(&(0, c.key)); // a new connection with old ports
        } else if c.tcp_flags & (FIN | RST) == FIN {
            self.add_follow(0, c, Some(c.end), now + ANSWER_NS, now);
        }
    }

    /// Looks up the flow of one packet. A verdict of Go is never used for longer than LEASE + GRACE (I6).
    pub fn hit(&mut self, owner: u64, key: Key5, now: u64, to_go: u64) -> Hit {
        if self.must_follow(owner, key, now) {
            return Hit::Miss;
        }
        let k = (owner, key);
        let Some(f) = self.flows.get_mut(&k) else {
            return Hit::Miss;
        };
        if key.is_udp()
            && now < f.expires
            && to_go - f.to_go >= REFRESH_PKTS
            && now + LEASE_NS >= f.expires + REFRESH_NS
        {
            f.expires = now; // the lease ends early
        }
        if now < f.expires || (f.renewing && now < f.expires + GRACE_NS) {
            return Hit::Fast(f.peer);
        }
        if now < f.expires + GRACE_NS {
            // The flow stays: Go answers only after it has written this packet, and what
            // arrives until then would otherwise queue up behind it.
            f.renewing = true;
        } else {
            self.flows.remove(&k);
        }
        Hit::Renew
    }

    /// Forgets all flows, but not which packets have to follow others: those may still be in Go.
    pub fn clear(&mut self) {
        self.flows.clear();
    }

    #[cfg(test)]
    fn len(&self) -> usize {
        self.flows.len()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testutil::{ipv4_udp, ipv6_tcp, Rng};

    fn parse(p: &[u8]) -> Option<Key5> {
        super::parse(p).map(|c| c.key)
    }

    #[test]
    fn eligible() {
        let u = ipv4_udp([10, 0, 0, 1], [10, 0, 0, 2], 1000, 2000, b"hello");
        let t = ipv6_tcp([1; 16], [2; 16], 1000, 443, 0x10, b"data");
        assert!(parse(&u).unwrap().is_udp());
        assert!(!parse(&t).unwrap().is_udp());
        assert!(parse(&ipv6_tcp([1; 16], [2; 16], 1, 2, 0x18, b"")).is_some());

        type Edit = fn(&mut Vec<u8>);
        let bad_v4: [(&str, Edit); 12] = [
            ("empty", |p| p.clear()),
            ("short", |p| p.truncate(19)),
            ("options", |p| p[0] = 0x46),
            ("version", |p| p[0] = 0x55),
            ("total length too big", |p| p[3] += 1),
            ("trailing byte", |p| p.push(0)),
            ("more fragments", |p| p[6] = 0x20),
            ("fragment offset", |p| p[7] = 1),
            ("ICMP", |p| p[9] = 1),
            ("SCTP", |p| p[9] = 132),
            ("UDP length", |p| p[25] -= 1),
            ("disco", |p| {
                p.extend([0; 1]);
                p[3] += 1;
                p[25] += 1;
                p[28..].copy_from_slice(&DISCO_MAGIC)
            }),
        ];
        for (name, edit) in bad_v4 {
            let mut p = u.clone();
            edit(&mut p);
            assert_eq!(parse(&p), None, "{name}");
        }
        let bad_v6: [(&str, Edit); 9] = [
            ("SYN", |p| p[53] = 0x02),
            ("SYN ACK", |p| p[53] = 0x12),
            ("FIN", |p| p[53] = 0x11),
            ("RST", |p| p[53] = 0x04),
            ("data offset too small", |p| p[52] = 0x40),
            ("data offset too big", |p| p[52] = 0x70),
            ("hop-by-hop header", |p| p[6] = 0),
            ("fragment header", |p| p[6] = 44),
            ("payload length", |p| p[5] += 1),
        ];
        for (name, edit) in bad_v6 {
            let mut p = t.clone();
            edit(&mut p);
            assert_eq!(parse(&p), None, "{name}");
        }
        // Don't fragment is not a fragment.
        let mut p = u.clone();
        p[6] = 0x40;
        assert_eq!(parse(&p), parse(&u));
    }

    #[test]
    fn key_covers_the_five_tuple() {
        let p = ipv4_udp([10, 0, 0, 1], [10, 0, 0, 2], 1000, 2000, b"hello");
        let base = parse(&p).unwrap();
        for i in 0..p.len() {
            let mut q = p.clone();
            q[i] ^= 1;
            let in_tuple = (12..24).contains(&i);
            match parse(&q) {
                Some(k) => assert_eq!(k != base, in_tuple, "byte {i}"),
                None => assert!(!in_tuple, "byte {i}"),
            }
        }
        let t = ipv6_tcp([1; 16], [2; 16], 1000, 443, 0x10, b"data");
        let base = parse(&t).unwrap();
        for i in 8..44 {
            let mut q = t.clone();
            q[i] ^= 1;
            assert_ne!(parse(&q).unwrap(), base, "byte {i}");
        }
        // The same bytes as another protocol or version are another flow.
        let a = ipv4_udp([0; 4], [0; 4], 0, 0, b"");
        assert_ne!(parse(&a).unwrap().0[4], base.0[4]);
    }

    /// Random and mutated packets never panic, and an accepted packet obeys the rules when they are
    /// checked in another way.
    #[test]
    fn fuzz_parser() {
        let mut r = Rng::new(0x5eed_0015);
        println!("seed {:#x}", r.seed);
        let mut accepted = 0;
        for round in 0..400_000 {
            let mut p = match round % 3 {
                0 => {
                    let mut p = vec![0; r.below(80)];
                    r.fill(&mut p);
                    p
                }
                1 => ipv4_udp([10, 1, 2, 3], [100, 64, 0, 1], 5, 6, &vec![7; r.below(40)]),
                _ => ipv6_tcp([3; 16], [4; 16], 5, 6, 0x10, &vec![7; r.below(40)]),
            };
            for _ in 0..r.below(4) {
                if !p.is_empty() {
                    let i = r.below(p.len());
                    p[i] = r.next() as u8;
                }
            }
            if r.below(8) == 0 {
                p.truncate(r.below(p.len() + 1));
            }
            // The exact allocation lets a sanitizer see any read past the end.
            let p = p.into_boxed_slice();
            let Some(_) = parse(&p) else { continue };
            accepted += 1;
            let (proto, l4) = if p[0] >> 4 == 4 {
                assert!(p[0] & 15 == 5 && p[6] & 0x3f == 0 && p[7] == 0);
                assert_eq!(usize::from(p[2]) << 8 | usize::from(p[3]), p.len());
                (p[9], &p[20..])
            } else {
                assert_eq!(p[0] >> 4, 6);
                assert_eq!((usize::from(p[4]) << 8 | usize::from(p[5])) + 40, p.len());
                (p[6], &p[40..])
            };
            match proto {
                TCP => assert!(l4.len() >= 20 && l4[13] & 7 == 0),
                UDP => assert!(usize::from(l4[4]) << 8 | usize::from(l4[5]) == l4.len()),
                _ => panic!("protocol {proto}"),
            }
        }
        assert!(accepted > 50_000, "only {accepted} accepted");
    }

    fn tcp(flags: u8, seq: u32, ack: u32, data: &[u8]) -> Class {
        let mut p = ipv6_tcp([1; 16], [2; 16], 1000, 443, flags, data);
        p[44..48].copy_from_slice(&seq.to_be_bytes());
        p[48..52].copy_from_slice(&ack.to_be_bytes());
        classify(&p).unwrap()
    }

    /// What the other side of the connection of [`tcp`] sends.
    fn answer(flags: u8, ack: u32) -> Class {
        let mut p = ipv6_tcp([2; 16], [1; 16], 443, 1000, flags, b"");
        p[48..52].copy_from_slice(&ack.to_be_bytes());
        classify(&p).unwrap()
    }

    #[test]
    fn sequence_numbers() {
        for (flags, data, closes, end) in [
            (0x10, &b""[..], false, 7),
            (0x18, b"abc", false, 10),
            (SYN, b"", false, 8),
            (SYN | 0x10, b"", false, 8),
            (FIN | 0x10, b"", true, 8),
            (FIN | 0x18, b"abc", true, 11),
            (RST, b"", true, 7),
        ] {
            let c = tcp(flags, 7, 9, data);
            assert_eq!(c.key, tcp(0x10, 0, 0, b"").key);
            assert_eq!((c.closes(), c.end, c.ack), (closes, end, 9), "{flags:#x}");
        }
        assert_eq!(tcp(FIN, u32::MAX, 0, b"ab").end, 2, "wraps around");
        let (out, back) = (tcp(0x10, 0, 0, b"").key, answer(0x10, 0).key);
        assert_eq!((out.reversed(), back.reversed()), (back, out));
        let u = ipv4_udp([10, 0, 0, 1], [10, 0, 0, 2], 1000, 2000, b"");
        let v = ipv4_udp([10, 0, 0, 2], [10, 0, 0, 1], 2000, 1000, b"");
        assert_eq!(parse(&u).unwrap().reversed(), parse(&v).unwrap());
    }

    /// Nothing overtakes the ACK that Go learned the flow from, however long that takes.
    #[test]
    fn follows_the_handshake() {
        let mut t = Table::default();
        let (ack, data) = (tcp(0x10, 1, 1, b""), tcp(0x18, 1, 1, b"GET /"));
        let key = ack.key;
        assert!(t.install_behind(&ack, 7, 100, 0));
        assert_eq!(t.hit(0, key, 100, 0), Hit::Miss);
        // Go teaches it again with each packet. That changes nothing.
        assert!(t.install_behind(&data, 7, 200, 0));
        assert!(t.must_follow(0, key, 99 + ANSWER_NS));
        // Another connection, or the answer to the SYN, which may be a late copy.
        t.answered(&ack);
        t.answered(&answer(SYN | 0x10, 1));
        t.answered(&answer(0x10, 0));
        assert_eq!(t.hit(0, key, 200, 0), Hit::Miss);
        t.clear();
        assert!(t.must_follow(0, key, 200), "the ACK may still be in Go");
        assert!(t.install_behind(&data, 7, 200, 0));
        t.answered(&answer(0x10, 1));
        assert_eq!(t.hit(0, key, 200, 0), Hit::Fast(7));
        assert!(t.install_behind(&data, 7, 201, 0));
        assert_eq!(t.hit(0, key, 201, 0), Hit::Fast(7), "only once");
        assert!(t.follow.is_empty());

        // Without an answer it ends some time. UDP has no handshake.
        t.clear();
        assert!(t.install_behind(&ack, 7, 100, 0));
        assert_eq!(t.hit(0, key, 100 + ANSWER_NS, 0), Hit::Fast(7));
        let udp = classify(&ipv4_udp([10, 0, 0, 1], [10, 0, 0, 2], 1, 1, b"")).unwrap();
        assert!(t.install_behind(&udp, 7, 100, 0));
        assert_eq!(t.hit(0, udp.key, 100, 0), Hit::Fast(7));
    }

    #[test]
    fn follows_a_fin() {
        let mut t = Table::default();
        let (ack, fin) = (tcp(0x10, 33, 1, b""), tcp(FIN | 0x10, 33, 1, b""));
        let key = ack.key;
        assert!(t.install(0, key, 7, 100, 0));
        // A FIN overtakes nothing.
        assert!(!t.in_line(0, key, 99 + CLOSING_NS));
        assert!(t.in_line(0, key, 100 + CLOSING_NS));
        t.note_slow_out(&ack, 100 + CLOSING_NS);
        assert!(!t.in_line(0, key, 99 + 2 * CLOSING_NS));
        assert!(t.in_line(0, key, 100 + 2 * CLOSING_NS));
        assert!(!t.in_line(9, key, 100 + 2 * CLOSING_NS), "unknown");

        // Nothing overtakes it, also if the rules change meanwhile, until the other side has it.
        t.note_slow_out(&fin, 200);
        assert_eq!(t.hit(0, key, 200, 0), Hit::Miss);
        assert!(!t.install_behind(&ack, 7, 201, 0));
        t.clear();
        assert!(!t.install_behind(&ack, 7, 201, 0));
        t.answered(&answer(0x10, 33));
        assert!(!t.install_behind(&ack, 7, 202, 0));
        t.answered(&answer(0x10, 34));
        // Half-closed connections can go on for long.
        assert!(t.install(0, key, 7, 203, 0));
        assert_eq!(t.hit(0, key, 203, 0), Hit::Fast(7));
        // The flow of an acknowledged FIN needs no new verdict.
        t.note_slow_out(&fin, 300);
        t.answered(&answer(0x10, 40));
        assert_eq!(t.hit(0, key, 300, 0), Hit::Fast(7));
        // A new connection with the same ports.
        t.note_slow_out(&fin, 400);
        t.note_slow_out(&tcp(SYN, 5, 0, b""), 401);
        assert!(!t.must_follow(0, key, 401));
        // Nobody answers a RST.
        t.note_slow_out(&tcp(RST, 5, 0, b""), 500);
        assert!(!t.install_behind(&ack, 7, 499 + CLOSING_NS, 0));
        assert!(t.install_behind(&ack, 7, 500 + CLOSING_NS, 0));

        // The kernel gets the inbound ones, and forgives.
        let mut t = Table::default();
        assert!(t.install(7, key, 7, 100, 0));
        assert!(t.install(8, key, 8, 100, 0));
        t.note_slow(7, &fin, 100);
        t.answered(&answer(0x10, 34));
        assert_eq!(t.hit(7, key, 99 + CLOSING_NS, 0), Hit::Miss);
        assert!(!t.install(7, key, 7, 99 + CLOSING_NS, 0));
        assert_eq!(t.hit(8, key, 100, 0), Hit::Fast(8), "another peer's");
        assert_eq!(t.hit(7, key, 100 + CLOSING_NS, 0), Hit::Fast(7));
        assert!(t.follow.is_empty());
    }

    #[test]
    fn follow_capacity() {
        let mut t = Table::default();
        let rst = |i| Class {
            key: key(i),
            ..tcp(RST, 0, 0, b"")
        };
        for i in 0..=CAPACITY as u16 {
            t.note_slow(0, &rst(i), 100);
        }
        assert_eq!(t.follow.len(), 1);
        for i in 1..CAPACITY as u16 {
            t.note_slow(0, &rst(i), 200 + u64::from(i));
        }
        t.note_slow(0, &rst(u16::MAX), 210 + CLOSING_NS);
        assert_eq!(t.follow.len(), CAPACITY - 10); // those of 11.. and the new one
    }

    fn key(i: u16) -> Key5 {
        parse(&ipv4_udp([10, 0, 0, 1], [10, 0, 0, 2], i, 1, b"")).unwrap()
    }

    #[test]
    fn capacity() {
        let mut t = Table::default();
        for i in 0..CAPACITY as u16 {
            t.install(0, key(i), 1, 0, 0);
        }
        t.install(0, key(0), 2, 0, 0); // known: does not clear
        assert_eq!(t.len(), CAPACITY);
        assert_eq!(t.hit(0, key(0), 1, 0), Hit::Fast(2));
        t.install(0, key(u16::MAX), 1, 0, 0);
        assert_eq!(t.len(), 1);
        assert_eq!(t.hit(0, key(0), 1, 0), Hit::Miss);
    }

    #[test]
    fn lease() {
        let mut t = Table::default();
        let end = 100 + LEASE_NS;
        t.install(7, key(1), 7, 100, 0);
        assert_eq!(t.hit(8, key(1), 100, 0), Hit::Miss);
        assert_eq!(t.hit(7, key(1), end - 1, 0), Hit::Fast(7));
        assert_eq!(t.hit(7, key(1), end, 0), Hit::Renew);
        assert_eq!(t.hit(7, key(1), end, 0), Hit::Fast(7));
        assert_eq!(t.hit(7, key(1), end + GRACE_NS - 1, 0), Hit::Fast(7));
        assert_eq!(t.hit(7, key(1), end + GRACE_NS, 0), Hit::Renew);
        assert_eq!(t.hit(7, key(1), end + GRACE_NS, 0), Hit::Miss);

        t.install(7, key(1), 7, end, 0); // renewed
        assert_eq!(t.hit(7, key(1), end + LEASE_NS, 0), Hit::Renew);
        t.install(7, key(1), 7, end + LEASE_NS + 5, 0);
        assert_eq!(t.hit(7, key(1), end + LEASE_NS + 6, 0), Hit::Fast(7));

        // An idle flow gets no grace period.
        assert_eq!(t.hit(7, key(1), end + 60_000_000_000, 0), Hit::Renew);
        assert_eq!(t.hit(7, key(1), end + 60_000_000_000, 0), Hit::Miss);

        let tcp = tcp(0x10, 0, 0, b"").key;
        t.install(0, tcp, 7, 0, 0);
        assert_eq!(t.hit(0, tcp, u64::MAX - 1, 0), Hit::Fast(7));
    }

    /// A flow asks Go again before 512 other flows can have pushed it out of the filter's table.
    #[test]
    fn refresh() {
        let mut t = Table::default();
        let n = 1000 + REFRESH_PKTS;
        t.install(7, key(1), 7, 100, 1000);
        // Neither the packets nor the time alone.
        assert_eq!(t.hit(7, key(1), 99 + REFRESH_NS, n), Hit::Fast(7));
        assert_eq!(t.hit(7, key(1), 99 + LEASE_NS, n - 1), Hit::Fast(7));

        let at = 100 + REFRESH_NS;
        assert_eq!(t.hit(7, key(1), at, n), Hit::Renew);
        // One packet asks, the others stay fast for the grace period.
        assert_eq!(t.hit(7, key(1), at, n + 1000), Hit::Fast(7));
        assert_eq!(t.hit(7, key(1), at + GRACE_NS - 1, n + 1000), Hit::Fast(7));
        t.install(7, key(1), 7, at + 5, n + 1);
        assert_eq!(t.hit(7, key(1), at + REFRESH_NS, n + 1), Hit::Fast(7));

        // Without an answer the flow ends.
        let at = at + 5 + REFRESH_NS;
        assert_eq!(t.hit(7, key(1), at, n + 1 + REFRESH_PKTS), Hit::Renew);
        assert_eq!(
            t.hit(7, key(1), at + GRACE_NS, n + 1 + REFRESH_PKTS),
            Hit::Renew
        );
        assert_eq!(
            t.hit(7, key(1), at + GRACE_NS, n + 1 + REFRESH_PKTS),
            Hit::Miss
        );

        // The filter needs no state for TCP.
        let tcp = tcp(0x10, 0, 0, b"").key;
        t.install(0, tcp, 7, 0, 0);
        assert_eq!(t.hit(0, tcp, LEASE_NS, 1 << 40), Hit::Fast(7));
    }
}
