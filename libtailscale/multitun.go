// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package libtailscale

import (
	"log"
	"os"
	"runtime/debug"
	"sync"

	"github.com/tailscale/wireguard-go/tun"
)

const defaultMTU = 1280 // minimalMTU from wgengine/userspace.go

// multiTUN implements a [tun.Device] whose underlying device can be replaced at
// runtime. Android VPN descriptors have immutable routes and DNS settings,
// while wgengine.NewUserspaceEngine expects a single static [tun.Device].
type multiTUN struct {
	events chan tun.Event
	done   chan struct{} // closed only by permanent Close, never replacement/Shutdown

	// lifeMu serializes add, Shutdown, and Close so only one device
	// transition runs at a time. Never acquired by I/O methods.
	lifeMu    sync.Mutex
	closedErr error

	mu      sync.Mutex
	cur     *tunDevice
	changed chan struct{} // closed and replaced whenever cur or closed changes
	closed  bool
}

// tunDevice wraps a single underlying tun.Device and tracks in-flight operations.
type tunDevice struct {
	dev  tun.Device
	stop chan struct{}
	wg   sync.WaitGroup
}

func newTUNDevices() *multiTUN {
	return &multiTUN{
		events:  make(chan tun.Event),
		done:    make(chan struct{}),
		changed: make(chan struct{}),
	}
}

func (d *multiTUN) notifyLocked() {
	close(d.changed)
	d.changed = make(chan struct{})
}

func (d *multiTUN) acquire() (cur *tunDevice, changed <-chan struct{}, closed bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, nil, true
	}
	if d.cur != nil {
		d.cur.wg.Add(1)
	}
	return d.cur, d.changed, false
}

func (dev *tunDevice) shutdown() error {
	if dev == nil {
		return nil
	}
	// Signal stop before closing dev.dev so unblocked Read/Write calls observe
	// dev.stop as closed. Android's VpnService.Builder.establish does not
	// unblock pending reads on a replaced descriptor, so dev.dev must be closed
	// explicitly.
	close(dev.stop)
	err := dev.dev.Close()
	dev.wg.Wait()
	return err
}

func (d *multiTUN) pumpEvents(dev *tunDevice) {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("panic in multiTUN.pumpEvents %s: %s", p, debug.Stack())
			panic(p)
		}
	}()

	events := dev.dev.Events()
	for {
		select {
		case e, ok := <-events:
			if !ok {
				return
			}
			select {
			case d.events <- e:
			case <-dev.stop:
				return
			}
		case <-dev.stop:
			return
		}
	}
}

func (d *multiTUN) add(dev tun.Device) {
	d.lifeMu.Lock()
	defer d.lifeMu.Unlock()

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		dev.Close()
		return
	}
	old := d.cur
	wrap := &tunDevice{
		dev:  dev,
		stop: make(chan struct{}),
	}
	wrap.wg.Go(func() { d.pumpEvents(wrap) })
	d.cur = wrap
	d.notifyLocked()
	d.mu.Unlock()

	old.shutdown()
}

func (d *multiTUN) File() *os.File {
	// The underlying TUN descriptor changes across Android VPN reconfigurations.
	panic("not available on Android")
}

func (d *multiTUN) Read(slab []byte, packets []tun.ReadPacket) (int, error) {
	for {
		cur, changed, closed := d.acquire()
		if closed {
			return 0, os.ErrClosed
		}
		if cur == nil {
			<-changed
			continue
		}

		n, err := cur.dev.Read(slab, packets)
		cur.wg.Done()
		if err != nil {
			select {
			case <-cur.stop:
				// The underlying device was replaced or shut down;
				// retry on the next device or return os.ErrClosed.
				continue
			default:
			}
		}
		return n, err
	}
}

// Write writes packets to the active underlying device. When no underlying
// device is active, packets are dropped immediately rather than blocking so
// wireguard-go peer removal (which waits for RoutineSequentialReceiver) cannot
// deadlock while disconnected. See tailscale/tailscale#18679.
func (d *multiTUN) Write(data [][]byte, offset int) (int, error) {
	for {
		cur, _, closed := d.acquire()
		if closed {
			return 0, os.ErrClosed
		}
		if cur == nil {
			return 0, nil
		}

		n, err := cur.dev.Write(data, offset)
		cur.wg.Done()
		if err != nil {
			select {
			case <-cur.stop:
				if n == 0 {
					continue
				}
				return n, nil
			default:
			}
		}
		return n, err
	}
}

func (d *multiTUN) MTU() (int, error) {
	for {
		cur, _, closed := d.acquire()
		if closed {
			return 0, os.ErrClosed
		}
		if cur == nil {
			return defaultMTU, nil
		}

		mtu, err := cur.dev.MTU()
		cur.wg.Done()
		if err != nil {
			select {
			case <-cur.stop:
				continue
			default:
			}
		}
		return mtu, err
	}
}

func (d *multiTUN) Name() (string, error) {
	for {
		cur, _, closed := d.acquire()
		if closed {
			return "", os.ErrClosed
		}
		if cur == nil {
			return "", nil
		}

		name, err := cur.dev.Name()
		cur.wg.Done()
		if err != nil {
			select {
			case <-cur.stop:
				continue
			default:
			}
		}
		return name, err
	}
}

func (d *multiTUN) Events() <-chan tun.Event {
	return d.events
}

func (d *multiTUN) Shutdown() {
	d.lifeMu.Lock()
	defer d.lifeMu.Unlock()

	d.mu.Lock()
	old := d.cur
	d.cur = nil
	if old != nil {
		d.notifyLocked()
	}
	d.mu.Unlock()

	old.shutdown()
}

func (d *multiTUN) Close() error {
	d.lifeMu.Lock()
	defer d.lifeMu.Unlock()

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return d.closedErr
	}
	d.closed = true
	close(d.done)
	old := d.cur
	d.cur = nil
	d.notifyLocked()
	d.mu.Unlock()

	d.closedErr = old.shutdown()
	close(d.events)
	return d.closedErr
}

// Done is closed when the multiTUN is permanently closed. Errors from a
// replaced underlying device do not close it.
func (d *multiTUN) Done() <-chan struct{} {
	return d.done
}

func (d *multiTUN) BatchSize() int {
	// TODO(raggi): currently Android disallows the necessary ioctls to enable
	// batching. File a bug.
	return 1
}
