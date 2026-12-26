// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! Shared by the unit tests, and included by the integration tests and the benchmark.

/// xorshift64*. Tests print the seed.
pub struct Rng {
    pub seed: u64,
    x: u64,
}

impl Rng {
    pub fn new(seed: u64) -> Self {
        Rng { seed, x: seed }
    }

    pub fn next(&mut self) -> u64 {
        self.x ^= self.x >> 12;
        self.x ^= self.x << 25;
        self.x ^= self.x >> 27;
        self.x.wrapping_mul(0x2545_f491_4f6c_dd1d)
    }

    /// A number in 0..n.
    pub fn below(&mut self, n: usize) -> usize {
        (self.next() >> 16) as usize % n
    }

    pub fn fill(&mut self, b: &mut [u8]) {
        b.iter_mut().for_each(|b| *b = self.next() as u8);
    }
}

pub fn ipv4_udp(src: [u8; 4], dst: [u8; 4], sport: u16, dport: u16, data: &[u8]) -> Vec<u8> {
    let len = 28 + data.len();
    let mut p = vec![
        0x45,
        0,
        (len >> 8) as u8,
        len as u8,
        0,
        0,
        0,
        0,
        64,
        17,
        0,
        0,
    ];
    p.extend(src);
    p.extend(dst);
    p.extend(sport.to_be_bytes());
    p.extend(dport.to_be_bytes());
    p.extend((8 + data.len() as u16).to_be_bytes());
    p.extend([0, 0]);
    p.extend(data);
    p
}

pub fn ipv6_tcp(
    src: [u8; 16],
    dst: [u8; 16],
    sport: u16,
    dport: u16,
    flags: u8,
    data: &[u8],
) -> Vec<u8> {
    let mut p = vec![0x60, 0, 0, 0];
    p.extend((20 + data.len() as u16).to_be_bytes());
    p.extend([6, 64]);
    p.extend(src);
    p.extend(dst);
    p.extend(sport.to_be_bytes());
    p.extend(dport.to_be_bytes());
    p.extend([0; 8]);
    p.extend([0x50, flags, 1, 0, 0, 0, 0, 0]);
    p.extend(data);
    p
}
