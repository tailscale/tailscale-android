// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
//go:build ts_android_multi_profile

package libtailscale

import (
	"fmt"
	"regexp"
	"strings"

	"tailscale.com/types/logger"
)

var (
	transportProfile   = regexp.MustCompile(`^\[profile ([a-zA-Z0-9_-]{1,48})\] (.*)$`)
	transportPhase     = regexp.MustCompile(`^(?:\[v1\] )?derphttp: setup phase=(tcp|transport|tls|http-upgrade|http-fast-start-prepare|derp-client) ms=([0-9]+) ok=(true|false) canceled=(true|false) deadline=(true|false)$`)
	transportConnected = regexp.MustCompile(`^magicsock: derp-([0-9]+) connected; connGen=([0-9]+)$`)
	transportNetwork   = regexp.MustCompile(`^magicsock: SetNetworkUp\((true|false)\)$`)
	transportClosed    = regexp.MustCompile(`^magicsock: closing connection to derp-([0-9]+) \((network-down|rebind-no-localaddr|rebind-default-route-change|rebind-ping-fail|conn-close|idle)\), age .*`)
)

// secondaryTransportLogger forwards only recognized, typed transport events
// to the app's existing logging sink (and its existing upload preference).
// Unknown messages are discarded, including control/auth logs and raw errors.
// It adds no uploader, destinations, keys, names, URLs or packet contents.
func secondaryTransportLogger(out logger.Logf) logger.Logf {
	return func(format string, args ...any) {
		if !strings.HasPrefix(format, "[profile %s] ") {
			return
		}
		match := transportProfile.FindStringSubmatch(fmt.Sprintf(format, args...))
		if match == nil {
			return
		}
		id, line := match[1], match[2]
		emit := func(event string, fields ...any) {
			out("MultiProfile transport: profile=%s "+event, append([]any{id}, fields...)...)
		}
		switch {
		case strings.HasPrefix(line, "Rebind; defIf="):
			emit("event=rebind")
		case strings.HasPrefix(line, "magicsock: disco: node ") && strings.Contains(line, " now using "):
			// A path observation is not per-flow path attribution.
			emit("event=path-observed")
		default:
			if m := transportPhase.FindStringSubmatch(line); m != nil {
				emit("event=derp-setup phase=%s ms=%s ok=%s canceled=%s deadline=%s", m[1], m[2], m[3], m[4], m[5])
			} else if m := transportConnected.FindStringSubmatch(line); m != nil {
				emit("event=derp-connected region=%s generation=%s", m[1], m[2])
			} else if m := transportNetwork.FindStringSubmatch(line); m != nil {
				emit("event=network up=%s", m[1])
			} else if m := transportClosed.FindStringSubmatch(line); m != nil {
				emit("event=derp-close region=%s reason=%s", m[1], m[2])
			}
		}
	}
}
