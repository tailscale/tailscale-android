// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
//go:build ts_android_multi_profile

package libtailscale

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tailscale/wireguard-go/tun"
	"tailscale.com/feature/taildrop"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnlocal"
	"tailscale.com/net/dns"
	"tailscale.com/net/tsdial"
	"tailscale.com/paths"
	"tailscale.com/tsnet"
	"tailscale.com/types/nettype"
	"tailscale.com/util/dnsname"
	"tailscale.com/version"
	"tailscale.com/wgengine/netstack"
	"tailscale.com/wgengine/router"
)

const multiProfilePref = "experimental-multi-profile"

func experimentalEnabled(app AppContext) bool {
	v, err := app.DecryptFromPref(multiProfilePref)
	return err == nil && v == "true"
}
func appEngineTUN(b *backend) tun.Device {
	if b.experimentalMode {
		return nil
	}
	return b.devices
}

const (
	// gatewayRestartLimit bounds automatic gateway restarts within
	// gatewayRestartWindow. Restarts happen only after Android establishes a
	// new VPN interface; beyond the limit, the user must retry explicitly.
	gatewayRestartLimit  = 5
	gatewayRestartWindow = 2 * time.Minute
	connectTimeout       = 30 * time.Second
	restoreTimeout       = 25 * time.Second
	// restoreBackoff bounds retries of a failed restore of other tailnets.
	restoreBackoffMin = 5 * time.Second
	restoreBackoffMax = 2 * time.Minute
	// writeStallLimit is how long the VPN interface may refuse every packet
	// before the VPN is reported as degraded.
	writeStallLimit = 5 * time.Second
)

// profileNet is the part of [tsnet.ProfileNetwork] the coordinator uses. It
// is an interface so lifecycle tests can substitute a fake composition.
type profileNet interface {
	Status() (tsnet.ProfileNetworkStatus, error)
	VPNRoutes() ([]netip.Prefix, error)
	VPNSearchDomains() []dnsname.FQDN
	VPNDNSStats() tsnet.VPNDNSStats
	Onboarding() []tsnet.ProfileOnboardingState
	OnboardingFor(ipn.ProfileID) *tsnet.ProfileOnboarding
	BeginLogin(controlURL string) (*tsnet.ProfileOnboarding, error)
	DismissOnboarding(ipn.ProfileID)
	SetPreferred(ipn.ProfileID) error
	Connect(context.Context, ipn.ProfileID) error
	Disconnect(ipn.ProfileID) error
	Rebind() bool
	NotifyNetworkChange() bool
	Close() error
}

// vpnGateway is the part of [tsnet.VPNGateway] the coordinator uses.
type vpnGateway interface {
	Serve(tun.Device) error
	Close()
	Stats() tsnet.VPNGatewayStats
	SetDestinationDiagnostics(bool)
}

// lifecycleInputs are the platform conditions that allow other tailnets to
// run. They are read without holding the coordinator's lock.
type lifecycleInputs struct {
	service     bool      // an Android VpnService is held
	wantRunning bool      // the primary's WantRunning preference
	state       ipn.State // the primary's backend state
}

// allowed reports whether other tailnets may stay connected, and why not.
// Stopping the VPN, revoking its permission or turning Tailscale off all end
// the composition; transient primary states such as Starting do not.
func (in lifecycleInputs) allowed() (bool, string) {
	switch {
	case !in.wantRunning:
		return false, "Tailscale turned off"
	case !in.service:
		return false, "VPN service stopped"
	case in.state == ipn.Stopped || in.state == ipn.NeedsLogin || in.state == ipn.NeedsMachineAuth:
		return false, "primary account not connected"
	}
	return true, ""
}

type androidProfiles struct {
	tickMu          sync.Mutex // serializes VPN application with primary changes
	actionMu        sync.Mutex // serializes short POST validation and admission
	changingPrimary ipn.ProfileID
	pendingPrimary  ipn.ProfileID
	primaryDeadline time.Time
	primaryStarted  time.Time
	primaryError    string
	mu              sync.Mutex
	b               *backend
	diag            *diagLog
	network         profileNet
	gateway         *ownedGateway
	dev             *gatewayDevice
	// compose and newGateway create the composition and its gateway; inputs
	// reads the platform lifecycle. Tests replace them.
	compose    func(ctx, lifetime context.Context) (profileNet, error)
	newGateway func(profileNet) (vpnGateway, error)
	inputs     func() lifecycleInputs
	wake       chan struct{}
	// epoch increments on each teardown. Work started in an older epoch, such
	// as a restore or Connect, must not publish into a newer one.
	epoch       uint64
	restoring   bool
	restoreDone <-chan struct{}
	closing     int // compositions still closing in the background
	lifeCancel  context.CancelFunc
	stopReason  string // why other tailnets are not running, if stopped
	// Restore failures back off; retry-vpn or a saved-selection edit resets it.
	restoreFailures int
	nextRestore     time.Time
	// gatewayErr is the terminal cause of the last gateway stop, if it has not
	// been replaced. gatewayFailGen is the TUN generation when it stopped.
	gatewayErr      string
	gatewayFailGen  uint64
	gatewayRestarts []time.Time
	networkErr      string // last failure creating the composed network
	routeErr        string // unsupported mode or invalid routes
	busy            map[ipn.ProfileID]string
	profileErr      map[ipn.ProfileID]string
	// Configuration runs while ProfileNetwork owns its lock. It must not take
	// mu, since status polling takes mu before asking ProfileNetwork for status.
	taildropMu      sync.Mutex
	taildrop        map[ipn.ProfileID]string
	states          map[ipn.ProfileID]ipn.State
	lastRoutes      int
	lastSearch      int
	lastPrimary     ipn.ProfileID
	destDiagnostics bool
	applied         *router.Config
	appliedDNS      *dns.OSConfig
	appliedOK       bool
	applyErr        string
	stalled         bool
	// Folder checks cross into a document provider. Never do that in a status
	// request or while holding mu; the actual file operations still verify access.
	folderAvailable atomic.Int32 // 0 unknown, 1 available, -1 unavailable
	folderChecking  atomic.Bool
	folderChecked   atomic.Int64
	checkFolder     func() bool
}

