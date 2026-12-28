// Copyright (c) Tailscale Inc & AUTHORS
// SPDX-License-Identifier: BSD-3-Clause

package libtailscale

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"sync"
	"sync/atomic"

	"tailscale.com/drive/driveimpl"
	_ "tailscale.com/feature/condregister"
	"tailscale.com/feature/taildrop"
	"tailscale.com/hostinfo"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnauth"
	"tailscale.com/ipn/ipnlocal"
	"tailscale.com/ipn/localapi"
	"tailscale.com/logtail"
	"tailscale.com/net/dns"
	"tailscale.com/net/netmon"
	"tailscale.com/net/netns"
	"tailscale.com/net/tsdial"
	"tailscale.com/paths"
	"tailscale.com/tsd"
	"tailscale.com/types/logger"
	"tailscale.com/types/logid"
	"tailscale.com/util/eventbus"
	"tailscale.com/wgengine"
	"tailscale.com/wgengine/netstack"
	"tailscale.com/wgengine/router"
)

type App struct {
	dataDir string

	// passes along SAF file information for the taildrop manager
	directFileRoot  string
	shareFileHelper ShareFileHelper

	// appCtx is a global reference to the com.tailscale.ipn.App instance.
	appCtx AppContext

	store             *stateStore
	policyStore       *syspolicyStore
	logIDPublicAtomic atomic.Pointer[logid.PublicID]

	localAPIHandler http.Handler
	backend         *ipnlocal.LocalBackend
	ready           sync.WaitGroup
	backendMu       sync.Mutex

	// logger is the logtail logger whose uploads follow the user's
	// IsClientLoggingEnabled preference. Populated once runBackend wires
	// up the backend; nil before then.
	logger atomic.Pointer[logtail.Logger]
}

func start(dataDir, directFileRoot string, hwAttestationPref bool, appCtx AppContext) Application {
	defer func() {
		if p := recover(); p != nil {
			log.Printf("panic in Start %s: %s", p, debug.Stack())
			panic(p)
		}
	}()

	initLogging(appCtx)
	// Set XDG_CACHE_HOME to make os.UserCacheDir work.
	if _, exists := os.LookupEnv("XDG_CACHE_HOME"); !exists {
		cachePath := filepath.Join(dataDir, "cache")
		os.Setenv("XDG_CACHE_HOME", cachePath)
	}
	// Set XDG_CONFIG_HOME to make os.UserConfigDir work.
	if _, exists := os.LookupEnv("XDG_CONFIG_HOME"); !exists {
		cfgPath := filepath.Join(dataDir, "config")
		os.Setenv("XDG_CONFIG_HOME", cfgPath)
	}
	// Set HOME to make os.UserHomeDir work.
	if _, exists := os.LookupEnv("HOME"); !exists {
		os.Setenv("HOME", dataDir)
	}

	return newApp(dataDir, directFileRoot, hwAttestationPref, appCtx)
}

type backend struct {
	engine     wgengine.Engine
	backend    *ipnlocal.LocalBackend
	sys        *tsd.System
	devices    *multiTUN
	settings   settingsFunc
	lastCfg    *router.Config
	lastDNSCfg *dns.OSConfig
	netMon     *netmon.Monitor
	vpnFacade  *VPNFacade

	logIDPublic logid.PublicID
	logger      *logtail.Logger

	bus *eventbus.Bus

	// avoidEmptyDNS controls whether to use fallback nameservers
	// when no nameservers are provided by Tailscale.
	avoidEmptyDNS bool

	appCtx           AppContext
	experimentalMode bool
	// These callbacks report whether a live composition refreshed the primary.
	// False retains primary-only handling while the composition is unavailable.
	experimentalRebind         func() bool
	experimentalNetworkChanged func() bool
	// experimentalEvent, if set, records VPN service and network transitions.
	experimentalEvent func(kind, msg string, err error)
	// tunGeneration counts VPN interfaces established by updateTUN.
	tunGeneration atomic.Uint64
	// vpnServiceUp reports whether runBackend holds an Android VpnService.
	vpnServiceUp atomic.Bool
	// tunReady reports whether the last updateTUN for the current service
	// established an interface; tunErr holds the last establish failure.
	tunReady atomic.Bool
	tunErr   atomic.Pointer[string]
	// experimentalWake, if set, asks the experimental coordinator to
	// re-evaluate the VPN lifecycle now. It must not block.
	experimentalWake func()

	// androidNetwork is the last network snapshot applied by runBackend. DNS
	// recompilation reads its DNS config rather than Kotlin's newer queued state.
	androidNetworkMu sync.RWMutex
	androidNetwork   networkState
}

