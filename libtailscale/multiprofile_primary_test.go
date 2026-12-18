// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
//go:build ts_android_multi_profile

package libtailscale

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnlocal"
	"tailscale.com/net/dns"
	"tailscale.com/tsnet"
	"tailscale.com/wgengine/router"
)

func primaryHarness(t *testing.T) *lifecycleHarness {
	h := newLifecycleHarness(t)
	if err := h.m.b.backend.SaveProfileNetworkConfig(ipnlocal.ProfileNetworkConfig{Primary: "home", Secondary: []ipn.ProfileID{"work"}, Preferred: "home"}); err != nil {
		t.Fatal(err)
	}
	h.forwarding()
	_, profiles := syntheticBackend(t)
	h.nets[0].status = &tsnet.ProfileNetworkStatus{Primary: "home", Preferred: "home", Profiles: []tsnet.ProfileNetworkMember{
		{Profile: profiles["home"], State: ipn.Running}, {Profile: profiles["work"], State: ipn.Running},
	}}
	return h
}
func waitPrimaryChange(t *testing.T, m *androidProfiles) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m.mu.Lock()
		done := m.changingPrimary == ""
		m.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("primary change did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestPrimaryChangeKeepsVPNAndSelection(t *testing.T) {
	h := primaryHarness(t)
	n, g := h.nets[0], h.gateways[0]
	gate := make(chan struct{})
	n.closeGate = gate
	w := httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=make-primary&profile=work", nil))
	if w.Code != 202 {
		t.Fatalf("admission: %d %s", w.Code, w.Body)
	}
	// Forwarding is never claimed during the transition, and no second action
	// can race into a composition that is closing.
	if v := h.vpn(); v.Ready || v.State != "starting" {
		t.Fatalf("transition readiness: %+v", v)
	}
	w = httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=disconnect&profile=work", nil))
	if w.Code != 409 {
		t.Fatalf("concurrent action: %d", w.Code)
	}
	if h.m.b.backend.CurrentProfile().ID() != "home" {
		t.Fatal("changed identity before closing its runtime")
	}
	close(gate)
	waitPrimaryChange(t, h.m)
	if !n.closed.Load() || g.closed.Load() != 1 {
		t.Fatal("old data plane survived promotion")
	}
	if !h.m.b.vpnServiceUp.Load() || !h.m.b.tunReady.Load() {
		t.Fatal("VPN service/interface was stopped")
	}
	c, err := h.m.b.backend.ProfileNetworkConfig()
	if err != nil || c.Primary != "work" || c.Preferred != "home" || len(c.Secondary) != 1 || c.Secondary[0] != "home" {
		t.Fatalf("selection: %+v %v", c, err)
	}
	h.set(func(in *lifecycleInputs) { in.state = ipn.NoState })
	h.m.tick()
	if v := h.vpn(); v.State != "starting" || v.Message != "Changing primary account; reconnecting selected tailnets" {
		t.Fatalf("reconnection progress: %+v", v)
	}
	h.m.mu.Lock()
	if h.m.statusLocked().ChangingPrimary != "work" {
		t.Fatal("lost pending primary before reconnect")
	}
	h.m.mu.Unlock()
	h.set(func(in *lifecycleInputs) { in.state = ipn.Running })
	h.forwarding()
	h.m.mu.Lock()
	if h.m.pendingPrimary != "" {
		t.Fatal("pending primary not cleared when ready")
	}
	h.m.mu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	captureAll := false
	for _, c := range h.settings {
		if len(c.Routes) == 2 && c.Routes[0].Bits() == 0 && c.Routes[1].Bits() == 0 {
			captureAll = true
		}
	}
	if !captureAll {
		t.Fatal("did not retain capture-all protection")
	}
}

func TestPrimaryChangeFailuresRemainBlocked(t *testing.T) {
	for _, mode := range []string{"close", "apply", "revoke"} {
		t.Run(mode, func(t *testing.T) {
			h := primaryHarness(t)
			gate := make(chan struct{})
			h.nets[0].closeGate = gate
			switch mode {
			case "close":
				h.nets[0].closeErr = errors.New("fixture close failure")
			case "apply":
				h.m.b.settings = func(*router.Config, *dns.OSConfig) error { return errors.New("fixture apply failure") }
			}
			w := httptest.NewRecorder()
			h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=make-primary&profile=work", nil))
			if w.Code != 202 {
				t.Fatalf("admission: %d %s", w.Code, w.Body)
			}
			if mode == "revoke" {
				h.set(func(in *lifecycleInputs) { in.service = false })
				h.m.b.vpnServiceUp.Store(false)
			}
			close(gate)
			waitPrimaryChange(t, h.m)
			h.m.tick()
			h.m.mu.Lock()
			defer h.m.mu.Unlock()
			if h.m.network != nil || h.m.primaryError == "" || h.m.vpnStateLocked().Ready {
				t.Fatal("failed change published a working network")
			}
			if h.m.b.backend.CurrentProfile().ID() != "home" {
				t.Fatal("failed preflight changed primary")
			}
		})
	}
}

func TestPrimaryChangeRejectsUnreadyAccount(t *testing.T) {
	h := primaryHarness(t)
	for _, id := range []string{"home", "missing", "pending"} {
		w := httptest.NewRecorder()
		h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=make-primary&profile="+id, nil))
		if w.Code != 409 {
			t.Fatalf("%s: %d", id, w.Code)
		}
	}
	h.nets[0].status.Profiles[1].Error = "unsupported settings"
	w := httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=make-primary&profile=work", nil))
	if w.Code != 409 {
		t.Fatalf("quarantined account: %d", w.Code)
	}
}