func newAndroidProfiles(b *backend) *androidProfiles {
	m := &androidProfiles{
		b:          b,
		diag:       newDiagLog(paths.AppSharedDir.Load()),
		busy:       map[ipn.ProfileID]string{},
		profileErr: map[ipn.ProfileID]string{},
		taildrop:   map[ipn.ProfileID]string{},
		states:     map[ipn.ProfileID]ipn.State{},
		wake:       make(chan struct{}, 1),
	}
	m.compose = m.composeApp
	m.newGateway = func(n profileNet) (vpnGateway, error) {
		pn, ok := n.(*tsnet.ProfileNetwork)
		if !ok {
			return nil, errors.New("unsupported profile network")
		}
		return tsnet.NewVPNGateway(context.Background(), pn)
	}
	m.inputs = func() lifecycleInputs {
		lb := m.b.backend
		return lifecycleInputs{service: m.b.vpnServiceUp.Load(), wantRunning: lb.Prefs().WantRunning(), state: lb.State()}
	}
	m.checkFolder = profileFolderAvailable
	return m
}

// poke asks the run loop to re-evaluate now instead of on its next tick.
func (m *androidProfiles) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func initializeExperimental(b *backend, ns *netstack.Impl, d *tsdial.Dialer) {
	m := newAndroidProfiles(b)
	b.backend.SetProfileNetworkHandler(m)
	if !b.experimentalMode {
		return
	}
	m.diag.info("mode", "", "Started with simultaneous tailnets enabled")
	b.experimentalEvent = m.platformEvent
	b.experimentalWake = m.poke
	b.experimentalRebind = func() bool {
		m.mu.Lock()
		n := m.network
		m.mu.Unlock()
		return n != nil && n.Rebind()
	}
	b.experimentalNetworkChanged = func() bool {
		m.mu.Lock()
		n := m.network
		m.mu.Unlock()
		return n != nil && n.NotifyNetworkChange()
	}
	if ext, ok := ipnlocal.GetExt[*taildrop.Extension](b.backend); ok {
		ext.SetProfileFileOps(func(p ipn.LoginProfileView) taildrop.FileOps {
			return &scopedProfileFileOps{profile: p}
		})
	}
	m.dev = newGatewayDevice(b.devices, b.devices.Done())
	configureExperimentalNetstack(ns)
	d.UseNetstackForIP = func(ip netip.Addr) bool { _, ok := b.backend.PeerForIP(ip); return ok }
	source := func(dst netip.AddrPort) netip.Addr {
		for _, a := range b.backend.StatusWithoutPeers().TailscaleIPs {
			if a.Is6() == dst.Addr().Is6() {
				return a
			}
		}
		return netip.Addr{}
	}
	d.NetstackDialTCP = func(ctx context.Context, dst netip.AddrPort) (net.Conn, error) {
		c, e := ns.DialContextTCPWithBind(ctx, source(dst), dst)
		if e != nil {
			return nil, e
		}
		return c, nil
	}
	d.NetstackDialUDP = func(ctx context.Context, dst netip.AddrPort) (net.Conn, error) {
		c, e := ns.DialContextUDPWithBind(ctx, source(dst), dst)
		if e != nil {
			return nil, e
		}
		return c, nil
	}
	go m.run()
}

// platformEvent records VPN service and underlying network transitions from
// the shared Android backend. Messages carry no addresses or DNS servers.
func (m *androidProfiles) platformEvent(kind, msg string, err error) {
	if err != nil {
		m.diag.warn(kind, "", msg, err)
		return
	}
	m.diag.info(kind, "", msg)
}

func blackholeVPNConfig() *router.Config {
	return &router.Config{LocalAddrs: tsnet.VPNLocalAddresses(), Routes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")}}
}

func vpnDNSConfig() *dns.OSConfig {
	return &dns.OSConfig{Nameservers: []netip.Addr{netip.MustParseAddr("100.100.100.100")}}
}

// displayName is a profile's name for the in-memory UI status only. It may
// be an email address, so it never goes to diagnostics or exports.
func (m *androidProfiles) displayName(id ipn.ProfileID) string {
	for _, p := range m.b.backend.ListProfiles() {
		if p.ID() == id {
			if n := p.Name(); n != "" {
				return n
			}
		}
	}
	return ""
}

// diagLabel is the pseudonymous label recorded in diagnostics. Profile IDs
// are random local identifiers, stable for a saved account, and carry no
// name, email or tailnet. The app maps them to names only on screen.
func diagLabel(id ipn.ProfileID) string { return string(id) }

// configureProfile installs profile-scoped Taildrop storage before a
// secondary backend starts. Without an app-provided factory, Taildrop
// receive handling stays disabled for that profile; the primary's adapter is
// never shared, so files cannot cross identities.
func (m *androidProfiles) configureProfile(p ipn.LoginProfileView, lb *ipnlocal.LocalBackend) error {
	ext, ok := ipnlocal.GetExt[*taildrop.Extension](lb)
	if !ok {
		return nil
	}
	label := diagLabel(p.ID())
	status := "unavailable"
	defer func() {
		m.taildropMu.Lock()
		m.taildrop[p.ID()] = status
		m.taildropMu.Unlock()
	}()
	factory := profileShareFileHelpers()
	if factory == nil {
		m.diag.warn("taildrop", label, "Taildrop receiving disabled: no profile storage", nil)
		return nil
	}
	helper, err := factory.ForProfile(taildropProfileDir(p))
	if err != nil || helper == nil {
		m.diag.warn("taildrop", label, "Taildrop receiving disabled", err)
		return nil
	}
	ops := newAndroidFileOps(helper)
	ext.SetFileOps(ops)
	status = "ready"
	return nil
}

// taildropProfileDir names one saved login, including its creation identity.
// Short profile IDs may be reused after deletion. Legacy folders with no owner
// discriminator are retained but never automatically adopted by a new login.
func taildropProfileDir(p ipn.LoginProfileView) string {
	owner := fmt.Sprintf("%x", p.Created().UnixNano())
	if p.Created().IsZero() {
		digest := sha256.Sum256([]byte(string(p.ID()) + "\x00" + p.ControlURL() + "\x00" + string(p.LocalUserID()) + "\x00" + string(p.NodeID())))
		owner = fmt.Sprintf("%x", digest[:16])
	}
	return taildropDirName(p.ID()) + "-" + owner
}

func taildropDirName(id ipn.ProfileID) string {
	clean := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		}
		return '-'
	}, string(id))
	if len(clean) > 48 {
		clean = clean[:48]
	}
	return "Tailscale " + clean
}

// composeApp restores the current primary's saved selection. The core keeps
// selections separate for each primary and retains unavailable members' claims.
func (m *androidProfiles) composeApp(ctx, lifetime context.Context) (profileNet, error) {
	lb := m.b.backend
	return tsnet.NewAppProfileNetwork(ctx, lifetime, lb, m.b.sys, tsnet.AppProfileOptions{
		ConfigureBackend: m.configureProfile,
		Logf:             secondaryTransportLogger(log.Printf),
	})
}

