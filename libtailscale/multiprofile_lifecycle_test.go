// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
//go:build ts_android_multi_profile

package libtailscale

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tailscale/wireguard-go/tun"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnlocal"
	"tailscale.com/net/dns"
	"tailscale.com/tsnet"
	"tailscale.com/util/dnsname"
	"tailscale.com/wgengine/router"
)

// fakeNet stands in for a composed ProfileNetwork. It records whether it was
// closed and can block or fail Connect.
type fakeNet struct {
	closed    atomic.Bool
	connect   chan error // Connect returns the next value sent, if non-nil
	routes    []netip.Prefix
	routeErr  error
	closeGate <-chan struct{}
	closeErr  error
	status    *tsnet.ProfileNetworkStatus
}

func (n *fakeNet) Status() (tsnet.ProfileNetworkStatus, error) {
	if n.status != nil {
		return *n.status, nil
	}
	return tsnet.ProfileNetworkStatus{}, errors.New("fake")
}

func TestStatusPreservesQuarantine(t *testing.T) {
	h := newLifecycleHarness(t)
	lb, profiles := syntheticBackend(t)
	h.m.b.backend = lb
	st := &tsnet.ProfileNetworkStatus{Profiles: []tsnet.ProfileNetworkMember{
		{Profile: profiles["home"], State: ipn.Running},
		{Profile: profiles["work"], State: ipn.Running, Error: "exit nodes are unsupported"},
	}}
	h.m.network = &fakeNet{status: st}
	h.m.profileErr["work"] = "previous action failed"
	check := func(want string, quarantined bool) {
		t.Helper()
		s := h.m.statusLocked()
		for _, p := range s.Profiles {
			if p.Profile.ID == "work" {
				if p.Error != want || p.Quarantined != quarantined {
					t.Fatalf("work status = %+v", p)
				}
				return
			}
		}
		t.Fatal("work profile missing")
	}
	check("exit nodes are unsupported", true)
	st.Profiles[1].Error = ""
	check("previous action failed", false)
}