func (b *backend) applyAndroidNetworkChange(change networkState) {
	b.androidNetworkMu.Lock()
	if change.networkHandle == 0 {
		// Keep the last DNS servers while offline; the new network will replace
		// them when its LinkProperties arrive.
		change.dnsConfig = b.androidNetwork.dnsConfig
	}
	old := b.androidNetwork
	b.androidNetwork = change
	b.androidNetworkMu.Unlock()
	if b.experimentalEvent != nil {
		switch {
		case change.networkHandle == 0:
			b.experimentalEvent("network", "Underlying network lost", nil)
		case change.networkHandle != old.networkHandle:
			b.experimentalEvent("network", fmt.Sprintf("Underlying network changed to %q", change.ifname), nil)
		case change.dnsConfig != old.dnsConfig:
			b.experimentalEvent("network", "Underlying network DNS changed", nil)
		}
	}

	netmon.UpdateLastKnownDefaultGateway(change.gateway)
	b.NetworkChanged(change.ifname)
}

// rebindTransports gives the composition sole ownership of the primary rebind
// when it exists. During restoration (or in an ordinary build), only the
// primary backend is available.
func (b *backend) rebindTransports() {
	if b.experimentalRebind != nil && b.experimentalRebind() {
		return
	}
	b.backend.DebugRebind()
	if b.experimentalMode {
		b.backend.DebugReSTUN()
	}
}

type settingsFunc func(*router.Config, *dns.OSConfig) error

