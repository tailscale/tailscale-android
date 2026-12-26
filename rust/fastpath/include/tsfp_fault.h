#ifndef TSFP_FAULT_H
#define TSFP_FAULT_H
#include "tsfp.h"
/* Only in libraries built with "build.sh host --features fault". For tests. */

void tsfp_fault_clock(tsfp_core *, uint64_t add_ns); /* moves Rust's clock forward, not Go's */

#define TSFP_FAULT_THREAD         (1u << 0) /* in the packet thread, lock held, before the next packet */
#define TSFP_FAULT_BUMP           (1u << 1) /* the others: in the FFI call, lock held, before it does anything */
#define TSFP_FAULT_PEER_STOP      (1u << 2)
#define TSFP_FAULT_SESSION_REVOKE (1u << 3)
#define TSFP_FAULT_PATH_SET       (1u << 4)
#define TSFP_FAULT_OPEN           (1u << 5) /* tsfp_tun_open and tsfp_udp_open */
void tsfp_fault_panic(tsfp_core *, uint32_t points); /* the next passage of each point panics */

void tsfp_fault_send(tsfp_core *, int err, uint32_t count); /* the next count sendmmsg calls fail with err; 0: send one message only */
void tsfp_fault_live(tsfp_core *, int64_t out[3]);          /* peers, sessions, paths in memory */
/* Shared blocks and nonces are filled with a pattern when they are freed and never reused. Returns how many words changed since. */
uint64_t tsfp_fault_dirty(void);
#endif
