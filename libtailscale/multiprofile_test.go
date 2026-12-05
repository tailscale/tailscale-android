// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
//go:build ts_android_multi_profile

package libtailscale

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tailscale.com/control/controlclient"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnlocal"
	"tailscale.com/ipn/store/mem"
	"tailscale.com/net/dns"
	"tailscale.com/net/netmon"
	"tailscale.com/net/tsdial"
	"tailscale.com/tailcfg"
	"tailscale.com/tsd"
	"tailscale.com/types/logger"
	"tailscale.com/types/logid"
	"tailscale.com/types/persist"
	"tailscale.com/wgengine"
	"tailscale.com/wgengine/netstack"
	"tailscale.com/wgengine/router"
	"testing"
)

type experimentContext struct {
	AppContext
	values map[string]string
}

func (c experimentContext) DecryptFromPref(k string) (string, error) { return c.values[k], nil }
func (c experimentContext) EncryptToPref(k, v string) error          { c.values[k] = v; return nil }
func TestExperimentalOptIn(t *testing.T) {
	c := experimentContext{values: map[string]string{}}
	if experimentalEnabled(c) {
		t.Fatal("enabled by default")
	}
	m := &androidProfiles{b: &backend{appCtx: c}}
	for _, tt := range []struct {
		query   string
		code    int
		enabled bool
	}{
		{"action=enable&enabled=garbage", 400, false},
		{"action=enable&enabled=true", 200, true},
		{"action=connect&profile=work", 409, true},
		{"action=enable&enabled=false", 200, false},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/localapi/v0/profile-network?"+tt.query, nil)
		m.ServeHTTP(w, r)
		if w.Code != tt.code || experimentalEnabled(c) != tt.enabled {
			t.Fatalf("%s: status %d enabled %v", tt.query, w.Code, experimentalEnabled(c))
		}
	}
	if appEngineTUN(&backend{experimentalMode: true}) != nil {
		t.Fatal("experimental engine got VPN TUN")
	}
}

func TestExperimentalRejectsUnsolicitedFlows(t *testing.T) {
	_, _, sys := syntheticBackendWithSystem(t)
	ns, err := netstack.Create(logger.Discard, sys.Tun.Get(), sys.Engine.Get(), sys.MagicSock.Get(), sys.Dialer.Get(), sys.DNSManager.Get(), sys.ProxyMapper())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ns.Close() })
	configureExperimentalNetstack(ns)
	src := netip.MustParseAddrPort("100.64.0.1:10000")
	dst := netip.MustParseAddrPort("100.64.0.2:8080")
	if h, intercept := ns.GetTCPHandlerForFlow(src, dst); h != nil || !intercept {
		t.Fatal("TCP could forward to localhost")
	}
	if h, intercept := ns.GetUDPHandlerForFlow(src, dst); h != nil || !intercept {
		t.Fatal("UDP could forward to localhost")
	}
}

// syntheticBackend is a stopped backend over a synthetic saved catalog: home
// is current, work is saved, and pending never finished login. No phone state,
// credentials or control servers are used.
func syntheticBackend(t *testing.T) (*ipnlocal.LocalBackend, map[ipn.ProfileID]ipn.LoginProfile) {
	t.Helper()
	lb, profiles, _ := syntheticBackendWithSystem(t)
	return lb, profiles
}

