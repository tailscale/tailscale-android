// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! Rust fast path for the Android app: moves WireGuard data packets of known flows between the TUN
//! and UDP sockets without waking Go. Everything else is handed to Go unchanged. See DESIGN.md;
//! the C ABI is include/tsfp.h.

pub mod core;
#[cfg(feature = "fault")]
pub mod fault;
pub mod ffi;
pub mod flow;
pub mod io;
pub mod path;
pub mod session;
pub mod sys;
#[cfg(test)]
mod testutil;