func (a *App) runBackend(ctx context.Context, hardwareAttestation bool) error {
	paths.AppSharedDir.Store(a.dataDir)
	hostinfo.SetOSVersion(a.osVersion())
	hostinfo.SetPackage(a.appCtx.GetInstallSource())
	deviceModel := a.deviceName()
	if a.isChromeOS() {
		deviceModel = "ChromeOS: " + deviceModel
	}
	hostinfo.SetDeviceModel(deviceModel)
	hostinfo.SetHostnameFn(func() (string, error) {
		return a.deviceName(), nil
	})

	type configPair struct {
		rcfg *router.Config
		dcfg *dns.OSConfig
	}
	configs := make(chan configPair)
	configErrs := make(chan error)
	b, err := a.newBackend(a.dataDir, a.appCtx, a.store, func(rcfg *router.Config, dcfg *dns.OSConfig) error {
		if rcfg == nil {
			return nil
		}
		configs <- configPair{rcfg, dcfg}
		return <-configErrs
	})
	if err != nil {
		return err
	}
	a.logIDPublicAtomic.Store(&b.logIDPublic)
	a.logger.Store(b.logger)
	a.backend = b.backend
	if hardwareAttestation {
		a.backend.SetHardwareAttested()
	}
	defer b.CloseTUNs()

	hc := localapi.HandlerConfig{
		Actor:    ipnauth.Self,
		Backend:  b.backend,
		Logf:     log.Printf,
		LogID:    *a.logIDPublicAtomic.Load(),
		EventBus: b.bus,
	}
	h := localapi.NewHandler(hc)
	h.PermitRead = true
	h.PermitWrite = true
	a.localAPIHandler = h

	a.ready.Done()

	// Contrary to the documentation for VpnService.Builder.addDnsServer,
	// ChromeOS doesn't fall back to the underlying network nameservers if
	// we don't provide any.
	b.avoidEmptyDNS = a.isChromeOS()

	var (
		cfg                      configPair
		state                    ipn.State
		lastAndroidNetworkHandle int64
		lastAndroidIfname        string
	)

	dnsRefresh := make(chan struct{}, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-dnsRefresh:
				if err := b.sys.DNSManager.Get().RecompileDNSConfig(); err != nil {
					if !errors.Is(err, dns.ErrNoDNSConfig) {
						log.Printf("RecompileDNSConfig after Android network change: %v", err)
					}
					continue
				}
				// SetDNS only caches the VPN DNS configuration. Flush it to the
				// VPN builder, as the engine does after a major link change.
				if err := b.vpnFacade.ReconfigureVPN(); err != nil {
					log.Printf("ReconfigureVPN after Android DNS change: %v", err)
				}
			}
		}
	}()

	stateCh := make(chan ipn.State)
	go b.backend.WatchNotifications(ctx, ipn.NotifyInitialPrefs|ipn.NotifyInitialState|ipn.NotifyNoNetMap, func() {}, func(notify *ipn.Notify) bool {
		if notify.State != nil {
			stateCh <- *notify.State
		}
		return true
	})
	for {
		select {
		case s := <-stateCh:
			state = s
			if state >= ipn.Starting && vpnService.service != nil && b.isConfigNonNilAndDifferent(cfg.rcfg, cfg.dcfg) {
				// On state change, check if there are router or config changes requiring an update to VPNBuilder
				if err := b.updateTUN(cfg.rcfg, cfg.dcfg); err != nil {
					if errors.Is(err, errMultipleUsers) {
						// TODO: surface error to user
					}
					a.closeVpnService(err, b)
				}
			}
		case c := <-configs:
			cfg = c
			if vpnService.service == nil && b.experimentalMode {
				// The coordinator must not treat a config with no VPN service
				// as installed. runBackend applies it when a service starts.
				configErrs <- errVPNServiceAbsent
				break
			}
			if vpnService.service == nil || !b.isConfigNonNilAndDifferent(cfg.rcfg, cfg.dcfg) {
				configErrs <- nil
				break
			}
			configErrs <- b.updateTUN(cfg.rcfg, cfg.dcfg)
		case s := <-onVPNRequested:
			if vpnService.service != nil && vpnService.service.ID() == s.ID() {
				// Still the same VPN instance, do nothing
				break
			}
			netns.SetAndroidProtectFunc(func(fd int) error {
				if !s.Protect(int32(fd)) {
					// TODO(bradfitz): return an error back up to netns if this fails, once
					// we've had some experience with this and analyzed the logs over a wide
					// range of Android phones. For now we're being paranoid and conservative
					// and do the JNI call to protect best effort, only logging if it fails.
					// The risk of returning an error is that it breaks users on some Android
					// versions even when they're not using exit nodes. I'd rather the
					// relatively few number of exit node users file bug reports if Tailscale
					// doesn't work and then we can look for this log print.
					if b.experimentalMode {
						return errors.New("experimental VPN socket protection failed")
					}
					log.Printf("[unexpected] VpnService.protect(%d) returned false", fd)
				}
				return nil // even on error. see big TODO above.
			})
			netns.SetAndroidBindToNetworkFunc(func(fd int) error {
				if ok := a.appCtx.BindSocketToNetwork(int32(fd)); !ok {
					if b.experimentalMode {
						return errors.New("experimental VPN socket binding failed")
					}
					log.Printf("[unexpected] IPNService.bindSocketToNetwork(%d) returned false", fd)
				}
				return nil
			})
			log.Printf("onVPNRequested: rebind required")
			// TODO(catzkorn): When we start the android application
			// we bind sockets before we have access to the VpnService.protect()
			// function which is needed to avoid routing loops. When we activate
			// the service we get access to the protect, but do not retrospectively
			// protect the sockets already opened, which breaks connectivity.
			// As a temporary fix, we rebind and protect the magicsock.Conn on connect
			// which restores connectivity.
			// See https://github.com/tailscale/corp/issues/13814
			b.rebindTransports()
			if b.experimentalEvent != nil {
				b.experimentalEvent("vpn", "VPN service started; transports rebound", nil)
			}

			vpnService.service = s
			b.setVPNService(true)

			if state >= ipn.Starting && b.isConfigNonNilAndDifferent(cfg.rcfg, cfg.dcfg) {
				if err := b.updateTUN(cfg.rcfg, cfg.dcfg); err != nil {
					a.closeVpnService(err, b)
				}
			}
		case s := <-onDisconnect:
			if vpnService.service != nil && vpnService.service.ID() == s.ID() {
				b.CloseTUNs()
				netns.SetAndroidProtectFunc(nil)
				netns.SetAndroidBindToNetworkFunc(nil)
				vpnService.service = nil
				b.setVPNService(false)
				if b.experimentalEvent != nil {
					b.experimentalEvent("vpn", "VPN service disconnected", nil)
				}
			}
		case <-networkStates.pending:
			change := networkStates.peek()
			b.applyAndroidNetworkChange(change)
			if change.networkHandle == 0 {
				// Keep the last physical network identity so a replacement using
				// the same interface name still gets a fresh socket binding.
				break
			}
			if lastAndroidNetworkHandle != 0 &&
				lastAndroidNetworkHandle != change.networkHandle &&
				lastAndroidIfname == change.ifname && change.ifname != "" {
				b.rebindTransports()
				if b.experimentalEvent != nil {
					b.experimentalEvent("network", "Replacement network on the same interface; transports rebound", nil)
				}
			}
			lastAndroidNetworkHandle = change.networkHandle
			lastAndroidIfname = change.ifname
			// A DNS-only LinkProperties change might not produce a major netmon
			// event. Recompile and reconfigure outside this loop because
			// ReconfigureVPN sends a config back to the loop.
			select {
			case dnsRefresh <- struct{}{}:
			default:
			}
		}
	}
}