func syntheticBackendWithSystem(t *testing.T) (*ipnlocal.LocalBackend, map[ipn.ProfileID]ipn.LoginProfile, *tsd.System) {
	t.Helper()
	st := new(mem.Store)
	profiles := map[ipn.ProfileID]ipn.LoginProfile{}
	for i, id := range []ipn.ProfileID{"home", "work", "third", "pending"} {
		p := ipn.LoginProfile{ID: id, Key: ipn.StateKey("profile-" + id), Name: string(id) + "@example.test", ControlURL: "http://127.0.0.1:1"}
		prefs := ipn.NewPrefs()
		prefs.WantRunning = false
		prefs.ControlURL = p.ControlURL
		if id != "pending" {
			p.NodeID = tailcfg.StableNodeID("n" + id)
			p.UserProfile = tailcfg.UserProfile{ID: tailcfg.UserID(i + 1), LoginName: p.Name}
			prefs.Persist = &persist.Persist{NodeID: p.NodeID, UserProfile: p.UserProfile}
		} else {
			prefs.LoggedOut = true
		}
		profiles[id] = p
		b, e := json.Marshal(prefs)
		if e != nil {
			t.Fatal(e)
		}
		st.WriteState(p.Key, b)
	}
	b, _ := json.Marshal(profiles)
	st.WriteState(ipn.KnownProfilesStateKey, b)
	st.WriteState(ipn.CurrentProfileStateKey, []byte("profile-home"))
	st.WriteState(ipn.ServerModeStartKey, []byte("profile-home"))
	sys := tsd.NewSystem()
	sys.Set(st)
	eng, err := wgengine.NewFakeUserspaceEngine(logger.Discard, sys.Set, sys.HealthTracker.Get(), sys.UserMetricsRegistry(), sys.Bus.Get())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(eng.Close)
	sys.Set(eng)
	if _, ok := sys.Dialer.GetOK(); !ok {
		d := tsdial.NewDialer(netmon.NewStatic())
		d.SetBus(sys.Bus.Get())
		sys.Set(d)
	}
	lb, err := ipnlocal.NewLocalBackend(logger.Discard, logid.PublicID{}, sys, controlclient.LocalBackendStartKeyOSNeutral)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lb.Shutdown)
	lb.SetVarRoot(t.TempDir())
	if lb.CurrentProfile().ID() != "home" {
		t.Fatal("saved fixture profile was not loaded")
	}
	return lb, profiles, sys
}

// Exercise the native saved-profile extension startup that crashed on Android:
// the app registers Taildrop globally, but secondary backends had no SAF
// adapter. Without a profile storage factory, receiving stays disabled.
func TestExperimentalSavedProfileStartupWithoutSAF(t *testing.T) {
	profileFileHelpers.Store(nil)
	lb, profiles := syntheticBackend(t)
	m := newAndroidProfiles(&backend{backend: lb})
	if err := m.configureProfile(view(profiles["work"]), lb); err != nil {
		t.Fatal(err)
	}
	if m.taildrop["work"] != "unavailable" {
		t.Fatalf("taildrop status %q", m.taildrop["work"])
	}
	if err := lb.Start(ipn.Options{}); err != nil {
		t.Fatal(err)
	}
}

type fakeProfileFiles struct {
	ShareFileHelper
	dirs     []string
	noFolder bool
}

func (f *fakeProfileFiles) FolderAvailable() bool { return !f.noFolder }

func (f *fakeProfileFiles) ForProfile(dir string) (ShareFileHelper, error) {
	f.dirs = append(f.dirs, dir)
	return f, nil
}

// Each secondary gets its own Taildrop directory before its backend starts;
// the primary's root adapter is never reused.
func TestExperimentalProfileScopedTaildrop(t *testing.T) {
	files := &fakeProfileFiles{}
	SetProfileShareFileHelpers(files)
	t.Cleanup(func() { profileFileHelpers.Store(nil) })
	lb, profiles := syntheticBackend(t)
	m := newAndroidProfiles(&backend{backend: lb})
	if err := m.configureProfile(view(profiles["work"]), lb); err != nil {
		t.Fatal(err)
	}
	if err := lb.Start(ipn.Options{}); err != nil {
		t.Fatal(err)
	}
	if m.taildrop["work"] != "ready" || len(files.dirs) != 1 || files.dirs[0] != taildropProfileDir(view(profiles["work"])) {
		t.Fatalf("status %q dirs %v", m.taildrop["work"], files.dirs)
	}
	// The directory depends only on the profile ID: not on the login name,
	// which is empty during onboarding and may change later.
	home, work := taildropDirName("home"), taildropDirName("work")
	if home == work || work != "Tailscale work" || strings.Contains(work, "@") {
		t.Fatalf("directory names %q %q", home, work)
	}
	if n := taildropDirName("../../a/b:c d"); strings.ContainsAny(n[len("Tailscale "):], "/\\: .") {
		t.Fatalf("unsafe directory %q", n)
	}
}

