// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! Thin libc wrappers and wiped memory. Errors are plain errno values.
//! No fd here ever blocks the caller: they are all non-blocking (I12).

use crate::io::{Addr, ADDR_LEN};
use libc::{c_int, c_void, iovec, mmsghdr, sockaddr_in, sockaddr_in6, socklen_t};
use std::mem::{size_of, zeroed, MaybeUninit};
use std::os::fd::{AsRawFd, FromRawFd, OwnedFd, RawFd};
use std::ptr::null_mut;
use std::sync::atomic::{compiler_fence, Ordering};

pub type Res<T> = Result<T, i32>;

fn errno() -> i32 {
    std::io::Error::last_os_error()
        .raw_os_error()
        .unwrap_or(libc::EIO)
}

fn check(r: isize) -> Res<usize> {
    #[cfg(feature = "fault")]
    crate::fault::SYSCALLS.fetch_add(1, Ordering::Relaxed);
    usize::try_from(r).map_err(|_| errno())
}

/// Repeats a call that was interrupted by a signal.
fn retry(mut f: impl FnMut() -> isize) -> Res<usize> {
    loop {
        match check(f()) {
            Err(libc::EINTR) => {}
            r => return r,
        }
    }
}

// ---- time ----

fn clock(id: libc::clockid_t) -> u64 {
    let mut ts = libc::timespec {
        tv_sec: 0,
        tv_nsec: 0,
    };
    if unsafe { libc::clock_gettime(id, &mut ts) } != 0 {
        return 0;
    }
    ts.tv_sec as u64 * 1_000_000_000 + ts.tv_nsec as u64
}

/// CLOCK_BOOTTIME in ns. Unlike CLOCK_MONOTONIC it goes on while the device sleeps, so a key that the
/// other side has dropped in the meantime is too old here as well.
pub fn now() -> u64 {
    clock(libc::CLOCK_BOOTTIME)
}

/// The CPU clock of the calling thread, in a form that other threads can read with [`cpu_time`].
pub fn thread_cpu_clock() -> Option<libc::clockid_t> {
    let mut id = 0;
    let r = unsafe { libc::pthread_getcpuclockid(libc::pthread_self(), &mut id) };
    (r == 0).then_some(id)
}

pub fn cpu_time(id: libc::clockid_t) -> u64 {
    clock(id)
}

// ---- threads ----

/// Leaves only the signals of a crash enabled. All others are Go's and must not run on this thread.
pub fn block_signals() {
    unsafe {
        let mut set = zeroed();
        libc::sigfillset(&mut set);
        for s in [
            libc::SIGSEGV,
            libc::SIGBUS,
            libc::SIGFPE,
            libc::SIGILL,
            libc::SIGABRT,
            libc::SIGTRAP,
        ] {
            libc::sigdelset(&mut set, s);
        }
        libc::pthread_sigmask(libc::SIG_SETMASK, &set, null_mut());
    }
}

// ---- fds ----

fn owned(r: c_int) -> Res<OwnedFd> {
    check(r as isize)?;
    Ok(unsafe { OwnedFd::from_raw_fd(r) })
}

pub fn dup(fd: RawFd) -> Res<OwnedFd> {
    owned(unsafe { libc::fcntl(fd, libc::F_DUPFD_CLOEXEC, 0) })
}

/// Takes over a caller's fd.
///
/// # Safety
/// fd must be open and must have no other owner.
pub unsafe fn adopt(fd: RawFd) -> OwnedFd {
    OwnedFd::from_raw_fd(fd)
}

/// Fails for a number that is no open fd.
pub fn set_nonblock(fd: RawFd) -> Res<()> {
    let flags = check(unsafe { libc::fcntl(fd, libc::F_GETFL) } as isize)? as c_int;
    check(unsafe { libc::fcntl(fd, libc::F_SETFL, flags | libc::O_NONBLOCK) } as isize)?;
    Ok(())
}

/// A packet pair: one frame is one message.
pub fn seqpacket_pair() -> Res<(OwnedFd, OwnedFd)> {
    let mut fds = [0; 2];
    let ty = libc::SOCK_SEQPACKET | libc::SOCK_NONBLOCK | libc::SOCK_CLOEXEC;
    check(unsafe { libc::socketpair(libc::AF_UNIX, ty, 0, fds.as_mut_ptr()) } as isize)?;
    Ok(unsafe { (OwnedFd::from_raw_fd(fds[0]), OwnedFd::from_raw_fd(fds[1])) })
}

