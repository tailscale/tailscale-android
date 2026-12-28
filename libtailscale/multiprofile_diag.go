// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
//go:build ts_android_multi_profile

package libtailscale

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// diagEvent is one structured, bounded diagnostic record. Events describe
// profile, gateway, DNS ownership, VPN and network state transitions. They
// name accounts only by local profile ID, and causes are scrubbed of URLs,
// email addresses, IP addresses and DNS names, so persisted events contain no
// keys, auth URLs, account names, queried names or destinations.
type diagEvent struct {
	At      time.Time `json:"at"`
	Kind    string    `json:"kind"`  // mode, profile, login, gateway, vpn, dns, network, taildrop
	Level   string    `json:"level"` // info, warn, error
	Profile string    `json:"profile,omitempty"`
	Message string    `json:"message"`
	Cause   string    `json:"cause,omitempty"`
	// Repeats counts identical events coalesced into this one.
	Repeats int       `json:"repeats,omitempty"`
	Last    time.Time `json:"last,omitzero"`
}

const (
	diagMaxEvents   = 400
	diagMaxFileSize = 256 << 10 // per file; one rotated backup is kept
	diagCoalesce    = time.Minute
	diagFileName    = "multitailnet-events-v2.jsonl"
	// diagLegacyFile held events that could name accounts; it is deleted.
	diagLegacyFile = "multitailnet-events.jsonl"
	diagMaxCause   = 160
)

// diagLog keeps recent events in memory and in a small rotating file in the
// app's private storage, so handover history survives logcat rotation and
// app restarts. Total storage is bounded to two files of diagMaxFileSize.
type diagLog struct {
	mu     sync.Mutex
	events []diagEvent
	path   string // empty disables persistence
	size   int64
	counts map[string]uint64 // by level
	now    func() time.Time
	// rename rotates the event file; tests make it fail.
	rename func(oldpath, newpath string) error
	// dropped counts events not persisted because the file could not be
	// rotated or truncated; the size bound is never exceeded.
	dropped uint64
}

func newDiagLog(dir string) *diagLog {
	l := &diagLog{counts: map[string]uint64{}, now: time.Now, rename: os.Rename}
	if dir == "" {
		return l
	}
	legacy := filepath.Join(dir, diagLegacyFile)
	os.Remove(legacy + ".1")
	os.Remove(legacy)
	l.path = filepath.Join(dir, diagFileName)
	for _, p := range []string{l.path + ".1", l.path} {
		l.load(p)
	}
	if fi, err := os.Stat(l.path); err == nil {
		l.size = fi.Size()
	}
	return l
}

func (l *diagLog) load(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	s := bufio.NewScanner(io.LimitReader(f, diagMaxFileSize*2))
	for s.Scan() {
		var e diagEvent
		if json.Unmarshal(s.Bytes(), &e) == nil && !e.At.IsZero() {
			l.appendLocked(e)
		}
	}
}

func (l *diagLog) appendLocked(e diagEvent) {
	l.events = append(l.events, e)
	if len(l.events) > diagMaxEvents {
		l.events = append(l.events[:0], l.events[len(l.events)-diagMaxEvents:]...)
	}
}

func (l *diagLog) add(kind, level, profile, msg string, cause error) {
	e := diagEvent{At: l.now(), Kind: kind, Level: level, Profile: profile, Message: scrubText(msg)}
	if cause != nil {
		e.Cause = sanitizeCause(cause)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.counts[level]++
	if n := len(l.events); n > 0 {
		last := &l.events[n-1]
		lastAt := last.At
		if !last.Last.IsZero() {
			lastAt = last.Last
		}
		if last.Kind == e.Kind && last.Level == e.Level && last.Profile == e.Profile && last.Message == e.Message && last.Cause == e.Cause && e.At.Sub(lastAt) < diagCoalesce {
			last.Repeats++
			last.Last = e.At
			return // not persisted again; the in-memory record carries the count
		}
	}
	l.appendLocked(e)
	l.persistLocked(e)
}

func (l *diagLog) persistLocked(e diagEvent) {
	if l.path == "" {
		return
	}
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	b = append(b, '\n')
	if l.size+int64(len(b)) > diagMaxFileSize {
		if err := l.rename(l.path, l.path+".1"); err != nil {
			// Without rotation, start the file over rather than grow it.
			if err := os.Truncate(l.path, 0); err != nil && !os.IsNotExist(err) {
				l.dropped++
				return
			}
		}
		l.size = 0
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	n, _ := f.Write(b)
	f.Close()
	l.size += int64(n)
}

func (l *diagLog) info(kind, profile, msg string)            { l.add(kind, "info", profile, msg, nil) }
func (l *diagLog) warn(kind, profile, msg string, err error) { l.add(kind, "warn", profile, msg, err) }
func (l *diagLog) error(kind, profile, msg string, err error) {
	l.add(kind, "error", profile, msg, err)
}

// recent returns up to n events, newest first.
func (l *diagLog) recent(n int) []diagEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]diagEvent, 0, min(n, len(l.events)))
	for i := len(l.events) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, l.events[i])
	}
	return out
}

