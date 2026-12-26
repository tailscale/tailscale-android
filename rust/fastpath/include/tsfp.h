#ifndef TSFP_H
#define TSFP_H
#include <stdint.h>
#include <stddef.h>
/* All functions may be called from any thread at any time unless stated otherwise. None calls back into Go, none blocks
 * longer than one packet batch. int results: >= 0 ok, negative = -errno. No function unwinds; an internal panic
 * marks the core dead (3.4) and returns -EIO / NULL / 0. NULL handles are accepted by *_stop, *_revoke, *_close, *_free.
 *
 * Lifetime: every peer/session/path handle is freed exactly once by its *_free, in ANY order relative to the other handles. After
 * tsfp_X_free(h) only h itself and the memory obtained through h (shared block, nonce) are invalid. In particular a session may outlive
 * its peer: tsfp_session_accept/_revoke/_activate/_free are valid after tsfp_peer_free of the owning peer (activate then returns -EPERM). */

typedef struct tsfp_core tsfp_core;       /* never freed: at most one per process in the app, a few in tests */
typedef struct tsfp_peer tsfp_peer;       /* one per wireguard-go Peer.Start */
typedef struct tsfp_session tsfp_session; /* one per wireguard-go Keypair */
typedef struct tsfp_path tsfp_path;       /* one per magicsock endpoint */

/* ---- shared memory: naturally aligned, accessed by both sides with atomic operations only ---- */
typedef struct {            /* 16 bytes, lives as long as the core */
  uint64_t gen;             /* current generation, or 0 while blocked. Written by Rust only. */
  uint64_t last_fast_ns;    /* CLOCK_BOOTTIME of the last fast packet, 0 = never. Rust only. */
} tsfp_shared;

typedef struct {            /* 64 bytes, valid until tsfp_peer_free. Section 7. */
  uint64_t tx_unanswered_since; /* CLOCK_BOOTTIME ns of oldest unanswered data sent, 0 = none */
  uint64_t rx_unacked_since;    /* same for received data that we did not answer yet */
  uint32_t hs_armed;            /* 1: Go's newHandshake timer is (being) armed */
  uint32_t ka_armed;            /* 1: Go's sendKeepalive timer is (being) armed */
  uint32_t tx_hold;             /* 1: Rust must not send for this peer. Written by Go only. */
  uint32_t reserved;
  uint64_t tx_bytes;            /* Rust adds, Go swaps to 0. Per data packet: padded + 40 */
  uint64_t rx_bytes;            /* Rust adds, Go swaps to 0. Per packet: plaintext incl. padding + 32 */
  uint64_t rx_replays;          /* Rust adds, Go swaps to 0 */
  uint64_t reserved2;
} tsfp_peer_shared;

typedef struct {            /* 24 bytes; also the header of forwarded UDP frames */
  uint8_t  family;          /* 4 or 6 */
  uint8_t  zero;
  uint16_t port;            /* host byte order */
  uint32_t scope;           /* IPv6 scope id, else 0 */
  uint8_t  addr[16];        /* IPv4 in the first 4 bytes, rest 0 */
} tsfp_addr;

/* ---- core ---- */
/* Creates the core and starts its thread. State: blocked with TSFP_BLOCK_NO_KEY, UDP not parked. *event_fd is a non-blocking SEQPACKET fd owned by the
 * caller; EOF on it means the thread has ended. mtu is used for padding only. NULL on failure. */
tsfp_core *tsfp_new(uint32_t mtu, int *event_fd);
/* Ends and joins the thread, blocks everything, wipes all keys. Idempotent. Fds stay owned by the core until closed/released and the
 * packet pairs stay open (no EOF for Go). Afterwards tsfp_tun_open, tsfp_tun_start and tsfp_udp_open return -ESHUTDOWN, as on a dead core;
 * tsfp_session_accept, tsfp_udp_send, tsfp_tun_write, tsfp_fd_close, tsfp_tun_release and all *_free keep working. */
void tsfp_stop(tsfp_core *);
tsfp_shared *tsfp_shared_ptr(tsfp_core *);

/* ---- policy ---- */
void tsfp_bump(tsfp_core *);                       /* drop all flows and unsent sealed packets, new generation */
#define TSFP_BLOCK_NO_KEY       (1u << 0)
#define TSFP_BLOCK_NET_DOWN     (1u << 1)
#define TSFP_BLOCK_CLOSING      (1u << 2)
#define TSFP_BLOCK_CAPTURE_TUN  (1u << 3)
#define TSFP_BLOCK_CAPTURE_SOCK (1u << 4)
#define TSFP_BLOCK_NETLOG_TUN   (1u << 5)
#define TSFP_BLOCK_NETLOG_SOCK  (1u << 6)
#define TSFP_BLOCK_CONN25       (1u << 7)
void tsfp_block(tsfp_core *, uint32_t bit, int on); /* any bit set = no offload; all packets go to Go. Every change also bumps. */
/* on=1: stop polling all UDP sockets, present and future; no wakeups from them after return. on=0: discard what is queued in them (at most
 * 4096 datagrams each), then poll again. Idempotent. Independent of the block bits. */
void tsfp_udp_park(tsfp_core *, int on);

/* ---- fds. On success the core owns fd, and its number is gone: the core works on a duplicate. On every error the caller still owns fd,
 * unchanged, also on -EIO after a panic. ---- */