func (m *androidProfiles) run() {
	// Capture traffic before restoring profiles; failed attachment must not
	// leave an apparently active VPN with no routing policy.
	m.apply(blackholeVPNConfig(), vpnDNSConfig())

	// Other tailnets live only while the VPN service runs and the primary
	// wants to run; see tick. Backend lifetime equals process lifetime.
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-m.wake:
		}
		m.tick()
	}
}

// startRestoreLocked composes other tailnets in the background, so status,
// teardown and the Android backend loop never wait for restoration.
func (m *androidProfiles) startRestoreLocked() {
	life, cancel := context.WithCancel(context.Background())
	m.lifeCancel, m.restoring = cancel, true
	done := make(chan struct{})
	m.restoreDone = done
	epoch := m.epoch
	go func() {
		defer close(done)
		ctx, stop := context.WithTimeout(life, restoreTimeout)
		n, err := m.compose(ctx, life)
		stop()
		m.mu.Lock()
		if epoch != m.epoch {
			// Torn down while restoring: never publish a stale composition.
			m.mu.Unlock()
			if n != nil {
				n.Close()
			}
			return
		}
		m.restoring = false
		m.restoreDone = nil
		if err != nil {
			cancel()
			m.lifeCancel = nil
			m.restoreFailures++
			m.nextRestore = time.Now().Add(min(restoreBackoffMin<<min(m.restoreFailures-1, 8), restoreBackoffMax))
			if cause := sanitizeCause(err); m.networkErr != cause {
				m.diag.error("profile", "", "Could not start simultaneous tailnets", err)
				m.networkErr = cause
			}
		} else {
			m.networkErr, m.restoreFailures, m.nextRestore = "", 0, time.Time{}
			m.network = n
			m.stopReason = ""
			m.diag.info("profile", diagLabel(m.b.backend.CurrentProfile().ID()), "Primary profile composed; default DNS owner")
		}
		m.mu.Unlock()
		m.poke()
	}()
}

// teardownLocked disconnects other tailnets and their gateway, keeping the
// saved selection and preference for the next start. Closing runs in the
// background; a new composition waits until it finishes.
func (m *androidProfiles) teardownLocked(reason string) <-chan error {
	if m.network == nil && !m.restoring && m.gateway == nil {
		done := make(chan error, 1)
		done <- nil
		return done
	}
	m.epoch++
	if m.lifeCancel != nil {
		m.lifeCancel()
		m.lifeCancel = nil
	}
	n, g, restoreDone := m.network, m.gateway, m.restoreDone
	m.network, m.gateway, m.restoring, m.restoreDone = nil, nil, false, nil
	m.gatewayErr, m.gatewayFailGen, m.gatewayRestarts = "", 0, nil
	m.routeErr, m.stopReason = "", reason
	clear(m.busy)
	clear(m.profileErr)
	m.closing++
	done := make(chan error, 1)
	m.diag.info("lifecycle", "", "Other tailnets disconnected ("+reason+"); saved selection kept")
	go func() {
		if restoreDone != nil {
			<-restoreDone
		}
		if g != nil {
			g.close()
		}
		var err error
		if n != nil {
			err = n.Close()
		}
		done <- err
		close(done)
		m.mu.Lock()
		m.closing--
		m.mu.Unlock()
		m.poke()
	}()
	return done
}

func (m *androidProfiles) tick() {
	m.tickMu.Lock()
	defer m.tickMu.Unlock()
	in := m.inputs()
	ok, reason := in.allowed()
	m.mu.Lock()
	if m.pendingPrimary != "" && !m.primaryDeadline.IsZero() && time.Now().After(m.primaryDeadline) {
		m.teardownLocked("primary reconnect timed out")
		m.diag.warn("profile", diagLabel(m.pendingPrimary), "Primary reconnect timed out; forwarding blocked", nil)
		m.pendingPrimary = ""
		m.primaryError = "Timed out reconnecting the selected tailnets"
	}
	switch {
	case !ok:
		m.pendingPrimary = ""
		m.teardownLocked(reason)
	case m.changingPrimary != "" || m.primaryError != "":
		// Admission and failures retain the VPN without publishing a composition.
	case m.network == nil && !m.restoring && m.closing == 0 && in.state == ipn.Running && !time.Now().Before(m.nextRestore):
		m.startRestoreLocked()
	}
	m.maybeStartGatewayLocked()
	cfg, dcfg := blackholeVPNConfig(), vpnDNSConfig()
	if m.network != nil && m.gateway != nil {
		routes, err := m.network.VPNRoutes()
		if err != nil {
			if cause := sanitizeCause(err); m.routeErr != cause {
				m.diag.warn("vpn", "", "VPN traffic paused; capture-all retained", err)
				m.routeErr = cause
			}
		} else {
			if m.routeErr != "" {
				m.diag.info("vpn", "", "Supported configuration restored")
			}
			m.routeErr = ""
			cfg.Routes = append(routes, netip.MustParsePrefix("100.100.100.100/32"))
			dcfg.SearchDomains = m.network.VPNSearchDomains()
		}
	}
	if len(cfg.Routes) != m.lastRoutes {
		m.lastRoutes = len(cfg.Routes)
		m.diag.info("vpn", "", fmt.Sprintf("VPN routes changed (%d prefixes)", len(cfg.Routes)))
	}
	if len(dcfg.SearchDomains) != m.lastSearch {
		m.lastSearch = len(dcfg.SearchDomains)
		m.diag.info("dns", "", fmt.Sprintf("Search domains changed (%d)", len(dcfg.SearchDomains)))
	}
	if m.dev != nil {
		if stalled := m.dev.stalledFor(time.Now()) > writeStallLimit; stalled != m.stalled {
			m.stalled = stalled
			if stalled {
				m.diag.warn("vpn", "", "VPN interface is not accepting packets", nil)
			} else {
				m.diag.info("vpn", "", "VPN interface accepting packets again")
			}
		}
	}
	if m.pendingPrimary != "" && m.vpnStateLocked().Ready {
		m.diag.info("profile", diagLabel(m.pendingPrimary), fmt.Sprintf("Primary change complete; forwarding ready (%d ms)", time.Since(m.primaryStarted).Milliseconds()))
		m.pendingPrimary = ""
	}
	if m.b.backend != nil {
		m.trackStatesLocked()
	}
	m.mu.Unlock()
	// Unsupported modes retain a capture-all VPN; the gateway rejects their flows.
	m.apply(cfg, dcfg)
}

