// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package libtailscale

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/tailscale/wireguard-go/tun"
)

type fakeTUN struct {
	name string
	mtu  int

	readCh  chan []byte
	writeCh chan []byte
	events  chan tun.Event

	closeOnce  sync.Once
	closed     chan struct{}
	closeCount atomic.Int32
	closeErr   error

	blockWrite bool
	blockMeta  bool // block MTU/Name until Close (simulating race with NativeTun.Close)
}

func newFakeTUN(name string, mtu int) *fakeTUN {
	return &fakeTUN{
		name:    name,
		mtu:     mtu,
		readCh:  make(chan []byte, 16),
		writeCh: make(chan []byte, 16),
		events:  make(chan tun.Event, 16),
		closed:  make(chan struct{}),
	}
}

func (f *fakeTUN) isClosed() bool {
	select {
	case <-f.closed:
		return true
	default:
		return false
	}
}

func (f *fakeTUN) File() *os.File { return nil }

func (f *fakeTUN) Read(slab []byte, packets []tun.ReadPacket) (int, error) {
	select {
	case <-f.closed:
		return 0, os.ErrClosed
	case pkt := <-f.readCh:
		n := copy(slab, pkt)
		packets[0] = tun.ReadPacket{Offset: 0, Size: n}
		return 1, nil
	}
}

func (f *fakeTUN) Write(bufs [][]byte, offset int) (int, error) {
	if f.blockWrite {
		<-f.closed
		return 0, os.ErrClosed
	}
	for _, b := range bufs {
		cp := append([]byte(nil), b[offset:]...)
		select {
		case <-f.closed:
			return 0, os.ErrClosed
		case f.writeCh <- cp:
		}
	}
	return len(bufs), nil
}

func (f *fakeTUN) MTU() (int, error) {
	if f.blockMeta {
		<-f.closed
	}
	if f.isClosed() {
		return 0, os.ErrClosed
	}
	return f.mtu, nil
}

func (f *fakeTUN) Name() (string, error) {
	if f.blockMeta {
		<-f.closed
	}
	if f.isClosed() {
		return "", os.ErrClosed
	}
	return f.name, nil
}

func (f *fakeTUN) Events() <-chan tun.Event { return f.events }

func (f *fakeTUN) Close() error {
	f.closeCount.Add(1)
	f.closeOnce.Do(func() {
		close(f.closed)
		close(f.events)
	})
	return f.closeErr
}

func (f *fakeTUN) BatchSize() int { return 1 }

// TestMultiTUNAddThenShutdown reproduces the panic from tailscale/tailscale#23120:
// adding a replacement device while the previous device was still in the list,
// followed by Shutdown, previously panicked with "close of closed channel".
func TestMultiTUNAddThenShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTUNDevices()
		defer m.Close()

		d1 := newFakeTUN("tun1", 1280)
		d2 := newFakeTUN("tun2", 1400)

		m.add(d1)
		m.add(d2)
		m.Shutdown()

		if got := d1.closeCount.Load(); got != 1 {
			t.Fatalf("d1 close count = %d, want 1", got)
		}
		if got := d2.closeCount.Load(); got != 1 {
			t.Fatalf("d2 close count = %d, want 1", got)
		}
	})
}

func TestMultiTUNShutdownWithoutActiveReaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTUNDevices()
		defer m.Close()

		// Shutdown with no devices should be a no-op.
		m.Shutdown()

		d1 := newFakeTUN("tun1", 1280)
		m.add(d1)
		m.Shutdown()

		if got := d1.closeCount.Load(); got != 1 {
			t.Fatalf("d1 close count = %d, want 1", got)
		}

		// Second Shutdown with no active devices should also succeed.
		m.Shutdown()
	})
}

func TestMultiTUNHandoverReadWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTUNDevices()
		defer m.Close()

		d1 := newFakeTUN("tun1", 1280)
		m.add(d1)

		// Verify MTU and Name reflect d1.
		if mtu, err := m.MTU(); err != nil || mtu != 1280 {
			t.Fatalf("MTU() = (%d, %v), want (1280, nil)", mtu, err)
		}
		if name, err := m.Name(); err != nil || name != "tun1" {
			t.Fatalf("Name() = (%q, %v), want (%q, nil)", name, err, "tun1")
		}

		// Verify Write delivers to d1.
		if n, err := m.Write([][]byte{[]byte("hello1")}, 0); err != nil || n != 1 {
			t.Fatalf("Write(d1) = (%d, %v), want (1, nil)", n, err)
		}
		if got := string(<-d1.writeCh); got != "hello1" {
			t.Fatalf("d1 wrote %q, want %q", got, "hello1")
		}

		// Start a Read and wait until it is durably blocked in d1.Read.
		type readRes struct {
			n    int
			data string
			err  error
		}
		readDone := make(chan readRes, 1)
		go func() {
			slab := make([]byte, 128)
			pkts := make([]tun.ReadPacket, 1)
			n, err := m.Read(slab, pkts)
			var s string
			if n > 0 {
				s = string(slab[pkts[0].Offset : pkts[0].Offset+pkts[0].Size])
			}
			readDone <- readRes{n, s, err}
		}()
		synctest.Wait()

		// Replace d1 with d2 while Read is blocked in d1.
		d2 := newFakeTUN("tun2", 1420)
		m.add(d2)
		synctest.Wait()

		if got := d1.closeCount.Load(); got != 1 {
			t.Fatalf("d1 close count = %d, want 1", got)
		}

		// MTU and Name should now reflect d2.
		if mtu, err := m.MTU(); err != nil || mtu != 1420 {
			t.Fatalf("MTU() = (%d, %v), want (1420, nil)", mtu, err)
		}
		if name, err := m.Name(); err != nil || name != "tun2" {
			t.Fatalf("Name() = (%q, %v), want (%q, nil)", name, err, "tun2")
		}

		// The in-flight Read seamlessly continues onto d2.
		d2.readCh <- []byte("pkt-from-d2")
		res := <-readDone
		if res.n != 1 || res.err != nil || res.data != "pkt-from-d2" {
			t.Fatalf("Read across handover = (%d, %q, %v), want (1, %q, nil)", res.n, res.data, res.err, "pkt-from-d2")
		}

		// Next Write should write to d2.
		if n, err := m.Write([][]byte{[]byte("hello2")}, 0); err != nil || n != 1 {
			t.Fatalf("Write(d2) = (%d, %v), want (1, nil)", n, err)
		}
		if got := string(<-d2.writeCh); got != "hello2" {
			t.Fatalf("d2 wrote %q, want %q", got, "hello2")
		}

		// After Shutdown, MTU falls back to defaultMTU and Name returns "".
		m.Shutdown()
		if mtu, err := m.MTU(); err != nil || mtu != defaultMTU {
			t.Fatalf("MTU() after Shutdown = (%d, %v), want (%d, nil)", mtu, err, defaultMTU)
		}
		if name, err := m.Name(); err != nil || name != "" {
			t.Fatalf("Name() after Shutdown = (%q, %v), want (\"\", nil)", name, err)
		}
	})
}

func TestMultiTUNMultipleRapidAdds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTUNDevices()
		defer m.Close()

		var devs []*fakeTUN
		for i := range 10 {
			d := newFakeTUN(fmt.Sprintf("tun%d", i), 1280+i)
			devs = append(devs, d)
			m.add(d)
		}
		m.Shutdown()

		for i, d := range devs {
			if got := d.closeCount.Load(); got != 1 {
				t.Errorf("dev[%d] close count = %d, want 1", i, got)
			}
		}
	})
}