func (a *App) newBackend(dataDir string, appCtx AppContext, store *stateStore,
	settings settingsFunc) (*backend, error) {

	sys := tsd.NewSystem()
	sys.Set(store)

	if pemData, err := appCtx.GetUserCACertsPEM(); err != nil {
		log.Printf("GetUserCACertsPEM: %v", err)
	} else if len(pemData) > 0 {
		pool, err := x509.SystemCertPool()
		if err != nil {
			log.Printf("x509.SystemCertPool: %v; using empty pool", err)
			pool = x509.NewCertPool()
		}
		if pool.AppendCertsFromPEM(pemData) {
			sys.ExtraRootCAs = pool
			log.Printf("loaded user CA certificates into ExtraRootCAs")
		} else {
			log.Printf("failed to parse any user CA certificates from PEM data")
		}
	}

	logf := logger.Logf(log.Printf)
	b := &backend{
		devices:  newTUNDevices(),
		settings: settings,
		appCtx:   appCtx,
		bus:      sys.Bus.Get(),
	}

	var logID logid.PrivateID
	logID.UnmarshalText([]byte("dead0000dead0000dead0000dead0000dead0000dead0000dead0000dead0000"))
	storedLogID, err := store.read(logPrefKey)
	// In all failure cases we ignore any errors and continue with the dead value above.
	if err != nil || storedLogID == nil {
		// Read failed or there was no previous log id.
		newLogID, err := logid.NewPrivateID()
		if err == nil {
			logID = newLogID
			enc, err := newLogID.MarshalText()
			if err == nil {
				store.write(logPrefKey, enc)
			}
		}
	} else {
		logID.UnmarshalText([]byte(storedLogID))
	}

	netMon, err := netmon.New(b.bus, logf)
	if err != nil {
		log.Printf("netmon.New: %v", err)
	}
	b.netMon = netMon
	b.setupLogs(dataDir, logID, logf, sys.HealthTracker.Get(), a.isClientLoggingEnabled())
	dialer := new(tsdial.Dialer)
	vf := &VPNFacade{
		SetBoth:           b.setCfg,
		GetBaseConfigFunc: b.getDNSBaseConfig,
	}
	b.vpnFacade = vf
	b.experimentalMode = experimentalEnabled(appCtx)
	if b.experimentalMode {
		vf.SetBoth = func(*router.Config, *dns.OSConfig) error { return nil }
	}
	engine, err := wgengine.NewUserspaceEngine(logf, wgengine.Config{
		Tun:            appEngineTUN(b),
		Router:         vf,
		DNS:            vf,
		ReconfigureVPN: vf.ReconfigureVPN,
		Dialer:         dialer,
		ExtraRootCAs:   sys.ExtraRootCAs,
		SetSubsystem:   sys.Set,
		NetMon:         b.netMon,
		HealthTracker:  sys.HealthTracker.Get(),
		Metrics:        sys.UserMetricsRegistry(),
		DriveForLocal:  driveimpl.NewFileSystemForLocal(logf),
		EventBus:       sys.Bus.Get(),
	})
	if err != nil {
		return nil, fmt.Errorf("runBackend: NewUserspaceEngine: %v", err)
	}
	sys.Set(engine)
	b.logIDPublic = logID.Public()
	ns, err := netstack.Create(logf, sys.Tun.Get(), engine, sys.MagicSock.Get(), dialer, sys.DNSManager.Get(), sys.ProxyMapper())
	if err != nil {
		return nil, fmt.Errorf("netstack.Create: %w", err)
	}
	sys.Set(ns)
	ns.ProcessLocalIPs = b.experimentalMode // let Android kernel handle it; VpnBuilder sets this up
	ns.ProcessSubnets = true                // for Android-being-an-exit-node support
	sys.NetstackRouter.Set(true)
	if w, ok := sys.Tun.GetOK(); ok {
		w.Start()
	}
	lb, err := ipnlocal.NewLocalBackend(logf, logID.Public(), sys, 0)
	if ext, ok := ipnlocal.GetExt[*taildrop.Extension](lb); ok {
		ext.SetFileOps(newAndroidFileOps(a.shareFileHelper))
	}

	if err != nil {
		engine.Close()
		return nil, fmt.Errorf("runBackend: NewLocalBackend: %v", err)
	}
	if err := ns.Start(lb); err != nil {
		return nil, fmt.Errorf("startNetstack: %w", err)
	}
	if b.logger != nil {
		lb.SetLogUploader(b.logger)
		lb.SetLogFlusher(b.logger.StartFlush)
	}
	b.engine = engine
	b.backend = lb
	b.sys = sys
	initializeExperimental(b, ns, dialer)
	go func() {
		err := lb.Start(ipn.Options{})
		if err != nil {
			log.Printf("Failed to start LocalBackend, panicking: %s", err)
			panic(err)
		}
		a.ready.Done()
	}()
	return b, nil
}