func TestStatusDoesNotWaitForDocumentProvider(t *testing.T) {
	h := newLifecycleHarness(t)
	entered, release := make(chan struct{}), make(chan struct{})
	h.m.checkFolder = func() bool { close(entered); <-release; return false }
	defer close(release)
	finished := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		h.m.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		finished <- w.Code
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("folder check not started")
	}
	select {
	case code := <-finished:
		if code != 200 {
			t.Fatalf("status: %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("status waited for document provider")
	}
}
func (n *fakeNet) VPNRoutes() ([]netip.Prefix, error)                   { return n.routes, n.routeErr }
func (n *fakeNet) VPNSearchDomains() []dnsname.FQDN                     { return nil }
func (n *fakeNet) VPNDNSStats() tsnet.VPNDNSStats                       { return tsnet.VPNDNSStats{} }
func (n *fakeNet) Onboarding() []tsnet.ProfileOnboardingState           { return nil }
func (n *fakeNet) OnboardingFor(ipn.ProfileID) *tsnet.ProfileOnboarding { return nil }
func (n *fakeNet) BeginLogin(string) (*tsnet.ProfileOnboarding, error) {
	return nil, errors.New("fake")
}
func (n *fakeNet) DismissOnboarding(ipn.ProfileID)  {}
func (n *fakeNet) SetPreferred(ipn.ProfileID) error { return nil }
func (n *fakeNet) Disconnect(ipn.ProfileID) error   { return nil }
func (n *fakeNet) Rebind() bool                     { return true }
func (n *fakeNet) NotifyNetworkChange() bool        { return true }
func (n *fakeNet) Close() error {
	if n.closeGate != nil {
		<-n.closeGate
	}
	n.closed.Store(true)
	return n.closeErr
}
func (n *fakeNet) Connect(ctx context.Context, id ipn.ProfileID) error {
	if n.connect == nil {
		return nil
	}
	return <-n.connect
}

// fakeGateway serves until closed, like the real gateway after its device
// stops delivering packets.
type fakeGateway struct {
	once   sync.Once
	done   chan struct{}
	closed atomic.Int32
}

func newFakeGateway() *fakeGateway { return &fakeGateway{done: make(chan struct{})} }
func (g *fakeGateway) Serve(tun.Device) error {
	<-g.done
	return errors.New("VPN gateway closed")
}
func (g *fakeGateway) Close()                         { g.closed.Add(1); g.once.Do(func() { close(g.done) }) }
func (g *fakeGateway) Stats() tsnet.VPNGatewayStats   { return tsnet.VPNGatewayStats{} }
func (g *fakeGateway) SetDestinationDiagnostics(bool) {}

// profileFakeTUN reports writes with a configurable result.
type profileFakeTUN struct {
	tun.Device
	n   int
	err error
}

func (d *profileFakeTUN) Write(bufs [][]byte, _ int) (int, error) {
	if d.n < 0 {
		return len(bufs), d.err
	}
	return d.n, d.err
}

type lifecycleHarness struct {
	t        *testing.T
	m        *androidProfiles
	mu       sync.Mutex
	in       lifecycleInputs
	nets     []*fakeNet
	gateways []*fakeGateway
	// composeGate, if set, blocks compose until it receives the result.
	composeGate  chan error
	closeGate    <-chan struct{}
	composeCalls int
	composeCtx   context.Context
	settings     []*router.Config
}

// newLifecycleHarness returns a coordinator over a synthetic stopped primary
// with fake composition, gateway, VPN device and platform inputs.
func newLifecycleHarness(t *testing.T) *lifecycleHarness {
	lb, _ := syntheticBackend(t)
	h := &lifecycleHarness{t: t, in: lifecycleInputs{service: true, wantRunning: true, state: ipn.Running}}
	b := &backend{backend: lb, experimentalMode: true, appCtx: experimentContext{values: map[string]string{}}, devices: newTUNDevices()}
	t.Cleanup(func() {
		select {
		case <-b.devices.Done():
		default:
			b.devices.Close()
		}
	})
	b.vpnServiceUp.Store(true)
	b.tunReady.Store(true)
	b.settings = func(c *router.Config, _ *dns.OSConfig) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.settings = append(h.settings, c)
		return nil
	}
	m := newAndroidProfiles(b)
	m.dev = newGatewayDevice(&profileFakeTUN{n: -1}, make(chan struct{}))
	m.inputs = func() lifecycleInputs { h.mu.Lock(); defer h.mu.Unlock(); return h.in }
	m.compose = func(ctx, lifetime context.Context) (profileNet, error) {
		h.mu.Lock()
		gate := h.composeGate
		h.composeCalls++
		closeGate := h.closeGate
		h.composeCtx = ctx
		h.mu.Unlock()
		if gate != nil {
			if err := <-gate; err != nil {
				return nil, err
			}
		}
		n := &fakeNet{closeGate: closeGate, routes: []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10")}}
		h.mu.Lock()
		h.nets = append(h.nets, n)
		h.mu.Unlock()
		return n, nil
	}
	m.newGateway = func(profileNet) (vpnGateway, error) {
		g := newFakeGateway()
		h.mu.Lock()
		h.gateways = append(h.gateways, g)
		h.mu.Unlock()
		return g, nil
	}
	h.m = m
	return h
}

func (h *lifecycleHarness) set(f func(*lifecycleInputs)) {
	h.mu.Lock()
	f(&h.in)
	h.mu.Unlock()
}

// until ticks the coordinator until cond holds.
func (h *lifecycleHarness) until(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.m.tick()
		h.m.mu.Lock()
		ok := cond()
		h.m.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (h *lifecycleHarness) forwarding() {
	h.t.Helper()
	h.until("forwarding", func() bool { return h.m.network != nil && h.m.gateway != nil && h.m.vpnStateLocked().Ready })
}

func (h *lifecycleHarness) vpn() uiVPN {
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	return h.m.vpnStateLocked()
}

// Stopping the VPN service, revoking it (which also clears WantRunning) and
// turning Tailscale off must close the other tailnets' engines and gateway,
// keep their saved selection for the next start, and restore on reconnect.
// Transient primary states do not tear the composition down.
func TestLifecycleTeardownAndRestore(t *testing.T) {
	h := newLifecycleHarness(t)
	saved := ipnlocal.ProfileNetworkConfig{Primary: "home", Preferred: "work", Secondary: []ipn.ProfileID{"work"}}
	if err := h.m.b.backend.SaveProfileNetworkConfig(saved); err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct {
		name   string
		change func(*lifecycleInputs)
	}{
		{"VPN service stopped", func(in *lifecycleInputs) { in.service = false }},
		{"Tailscale turned off", func(in *lifecycleInputs) { in.wantRunning = false }},
		{"primary account not connected", func(in *lifecycleInputs) { in.state = ipn.NeedsLogin }},
	} {
		h.forwarding()
		n, g := h.nets[i], h.gateways[i]
		// A transient primary state keeps other tailnets connected.
		h.set(func(in *lifecycleInputs) { in.state = ipn.Starting })
		h.m.tick()
		if h.m.network != n || n.closed.Load() {
			t.Fatalf("%s: torn down on transient Starting state", c.name)
		}
		h.set(func(in *lifecycleInputs) { in.state = ipn.Running })
		h.set(c.change)
		h.until(c.name+" teardown", func() bool { return h.m.network == nil && h.m.closing == 0 })
		if !n.closed.Load() || g.closed.Load() != 1 {
			t.Fatalf("%s: network closed %v, gateway closes %d", c.name, n.closed.Load(), g.closed.Load())
		}
		if v := h.vpn(); v.Ready || v.State == "forwarding" || h.m.stopReason != c.name {
			t.Fatalf("%s: VPN %+v reason %q", c.name, v, h.m.stopReason)
		}
		// Nothing restores while the condition persists.
		for range 3 {
			h.m.tick()
		}
		if len(h.nets) != i+1 {
			t.Fatalf("%s: restored while stopped", c.name)
		}
		got, err := h.m.b.backend.ProfileNetworkConfig()
		if err != nil || got.Preferred != "work" || len(got.Secondary) != 1 {
			t.Fatalf("%s: saved selection changed: %+v %v", c.name, got, err)
		}
		h.set(func(in *lifecycleInputs) { *in = lifecycleInputs{service: true, wantRunning: true, state: ipn.Running} })
	}
	h.forwarding()
	if len(h.nets) != 4 {
		t.Fatalf("compositions %d, want 4", len(h.nets))
	}
}

// A restore that finishes after the VPN stopped must not publish its
// composition, and teardown cancels its context.
func TestLifecycleLateRestoreNotPublished(t *testing.T) {
	h := newLifecycleHarness(t)
	h.composeGate = make(chan error)
	var ctx context.Context
	h.until("restoring", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		ctx = h.composeCtx
		return ctx != nil
	})
	h.set(func(in *lifecycleInputs) { in.service = false })
	h.m.tick()
	if ctx.Err() == nil {
		t.Fatal("teardown did not cancel the restore")
	}
	h.composeGate <- nil // the restore completes anyway
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.mu.Lock()
		published := len(h.nets) == 1
		h.mu.Unlock()
		if published && h.nets[0].closed.Load() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("late composition was not closed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if h.m.network != nil || h.m.gateway != nil {
		t.Fatal("late composition published after stop")
	}
}

// A Connect that returns after teardown must not publish its result into
// the next composition.
func TestLifecycleLateConnectDiscarded(t *testing.T) {
	h := newLifecycleHarness(t)
	h.forwarding()
	n := h.nets[0]
	n.connect = make(chan error)
	w := httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=connect&profile=work", nil))
	if w.Code != 202 {
		t.Fatalf("connect: %d %s", w.Code, w.Body)
	}
	h.set(func(in *lifecycleInputs) { in.service = false })
	h.until("teardown", func() bool { return h.m.network == nil })
	n.connect <- errors.New("dial tcp 100.64.0.9:443: connection refused")
	time.Sleep(50 * time.Millisecond)
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if len(h.m.busy) != 0 || len(h.m.profileErr) != 0 {
		t.Fatalf("stale connect published busy=%v err=%v", h.m.busy, h.m.profileErr)
	}
}

// A restore that fails backs off instead of retrying every tick, reports a
// blocked VPN, and the failing attachment can be removed from the saved
// selection without a composition. The account itself stays saved.
func TestLifecycleFailedRestoreRemoveSaved(t *testing.T) {
	h := newLifecycleHarness(t)
	if err := h.m.b.backend.SaveProfileNetworkConfig(ipnlocal.ProfileNetworkConfig{Primary: "home", Preferred: "work", Secondary: []ipn.ProfileID{"work"}}); err != nil {
		t.Fatal(err)
	}
	h.composeGate = make(chan error, 1)
	h.composeGate <- errors.New(`profile "work": key expired for alice@example.com via https://login.example.com/a/b`)
	h.until("restore failure", func() bool { return h.m.networkErr != "" })
	v := h.vpn()
	if v.State != "stopped" || !v.CanRetry || strings.Contains(v.Cause, "alice") || strings.Contains(v.Cause, "https") {
		t.Fatalf("VPN %+v", v)
	}
	for range 5 {
		h.m.tick()
	}
	h.m.mu.Lock()
	restoring := h.m.restoring
	h.m.mu.Unlock()
	if restoring {
		t.Fatal("failed restore retried without backoff")
	}
	w := httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if !strings.Contains(w.Body.String(), `"savedSelection":true`) {
		t.Fatalf("status does not mark the saved attachment: %s", w.Body)
	}
	w = httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=remove-saved&profile=work", nil))
	if w.Code != 200 {
		t.Fatalf("remove-saved: %d %s", w.Code, w.Body)
	}
	saved, err := h.m.b.backend.ProfileNetworkConfig()
	if err != nil || len(saved.Secondary) != 0 || saved.Preferred != "home" {
		t.Fatalf("saved %+v %v", saved, err)
	}
	found := false
	for _, p := range h.m.b.backend.ListProfiles() {
		found = found || p.ID() == "work"
	}
	if !found {
		t.Fatal("account deleted")
	}
	h.composeGate = nil
	h.forwarding()
	w = httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=remove-saved&profile=work", nil))
	if w.Code != 409 {
		t.Fatalf("remove-saved while composed: %d", w.Code)
	}
}

// Switching primary does not restore or overwrite the original primary's
// selection. Each primary can independently save its own selection.
func TestPrimarySelectionScopedToAccount(t *testing.T) {
	lb, _ := syntheticBackend(t)
	if err := lb.SaveProfileNetworkConfig(ipnlocal.ProfileNetworkConfig{Primary: "home", Preferred: "work", Secondary: []ipn.ProfileID{"work"}}); err != nil {
		t.Fatal(err)
	}
	// The user switches the primary account with the mode on.
	if err := lb.SwitchProfile("work"); err != nil {
		t.Fatal(err)
	}
	m := newAndroidProfiles(&backend{backend: lb})
	if _, err := m.composeApp(context.Background(), context.Background()); err == nil {
		t.Fatal("fixture has no netstack")
	}
	saved, err := lb.ProfileNetworkConfig()
	if err != nil || saved.Primary != "" || saved.Preferred != "" || len(saved.Secondary) != 0 {
		t.Fatalf("saved %+v %v", saved, err)
	}
	if err := lb.SaveProfileNetworkConfig(ipnlocal.ProfileNetworkConfig{Primary: "work", Preferred: "work"}); err != nil {
		t.Fatal(err)
	}
	if err := lb.SwitchProfile("home"); err != nil {
		t.Fatal(err)
	}
	saved, err = lb.ProfileNetworkConfig()
	if err != nil || saved.Primary != "home" || saved.Preferred != "work" || len(saved.Secondary) != 1 || saved.Secondary[0] != "work" {
		t.Fatalf("original selection lost: %+v %v", saved, err)
	}
}

// Forwarding means the service holds an interface with the applied config
// and packets are accepted. Each missing part reports a distinct state.
func TestReadinessStates(t *testing.T) {
	h := newLifecycleHarness(t)
	h.forwarding()
	b := h.m.b

	b.tunReady.Store(false)
	msg := "VpnService.Builder.establish: permission revoked"
	b.tunErr.Store(&msg)
	if v := h.vpn(); v.State != "degraded" || v.Ready || !v.CanRetry || v.Cause == "" {
		t.Fatalf("interface not ready: %+v", v)
	}
	b.tunReady.Store(true)

	// A config applied with no VPN service is not installed.
	b.settings = func(*router.Config, *dns.OSConfig) error { return errVPNServiceAbsent }
	h.m.mu.Lock()
	h.m.appliedOK = false
	h.m.mu.Unlock()
	h.m.tick()
	if v := h.vpn(); v.State != "degraded" || v.Applied || v.Ready {
		t.Fatalf("service absent apply: %+v", v)
	}
	b.settings = func(*router.Config, *dns.OSConfig) error { return errors.New("establish failed") }
	h.m.tick()
	if v := h.vpn(); v.State != "degraded" || v.Cause != "establish failed" {
		t.Fatalf("apply failure: %+v", v)
	}
	b.settings = func(*router.Config, *dns.OSConfig) error { return nil }
	h.forwarding()

	// Writes the interface drops while down count as failures, not packets.
	dev := &profileFakeTUN{n: 0}
	now := time.Unix(100, 0)
	h.m.dev.Device = dev
	h.m.dev.now = func() time.Time { return now }
	for range 3 {
		if _, err := h.m.dev.Write([][]byte{{0x45}}, 0); !errors.Is(err, errVPNInterfaceDown) {
			t.Fatalf("down write: %v", err)
		}
	}
	h.m.dev.now = time.Now
	h.m.tick()
	if v := h.vpn(); v.State != "degraded" || v.Ready {
		t.Fatalf("stalled writes: %+v", v)
	}
	dev.n = -1
	if _, err := h.m.dev.Write([][]byte{{0x45}}, 0); err != nil {
		t.Fatal(err)
	}
	h.forwarding()
	if h.m.dev.written.Load() != 1 || h.m.dev.dropped.Load() != 3 {
		t.Fatalf("written %d dropped %d", h.m.dev.written.Load(), h.m.dev.dropped.Load())
	}

	// No VPN service: off, not forwarding, and other tailnets are stopped.
	b.vpnServiceUp.Store(false)
	h.set(func(in *lifecycleInputs) { in.service = false })
	h.until("teardown", func() bool { return h.m.network == nil })
	if v := h.vpn(); v.State != "off" || v.Service || v.Ready {
		t.Fatalf("no service: %+v", v)
	}
}

// The real multiTUN reports a dropped packet as a successful zero-packet
// write while down; the gateway's view turns that into an error.
func TestGatewayDeviceDownMultiTUN(t *testing.T) {
	d := newTUNDevices()
	defer d.Close()
	if n, err := d.Write([][]byte{{0x45}}, 0); n != 0 || err != nil {
		t.Fatalf("multiTUN down write: %d %v (test premise changed)", n, err)
	}
	g := newGatewayDevice(d, d.Done())
	if _, err := g.Write([][]byte{{0x45}}, 0); !errors.Is(err, errVPNInterfaceDown) {
		t.Fatalf("gateway write: %v", err)
	}
	if g.written.Load() != 0 || g.dropped.Load() != 1 {
		t.Fatal("dropped packet counted as written")
	}
}

func TestMultiTUNDoneTracksPermanentClose(t *testing.T) {
	d := newTUNDevices()
	defer d.Close()
	checkOpen := func() {
		t.Helper()
		select {
		case <-d.Done():
			t.Fatal("replacement or Shutdown permanently closed multiTUN")
		default:
		}
	}
	checkOpen()
	d.add(newFakeTUN("first", 1280))
	d.add(newFakeTUN("replacement", 1280))
	checkOpen()
	d.Shutdown()
	checkOpen()
	d.Close()
	select {
	case <-d.Done():
	default:
		t.Fatal("Close did not close Done")
	}
}

func TestGatewayDeviceCountsPacketsWithByteResult(t *testing.T) {
	d := newGatewayDevice(&profileFakeTUN{n: 64}, make(chan struct{}))
	if n, err := d.Write([][]byte{make([]byte, 64)}, 0); n != 64 || err != nil {
		t.Fatalf("native byte result changed: %d %v", n, err)
	}
	if d.written.Load() != 1 || d.dropped.Load() != 0 {
		t.Fatalf("packet count: written=%d dropped=%d", d.written.Load(), d.dropped.Load())
	}
}

// Retry refuses causes only the user can fix and otherwise resends the VPN
// configuration, so Android re-establishes a missing interface.
func TestRetry(t *testing.T) {
	h := newLifecycleHarness(t)
	h.forwarding()
	n := len(h.settings)
	h.m.b.vpnServiceUp.Store(false)
	w := httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=retry-vpn", nil))
	if w.Code != 409 {
		t.Fatalf("retry without service: %d", w.Code)
	}
	h.m.b.vpnServiceUp.Store(true)
	w = httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=retry-vpn", nil))
	h.m.tick()
	if w.Code != 200 || len(h.settings) != n+1 {
		t.Fatalf("retry: %d, settings %d -> %d", w.Code, n, len(h.settings))
	}
	h.m.b.devices.Close()
	w = httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=retry-vpn", nil))
	if w.Code != 409 || !strings.Contains(w.Body.String(), "restart") {
		t.Fatalf("retry on closed device: %d %s", w.Code, w.Body)
	}
}

// Diagnostics never persist account names, URLs, addresses or DNS names.
func TestDiagnosticsScrubbed(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, diagLegacyFile)
	os.WriteFile(legacy, []byte(`{"at":"2026-01-01T00:00:00Z","profile":"alice@example.com"}`+"\n"), 0o600)
	l := newDiagLog(dir)
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatal("legacy event file kept")
	}
	l.error("login", "ab12", "Login failed", errors.New(`Post "https://controlplane.example.com/machine/register?x=1": dial tcp 192.0.2.4:443 alice@example.com [fd7a:115c:a1e0::1]:53 host.tail1234.ts.net`))
	b, _ := os.ReadFile(filepath.Join(dir, diagFileName))
	for _, bad := range []string{"https", "example.com", "alice", "192.0.2.4", "fd7a", "ts.net", "tail1234"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("persisted %q: %s", bad, b)
		}
	}
	if got := sanitizeCause(context.DeadlineExceeded); got != "timed out" {
		t.Errorf("typed cause %q", got)
	}
}

