// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && fastpath_fault && linux && !android && amd64 && fastpath_host

package fastpath

func init() {
	injectPanic = func(c *Core) { c.faultPanic(faultThread) }
}
