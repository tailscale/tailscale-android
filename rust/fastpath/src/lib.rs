// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//! Rust fast path for the Android app: moves WireGuard data packets of known flows between the TUN
//! and UDP sockets without waking Go. Everything else is handed to Go unchanged. See DESIGN.md.

pub mod flow;
#[cfg(test)]
mod testutil;