// The export identifies profiles by ID, and includes in-memory failed
// destinations only when both requested and enabled.
func TestExportPseudonymous(t *testing.T) {
	h := newLifecycleHarness(t)
	h.forwarding()
	w := httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("GET", "/?view=export&includeDestinations=true", nil))
	out := w.Body.String()
	if strings.Contains(out, "@example.test") || !strings.Contains(out, "home role=primary") {
		t.Fatalf("export names accounts:\n%s", out)
	}
	if strings.Contains(out, "WARNING") {
		t.Fatal("destinations included while diagnostics are off")
	}
}

// Rotation failure must not let the event file grow past its bound.
func TestDiagLogBoundedWhenRotationFails(t *testing.T) {
	dir := t.TempDir()
	l := newDiagLog(dir)
	l.rename = func(string, string) error { return errors.New("rename failed") }
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }
	for i := range diagMaxEvents * 3 {
		now = now.Add(2 * diagCoalesce)
		l.info("network", "", strings.Repeat("x", 600)+string(rune('a'+i%26)))
	}
	fi, err := os.Stat(filepath.Join(dir, diagFileName))
	if err != nil || fi.Size() > diagMaxFileSize {
		t.Fatalf("event file %v %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(dir, diagFileName+".1")); !os.IsNotExist(err) {
		t.Fatal("unexpected rotated file")
	}
}