// apply sends a changed VPN configuration to the Android backend. Unchanged
// configurations are not resent, avoiding per-second logs in runBackend. A
// configuration counts as applied only when a VpnService installed it.
func (m *androidProfiles) apply(cfg *router.Config, dcfg *dns.OSConfig) {
	m.mu.Lock()
	same := m.appliedOK && reflect.DeepEqual(cfg, m.applied) && reflect.DeepEqual(dcfg, m.appliedDNS)
	m.mu.Unlock()
	if same {
		return
	}
	err := m.b.settings(cfg, dcfg)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.applied, m.appliedDNS, m.appliedOK = cfg, dcfg, err == nil
	cause := ""
	if err != nil {
		cause = sanitizeCause(err)
	}
	if err != nil && cause != m.applyErr && !errors.Is(err, errVPNServiceAbsent) {
		m.diag.error("vpn", "", "Could not apply VPN configuration", err)
	}
	m.applyErr = cause
}

func (m *androidProfiles) maybeStartGatewayLocked() {
	if m.network == nil || m.gateway != nil || m.dev == nil {
		return
	}
	gen := m.b.tunGeneration.Load()
	if m.gatewayErr != "" {
		// Restart only after Android establishes a new interface, with a bound.
		if gen <= m.gatewayFailGen {
			return
		}
		cutoff := time.Now().Add(-gatewayRestartWindow)
		m.gatewayRestarts = slices.DeleteFunc(m.gatewayRestarts, func(t time.Time) bool { return t.Before(cutoff) })
		if len(m.gatewayRestarts) >= gatewayRestartLimit {
			return
		}
		m.gatewayRestarts = append(m.gatewayRestarts, time.Now())
	}
	gw, err := m.newGateway(m.network)
	if err != nil {
		m.gatewayErr = sanitizeCause(err)
		m.gatewayFailGen = gen
		m.diag.error("gateway", "", "Could not create VPN gateway", err)
		return
	}
	g := &ownedGateway{vpnGateway: gw}
	g.SetDestinationDiagnostics(m.destDiagnostics)
	if m.gatewayErr != "" {
		m.diag.info("gateway", "", "VPN gateway restarted on new VPN interface")
	} else {
		m.diag.info("gateway", "", "VPN gateway started")
	}
	m.gatewayErr = ""
	m.gateway = g
	dev := m.dev
	go func() {
		err := g.Serve(dev)
		stats := g.Stats()
		m.mu.Lock()
		current := m.gateway == g
		if current {
			m.gateway = nil
		}
		m.mu.Unlock()
		g.close()
		if !current {
			return // closed by teardown; not a failure
		}
		if err == nil {
			err = errors.New("stopped")
		}
		m.mu.Lock()
		m.gatewayErr = sanitizeCause(err)
		m.gatewayFailGen = m.b.tunGeneration.Load()
		m.mu.Unlock()
		log.Printf("experimental VPN gateway stopped: %v (write errors %d, read errors %d)", err, stats.WriteErrors, stats.ReadErrors)
		m.diag.error("gateway", "", fmt.Sprintf("VPN gateway stopped (write errors %d, read errors %d)", stats.WriteErrors, stats.ReadErrors), err)
	}()
}

// ownedGateway closes its gateway once, whether teardown or Serve's return
// gets there first.
type ownedGateway struct {
	vpnGateway
	once sync.Once
}

func (g *ownedGateway) close() { g.once.Do(g.vpnGateway.Close) }

// errVPNInterfaceDown reports a packet the VPN interface dropped because it
// was down. multiTUN reports such drops as a successful write of zero packets.
var errVPNInterfaceDown = errors.New("VPN interface down; packet dropped")

// gatewayDevice is the gateway's view of the shared Android TUN. It turns
// silent drops into errors, so gateway statistics count only packets Android
// accepted, and tracks how long every write has been failing.
type gatewayDevice struct {
	tun.Device
	done         <-chan struct{}
	written      atomic.Uint64
	dropped      atomic.Uint64
	failingSince atomic.Int64 // UnixNano of the first failure in a run, 0 if none
	now          func() time.Time
}

func newGatewayDevice(dev tun.Device, done <-chan struct{}) *gatewayDevice {
	return &gatewayDevice{Device: dev, done: done, now: time.Now}
}

// Done reports permanent closure, so the gateway stops instead of retrying
// a device that can never work again.
func (d *gatewayDevice) Done() <-chan struct{} { return d.done }

func (d *gatewayDevice) Write(bufs [][]byte, offset int) (int, error) {
	n, err := d.Device.Write(bufs, offset)
	if err == nil && n < len(bufs) {
		err = errVPNInterfaceDown
	}
	if err != nil {
		d.dropped.Add(1)
		d.failingSince.CompareAndSwap(0, d.now().UnixNano())
		return n, err
	}
	// Native Linux/Android TUNs return bytes; synthetic devices may return
	// packets. With no error and a positive result the submitted batch was
	// accepted. Keep packet counters independent of that return convention.
	d.written.Add(uint64(len(bufs)))
	d.failingSince.Store(0)
	return n, nil
}

// stalledFor reports how long every write has been failing.
func (d *gatewayDevice) stalledFor(now time.Time) time.Duration {
	since := d.failingSince.Load()
	if since == 0 {
		return 0
	}
	return now.Sub(time.Unix(0, since))
}

// trackStatesLocked records profile state transitions and DNS ownership.
func (m *androidProfiles) trackStatesLocked() {
	seen := map[ipn.ProfileID]bool{}
	primary := m.b.backend.CurrentProfile()
	record := func(id ipn.ProfileID, st ipn.State) {
		seen[id] = true
		if old, ok := m.states[id]; !ok || old != st {
			level := m.diag.info
			if st == ipn.NeedsLogin || st == ipn.NeedsMachineAuth || (ok && old == ipn.Running) {
				level = func(k, p, msg string) { m.diag.warn(k, p, msg, nil) }
			}
			level("profile", diagLabel(id), "State "+st.String())
			m.states[id] = st
		}
	}
	record(primary.ID(), m.b.backend.State())
	if primary.ID() != m.lastPrimary {
		m.lastPrimary = primary.ID()
		m.diag.info("dns", diagLabel(primary.ID()), "Default DNS owner")
	}
	if m.network != nil {
		if st, err := m.network.Status(); err == nil && len(st.Profiles) > 0 {
			for _, p := range st.Profiles[1:] {
				record(p.Profile.ID, p.State)
			}
		}
	}
	for id := range m.states {
		if !seen[id] {
			delete(m.states, id)
		}
	}
}