func TestMultiTUNBlockedWriteDuringHandoverAndShutdown(t *testing.T) {
	t.Run("handover retries on new device", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := newTUNDevices()
			defer m.Close()

			d1 := newFakeTUN("tun1", 1280)
			d1.blockWrite = true
			m.add(d1)

			type writeRes struct {
				n   int
				err error
			}
			writeDone := make(chan writeRes, 1)
			go func() {
				n, err := m.Write([][]byte{[]byte("pkt")}, 0)
				writeDone <- writeRes{n, err}
			}()
			synctest.Wait()

			d2 := newFakeTUN("tun2", 1400)
			m.add(d2)

			res := <-writeDone
			if res.n != 1 || res.err != nil {
				t.Fatalf("Write across handover = (%d, %v), want (1, nil)", res.n, res.err)
			}
			if got := string(<-d2.writeCh); got != "pkt" {
				t.Fatalf("d2 wrote %q, want %q", got, "pkt")
			}
		})
	})

	t.Run("shutdown drops cleanly", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := newTUNDevices()
			defer m.Close()

			d1 := newFakeTUN("tun1", 1280)
			d1.blockWrite = true
			m.add(d1)

			type writeRes struct {
				n   int
				err error
			}
			writeDone := make(chan writeRes, 1)
			go func() {
				n, err := m.Write([][]byte{[]byte("pkt")}, 0)
				writeDone <- writeRes{n, err}
			}()
			synctest.Wait()

			m.Shutdown()

			res := <-writeDone
			if res.n != 0 || res.err != nil {
				t.Fatalf("blocked Write during Shutdown = (%d, %v), want (0, nil)", res.n, res.err)
			}
		})
	})
}

func TestMultiTUNMTUAndNameDuringTransitions(t *testing.T) {
	t.Run("handover", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := newTUNDevices()
			defer m.Close()

			d1 := newFakeTUN("tun1", 1280)
			d1.blockMeta = true
			m.add(d1)

			mtuDone := make(chan int, 1)
			nameDone := make(chan string, 1)
			go func() {
				mtu, err := m.MTU()
				if err != nil {
					t.Errorf("MTU() = %v", err)
				}
				mtuDone <- mtu
			}()
			go func() {
				name, err := m.Name()
				if err != nil {
					t.Errorf("Name() = %v", err)
				}
				nameDone <- name
			}()
			synctest.Wait()

			d2 := newFakeTUN("tun2", 1420)
			m.add(d2)

			if got := <-mtuDone; got != 1420 {
				t.Fatalf("MTU() across handover = %d, want 1420", got)
			}
			if got := <-nameDone; got != "tun2" {
				t.Fatalf("Name() across handover = %q, want %q", got, "tun2")
			}
		})
	})

	t.Run("shutdown", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := newTUNDevices()
			defer m.Close()

			d1 := newFakeTUN("tun1", 1280)
			d1.blockMeta = true
			m.add(d1)

			mtuDone := make(chan int, 1)
			nameDone := make(chan string, 1)
			go func() {
				mtu, err := m.MTU()
				if err != nil {
					t.Errorf("MTU() = %v", err)
				}
				mtuDone <- mtu
			}()
			go func() {
				name, err := m.Name()
				if err != nil {
					t.Errorf("Name() = %v", err)
				}
				nameDone <- name
			}()
			synctest.Wait()

			m.Shutdown()

			if got := <-mtuDone; got != defaultMTU {
				t.Fatalf("MTU() across Shutdown = %d, want %d", got, defaultMTU)
			}
			if got := <-nameDone; got != "" {
				t.Fatalf("Name() across Shutdown = %q, want \"\"", got)
			}
		})
	})

	t.Run("close", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := newTUNDevices()

			d1 := newFakeTUN("tun1", 1280)
			d1.blockMeta = true
			m.add(d1)

			mtuErr := make(chan error, 1)
			nameErr := make(chan error, 1)
			go func() {
				_, err := m.MTU()
				mtuErr <- err
			}()
			go func() {
				_, err := m.Name()
				nameErr <- err
			}()
			synctest.Wait()

			if err := m.Close(); err != nil {
				t.Fatalf("Close() = %v", err)
			}

			if err := <-mtuErr; !errors.Is(err, os.ErrClosed) {
				t.Fatalf("MTU() across Close = %v, want os.ErrClosed", err)
			}
			if err := <-nameErr; !errors.Is(err, os.ErrClosed) {
				t.Fatalf("Name() across Close = %v, want os.ErrClosed", err)
			}
		})
	})
}

