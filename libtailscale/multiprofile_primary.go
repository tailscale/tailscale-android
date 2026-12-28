// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause
//go:build ts_android_multi_profile

package libtailscale

import (
	"errors"
	"net/http"
	"time"

	"tailscale.com/ipn"
	"tailscale.com/tsnet"
)

// serveMakePrimary admits only a healthy selected account, with no outstanding
// membership/login work. The UI gets an immediate response and observes progress
// through status; it never has to restart the process or stop VpnService.
func (m *androidProfiles) serveMakePrimary(w http.ResponseWriter, id ipn.ProfileID) {
	m.servePrimaryChange(w, id, true)
}

// keepSelection promotes within the current group. A saved-account switch
// instead restores only that target account's independently saved selection.
func (m *androidProfiles) servePrimaryChange(w http.ResponseWriter, id ipn.ProfileID, keepSelection bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.b.experimentalMode || (keepSelection && (m.network == nil || !m.vpnStateLocked().Ready)) {
		httpError(w, "Connect the VPN before changing primary", http.StatusConflict)
		return
	}
	if len(m.busy) != 0 || (keepSelection && m.restoring) || m.closing != 0 {
		httpError(w, "Wait for the current account operation to finish", http.StatusConflict)
		return
	}
	if m.network != nil {
		for _, o := range m.network.Onboarding() {
			if o.Phase != "attached" && o.Phase != "failed" && o.Phase != "canceled" {
				httpError(w, "Finish or cancel sign-in first", http.StatusConflict)
				return
			}
		}
	}
	var st tsnet.ProfileNetworkStatus
	if m.network != nil {
		var err error
		st, err = m.network.Status()
		if err != nil {
			httpError(w, "Could not read connected accounts", http.StatusConflict)
			return
		}
	}
	found := false
	for _, p := range st.Profiles {
		if p.Profile.ID == id {
			found = id != m.b.backend.CurrentProfile().ID() && p.State == ipn.Running && p.Error == ""
		}
	}
	if !keepSelection {
		found = false
		if id != m.b.backend.CurrentProfile().ID() {
			for _, p := range m.b.backend.ListProfiles() {
				if p.ID() == id && p.NodeID() != "" {
					found = true
				}
			}
		}
	}
	if !found {
		httpError(w, "Choose a connected secondary to promote, or a saved account to switch to", http.StatusConflict)
		return
	}
	if keepSelection {
		if _, err := m.network.VPNRoutes(); err != nil {
			httpError(w, "Resolve unsupported network settings first", http.StatusConflict)
			return
		}
	} else if err := m.b.backend.CheckProfileNetworkAccount(id, tsnet.ValidateAppProfilePrefs); err != nil {
		httpError(w, "This saved account requires sign-in or uses unsupported networking settings; use single-tailnet mode to manage it", http.StatusConflict)
		return
	}
	m.changingPrimary, m.pendingPrimary = id, id
	m.primaryStarted = time.Now()
	m.primaryDeadline = time.Time{}
	m.primaryError = ""
	m.diag.info("profile", diagLabel(id), "Primary account change requested")
	go m.changePrimary(id, keepSelection)
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, map[string]bool{"ok": true})
}

func (m *androidProfiles) changePrimary(id ipn.ProfileID, keepSelection bool) {
	// No stale tick may reinstall old routes after this transition starts.
	m.tickMu.Lock()
	defer m.tickMu.Unlock()
	var err error
	defer func() {
		m.mu.Lock()
		m.changingPrimary = ""
		if err != nil {
			m.pendingPrimary = ""
			m.primaryError = sanitizeCause(err)
			m.diag.error("profile", diagLabel(id), "Could not change primary; forwarding blocked", err)
		} else {
			m.primaryDeadline = time.Now().Add(restoreTimeout)
			m.nextRestore = time.Time{}
			m.restoreFailures = 0
			m.diag.info("profile", diagLabel(id), "Primary changed; restoring selected tailnets")
		}
		m.mu.Unlock()
		m.poke()
	}()
	protected := m.inputs().service
	m.mu.Lock()
	done := m.teardownLocked("changing primary account")
	m.mu.Unlock()
	// Close existing flows and engines before changing identity. Keep the Android
	// VPN interface up with capture-all routes while there is no gateway.
	if protected {
		m.apply(blackholeVPNConfig(), vpnDNSConfig())
	}
	select {
	case err = <-done:
		if err != nil {
			return
		}
	case <-time.After(connectTimeout):
		err = errors.New("timed out closing connected accounts")
		return
	}
	in := m.inputs()
	if (protected && !in.service) || (keepSelection && (!in.service || !in.wantRunning)) {
		err = errors.New("VPN stopped during primary change")
		return
	}
	m.mu.Lock()
	applied := m.appliedOK
	m.mu.Unlock()
	if protected && !applied {
		err = errors.New("could not apply VPN protection during primary change")
		return
	}
	if keepSelection {
		err = m.b.backend.SwitchProfileNetworkPrimary(id)
	} else {
		err = m.b.backend.SwitchProfileNetworkAccount(id)
	}
}