// Status model for the app UI. It is a stable view, not the raw core status.

type uiProfile struct {
	Profile        ipn.LoginProfile `json:"profile"`
	Role           string           `json:"role"` // primary, attached, saved
	State          string           `json:"state"`
	Busy           string           `json:"busy,omitempty"`
	Error          string           `json:"error,omitempty"`
	Quarantined    bool             `json:"quarantined,omitempty"`
	Addresses      []netip.Addr     `json:"addresses,omitempty"`
	MagicDNSSuffix string           `json:"magicDNSSuffix,omitempty"`
	Tailnet        string           `json:"tailnet,omitempty"`
	DefaultDNS     bool             `json:"defaultDNS"`
	Preferred      bool             `json:"preferred"`
	// Taildrop is ready, needs-folder, unavailable or primary. Secondary
	// accounts only receive; sending uses the primary account.
	Taildrop string `json:"taildrop,omitempty"`
	// SavedSelection marks a saved account the next start tries to restore.
	SavedSelection bool `json:"savedSelection,omitempty"`
}

// uiOverlap names profiles by ID; the app maps IDs to names on screen.
type uiOverlap struct {
	Prefix   netip.Prefix    `json:"prefix"`
	Profiles []ipn.ProfileID `json:"profiles"`
	Selected ipn.ProfileID   `json:"selected,omitempty"`
}

type uiVPN struct {
	// State is off, stopped, starting, forwarding, degraded or paused.
	State   string `json:"state"`
	Message string `json:"message"`
	Cause   string `json:"cause,omitempty"`
	// CanRetry means a retry request may help.
	CanRetry bool `json:"canRetry"`
	// Readiness parts. Ready means the VPN service holds an interface with
	// the current configuration and the gateway is serving it.
	Service        bool `json:"service"`
	InterfaceReady bool `json:"interfaceReady"`
	Applied        bool `json:"applied"`
	Ready          bool `json:"ready"`
}

type uiStatus struct {
	Available       bool                           `json:"available"`
	Enabled         bool                           `json:"enabled"`
	Active          bool                           `json:"active"`
	RestartRequired bool                           `json:"restartRequired"`
	Composed        bool                           `json:"composed"`
	VPN             uiVPN                          `json:"vpn"`
	ChangingPrimary ipn.ProfileID                  `json:"changingPrimary,omitempty"`
	Primary         ipn.ProfileID                  `json:"primary"`
	Preferred       ipn.ProfileID                  `json:"preferred"`
	Profiles        []uiProfile                    `json:"profiles"`
	Overlaps        []uiOverlap                    `json:"overlaps"`
	Logins          []loginState                   `json:"logins"`
	Gateway         *tsnet.VPNGatewayStats         `json:"gateway,omitempty"`
	DNS             *tsnet.VPNDNSStats             `json:"dns,omitempty"`
	InterfaceAddrs  []netip.Prefix                 `json:"interfaceAddresses"`
	DestDiagnostics bool                           `json:"destinationDiagnostics"`
	Events          []diagEvent                    `json:"events"`
	EventCounts     map[string]uint64              `json:"eventCounts"`
	Network         *androidNetworkSummary         `json:"network,omitempty"`
	Saved           *ipnlocal.ProfileNetworkConfig `json:"saved,omitempty"`
	// PacketsWritten counts packets Android accepted from the gateway, and
	// PacketsDropped those it refused or dropped while the interface was down.
	PacketsWritten uint64 `json:"packetsWritten"`
	PacketsDropped uint64 `json:"packetsDropped"`
}

type loginState struct {
	tsnet.ProfileOnboardingState
	Name string `json:"name,omitempty"`
}

// androidNetworkSummary describes the underlying network without addresses.
type androidNetworkSummary struct {
	Interface string `json:"interface,omitempty"`
	Online    bool   `json:"online"`
}

func (m *androidProfiles) statusLocked() uiStatus {
	s := uiStatus{
		ChangingPrimary: m.changingPrimary,
		Available:       true, Enabled: experimentalEnabled(m.b.appCtx), Active: m.b.experimentalMode,
		Composed: m.network != nil, InterfaceAddrs: tsnet.VPNLocalAddresses(), DestDiagnostics: m.destDiagnostics,
		Events: m.diag.recent(50), EventCounts: m.diag.levelCounts(),
		// Empty lists, not null: the app decodes them as non-null.
		Profiles: []uiProfile{}, Overlaps: []uiOverlap{}, Logins: []loginState{},
	}
	if m.pendingPrimary != "" {
		s.ChangingPrimary = m.pendingPrimary
	}
	s.RestartRequired = s.Enabled != s.Active
	if n := m.b.currentAndroidNetwork(); n != nil {
		s.Network = n
	}
	if m.dev != nil {
		s.PacketsWritten, s.PacketsDropped = m.dev.written.Load(), m.dev.dropped.Load()
	}
	primary := m.b.backend.CurrentProfile()
	s.Primary, s.Preferred = primary.ID(), primary.ID()
	attached := map[ipn.ProfileID]bool{}
	if m.network != nil {
		if st, err := m.network.Status(); err == nil {
			s.Preferred = st.Preferred
			for i, p := range st.Profiles {
				attached[p.Profile.ID] = true
				role := "attached"
				m.taildropMu.Lock()
				td := m.taildrop[p.Profile.ID]
				m.taildropMu.Unlock()
				if i == 0 {
					td = m.primaryTaildropStatus(p.Profile.ID)
				}
				if td == "ready" {
					switch m.folderAvailable.Load() {
					case 0:
						td = "checking-folder"
					case -1:
						td = "needs-folder"
					}
				}
				if i == 0 {
					role = "primary"
				}
				s.Profiles = append(s.Profiles, uiProfile{
					Profile: p.Profile, Role: role, State: p.State.String(), Addresses: p.Addresses,
					MagicDNSSuffix: p.MagicDNSSuffix, Tailnet: p.Tailnet, DefaultDNS: i == 0,
					Preferred: p.Profile.ID == st.Preferred, Taildrop: td,
					Error: p.Error, Quarantined: p.Error != "",
				})
			}
			for _, o := range st.Overlaps {
				s.Overlaps = append(s.Overlaps, uiOverlap{o.Prefix, []ipn.ProfileID{o.Profiles[0], o.Profiles[1]}, o.Selected})
			}
		}
		g, d := m.network.VPNDNSStats(), (*tsnet.VPNGatewayStats)(nil)
		s.DNS = &g
		if m.gateway != nil {
			st := m.gateway.Stats()
			d = &st
		}
		s.Gateway = d
		for _, o := range m.network.Onboarding() {
			s.Logins = append(s.Logins, loginState{o, m.displayName(o.Profile)})
		}
	} else if saved, err := m.b.backend.ProfileNetworkConfig(); err == nil && saved.Primary == primary.ID() {
		s.Saved = &saved
		s.Preferred = saved.Preferred
	}
	if !attached[primary.ID()] && primary.ID() != "" {
		s.Profiles = append(s.Profiles, uiProfile{Profile: *primary.AsStruct(), Role: "primary", State: m.b.backend.State().String(), DefaultDNS: true, Preferred: s.Preferred == primary.ID(), Taildrop: m.primaryTaildropStatus(primary.ID())})
	}
	pending := map[ipn.ProfileID]bool{}
	for _, l := range s.Logins {
		if l.Phase != tsnet.OnboardingAttached {
			pending[l.Profile] = true
		}
	}
	for _, p := range m.b.backend.ListProfiles() {
		// Unauthenticated profiles are in-progress logins, not saved accounts.
		if attached[p.ID()] || p.ID() == primary.ID() || p.NodeID() == "" || pending[p.ID()] {
			continue
		}
		up := uiProfile{Profile: *p.AsStruct(), Role: "saved", State: "Disconnected"}
		up.SavedSelection = s.Saved != nil && slices.Contains(s.Saved.Secondary, p.ID())
		s.Profiles = append(s.Profiles, up)
	}
	for i := range s.Profiles {
		id := s.Profiles[i].Profile.ID
		s.Profiles[i].Busy = m.busy[id]
		if s.Profiles[i].Error == "" {
			s.Profiles[i].Error = m.profileErr[id]
		}
	}
	s.VPN = m.vpnStateLocked()
	return s
}