/// Asks for a send buffer of the given size and returns what the kernel granted.
pub fn set_sndbuf(fd: &OwnedFd, size: c_int) -> usize {
    let mut got: c_int = 0;
    let mut len = size_of::<c_int>() as socklen_t;
    unsafe {
        libc::setsockopt(
            fd.as_raw_fd(),
            libc::SOL_SOCKET,
            libc::SO_SNDBUF,
            (&raw const size).cast(),
            len,
        );
        libc::getsockopt(
            fd.as_raw_fd(),
            libc::SOL_SOCKET,
            libc::SO_SNDBUF,
            (&raw mut got).cast(),
            &mut len,
        );
    }
    got.max(0) as usize
}

/// Bytes that the reader has not taken yet, or None if the ioctl is not allowed.
pub fn unread(fd: &OwnedFd) -> Option<usize> {
    let mut n: c_int = 0;
    // TIOCOUTQ is the same number as SIOCOUTQ.
    check(unsafe { libc::ioctl(fd.as_raw_fd(), libc::TIOCOUTQ as _, &mut n) } as isize).ok()?;
    Some(n.max(0) as usize)
}

pub fn shutdown(fd: &OwnedFd) {
    unsafe { libc::shutdown(fd.as_raw_fd(), libc::SHUT_RDWR) };
}

pub fn read(fd: &OwnedFd, b: &mut [u8]) -> Res<usize> {
    retry(|| unsafe { libc::read(fd.as_raw_fd(), b.as_mut_ptr().cast(), b.len()) })
}

pub fn write(fd: &OwnedFd, b: &[u8]) -> Res<usize> {
    retry(|| unsafe { libc::write(fd.as_raw_fd(), b.as_ptr().cast(), b.len()) })
}

pub fn send(fd: &OwnedFd, b: &[u8]) -> Res<usize> {
    let flags = libc::MSG_DONTWAIT | libc::MSG_NOSIGNAL;
    retry(|| unsafe { libc::send(fd.as_raw_fd(), b.as_ptr().cast(), b.len(), flags) })
}

pub fn sendto(fd: &OwnedFd, b: &[u8], to: &Sockaddr) -> Res<usize> {
    let flags = libc::MSG_DONTWAIT | libc::MSG_NOSIGNAL;
    retry(|| unsafe {
        libc::sendto(
            fd.as_raw_fd(),
            b.as_ptr().cast(),
            b.len(),
            flags,
            (&raw const to.sa).cast(),
            to.len,
        )
    })
}

// ---- epoll ----

pub fn epoll_create() -> Res<OwnedFd> {
    owned(unsafe { libc::epoll_create1(libc::EPOLL_CLOEXEC) })
}

/// Changes what fd is polled for from `old` to `new`; 0 is "not in the epoll set".
pub fn epoll_change(ep: &OwnedFd, fd: &OwnedFd, id: u64, old: u32, new: u32) -> Res<()> {
    let op = match (old, new) {
        (0, 0) => return Ok(()),
        (0, _) => libc::EPOLL_CTL_ADD,
        (_, 0) => libc::EPOLL_CTL_DEL,
        _ => libc::EPOLL_CTL_MOD,
    };
    let mut ev = libc::epoll_event {
        events: new,
        u64: id,
    };
    check(unsafe { libc::epoll_ctl(ep.as_raw_fd(), op, fd.as_raw_fd(), &mut ev) } as isize)?;
    Ok(())
}

pub type EpollEvent = libc::epoll_event;
pub const NO_EVENT: EpollEvent = EpollEvent { events: 0, u64: 0 };

/// Waits without a timeout (I17).
pub fn epoll_wait(ep: &OwnedFd, evs: &mut [EpollEvent]) -> Res<usize> {
    retry(|| unsafe {
        libc::epoll_wait(ep.as_raw_fd(), evs.as_mut_ptr(), evs.len() as c_int, -1) as isize
    })
}