// Turning the mode off clears the diagnostic history.
func TestModeOffClearsHistory(t *testing.T) {
	c := experimentContext{values: map[string]string{}}
	m := &androidProfiles{b: &backend{appCtx: c}, diag: newDiagLog(t.TempDir())}
	m.diag.warn("profile", "ab12", "State NeedsLogin", nil)
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=enable&enabled=false", nil))
	if ev := m.diag.recent(10); w.Code != 200 || len(ev) != 1 || ev[0].Kind != "mode" {
		t.Fatalf("events after mode off: %+v", ev)
	}
}

// A rapid service restart must wait for canceled construction and its stale
// result's cleanup. Otherwise a second constructor races the same profile leases
// and enters restore backoff despite a healthy VPN.
func TestLifecycleRapidRestartWaitsForCanceledRestore(t *testing.T) {
	h := newLifecycleHarness(t)
	h.composeGate = make(chan error, 1)
	closeGate := make(chan struct{})
	h.closeGate = closeGate
	h.until("first restore", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.composeCalls == 1 })
	h.set(func(in *lifecycleInputs) { in.service = false })
	h.m.tick()
	h.set(func(in *lifecycleInputs) { in.service = true })
	for range 3 {
		h.m.tick()
	}
	h.mu.Lock()
	calls := h.composeCalls
	h.mu.Unlock()
	if calls != 1 {
		t.Fatal("new restore raced canceled constructor")
	}
	h.composeGate <- nil
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.mu.Lock()
		returned := len(h.nets) == 1
		h.mu.Unlock()
		if returned {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("old restore did not return")
		}
		time.Sleep(time.Millisecond)
	}
	for range 3 {
		h.m.tick()
	}
	h.mu.Lock()
	calls = h.composeCalls
	h.mu.Unlock()
	if calls != 1 {
		t.Fatal("new restore raced stale result cleanup")
	}
	h.mu.Lock()
	h.composeGate = nil
	h.closeGate = nil
	h.mu.Unlock()
	close(closeGate)
	h.forwarding()
	h.mu.Lock()
	calls = h.composeCalls
	h.mu.Unlock()
	if calls != 2 {
		t.Fatalf("restoration attempts: %d", calls)
	}
	h.m.mu.Lock()
	defer h.m.mu.Unlock()
	if h.m.restoreFailures != 0 || !h.m.nextRestore.IsZero() {
		t.Fatal("rapid restart entered unnecessary backoff")
	}
}
