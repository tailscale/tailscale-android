// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

//go:build cgo && !ts_omit_fastpath && fastpath_multitun && linux && !android && amd64 && fastpath_host

package fastpath

import (
	"math/rand/v2"
	"os"
	"testing"
	"time"

	"github.com/tailscale/wireguard-go/tun"
	"golang.org/x/sys/unix"
)

// The tests below use the app's multiTUN, which is in the package of the app. That
// one needs Android's log library, so a copy is generated here:
//
//go:generate sh -c "sed 's/^package libtailscale/package fastpath/' ../multitun.go > zz_multitun_test.go"

// swapTUN gives e a new TUN, as the app does after each change of routes or DNS.
func (e *engine) swapTUN(t testing.TB, m *multiTUN) (app *os.File) {
	t.Helper()
	fd, app := tunPair(t)
	var dev tun.Device
	if d, err := newTUN(e.core, fd, "", openFileTUN); err == nil {
		dev = d
	} else if dev, err = openFileTUN(fd); err != nil {
		t.Fatal(err)
	}
	m.add(dev)
	return app
}

func newMultiPair(t testing.TB) (a, b *engine, m *multiTUN) {
	t.Helper()
	m = newTUNDevices()
	_, a, b = newPair(t, engineOptions{tun: func(e *engine) (tun.Device, *os.File) {
		return m, nil
	}}, engineOptions{})
	a.app = a.swapTUN(t, m)
	return a, b, m
}

// TestE2ESwap replaces the TUN while traffic flows.
func TestE2ESwap(t *testing.T) {
	rounds := 100
	if testing.Short() {
		rounds = 20
	}
	a, b, m := newMultiPair(t)
	in := newFlow(b, a, unix.IPPROTO_UDP, 2000)
	newSink(a.app)
	in.establish(t)
	defer in.stream(t, 800, 1000)()
	sinkB := newSink(b.app)
	fds := countFDs(t)
	for i := range rounds {
		old := a.app
		a.app = a.swapTUN(t, m)
		s := newSink(a.app)
		if i%10 == 9 {
			// Without a pause, and Shutdown at once.
			old2 := a.app
			a.app = a.swapTUN(t, m)
			m.Shutdown()
			old2.Close()
			a.app.Close()
			a.app = a.swapTUN(t, m)
			s = newSink(a.app)
		}
		waitFor(t, soon, "the new TUN gets nothing", func() bool { _, n := s.of(in); return n > 0 })
		out := newFlow(a, b, unix.IPPROTO_UDP, uint16(20000+2*i))
		waitFor(t, soon, "nothing comes from the new TUN", func() bool {
			out.send(t, 100)
			time.Sleep(time.Millisecond)
			_, n := sinkB.of(out)
			return n > 0
		})
		if sf, _ := s.of(in); sf.dup > 0 {
			t.Errorf("%d duplicates", sf.dup)
		}
		if _, err := old.Write([]byte("x")); err == nil {
			t.Error("the old TUN is still open")
		}
		old.Close()
	}
	o := a.stats()
	waitFor(t, soon, "not fast after the swaps", func() bool { return a.stats().RxFastPkts > o.RxFastPkts+50 })
	if n := countFDs(t); n > fds+4 {
		t.Errorf("%d fds, %d before", n, fds)
	}
}

// TestE2ESwapDisable ends the fast path at a random moment while the TUN is being
// replaced. The engine must go on, with the last TUN (I19).
func TestE2ESwapDisable(t *testing.T) {
	rounds := 30
	if testing.Short() {
		rounds = 5
	}
	for i := range rounds {
		a, b, m := newMultiPair(t)
		in := newFlow(b, a, unix.IPPROTO_UDP, 2000)
		newSink(a.app)
		in.establish(t)
		stop := in.stream(t, 200, 500)
		defer stop()
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			time.Sleep(time.Duration(rand.Int64N(int64(20 * time.Millisecond))))
			if injectPanic != nil && i%2 == 1 {
				injectPanic(a.core)
			} else {
				a.core.Disable("test")
			}
		}()
		var olds []*os.File
		var s *sink
		for range 10 {
			olds = append(olds, a.app)
			a.app = a.swapTUN(t, m)
			s = newSink(a.app)
			time.Sleep(time.Duration(rand.Int64N(int64(4 * time.Millisecond))))
		}
		// The last TUN keeps its one reader: a second one on the same file gets next to
		// nothing, because the first takes the read lock again before the other wakes up.
		<-ended
		_, before := s.of(in)
		waitFor(t, 20*time.Second, "the last TUN gets nothing", func() bool { _, n := s.of(in); return n > before+50 })
		sinkB := newSink(b.app)
		out := newFlow(a, b, unix.IPPROTO_UDP, 3000)
		waitFor(t, 20*time.Second, "nothing comes from the last TUN", func() bool {
			out.send(t, 100)
			time.Sleep(5 * time.Millisecond)
			_, n := sinkB.of(out)
			return n > 0
		})
		stop()
		// Our ends stay open until here. If one was closed before multiTUN has asked
		// the device to stop, Read would report EOF, which ends the engine. A real TUN
		// has no such end.
		for _, old := range olds {
			waitFor(t, soon, "an old TUN is still open", func() bool {
				_, err := old.Write([]byte("x"))
				return err != nil
			})
			old.Close()
		}
		select {
		case <-a.eng.Done():
			t.Fatal("the engine closed itself")
		default:
		}
		a.eng.Close()
		b.eng.Close()
	}
}