// Turning the mode on with a saved account records it for attachment when the
// app restarts, without switching the primary profile.
func TestExperimentalEnableWithProfile(t *testing.T) {
	c := experimentContext{values: map[string]string{}}
	lb, _ := syntheticBackend(t)
	m := newAndroidProfiles(&backend{backend: lb, appCtx: c})
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("POST", "/localapi/v0/profile-network?action=enable&enabled=true&profile=work", nil))
	if w.Code != 200 || !experimentalEnabled(c) {
		t.Fatalf("enable: %d %s", w.Code, w.Body)
	}
	saved, err := lb.ProfileNetworkConfig()
	if err != nil || saved.Primary != "home" || len(saved.Secondary) != 1 || saved.Secondary[0] != "work" || saved.Preferred != "home" {
		t.Fatalf("saved selection %+v %v", saved, err)
	}
	if lb.CurrentProfile().ID() != "home" {
		t.Fatal("primary switched")
	}
	w = httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("POST", "/localapi/v0/profile-network?action=enable&enabled=true&profile=home", nil))
	if w.Code != 400 {
		t.Fatalf("primary as secondary: %d", w.Code)
	}
	// Status lists the primary and saved accounts, not unfinished logins.
	w = httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest("GET", "/localapi/v0/profile-network", nil))
	if strings.Contains(w.Body.String(), `"overlaps":null`) || strings.Contains(w.Body.String(), `"logins":null`) {
		t.Fatalf("null lists break the app decoder: %s", w.Body)
	}
	var st uiStatus
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	var roles []string
	for _, p := range st.Profiles {
		if p.Profile.ID == "third" && p.SavedSelection {
			t.Fatal("third saved account was implicitly selected")
		}
		roles = append(roles, string(p.Profile.ID)+":"+p.Role)
	}
	if strings.Join(roles, ",") != "home:primary,third:saved,work:saved" || !st.RestartRequired || st.VPN.State != "off" || st.Saved == nil {
		t.Fatalf("status %v %+v", roles, st)
	}
}

// Unchanged VPN configurations are not resent each tick.
func TestExperimentalApplyDeduplicates(t *testing.T) {
	calls := 0
	m := newAndroidProfiles(&backend{settings: func(*router.Config, *dns.OSConfig) error { calls++; return nil }})
	for range 3 {
		m.apply(blackholeVPNConfig(), vpnDNSConfig())
	}
	cfg := blackholeVPNConfig()
	cfg.Routes = cfg.Routes[:1]
	m.apply(cfg, vpnDNSConfig())
	if calls != 2 {
		t.Fatalf("settings called %d times", calls)
	}
}

func TestDiagLogBoundedPersistentCoalesced(t *testing.T) {
	dir := t.TempDir()
	l := newDiagLog(dir)
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }
	for range 5 {
		l.warn("gateway", "", "write failed", errors.New("bad file descriptor"))
		now = now.Add(time.Second)
	}
	if ev := l.recent(10); len(ev) != 1 || ev[0].Repeats != 4 {
		t.Fatalf("coalescing: %+v", ev)
	}
	for i := range diagMaxEvents * 3 {
		now = now.Add(2 * diagCoalesce)
		l.info("network", "", fmt.Sprintf("event %d %s", i, strings.Repeat("x", 600)))
	}
	if n := len(l.recent(diagMaxEvents * 2)); n != diagMaxEvents {
		t.Fatalf("in-memory events %d", n)
	}
	for _, f := range []string{diagFileName, diagFileName + ".1"} {
		fi, err := os.Stat(filepath.Join(dir, f))
		if err != nil || fi.Size() > diagMaxFileSize {
			t.Fatalf("%s: %v %v", f, fi, err)
		}
	}
	reloaded := newDiagLog(dir)
	got := reloaded.recent(1)
	if len(got) != 1 || !strings.HasPrefix(got[0].Message, fmt.Sprintf("event %d ", diagMaxEvents*3-1)) {
		t.Fatalf("reloaded newest %+v", got)
	}
	reloaded.clear()
	if len(newDiagLog(dir).recent(1)) != 0 {
		t.Fatal("clear kept events")
	}
}

func view(p ipn.LoginProfile) ipn.LoginProfileView { return p.View() }

// Account attachment owns ProfileNetwork's mutex while configuring Taildrop.
// Status polling owns the UI mutex before reading ProfileNetwork. Taking that
// UI mutex in the configuration callback would invert the lock order.
func TestExperimentalProfileConfigurationDoesNotWaitForStatus(t *testing.T) {
	profileFileHelpers.Store(nil)
	lb, profiles := syntheticBackend(t)
	m := newAndroidProfiles(&backend{backend: lb})
	m.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- m.configureProfile(view(profiles["work"]), lb) }()
	select {
	case err := <-done:
		m.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		m.mu.Unlock()
		<-done
		t.Fatal("profile configuration waited for the status mutex")
	}
}
