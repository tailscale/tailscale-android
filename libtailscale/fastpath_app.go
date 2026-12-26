// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package libtailscale

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/tailscale-android/libtailscale/fastpath"
	"github.com/tailscale/wireguard-go/tun"
	"tailscale.com/version"
)

// fastPath is the Rust fast path of this process (package fastpath). It carries
// the packets of established flows. Without it, Go
// carries all packets.
var fastPath fastPathState

type fastPathState struct {
	canary fastPathCanary // has its own lock

	mu   sync.Mutex
	off  bool           // the user's setting
	core *fastpath.Core // nil if it was not started
	why  string         // why core is nil
}

const (
	whyUser    = "switched off by the user"
	whyRestart = "starts the next time the app starts"
)

// SetFastPathEnabled applies the user's setting. It must be called before
// [Start]. Later, false ends the fast path at once, without interrupting any
// connection for more than a few seconds, and true takes effect at the next
// start of the process. It may block and must not run on the main thread then.
func SetFastPathEnabled(enabled bool) { fastPath.setEnabled(enabled) }

// FastPathAvailable reports whether this build has the fast path.
func FastPathAvailable() bool { return fastpath.Available }

// FastPathOffReason returns why the fast path does not run although the user's
// setting is on, or "".
func FastPathOffReason() string { return fastPath.offReason() }

func (s *fastPathState) setEnabled(enabled bool) {
	s.mu.Lock()
	s.off = !enabled
	core := s.core
	if !enabled {
		// Switching off and on again is how the user retries after crashes.
		s.canary.reset()
		if core == nil {
			s.why = whyUser
		}
	}
	s.mu.Unlock()
	if core != nil && !enabled {
		core.Disable("user") // without s.mu: it waits for a thread
	}
}

// start creates the core. It returns nil if there is none.
func (s *fastPathState) start(dataDir string) *fastpath.Core {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.canary.open(filepath.Join(dataDir, "fastpath-canary"), version.Long())
	if s.off {
		s.canary.reset()
		s.why = whyUser
	} else if core, err := s.newCore(); err != nil {
		s.why = err.Error()
	} else {
		s.core = core
		core.OnDisable(s.canary.end)
		return core
	}
	log.Printf("fastpath: off: %s", s.why)
	return nil
}

// newCore starts Rust. The canary counts a crash in it, and otherwise says whether
// the fast path may be used.
func (s *fastPathState) newCore() (*fastpath.Core, error) {
	if err := s.canary.begin(time.Now()); err != nil {
		return nil, err
	}
	defer s.canary.end()
	return fastpath.New(defaultMTU, log.Printf)
}

func (s *fastPathState) offReason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	why := s.why
	if s.core != nil {
		why = s.core.Stats().DisableReason
	}
	switch {
	case s.off:
		return ""
	case why == whyUser || why == "user":
		return whyRestart
	}
	return why
}

// createTUN takes over tunFD and returns a device for it, which runs through the
// fast path if that is available. tunFD must not be used after the call, not
// even on an error.
func (s *fastPathState) createTUN(tunFD int) (tun.Device, error) {
	s.mu.Lock()
	core := s.core
	s.mu.Unlock()
	if core != nil {
		err := s.canary.begin(time.Now())
		if err == nil {
			var dev tun.Device
			if dev, err = fastpath.NewTUN(core, tunFD); err == nil {
				return dev, nil
			}
			s.canary.end()
		}
		log.Printf("fastpath: native TUN instead: %v", err)
	}
	dev, _, err := tun.CreateUnmonitoredTUNFromFD(tunFD)
	return dev, err
}

// tunsClosed is called when the VPN has been paused or stopped.
func (s *fastPathState) tunsClosed() { s.canary.end() }

const (
	// canaryLimit is the number of bad ends within canaryTime that switches the
	// fast path off.
	canaryLimit = 3
	canaryTime  = 24 * time.Hour
)

// fastPathCanary is a file that stops a crash loop: a memory error in Rust kills
// the process, and Android starts it again. The file has the app version and the
// Unix times at which Rust got a TUN. A pause or stop of the VPN takes the last
// time away again. So the others are those of processes that ended with a running
// VPN: by a crash, but also if Android or the user killed them.
type fastPathCanary struct {
	mu      sync.Mutex
	path    string // empty before open
	version string
	running bool // the last time in the file is that of this process
}

func (c *fastPathCanary) open(path, version string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.path, c.version = path, version
}

// begin notes that Rust starts to work, unless it does already. On an error it
// must not.
func (c *fastPathCanary) begin(now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running {
		return nil
	}
	times, err := c.read(now)
	if err != nil {
		return err
	}
	if len(times) >= canaryLimit {
		return fmt.Errorf("the app ended unexpectedly %d times within a day. It is tried again after a day or after switching this off and on, when the app starts", len(times))
	}
	if err := c.write(append(times, now.Unix())); err != nil {
		return err
	}
	c.running = true
	return nil
}

// end undoes begin.
func (c *fastPathCanary) end() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.running {
		return
	}
	c.running = false
	times, err := c.read(time.Now())
	if err == nil && len(times) > 0 {
		err = c.write(times[:len(times)-1])
	}
	if err != nil {
		log.Printf("fastpath: %v", err)
	}
}

// reset forgets all bad ends.
func (c *fastPathCanary) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.running = false
	if c.path == "" {
		return
	}
	if err := c.write(nil); err != nil {
		log.Printf("fastpath: %v", err)
	}
}

// read returns the times of this version within canaryTime before now.
func (c *fastPathCanary) read(now time.Time) (times []int64, err error) {
	b, err := os.ReadFile(c.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	f := strings.Fields(string(b))
	if len(f) == 0 || f[0] != c.version {
		return nil, nil
	}
	for _, s := range f[1:] {
		// A damaged file and a clock that was set back do not count.
		t, err := strconv.ParseInt(s, 10, 64)
		if err == nil && t <= now.Unix() && t > now.Add(-canaryTime).Unix() {
			times = append(times, t)
		}
	}
	return times, nil
}

func (c *fastPathCanary) write(times []int64) error {
	if len(times) == 0 {
		if err := os.Remove(c.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	b := []byte(c.version)
	for _, t := range times {
		b = fmt.Appendf(b, " %d", t)
	}
	return os.WriteFile(c.path, append(b, '\n'), 0o600)
}