// TestMultiTUNWriteDropsWhenNoDevice verifies the contract from
// tailscale/tailscale#18679: Write never blocks waiting for an underlying
// device (before the first add or after Shutdown), and drops packets with
// (0, nil) instead.
func TestMultiTUNWriteDropsWhenNoDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTUNDevices()
		defer m.Close()

		// Before any device is added: Write drops immediately without blocking.
		if n, err := m.Write([][]byte{[]byte("drop-initial")}, 0); err != nil || n != 0 {
			t.Fatalf("Write before add = (%d, %v), want (0, nil)", n, err)
		}

		// With an active device: Write delivers.
		d1 := newFakeTUN("tun1", 1280)
		m.add(d1)
		if n, err := m.Write([][]byte{[]byte("deliver")}, 0); err != nil || n != 1 {
			t.Fatalf("Write with active device = (%d, %v), want (1, nil)", n, err)
		}
		if got := string(<-d1.writeCh); got != "deliver" {
			t.Fatalf("d1 wrote %q, want %q", got, "deliver")
		}

		// After Shutdown: Write drops immediately without blocking.
		m.Shutdown()
		if n, err := m.Write([][]byte{[]byte("drop-after-shutdown")}, 0); err != nil || n != 0 {
			t.Fatalf("Write after Shutdown = (%d, %v), want (0, nil)", n, err)
		}
	})
}

// TestMultiTUNReadWaitsAcrossNoDevice verifies that Read blocks when no
// underlying device is active and resumes once a device is added or returns
// os.ErrClosed when Close is called.
func TestMultiTUNReadWaitsAcrossNoDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTUNDevices()

		readRes := make(chan string, 1)
		go func() {
			slab := make([]byte, 128)
			pkts := make([]tun.ReadPacket, 1)
			n, err := m.Read(slab, pkts)
			if err != nil || n != 1 {
				t.Errorf("Read = (%d, %v), want (1, nil)", n, err)
				return
			}
			readRes <- string(slab[pkts[0].Offset : pkts[0].Offset+pkts[0].Size])
		}()
		synctest.Wait()

		select {
		case got := <-readRes:
			t.Fatalf("Read returned %q before any device was added", got)
		default:
		}

		d1 := newFakeTUN("tun1", 1280)
		d1.readCh <- []byte("after-wait")
		m.add(d1)

		if got := <-readRes; got != "after-wait" {
			t.Fatalf("Read payload = %q, want %q", got, "after-wait")
		}

		// After Shutdown, Read parks again and unblocks on Close.
		m.Shutdown()
		readErr := make(chan error, 1)
		go func() {
			_, err := m.Read(make([]byte, 128), make([]tun.ReadPacket, 1))
			readErr <- err
		}()
		synctest.Wait()

		select {
		case err := <-readErr:
			t.Fatalf("Read returned %v while waiting after Shutdown", err)
		default:
		}

		if err := m.Close(); err != nil {
			t.Fatalf("Close() = %v", err)
		}
		if err := <-readErr; !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read after Close = %v, want os.ErrClosed", err)
		}
	})
}

func TestMultiTUNEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newTUNDevices()

		d1 := newFakeTUN("tun1", 1280)
		m.add(d1)
		d1.events <- tun.EventUp

		if ev := <-m.Events(); ev != tun.EventUp {
			t.Fatalf("event = %v, want EventUp", ev)
		}

		// Replace with d2 while nobody is reading m.Events() during handover:
		// shutting down d1 must not block even if d1 emits an event or closes its channel.
		d1.events <- tun.EventMTUUpdate
		synctest.Wait()

		d2 := newFakeTUN("tun2", 1400)
		m.add(d2)

		// Drain any queued event and verify d2 events flow.
		d2.events <- tun.EventDown
		for {
			ev, ok := <-m.Events()
			if !ok {
				t.Fatal("m.Events() closed unexpectedly")
			}
			if ev == tun.EventDown {
				break
			}
		}

		if err := m.Close(); err != nil {
			t.Fatalf("Close() = %v", err)
		}

		// m.Events() should be closed once Close() returns.
		if _, ok := <-m.Events(); ok {
			t.Fatal("received event after Close()")
		}
	})
}

func TestMultiTUNClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wantErr := errors.New("close boom")
		m := newTUNDevices()
		d1 := newFakeTUN("tun1", 1280)
		d1.closeErr = wantErr
		m.add(d1)

		// Park a Read on d1 before closing.
		readErr := make(chan error, 1)
		go func() {
			slab := make([]byte, 64)
			pkts := make([]tun.ReadPacket, 1)
			_, err := m.Read(slab, pkts)
			readErr <- err
		}()
		synctest.Wait()

		if err := m.Close(); !errors.Is(err, wantErr) {
			t.Fatalf("Close() = %v, want %v", err, wantErr)
		}
		// Second Close() must be idempotent and return the same error.
		if err := m.Close(); !errors.Is(err, wantErr) {
			t.Fatalf("second Close() = %v, want %v", err, wantErr)
		}

		if err := <-readErr; !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read during Close() = %v, want os.ErrClosed", err)
		}

		// Subsequent operations must not deadlock.
		if _, err := m.Read(make([]byte, 64), make([]tun.ReadPacket, 1)); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read after Close() = %v, want os.ErrClosed", err)
		}
		if _, err := m.Write([][]byte{[]byte("x")}, 0); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Write after Close() = %v, want os.ErrClosed", err)
		}
		if _, err := m.MTU(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("MTU after Close() = %v, want os.ErrClosed", err)
		}
		if _, err := m.Name(); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Name after Close() = %v, want os.ErrClosed", err)
		}
		m.Shutdown()

		// Adding a device after Close must close that device rather than leaking or deadlocking.
		d2 := newFakeTUN("tun2", 1280)
		m.add(d2)
		if got := d2.closeCount.Load(); got != 1 {
			t.Fatalf("d2 added after Close has close count = %d, want 1", got)
		}
	})
}

func TestMultiTUNStressConcurrent(t *testing.T) {
	m := newTUNDevices()

	var wg sync.WaitGroup
	// Continuous reader (like wireguard-go RoutineReadFromTUN).
	wg.Go(func() {
		slab := make([]byte, 128)
		pkts := make([]tun.ReadPacket, 1)
		for {
			_, err := m.Read(slab, pkts)
			if errors.Is(err, os.ErrClosed) {
				return
			}
			if err != nil {
				t.Errorf("unexpected Read error: %v", err)
				return
			}
		}
	})

	// Continuous writers.
	for range 3 {
		wg.Go(func() {
			pkt := [][]byte{[]byte("outbound")}
			for {
				_, err := m.Write(pkt, 0)
				if errors.Is(err, os.ErrClosed) {
					return
				}
				if err != nil {
					t.Errorf("unexpected Write error: %v", err)
					return
				}
			}
		})
	}

	// Continuous event consumer.
	wg.Go(func() {
		for range m.Events() {
		}
	})

	// Continuous MTU/Name callers.
	wg.Go(func() {
		for {
			if _, err := m.MTU(); errors.Is(err, os.ErrClosed) {
				return
			} else if err != nil {
				t.Errorf("unexpected MTU error: %v", err)
				return
			}
			if _, err := m.Name(); errors.Is(err, os.ErrClosed) {
				return
			} else if err != nil {
				t.Errorf("unexpected Name error: %v", err)
				return
			}
		}
	})

	var allDevs []*fakeTUN
	for i := range 50 {
		d := newFakeTUN(fmt.Sprintf("tun%d", i), 1280+i)
		allDevs = append(allDevs, d)
		m.add(d)
		select {
		case d.readCh <- []byte("in"):
		default:
		}
		select {
		case d.events <- tun.EventUp:
		default:
		}
		if i%5 == 0 {
			m.Shutdown()
		}
	}

	// Race Shutdown, add, and Close at the end.
	finalDev := newFakeTUN("tun-final", 1500)
	allDevs = append(allDevs, finalDev)
	var endWG sync.WaitGroup
	endWG.Go(func() { m.add(finalDev) })
	endWG.Go(func() { m.Shutdown() })
	endWG.Go(func() { _ = m.Close() })
	endWG.Wait()

	wg.Wait()

	for i, d := range allDevs {
		if got := d.closeCount.Load(); got < 1 {
			t.Errorf("dev[%d] (%s) was never closed", i, d.name)
		}
	}
}
