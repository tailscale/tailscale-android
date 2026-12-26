// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build !(cgo && !ts_omit_fastpath && ((android && arm64) || (linux && amd64 && fastpath_host)))

package fastpath

import (
	"github.com/tailscale/wireguard-go/tun"
	"tailscale.com/net/fastpath"
	"tailscale.com/types/logger"
)

// Available reports whether this build has the Rust library.
const Available = false

// Core is never created in this build.
type Core struct{ fastpath.Core }

// New returns [ErrUnavailable].
func New(mtu int, logf logger.Logf) (*Core, error) { return nil, ErrUnavailable }

func (c *Core) Stats() Stats { return Stats{} }

func (c *Core) StatsLine() string { return "" }

func (c *Core) Disable(reason string) {}

// NewTUN returns [ErrUnavailable]. The caller still owns fd.
func NewTUN(c *Core, fd int) (tun.Device, error) { return nil, ErrUnavailable }