/* Registers a TUN fd (no IFF_VNET_HDR, one packet per read/write). It is not read before tsfp_tun_start.
 * *go_fd: non-blocking, CLOEXEC, owned by the caller, yields packets for Go (5.1). */
int tsfp_tun_open(tsfp_core *, int fd, uint64_t *id, int *go_fd);
int tsfp_tun_start(tsfp_core *, uint64_t id);      /* begin reading; becomes the target of fast RX. Idempotent. -EBADF if closed/released */
int tsfp_tun_write(tsfp_core *, uint64_t id, const uint8_t *pkt, size_t len);  /* bytes, or -EBADF if closed/released */
int tsfp_tun_release(tsfp_core *, uint64_t id);    /* detach, close Rust's pair end (Go sees EOF), hand the TUN back (>= 0, another number) to the caller */
/* Registers a bound, unconnected UDP socket and makes it current for its family (4 or 6). */
int tsfp_udp_open(tsfp_core *, int fd, int family, uint64_t *id, int *go_fd);
int tsfp_udp_send(tsfp_core *, uint64_t id, const uint8_t *buf, size_t len, const tsfp_addr *to); /* bytes; -EAGAIN possible */
int tsfp_fd_close(tsfp_core *, uint64_t id);       /* TUN or UDP: detach and close. -EBADF if unknown. UDP: also clears all paths of the family */

/* ---- peers and sessions ---- */
tsfp_peer *tsfp_peer_new(tsfp_core *, const uint8_t key[32], uint64_t cookie, tsfp_peer_shared **shared);
void tsfp_peer_stop(tsfp_peer *);                  /* permanent: revokes sessions, refuses new ones, no more events */
void tsfp_peer_revoke_sessions(tsfp_peer *);       /* the peer stays usable for later sessions */
void tsfp_peer_free(tsfp_peer *);                  /* implies stop; ends the handle and its shared block, not the peer's sessions */

/* Copies the keys. *nonce points to the send counter (starts at 0), valid until tsfp_session_free. The session is known but
 * inactive: Rust neither sends nor receives with it. NULL if the peer is stopped or the core is dead/stopped. */
tsfp_session *tsfp_session_new(tsfp_peer *, const uint8_t send_key[32], const uint8_t recv_key[32],
                               uint32_t local_index, uint32_t remote_index, int is_initiator, uint64_t **nonce);
/* Becomes the peer's current session for sending and starts receiving. The previous one keeps receiving until revoked.
 * -EPERM if revoked, peer stopped, or nonce >= REJECT. */
int tsfp_session_activate(tsfp_session *);
void tsfp_session_revoke(tsfp_session *);          /* wipes keys; nonce and replay window live on */
int tsfp_session_accept(tsfp_session *, uint64_t counter); /* replay check-and-mark. 1 = accept, 0 = reject. Works after revoke and stop */
void tsfp_session_free(tsfp_session *);            /* implies revoke; the nonce pointer is dead afterwards */

/* ---- flows ---- */
#define TSFP_OUT 0
#define TSFP_IN  1
/* pkt is the complete inner IP packet Go accepted; it is only read during the call. 1 = installed, 0 = refused
 * (generation, block, stopped peer, ineligible packet). */
int tsfp_flow_install(tsfp_peer *, int dir, uint64_t gen, const uint8_t *pkt, size_t len);

/* ---- paths ---- */
/* An open path is also the permission to RECEIVE for this peer key: without one, Rust forwards all its packets to Go undecrypted. The path
 * need not be set or unexpired for receiving. */
typedef struct { uint64_t tx_age_ns, rx_age_ns;    /* UINT64_MAX = never */
                 uint64_t tx_pkts, tx_bytes; /* cumulative, UDP payload bytes */
                 uint64_t rx4_pkts, rx4_bytes, rx6_pkts, rx6_bytes; } tsfp_path_stats; /* by the family of the source */
tsfp_path *tsfp_path_open(tsfp_core *, const uint8_t key[32], uint64_t cookie); /* replaces an older path of the same key */
void tsfp_path_set(tsfp_path *, const tsfp_addr *, uint32_t token, uint64_t valid_ns); /* valid_ns == 0 or addr NULL: withdraw. No-op if replaced/closed */
void tsfp_path_get_stats(tsfp_path *, tsfp_path_stats *);
void tsfp_path_close(tsfp_path *);                 /* permanent withdrawal, ends fast TX and RX of the peer, no more events */
void tsfp_path_free(tsfp_path *);

/* ---- metrics, all cumulative ---- */
typedef struct {
  uint64_t wakeups, cpu_ns;                        /* returns of epoll_wait; CPU time of the thread */
  uint64_t tx_fast_pkts, tx_fast_bytes, rx_fast_pkts, rx_fast_bytes, rx_keepalives;
  uint64_t tun_to_go, udp_data_to_go, udp_ctl_to_go;
  uint64_t slow_blocked, slow_ineligible, slow_no_flow, slow_no_session, slow_no_path, slow_new_source, slow_renew;
  uint64_t drop_replay, drop_auth, drop_pipe_data, drop_pipe_ctl, drop_tun_write, drop_udp_send, drop_oversize, drop_pending;
  uint64_t backpressure, flow_installs, flow_refused, bumps, events_lost;
} tsfp_stats;
void tsfp_get_stats(tsfp_core *, tsfp_stats *);
#endif