pub fn eventfd() -> Res<OwnedFd> {
    owned(unsafe { libc::eventfd(0, libc::EFD_CLOEXEC | libc::EFD_NONBLOCK) })
}

// ---- datagrams ----

/// A socket address in the kernel's format. sockaddr_in6 has room for both families.
#[derive(Clone, Copy)]
pub struct Sockaddr {
    sa: sockaddr_in6,
    len: socklen_t,
}

impl Sockaddr {
    fn empty() -> Self {
        Sockaddr {
            sa: unsafe { zeroed() },
            len: size_of::<sockaddr_in6>() as socklen_t,
        }
    }

    /// None if the family is neither 4 nor 6.
    pub fn new(a: &Addr) -> Option<Self> {
        let mut s = Self::empty();
        match a.family {
            4 => {
                // Same size limits and alignment, and both types are plain data.
                let sin: &mut sockaddr_in = unsafe { &mut *(&raw mut s.sa).cast() };
                sin.sin_family = libc::AF_INET as _;
                sin.sin_port = a.port.to_be();
                sin.sin_addr.s_addr =
                    u32::from_ne_bytes([a.addr[0], a.addr[1], a.addr[2], a.addr[3]]);
                s.len = size_of::<sockaddr_in>() as socklen_t;
            }
            6 => {
                s.sa.sin6_family = libc::AF_INET6 as _;
                s.sa.sin6_port = a.port.to_be();
                s.sa.sin6_scope_id = a.scope;
                s.sa.sin6_addr.s6_addr = a.addr;
            }
            _ => return None,
        }
        Some(s)
    }

    fn addr(&self) -> Addr {
        let mut a = Addr {
            family: 6,
            zero: 0,
            port: u16::from_be(self.sa.sin6_port),
            scope: self.sa.sin6_scope_id,
            addr: self.sa.sin6_addr.s6_addr,
        };
        if c_int::from(self.sa.sin6_family) == libc::AF_INET {
            let sin: &sockaddr_in = unsafe { &*(&raw const self.sa).cast() };
            a.family = 4;
            a.scope = 0;
            a.addr = [0; 16];
            a.addr[..4].copy_from_slice(&sin.sin_addr.s_addr.to_ne_bytes());
        }
        a
    }
}

/// The most messages one [`sendmmsg`] takes.
pub const SEND_MAX: usize = 16;

/// Sends the messages in order with one system call and returns how many were sent. The error belongs
/// to the first message.
pub fn sendmmsg<'a>(
    fd: &OwnedFd,
    msgs: impl Iterator<Item = (&'a [u8], &'a Sockaddr)>,
) -> Res<usize> {
    let mut iov = [const { MaybeUninit::<iovec>::uninit() }; SEND_MAX];
    let mut hdr = [const { MaybeUninit::<mmsghdr>::uninit() }; SEND_MAX];
    let mut n = 0;
    for ((b, to), (iov, hdr)) in msgs.zip(iov.iter_mut().zip(hdr.iter_mut())) {
        let iov = iov.write(iovec {
            iov_base: b.as_ptr() as *mut c_void,
            iov_len: b.len(),
        });
        let mut h: mmsghdr = unsafe { zeroed() };
        h.msg_hdr.msg_name = (&raw const to.sa) as *mut c_void;
        h.msg_hdr.msg_namelen = to.len;
        h.msg_hdr.msg_iov = iov;
        h.msg_hdr.msg_iovlen = 1;
        hdr.write(h);
        n += 1;
    }
    let flags = (libc::MSG_DONTWAIT | libc::MSG_NOSIGNAL) as _;
    retry(|| unsafe { libc::sendmmsg(fd.as_raw_fd(), hdr.as_mut_ptr().cast(), n, flags) as isize })
}

/// The longest datagram and TUN packet that is passed on (wireguard-go's MaxSegmentSize on Android).
pub const MAX_FRAME: usize = 2200;
const RX_BUF: usize = ADDR_LEN + MAX_FRAME;

/// Receive buffers for one recvmmsg, allocated once.
pub struct RxBatch {
    bufs: Box<[[u8; RX_BUF]]>,
    names: Box<[Sockaddr]>,
    iov: Box<[iovec]>,
    hdrs: Box<[mmsghdr]>,
    /// The entries that the last call changed.
    used: usize,
}