// profileFolderAvailable reports whether the app currently has access to the
// Taildrop folder that holds secondary accounts' subfolders.
func profileFolderAvailable() bool {
	f := profileShareFileHelpers()
	return f != nil && f.FolderAvailable()
}

func (m *androidProfiles) refreshFolderStatus() {
	if time.Since(time.Unix(0, m.folderChecked.Load())) < 30*time.Second || !m.folderChecking.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer m.folderChecking.Store(false)
		available := int32(-1)
		check := m.checkFolder
		if check == nil {
			check = profileFolderAvailable
		}
		if check() {
			available = 1
		}
		m.folderAvailable.Store(available)
		m.folderChecked.Store(time.Now().UnixNano())
	}()
}

func (m *androidProfiles) vpnStateLocked() uiVPN {
	in := m.inputs()
	v := uiVPN{Service: in.service, InterfaceReady: m.b.tunReady.Load(), Applied: m.appliedOK}
	interfaceCause := func() string {
		if e := m.b.tunErr.Load(); e != nil {
			return sanitizeCause(errors.New(*e))
		}
		return ""
	}
	set := func(state, msg, cause string, retry bool) uiVPN {
		v.State, v.Message, v.Cause, v.CanRetry = state, msg, cause, retry
		return v
	}
	switch {
	case !m.b.experimentalMode:
		return set("off", "Simultaneous tailnets are off", "", false)
	case !v.Service:
		if m.stopReason != "" {
			return set("off", "VPN is off; other tailnets disconnected", m.stopReason, false)
		}
		return set("off", "VPN is off", "", false)
	case m.changingPrimary != "":
		return set("starting", "Changing primary account; VPN traffic is blocked", "", false)
	case m.primaryError != "":
		return set("stopped", "Could not change primary; VPN traffic is blocked", m.primaryError, true)
	case !in.wantRunning:
		return set("off", "Tailscale is off", m.stopReason, false)
	case m.pendingPrimary != "" && (in.state != ipn.Running || m.network == nil):
		return set("starting", "Changing primary account; reconnecting selected tailnets", "", false)
	case in.state != ipn.Running && m.network == nil:
		return set("off", "Primary account is not connected", "", false)
	case m.network == nil && m.networkErr != "":
		return set("stopped", "Could not restore other tailnets; VPN traffic is blocked", m.networkErr, true)
	case m.network == nil:
		return set("starting", "Restoring connected tailnets", "", false)
	case m.gateway == nil && m.gatewayErr != "":
		return set("stopped", "VPN traffic is paused; forwarding stopped", m.gatewayErr, true)
	case m.gateway == nil:
		return set("starting", "Starting VPN forwarding", "", false)
	case m.routeErr != "":
		return set("paused", "VPN traffic is paused by an unsupported setting", m.routeErr, false)
	case !v.InterfaceReady:
		return set("degraded", "Android has not established the VPN interface", interfaceCause(), true)
	case !v.Applied:
		return set("degraded", "VPN configuration is not applied", m.applyErr, true)
	case m.stalled:
		return set("degraded", "VPN interface is not accepting packets", "", true)
	}
	v.Ready = true
	return set("forwarding", "Forwarding", "", false)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (m *androidProfiles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		m.refreshFolderStatus()
		if r.FormValue("view") == "export" {
			m.serveExport(w, r.FormValue("includeDestinations") == "true")
			return
		}
		m.mu.Lock()
		s := m.statusLocked()
		m.mu.Unlock()
		writeJSON(w, s)
		return
	}
	if r.Method != "POST" {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	m.actionMu.Lock()
	defer m.actionMu.Unlock()
	m.mu.Lock()
	changing := m.changingPrimary != "" || m.pendingPrimary != ""
	m.mu.Unlock()
	if changing {
		httpError(w, "A primary account change is in progress", http.StatusConflict)
		return
	}
	id := ipn.ProfileID(r.FormValue("profile"))
	switch action := r.FormValue("action"); action {
	case "make-primary":
		m.serveMakePrimary(w, id)
	case "use-account":
		m.servePrimaryChange(w, id, false)
	case "enable":
		m.serveEnable(w, r, id)
	case "connect", "disconnect":
		m.serveAsync(w, action, id)
	case "prefer":
		m.withNetwork(w, func(n profileNet) error {
			err := n.SetPreferred(id)
			if err == nil {
				m.diag.info("profile", diagLabel(id), "Preferred for overlapping addresses")
			}
			return err
		})
	case "add-account":
		m.withNetwork(w, func(n profileNet) error {
			o, err := n.BeginLogin(r.FormValue("controlURL"))
			if err == nil {
				m.diag.info("login", "", "Adding an account alongside the primary")
				go m.watchLogin(o)
			}
			return err
		})
	case "cancel-login":
		m.withNetwork(w, func(n profileNet) error {
			if o := n.OnboardingFor(id); o != nil {
				go o.Cancel()
			}
			return nil
		})
	case "dismiss-login":
		m.withNetwork(w, func(n profileNet) error { n.DismissOnboarding(id); return nil })
	case "remove-saved":
		m.serveRemoveSaved(w, id)
	case "retry-vpn":
		m.serveRetry(w)
	case "destination-diagnostics":
		on := r.FormValue("enabled") == "true"
		m.mu.Lock()
		m.destDiagnostics = on
		if m.gateway != nil {
			m.gateway.SetDestinationDiagnostics(on)
		}
		m.mu.Unlock()
		m.diag.info("gateway", "", fmt.Sprintf("Destination diagnostics %v", map[bool]string{true: "enabled", false: "disabled"}[on]))
		writeJSON(w, map[string]bool{"ok": true})
	case "clear-events":
		m.diag.clear()
		writeJSON(w, map[string]bool{"ok": true})
	default:
		httpError(w, "unknown action", http.StatusBadRequest)
	}
}

// serveRetry handles an explicit retry. It refuses when only the user can fix
// the cause, restarts a failed restore immediately, allows one gateway
// restart, and resends the VPN configuration so Android re-establishes a
// missing interface.
func (m *androidProfiles) serveRetry(w http.ResponseWriter) {
	select {
	case <-m.b.devices.Done():
		httpError(w, "The VPN interface closed permanently; restart Tailscale", http.StatusConflict)
		return
	default:
	}
	if !m.b.vpnServiceUp.Load() {
		httpError(w, "Turn on the Tailscale VPN first", http.StatusConflict)
		return
	}
	m.mu.Lock()
	m.nextRestore, m.restoreFailures, m.primaryError = time.Time{}, 0, ""
	if m.gateway == nil && m.gatewayErr != "" {
		// Explicit retry: allow one restart now, even without a new interface.
		m.gatewayRestarts = nil
		m.gatewayFailGen = 0
	}
	m.appliedOK = false
	m.mu.Unlock()
	m.diag.info("vpn", "", "Retry requested")
	m.poke()
	writeJSON(w, map[string]bool{"ok": true})
}

// serveRemoveSaved removes an account from the saved selection without
// deleting it. It is for selections that cannot be restored, such as an
// account whose sign-in expired; while composed, use disconnect instead.
func (m *androidProfiles) serveRemoveSaved(w http.ResponseWriter, id ipn.ProfileID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.network != nil || m.restoring {
		httpError(w, "Disconnect the account instead", http.StatusConflict)
		return
	}
	saved, err := m.b.backend.ProfileNetworkConfig()
	primary := m.b.backend.CurrentProfile().ID()
	if err != nil || saved.Primary != primary || !slices.Contains(saved.Secondary, id) {
		httpError(w, "This account is not in the saved selection", http.StatusConflict)
		return
	}
	saved.Secondary = slices.DeleteFunc(slices.Clone(saved.Secondary), func(s ipn.ProfileID) bool { return s == id })
	if saved.Preferred == id {
		saved.Preferred = primary
	}
	if err := m.b.backend.SaveProfileNetworkConfig(saved); err != nil {
		httpError(w, "Could not update the saved selection", http.StatusConflict)
		return
	}
	m.nextRestore, m.restoreFailures, m.networkErr = time.Time{}, 0, ""
	m.diag.info("profile", diagLabel(id), "Removed from saved tailnets; account stays saved")
	m.poke()
	writeJSON(w, map[string]bool{"ok": true})
}

func (m *androidProfiles) withNetwork(w http.ResponseWriter, f func(profileNet) error) {
	m.mu.Lock()
	n := m.network
	m.mu.Unlock()
	if n == nil {
		httpError(w, notComposedMessage(m.b.experimentalMode), http.StatusConflict)
		return
	}
	if err := f(n); err != nil {
		httpError(w, sanitizeCause(err), http.StatusConflict)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func notComposedMessage(active bool) string {
	if !active {
		return "Turn on simultaneous tailnets first"
	}
	return "Connect Tailscale first"
}

// serveEnable persists the mode and, when turning it on with a profile,
// records that profile in the saved selection so it attaches on start. The
// app then restarts its process, because the VPN engine mode is chosen when
// the backend is created; see docs/multi-tailnet-android.md. Turning the mode
// off clears the diagnostic history.
func (m *androidProfiles) serveEnable(w http.ResponseWriter, r *http.Request, id ipn.ProfileID) {
	value := r.FormValue("enabled")
	if value != "true" && value != "false" {
		httpError(w, "invalid enabled value", http.StatusBadRequest)
		return
	}
	if value == "true" && id != "" && m.b.backend != nil {
		primary := m.b.backend.CurrentProfile().ID()
		if id == primary {
			httpError(w, "this account is already the primary", http.StatusBadRequest)
			return
		}
		saved, err := m.b.backend.ProfileNetworkConfig()
		if err != nil || saved.Primary != primary {
			saved = ipnlocal.ProfileNetworkConfig{Primary: primary, Preferred: primary}
		}
		if !slices.Contains(saved.Secondary, id) {
			saved.Secondary = append(saved.Secondary, id)
		}
		if err := m.b.backend.SaveProfileNetworkConfig(saved); err != nil {
			httpError(w, "Could not save the account selection", http.StatusConflict)
			return
		}
	}
	if err := m.b.appCtx.EncryptToPref(multiProfilePref, value); err != nil {
		httpError(w, "Could not save the setting", http.StatusInternalServerError)
		return
	}
	if m.diag != nil {
		if value == "false" {
			m.diag.clear()
		}
		m.diag.info("mode", "", "Simultaneous tailnets set to "+value+"; restart pending")
	}
	writeJSON(w, map[string]any{"ok": true, "restartRequired": (value == "true") != m.b.experimentalMode})
}

// serveAsync starts a profile connect or disconnect and returns immediately.
// Progress and errors appear in status. A result that arrives after the
// composition was torn down is discarded.
func (m *androidProfiles) serveAsync(w http.ResponseWriter, action string, id ipn.ProfileID) {
	m.mu.Lock()
	n := m.network
	if n == nil {
		m.mu.Unlock()
		httpError(w, notComposedMessage(m.b.experimentalMode), http.StatusConflict)
		return
	}
	if id == "" || id == m.b.backend.CurrentProfile().ID() {
		m.mu.Unlock()
		httpError(w, "the primary account stays connected while tailnets are combined", http.StatusConflict)
		return
	}
	if m.busy[id] != "" {
		m.mu.Unlock()
		httpError(w, "already in progress", http.StatusConflict)
		return
	}
	verb := map[string]string{"connect": "connecting", "disconnect": "disconnecting"}[action]
	m.busy[id] = verb
	delete(m.profileErr, id)
	epoch := m.epoch
	m.mu.Unlock()
	label := diagLabel(id)
	go func() {
		var err error
		if action == "connect" {
			ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
			err = n.Connect(ctx, id)
			cancel()
		} else {
			err = n.Disconnect(id)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if epoch != m.epoch {
			return
		}
		delete(m.busy, id)
		if err != nil {
			m.profileErr[id] = friendlyProfileError(action, err)
			m.diag.error("profile", label, "Could not "+action, err)
		} else {
			m.diag.info("profile", label, map[string]string{"connect": "Connected", "disconnect": "Disconnected; account stays saved"}[action])
		}
	}()
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]bool{"ok": true})
}

func friendlyProfileError(action string, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "Timed out. Check the network, or sign in to this account again."
	case strings.Contains(err.Error(), "machine approval"):
		return "This device needs approval by the tailnet admin."
	case errors.Is(err, ipnlocal.ErrProfileInUse):
		return "This account is in use elsewhere in the app."
	}
	return "Could not " + action + ": " + sanitizeCause(err)
}

// watchLogin records login progress transitions; it never logs the URL.
func (m *androidProfiles) watchLogin(o *tsnet.ProfileOnboarding) {
	last := tsnet.ProfileOnboardingPhase("")
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		s := o.State()
		if s.Phase != last {
			last = s.Phase
			label := diagLabel(s.Profile)
			switch s.Phase {
			case tsnet.OnboardingFailed:
				m.diag.error("login", label, "Login failed", errors.New(s.Error))
			case tsnet.OnboardingAttached:
				m.diag.info("login", label, "Signed in and connected alongside the primary")
			default:
				m.diag.info("login", "", "Login "+string(s.Phase))
			}
		}
		select {
		case <-o.Done():
			if s := o.State(); s.Phase != last {
				continue
			}
			return
		case <-t.C:
		}
	}
}