func (a *App) watchFileOpsChanges() {
	for {
		select {
		case helper := <-onShareFileHelper:
			log.Printf("Got ShareFileHelper")
			a.shareFileHelper = helper
		}
	}
}

func (b *backend) isConfigNonNilAndDifferent(rcfg *router.Config, dcfg *dns.OSConfig) bool {
	if reflect.DeepEqual(rcfg, b.lastCfg) && reflect.DeepEqual(dcfg, b.lastDNSCfg) {
		b.logger.Logf("isConfigNonNilAndDifferent: no change to Routes or DNS, ignore")
		return false
	}
	return rcfg != nil
}

func (a *App) closeVpnService(err error, b *backend) {
	log.Printf("VPN update failed: %v", err)

	mp := new(ipn.MaskedPrefs)
	mp.WantRunning = false
	mp.WantRunningSet = true

	if _, localApiErr := a.EditPrefs(*mp); localApiErr != nil {
		log.Printf("localapi edit prefs error %v", localApiErr)
	}

	b.CloseTUNs()

	vpnService.service.DisconnectVPN()
	vpnService.service = nil
	b.setVPNService(false)
}

// errVPNServiceAbsent is returned to the experimental coordinator when it
// applies a VPN configuration while no VpnService is running.
var errVPNServiceAbsent = errors.New("VPN service is not running")

// setVPNService records whether an Android VpnService is held and wakes the
// experimental coordinator, which ties other tailnets to the VPN's lifetime.
func (b *backend) setVPNService(up bool) {
	b.vpnServiceUp.Store(up)
	if !up {
		b.tunReady.Store(false)
	}
	if b.experimentalWake != nil {
		b.experimentalWake()
	}
}

// currentAndroidNetwork summarizes the last applied underlying network,
// without addresses or DNS servers.
func (b *backend) currentAndroidNetwork() *androidNetworkSummary {
	b.androidNetworkMu.RLock()
	defer b.androidNetworkMu.RUnlock()
	return &androidNetworkSummary{Interface: b.androidNetwork.ifname, Online: b.androidNetwork.networkHandle != 0}
}