/// One received datagram. `frame` is the message for Go: the `tsfp_addr`, then the datagram.
pub struct Datagram<'a> {
    pub frame: &'a [u8],
    pub from: Addr,
    pub truncated: bool,
}

impl RxBatch {
    pub fn new(n: usize) -> Self {
        RxBatch {
            bufs: vec![[0; RX_BUF]; n].into(),
            names: vec![Sockaddr::empty(); n].into(),
            iov: vec![
                iovec {
                    iov_base: null_mut(),
                    iov_len: 0
                };
                n
            ]
            .into(),
            hdrs: vec![unsafe { zeroed::<mmsghdr>() }; n].into(),
            used: n,
        }
    }

    /// Receives what is queued, at most one batch. Fewer than a full batch means: queue empty.
    pub fn recv(&mut self, fd: &OwnedFd) -> Res<usize> {
        for i in 0..self.used {
            self.iov[i] = iovec {
                iov_base: self.bufs[i][ADDR_LEN..].as_mut_ptr().cast(),
                iov_len: MAX_FRAME,
            };
            let h = &mut self.hdrs[i].msg_hdr;
            h.msg_name = (&raw mut self.names[i].sa).cast();
            h.msg_namelen = size_of::<sockaddr_in6>() as socklen_t;
            h.msg_iov = &mut self.iov[i];
            h.msg_iovlen = 1;
            h.msg_flags = 0;
        }
        self.used = 0;
        let (hdrs, n) = (self.hdrs.as_mut_ptr(), self.hdrs.len() as _);
        self.used = retry(|| unsafe {
            libc::recvmmsg(fd.as_raw_fd(), hdrs, n, libc::MSG_DONTWAIT as _, null_mut()) as isize
        })?;
        Ok(self.used)
    }

    pub fn datagram(&mut self, i: usize) -> Datagram<'_> {
        let from = self.names[i].addr();
        let len = (self.hdrs[i].msg_len as usize).min(MAX_FRAME);
        self.bufs[i][..ADDR_LEN].copy_from_slice(&from.to_bytes());
        Datagram {
            frame: &self.bufs[i][..ADDR_LEN + len],
            from,
            truncated: self.hdrs[i].msg_hdr.msg_flags & libc::MSG_TRUNC != 0,
        }
    }
}

/// Throws away what is queued in a datagram socket, at most `max` messages.
pub fn discard(fd: &OwnedFd, max: usize) {
    const N: usize = 64;
    let mut hdrs: [mmsghdr; N] = unsafe { zeroed() }; // no buffers: only the queue entry matters
    let mut left = max;
    while left > 0 {
        let n = left.min(N);
        let r = retry(|| unsafe {
            libc::recvmmsg(
                fd.as_raw_fd(),
                hdrs.as_mut_ptr(),
                n as _,
                libc::MSG_DONTWAIT as _,
                null_mut(),
            ) as isize
        });
        match r {
            Err(libc::EAGAIN) => return,
            // A pending socket error, which this call has cleared.
            Err(_) => left -= 1,
            Ok(k) if k < n => return,
            Ok(k) => left -= k,
        }
    }
}

// ---- secrets ----

/// Memory for a key object that has no destructor of its own. It is overwritten on drop. Keep it in a
/// Box: a move would leave a copy behind.
pub struct Secret<T>(MaybeUninit<T>);

impl<T> Secret<T> {
    pub fn new(v: T) -> Self {
        const { assert!(!std::mem::needs_drop::<T>()) };
        Secret(MaybeUninit::new(v))
    }

    pub fn get(&self) -> &T {
        // Initialized in new and wiped only in drop.
        unsafe { self.0.assume_init_ref() }
    }
}

impl<T> Drop for Secret<T> {
    fn drop(&mut self) {
        let p = self.0.as_mut_ptr().cast::<u8>();
        for i in 0..size_of::<T>() {
            unsafe { p.add(i).write_volatile(0) };
        }
        compiler_fence(Ordering::SeqCst);
    }
}

/// Overwrites the part of the stack that a function called just before has used.
#[inline(never)]
pub fn scrub_stack() {
    let mut a = [0u8; 4096];
    unsafe { (&raw mut a).write_volatile([0; 4096]) };
    std::hint::black_box(&a);
}