// serveExport writes a local diagnostics report. It names accounts only by
// pseudonymous profile ID and role, and contains states, counters and
// sanitized events: no keys, auth URLs, names, emails, tailnet or underlay
// addresses. Failed destinations, kept only in memory, are included only when
// includeDestinations is set and destination diagnostics are on.
func (m *androidProfiles) serveExport(w http.ResponseWriter, includeDestinations bool) {
	m.mu.Lock()
	s := m.statusLocked()
	m.mu.Unlock()
	var b bytes.Buffer
	fmt.Fprintf(&b, "Tailscale simultaneous tailnets diagnostics\nGenerated: %s\nVersion: %s\n", time.Now().UTC().Format(time.RFC3339), version.Long())
	fmt.Fprintf(&b, "Mode: enabled=%v active=%v composed=%v\nVPN: %s - %s", s.Enabled, s.Active, s.Composed, s.VPN.State, s.VPN.Message)
	if s.VPN.Cause != "" {
		fmt.Fprintf(&b, " (%s)", s.VPN.Cause)
	}
	fmt.Fprintf(&b, "\nReadiness: service=%v interface=%v applied=%v ready=%v packetsWritten=%d packetsDropped=%d\n",
		s.VPN.Service, s.VPN.InterfaceReady, s.VPN.Applied, s.VPN.Ready, s.PacketsWritten, s.PacketsDropped)
	if s.Network != nil {
		fmt.Fprintf(&b, "Underlying network: interface=%q online=%v\n", s.Network.Interface, s.Network.Online)
	}
	fmt.Fprintf(&b, "VPN interface addresses (transport only, not tailnet identities): %v\n\nProfiles (by local profile ID):\n", s.InterfaceAddrs)
	for _, p := range s.Profiles {
		fmt.Fprintf(&b, "  %s role=%s state=%s defaultDNS=%v preferred=%v taildrop=%s", diagLabel(p.Profile.ID), p.Role, p.State, p.DefaultDNS, p.Preferred, p.Taildrop)
		if p.Error != "" {
			fmt.Fprintf(&b, " error=%q", scrubText(p.Error))
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "Overlapping prefixes: %d\n", len(s.Overlaps))
	if s.Gateway != nil {
		g := *s.Gateway
		g.LastWriteError, g.LastReadError, g.StopCause = scrubText(g.LastWriteError), scrubText(g.LastReadError), scrubText(g.StopCause)
		dest := g.RecentFailures
		g.RecentFailures = nil
		gs, _ := json.MarshalIndent(g, "", "  ")
		fmt.Fprintf(&b, "\nGateway:\n%s\n", gs)
		if includeDestinations && s.DestDiagnostics && len(dest) > 0 {
			b.WriteString("\nWARNING: the following failed destinations were included on request. They are tailnet or internet addresses this phone tried to reach.\n")
			for _, f := range dest {
				fmt.Fprintf(&b, "  %s %s %s: %s\n", f.At.UTC().Format(time.RFC3339), f.Proto, f.Destination, scrubText(f.Error))
			}
		}
	}
	if s.DNS != nil {
		ds, _ := json.MarshalIndent(s.DNS, "", "  ")
		fmt.Fprintf(&b, "DNS:\n%s\n", ds)
	}
	b.WriteString("\nEvents (oldest first):\n")
	m.diag.writeText(&b)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Write(b.Bytes())
}

// The fake-TUN primary must reject unsolicited flows, matching tsnet rather
// than netstack's default forwarding to host loopback services. Established
// outbound endpoints and backend-owned services retain their native handling.
func configureExperimentalNetstack(ns *netstack.Impl) {
	ns.DisableInboundTransit()
	ns.GetTCPHandlerForFlow = func(src, dst netip.AddrPort) (func(net.Conn), bool) { return nil, true }
	ns.GetUDPHandlerForFlow = func(src, dst netip.AddrPort) (func(nettype.ConnPacketConn), bool) { return nil, true }
}

func (m *androidProfiles) primaryTaildropStatus(id ipn.ProfileID) string {
	if profileShareFileHelpers() != nil && id != "" {
		return "ready"
	}
	return "unavailable"
}