func (l *diagLog) levelCounts() map[string]uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]uint64, len(l.counts))
	for k, v := range l.counts {
		out[k] = v
	}
	return out
}

func (l *diagLog) clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = nil
	l.counts = map[string]uint64{}
	if l.path != "" {
		os.Remove(l.path + ".1")
		os.Remove(l.path)
		l.size = 0
	}
}

// writeText renders events oldest first for a local export.
func (l *diagLog) writeText(w *bytes.Buffer) {
	events := l.recent(diagMaxEvents)
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		fmt.Fprintf(w, "%s %-5s %-8s", e.At.UTC().Format(time.RFC3339), e.Level, e.Kind)
		if e.Profile != "" {
			fmt.Fprintf(w, " [%s]", e.Profile)
		}
		fmt.Fprintf(w, " %s", e.Message)
		if e.Cause != "" {
			fmt.Fprintf(w, ": %s", e.Cause)
		}
		if e.Repeats > 0 {
			fmt.Fprintf(w, " (repeated %d more times until %s)", e.Repeats, e.Last.UTC().Format(time.RFC3339))
		}
		w.WriteByte('\n')
	}
}

var (
	reURL   = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s"']+`)
	reEmail = regexp.MustCompile(`[^\s@"'<>()\[\],;]+@[^\s@"'<>()\[\],;]+`)
	reIPv4  = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}(:\d+)?(/\d{1,2})?\b`)
	reIPv6  = regexp.MustCompile(`\[?\b[0-9a-fA-F]{0,4}(:[0-9a-fA-F]{0,4}){2,7}\b(%[\w.]+)?\]?(:\d+)?(/\d{1,3})?`)
	reName  = regexp.MustCompile(`(?i)\b([a-z0-9_](?:[a-z0-9_-]{0,61}[a-z0-9_])?\.)+[a-z][a-z0-9-]*[a-z0-9]\.?\b`)
)

// scrubText replaces URLs, email addresses, IP addresses and DNS names with
// placeholders and bounds the length. It is applied to everything persisted
// or exported, as a backstop to typed causes.
func scrubText(s string) string {
	if s == "" {
		return s
	}
	s = reURL.ReplaceAllString(s, "<url>")
	s = reEmail.ReplaceAllString(s, "<account>")
	s = reIPv4.ReplaceAllString(s, "<address>")
	s = reIPv6.ReplaceAllString(s, "<address>")
	s = reName.ReplaceAllStringFunc(s, func(n string) string {
		// Keep Go package-qualified identifiers and file names readable.
		if strings.HasSuffix(n, ".go") {
			return n
		}
		return "<name>"
	})
	if len(s) > diagMaxCause {
		s = s[:diagMaxCause] + "…"
	}
	return s
}

// sanitizeCause turns an error into a typed, scrubbed cause. Well-known
// conditions get a fixed description; others keep their scrubbed text.
func sanitizeCause(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timed out"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, os.ErrClosed), errors.Is(err, net.ErrClosed):
		return "closed"
	case errors.Is(err, errVPNServiceAbsent):
		return "VPN service is not running"
	case errors.Is(err, errVPNInterfaceDown):
		return "VPN interface down"
	}
	return scrubText(err.Error())
}
