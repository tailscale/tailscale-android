# Fast path

On a phone, most of the CPU time of the VPN is spent on waking goroutines for a
packet and on system calls, not on cryptography. The fast path is one Rust
thread that moves the packets of flows that Go has already accepted, on direct
paths that Go already trusts. Everything else goes to Go, byte for byte as it
was read.

```
              apps                                        network
               |                                             |
          TUN fd (Rust)                              UDP v4/v6 fd (Rust)
               \____________ one Rust thread, one epoll _____/
  out: read TUN, look up flow, seal, send      in: receive, open, look up flow, write TUN
               |                                             |
               |  anything else, unchanged                   |  anything else, unchanged
               v                                             v
      multiTUN, tstun.Wrapper  <->  wireguard-go  <->  magicsock          (Go)
```

Go stays the only authority for handshakes, the packet filter, routing, path
choice, disco and DERP. Rust only remembers three things: "flow F of peer P was
accepted unmodified", "session K is the current one of P" and "address A is
trusted for P until T". If one of them is missing, the packet goes to Go.

## Files

| File | Content |
| --- | --- |
| `src/flow.rs` | packet parser and flow table, no I/O and no `unsafe` |
| `src/session.rs` | sessions, nonce counter, replay window, AEAD |
| `src/path.rs` | the trusted address of a peer |
| `src/io.rs` | the packet thread |
| `src/core.rs` | the state lock, policy generation, start and stop |
| `src/ffi.rs`, `include/tsfp.h` | the C ABI for Go |
| `src/sys.rs` | the only wrapper of system calls |
| `src/fault.rs` | fault injection for the tests, never in the app |

## Invariants

The code names an invariant, as in "(I1)", where it enforces it.

Cryptography

- **I1** A nonce is used at most once per key. Go and Rust draw from one counter,
  which refuses at `REJECT` and never wraps.
- **I2** Rust never sends with a session that is not Go's current one, that is
  older than 179 s or that was revoked. The age includes the time the device slept.
- **I3** There is one replay window per session. Whoever delivers a packet checks
  and marks it atomically. A packet that is handed to Go is not marked.
- **I4** A received packet has an effect only after its authentication succeeded.
- **I9** When a revoke or the stop of a peer returns, its keys are wiped and no
  packet is sent or delivered with them. A stopped peer gets no new session.

Policy

- **I5** An inbound flow is keyed by the peer that owns the decrypting session and
  the 5-tuple, so one peer can't use the flow of another.
- **I6** A flow exists only if Go accepted a packet of it, in this direction,
  unmodified and under the current generation. UDP flows ask Go again after 15 s
  at the latest, and earlier while Go sees many other packets.
- **I7** When a bump or block returns, all flows and all sealed but unsent packets
  are gone. This also holds if the call itself panics.
- **I8** A decision made with an old policy is never installed under a new one: the
  generation is sampled before the first policy read, and compared under the lock.
- **I10** Rust sends only to an address that Go published for the peer and that has
  not expired at the moment of sending. The source address of a received packet is
  never used for that.
- **I22** Rust decrypts for a peer only while magicsock has a path open for it.
  WireGuard-only peers and those without heartbeats stay in Go.

Life cycle

- **I11** When a close returns, no thread uses that file descriptor any more. Ids
  are never reused.
- **I12** The Rust thread never waits for Go and never calls into it.
- **I13** The FFI functions are leaves: Go may call them with any lock held.
- **I14** Forwarded packets are identical to what Go would have read itself.
- **I15** Under overload data is dropped before disco, STUN and handshakes.
- **I16** While blocked, Rust neither encrypts nor decrypts.
- **I17** While idle, the thread sleeps in `epoll_wait` without a timeout.
- **I18** On a direct path in steady state no goroutine runs per packet.
- **I19** A panic in Rust ends the fast path, not the tunnel: Go takes over with the
  same nonce counter and replay window.
- **I20** WireGuard's timers count fast packets too.
- **I21** Without the library everything behaves as if this directory did not exist.
- **I23** Handles may be freed in any order.

## Known costs

- A packet that has to go to Go takes one more hop than without the fast path. So
  traffic over DERP, or through a WireGuard-only exit node, gets slightly more
  expensive.
- When a flow changes from Go to Rust, a few packets can arrive out of order.
- The fast path is off while a packet capture, network flow logs or app connectors
  need to see every packet.