func TestPrimaryReconnectTimeoutAllowsRecovery(t *testing.T) {
	h := primaryHarness(t)
	h.m.mu.Lock()
	h.m.teardownLocked("fixture primary restart")
	h.m.pendingPrimary = "work"
	h.m.primaryDeadline = time.Now().Add(-time.Second)
	h.m.mu.Unlock()
	h.set(func(in *lifecycleInputs) { in.state = ipn.NoState })
	h.m.tick()
	h.m.mu.Lock()
	if h.m.pendingPrimary != "" || h.m.primaryError == "" || h.m.vpnStateLocked().Ready {
		t.Fatal("reconnect timeout did not unblock recovery")
	}
	h.m.mu.Unlock()
	w := httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=retry-vpn", nil))
	if w.Code != 200 {
		t.Fatalf("retry after timeout: %d %s", w.Code, w.Body)
	}
	h.set(func(in *lifecycleInputs) { in.state = ipn.Running })
	h.forwarding()
}

// A saved catalog is not an attachment list. The third account is a separate
// selection; switching to it must not connect the pair, and switching back must
// restore exactly the original pair and its conflict preference.
func TestThreeAccountsSwitchPreservesExplicitSelections(t *testing.T) {
	h := primaryHarness(t)
	for _, query := range []string{"action=make-primary&profile=third", "action=use-account&profile=home"} {
		w := httptest.NewRecorder()
		h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?"+query, nil))
		if w.Code != 409 {
			t.Fatalf("wrong action admitted: %s %d", query, w.Code)
		}
	}
	w := httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=use-account&profile=third", nil))
	if w.Code != 202 {
		t.Fatalf("switch third: %d %s", w.Code, w.Body)
	}
	waitPrimaryChange(t, h.m)
	h.forwarding()
	if h.m.b.backend.CurrentProfile().ID() != "third" {
		t.Fatal("did not switch account")
	}
	c, err := h.m.b.backend.ProfileNetworkConfig()
	if err != nil || len(c.Secondary) != 0 {
		t.Fatalf("third inherited pair: %+v %v", c, err)
	}
	_, profiles := syntheticBackend(t)
	h.mu.Lock()
	n := h.nets[len(h.nets)-1]
	h.mu.Unlock()
	n.status = &tsnet.ProfileNetworkStatus{Primary: "third", Preferred: "third", Profiles: []tsnet.ProfileNetworkMember{{Profile: profiles["third"], State: ipn.Running}}}
	w = httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=use-account&profile=home", nil))
	if w.Code != 202 {
		t.Fatalf("return to pair: %d %s", w.Code, w.Body)
	}
	waitPrimaryChange(t, h.m)
	h.forwarding()
	c, err = h.m.b.backend.ProfileNetworkConfig()
	if err != nil || c.Primary != "home" || c.Preferred != "home" || len(c.Secondary) != 1 || c.Secondary[0] != "work" {
		t.Fatalf("pair selection changed: %+v %v", c, err)
	}
}

func TestSavedAccountSwitchRecoversUnavailableCurrent(t *testing.T) {
	for _, mode := range []string{"stopped", "primary-needs-login", "restore-failed", "unsupported-current"} {
		t.Run(mode, func(t *testing.T) {
			h := primaryHarness(t)
			if mode == "unsupported-current" {
				h.nets[0].routeErr = errors.New("unsupported current settings")
				h.m.tick()
			} else {
				h.set(func(in *lifecycleInputs) {
					if mode == "stopped" {
						in.service = false
						in.wantRunning = false
						in.state = ipn.Stopped
					} else {
						in.state = ipn.NeedsLogin
					}
				})
				h.until("old network closed", func() bool { return h.m.network == nil && h.m.closing == 0 })
				if mode == "restore-failed" {
					h.m.mu.Lock()
					h.m.networkErr = "fixture restore error"
					h.m.mu.Unlock()
				}
			}
			if mode == "stopped" {
				h.m.b.vpnServiceUp.Store(false)
				h.m.b.tunReady.Store(false)
			}
			w := httptest.NewRecorder()
			h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=use-account&profile=third", nil))
			if w.Code != 202 {
				t.Fatalf("recovery switch: %d %s", w.Code, w.Body)
			}
			waitPrimaryChange(t, h.m)
			if h.m.b.backend.CurrentProfile().ID() != "third" {
				t.Fatal("could not leave unavailable current account")
			}
			if mode == "stopped" && h.m.b.backend.Prefs().WantRunning() {
				t.Fatal("offline switch enabled the VPN")
			}
		})
	}
}

func TestUnsupportedSavedTargetDoesNotInterruptCurrentSelection(t *testing.T) {
	h := primaryHarness(t)
	var target ipn.LoginProfileView
	for _, p := range h.m.b.backend.ListProfiles() {
		if p.ID() == "third" {
			target = p
		}
	}
	r, err := h.m.b.backend.AcquireProfile("third")
	if err != nil {
		t.Fatal(err)
	}
	data, err := r.ReadState(target.Key())
	if err != nil {
		t.Fatal(err)
	}
	prefs := ipn.NewPrefs()
	if err := json.Unmarshal(data, prefs); err != nil {
		t.Fatal(err)
	}
	prefs.CorpDNS = false
	data, err = json.Marshal(prefs)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.WriteState(target.Key(), data); err != nil {
		t.Fatal(err)
	}
	r.Close()
	w := httptest.NewRecorder()
	h.m.ServeHTTP(w, httptest.NewRequest("POST", "/?action=use-account&profile=third", nil))
	if w.Code != 409 {
		t.Fatalf("unsupported target admitted: %d", w.Code)
	}
	if h.nets[0].closed.Load() || h.m.b.backend.CurrentProfile().ID() != "home" || !h.vpn().Ready {
		t.Fatal("target preflight interrupted healthy pair")
	}
}
