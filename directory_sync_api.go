// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Dashboard side of the directory sync (directory_sync.go). Every route is
// super admin only (not in apiRolePolicy, and requireSuperAdmin):
//
//	GET  /api/directory-sync                            status, settings (never the token), agencies, paused change;
//	                                                     settings.connection_ready, connection_source, enabled_env, suggested_url
//	PUT  /api/directory-sync/settings                   {enabled, authentik_url, token, clear_token, interval_s,
//	                                                     mass_change_percent, mass_change_min, delete_after_days, user_path,
//	                                                     phone_callsigns ("login" or "agency_name", phone_callsign.go)}
//	POST /api/directory-sync/test                       read page 1, report counts, change nothing
//	POST /api/directory-sync/run                        a pass now ("Sync now")
//	GET  /api/directory-sync/skipped?page=N&kind=K      users the last pass did not sync, and why
//	POST /api/directory-sync/agencies/{id}/approve      {id, name, max_users}: a new MeshRelay agency for it
//	POST /api/directory-sync/agencies/approve-all       {agencies: [{directory_id, id, name, max_users}]}: several
//	                                                     waiting agencies at once, all or none (handleDirSyncApproveAll)
//	POST /api/directory-sync/agencies/{id}/link         {agency}: link it to an existing MeshRelay agency
//	POST /api/directory-sync/agencies/{id}/ignore       never sync it (remembered)
//	POST /api/directory-sync/agencies/{id}/restore      back to pending
//	PUT  /api/directory-sync/agencies/{id}/follow-name  {follow_name}
//	POST /api/directory-sync/paused/apply               {confirm: "APPLY", hash}: apply the paused change once
//	POST /api/directory-sync/paused/keep                keep it paused
//	POST /api/directory-sync/moves/{ext}/approve        {new_username}: move a synced account to the agency the directory puts it in
//	POST /api/directory-sync/moves/{ext}/refuse         leave it where it is (until its agency changes in the directory again)
//	POST /api/directory-sync/hand-links/handover        {ext, agency, username}: let the directory manage an account linked by hand
//	POST /api/directory-sync/address/confirm            {address}: the sync may read the address now in effect
//
// On the Users page, accounts the sync owns (external source "authentik" AND
// the account's directory_managed mark in users.json: it created them, or a
// super admin handed them over) cannot be renamed, moved, deleted, given a
// password or (by an agency admin) given another role, and an account the
// sync disabled cannot be enabled (directoryEditRefusalLocked and
// dirSyncDisableRefusalLocked, checked in the handlers under the server
// lock): the directory owns those. An agency admin sees the "Directory"
// badge. An account linked by hand (source "sso", or "authentik" without the
// mark) is not the sync's.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
)

func (s *Server) registerDirectorySyncRoutes(api *mux.Router) {
	su := s.requireSuperAdmin
	api.HandleFunc("/directory-sync", su(s.handleDirSyncStatus)).Methods("GET")
	api.HandleFunc("/directory-sync/settings", su(s.handleDirSyncSettings)).Methods("PUT")
	api.HandleFunc("/directory-sync/test", su(s.handleDirSyncTest)).Methods("POST")
	api.HandleFunc("/directory-sync/run", su(s.handleDirSyncRun)).Methods("POST")
	api.HandleFunc("/directory-sync/skipped", su(s.handleDirSyncSkipped)).Methods("GET")
	api.HandleFunc("/directory-sync/agencies/approve-all", su(s.handleDirSyncApproveAll)).Methods("POST")
	api.HandleFunc("/directory-sync/agencies/{id}/approve", su(s.handleDirSyncApprove)).Methods("POST")
	api.HandleFunc("/directory-sync/agencies/{id}/link", su(s.handleDirSyncLink)).Methods("POST")
	api.HandleFunc("/directory-sync/agencies/{id}/ignore", su(s.handleDirSyncAgencyState("ignored"))).Methods("POST")
	api.HandleFunc("/directory-sync/agencies/{id}/restore", su(s.handleDirSyncAgencyState("pending"))).Methods("POST")
	api.HandleFunc("/directory-sync/agencies/{id}/follow-name", su(s.handleDirSyncFollowName)).Methods("PUT")
	api.HandleFunc("/directory-sync/paused/apply", su(s.handleDirSyncApplyOnce)).Methods("POST")
	api.HandleFunc("/directory-sync/paused/keep", su(s.handleDirSyncKeepPaused)).Methods("POST")
	api.HandleFunc("/directory-sync/moves/{ext}/approve", su(s.handleDirSyncMove(true))).Methods("POST")
	api.HandleFunc("/directory-sync/moves/{ext}/refuse", su(s.handleDirSyncMove(false))).Methods("POST")
	api.HandleFunc("/directory-sync/hand-links/handover", su(s.handleDirSyncHandOver)).Methods("POST")
	api.HandleFunc("/directory-sync/address/confirm", su(s.handleDirSyncConfirmAddress)).Methods("POST")
}

func dirSessionName(r *http.Request, s *Server) string {
	if sess := s.getSession(r); sess != nil {
		return sess.Username
	}
	return "super admin"
}

// --- status ------------------------------------------------------------------------

func (s *Server) handleDirSyncStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	cfg := s.dirSyncConfigCopy()
	if cfg == nil {
		cfg = &DirectorySyncConfig{}
	}
	_, source, tokErr := s.dirSyncToken(cfg)
	tokenSet := tokErr == nil
	if errors.Is(tokErr, errNoDirectoryToken) {
		source = ""
	} else if source == "" && cfg.token == "" {
		source = map[bool]string{true: "token_file", false: "dashboard"}[cfg.TokenFile != ""]
	}
	locked := []string{}
	for k := range cfg.envFields {
		locked = append(locked, k)
	}
	sort.Strings(locked)
	settings := map[string]interface{}{
		"enabled": cfg.Enabled, "authentik_url": cfg.AuthentikURL, "interval_s": int(cfg.interval() / time.Second),
		"mass_change_percent": cfg.percent(), "mass_change_min": cfg.minChanges(), "delete_after_days": cfg.deleteAfterDays(),
		"user_path": cfg.UserPath, "ca_file": cfg.CAFile, "token_file": cfg.TokenFile, "phone_callsigns": cfg.phoneCallsignMode(),
		"takportal_agency_admins": cfg.PortalAdmins, "sso_configured": s.oidc != nil,
		"token_set": tokenSet, "token_source": source, "locked": locked,
	}
	if tokErr != nil && !errors.Is(tokErr, errNoDirectoryToken) {
		settings["token_problem"] = tokErr.Error()
	}
	// Set up but not switched on (an installer provisions the address and a
	// token, a super admin only ticks Enabled): connection_ready, where the
	// connection came from, and whether MESHRELAY_DIRECTORY_SYNC decides.
	_, urlErr := validateDirectoryURL(cfg.AuthentikURL)
	settings["connection_ready"] = urlErr == nil && tokenSet
	if src := dirConnectionSource(cfg); src != "" {
		settings["connection_source"] = src
	}
	if cfg.envFields["enabled"] {
		settings["enabled_env"] = map[bool]string{true: "on", false: "off"}[cfg.Enabled]
	}
	// No address yet: the single sign-on issuer's scheme and host are
	// offered (not saved until a super admin saves the settings).
	if cfg.AuthentikURL == "" && s.oidc != nil && s.oidc.cfg != nil {
		if u := dirSuggestedURL(s.oidc.cfg.Issuer); u != "" {
			settings["suggested_url"], settings["suggested_url_from"] = u, "sso"
		}
	}

	// MeshRelay agencies (for "link to existing") and synced account count,
	// before the sync's own lock (s.mu is never taken while it is held).
	type agencyOpt struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		LinkedTo string `json:"linked_to,omitempty"`
	}
	s.mu.RLock()
	agencies := make([]agencyOpt, 0, len(s.agencies))
	for _, a := range s.agencies {
		o := agencyOpt{ID: a.ID, Name: a.Name}
		if a.ExternalID != "" {
			o.LinkedTo = a.ExternalSource + "/" + a.ExternalID
		}
		agencies = append(agencies, o)
	}
	synced := 0 // accounts the directory manages
	for _, u := range s.users {
		if dirManaged(u) {
			synced++
		}
	}
	inUse := make(map[string]bool, len(s.agencies)) // agency IDs, lower case
	linkedName := map[string]string{}
	for _, a := range s.agencies {
		inUse[strings.ToLower(a.ID)] = true
		if a.ExternalSource == dirSyncAgencySource {
			linkedName[a.ExternalID] = a.ID
		}
	}
	s.mu.RUnlock()
	sort.Slice(agencies, func(i, j int) bool { return agencies[i].ID < agencies[j].ID })

	d := &s.dsync
	d.mu.Lock()
	defer d.mu.Unlock()
	loadErr := s.dirSyncLoadLocked()
	handLinks := append([]dirHandLink{}, d.handLinks...)
	type agencyOut struct {
		*dirAgencyRec
		MeshRelayAgency string `json:"meshrelay_agency,omitempty"`
		// ProposedID: for an agency that waits, an ID for it as
		// proposeAgencyID makes one, also distinct from the IDs proposed
		// for the waiting agencies listed before it (the Approve all
		// window starts from these).
		ProposedID string `json:"proposed_id,omitempty"`
		// PortalAdmins: how many active agency admins TAK Portal has for
		// it, with that switch on.
		PortalAdmins int `json:"portal_admins,omitempty"`
	}
	pa := d.state.PortalAdmins
	if pa == nil || !cfg.portalAdminsOn() {
		pa = &portalAdmins{}
	}
	dirAgencies := make([]agencyOut, 0, len(d.state.Agencies))
	for id, a := range d.state.Agencies {
		o := agencyOut{dirAgencyRec: a, MeshRelayAgency: linkedName[id]}
		if x := pa.Agencies[strings.ToLower(id)]; x != nil {
			o.PortalAdmins = x.Admins
		}
		dirAgencies = append(dirAgencies, o)
	}
	sort.Slice(dirAgencies, func(i, j int) bool {
		if dirAgencies[i].State != dirAgencies[j].State {
			return dirAgencies[i].State > dirAgencies[j].State // pending, linked, ignored
		}
		return strings.ToLower(dirAgencies[i].Name) < strings.ToLower(dirAgencies[j].Name)
	})
	for i := range dirAgencies {
		if dirAgencies[i].State != "pending" {
			continue
		}
		id := proposeAgencyIDIn(*dirAgencies[i].dirAgencyRec, func(id string) bool { return inUse[strings.ToLower(id)] })
		inUse[strings.ToLower(id)] = true
		dirAgencies[i].ProposedID = id
	}
	moves := make([]*dirPendingMove, 0, len(d.state.Moves))
	for _, m := range d.state.Moves {
		moves = append(moves, m)
	}
	sort.Slice(moves, func(i, j int) bool {
		if moves[i].State != moves[j].State {
			return moves[i].State < moves[j].State // approved, pending, refused
		}
		return moves[i].Username < moves[j].Username
	})
	out := map[string]interface{}{
		"settings": settings, "agencies": dirAgencies, "meshrelay_agencies": agencies, "synced_accounts": synced,
		"running": d.running, "last": d.state.Last, "last_ok": d.state.LastOK, "failing_since": d.state.FailingSince,
		"paused": d.state.Paused, "skipped_total": d.skippedN, "moves": moves, "role_held": d.roleHeld,
		"hand_links": handLinks, "portal_admins_read": pa.At, "portal_admins_problem": pa.Problem,
	}
	if d.running {
		out["running_since"] = d.runSince.Format(time.RFC3339)
	}
	if cfg.Enabled && !d.nextRun.IsZero() {
		out["next_run"] = d.nextRun.Format(time.RFC3339)
	}
	if loadErr != nil {
		out["state_problem"] = loadErr.Error()
	} else {
		if d.state.Restarted != "" && synced > 0 {
			out["restarted"] = d.state.Restarted
		}
		if to := dirNormURL(cfg.address()); d.state.LastURL != "" && d.state.LastURL != to {
			out["address_changed"] = map[string]string{"from": d.state.LastURL, "to": to}
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "status could not be encoded")
		return
	}
	w.Write(b)
}

// --- settings ----------------------------------------------------------------------

var dirUserPathRe = regexp.MustCompile(`^[A-Za-z0-9 ._-]+(/[A-Za-z0-9 ._-]+)*$`)

func (s *Server) handleDirSyncSettings(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req struct {
		Enabled           *bool   `json:"enabled"`
		AuthentikURL      *string `json:"authentik_url"`
		Token             *string `json:"token"`
		ClearToken        bool    `json:"clear_token"`
		IntervalS         *int    `json:"interval_s"`
		MassChangePercent *int    `json:"mass_change_percent"`
		MassChangeMin     *int    `json:"mass_change_min"`
		DeleteAfterDays   *int    `json:"delete_after_days"`
		UserPath          *string `json:"user_path"`
		PhoneCallsigns    *string `json:"phone_callsigns"`
		PortalAdmins      *bool   `json:"takportal_agency_admins"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request (token_file and ca_file are set in config.json or the environment, not here): "+err.Error())
		return
	}
	cur := s.dirSyncConfigCopy()
	if cur == nil {
		cur = &DirectorySyncConfig{}
	}
	next := cur.clone()
	envSet := func(f string) bool { return cur.envFields[f] }
	bad := func(msg string) { writeJSONError(w, http.StatusBadRequest, msg) }

	if req.Enabled != nil && *req.Enabled != cur.Enabled {
		if envSet("enabled") {
			bad("the sync is turned on or off by MESHRELAY_DIRECTORY_SYNC on this server")
			return
		}
		next.Enabled = *req.Enabled
	}
	newToken := ""
	if req.Token != nil {
		newToken = strings.TrimSpace(*req.Token)
	}
	if newToken != "" {
		if cur.token != "" || cur.TokenFile != "" {
			bad("the token is set on the server (MESHRELAY_DIRECTORY_TOKEN or token_file): change it there")
			return
		}
		if err := checkDirToken(newToken); err != nil {
			bad(err.Error())
			return
		}
	}
	urlChanged := false
	if req.AuthentikURL != nil && strings.TrimRight(strings.TrimSpace(*req.AuthentikURL), "/") != strings.TrimRight(cur.AuthentikURL, "/") {
		if envSet("authentik_url") {
			bad("the address is set by MESHRELAY_DIRECTORY_URL on this server")
			return
		}
		u, err := validateDirectoryURL(*req.AuthentikURL)
		if err != nil {
			bad(err.Error())
			return
		}
		// The token goes only where the admin who entered it meant it to:
		// a new address needs the token entered again.
		if cur.token != "" || cur.TokenFile != "" {
			bad("the token is set on the server (MESHRELAY_DIRECTORY_TOKEN or token_file): change the address there too")
			return
		}
		if newToken == "" {
			bad("enter the API token again with a new address (the stored token is not sent to a new address)")
			return
		}
		next.AuthentikURL, urlChanged = u.String(), true
	}
	if req.IntervalS != nil {
		if *req.IntervalS < dirSyncMinIntervalS || *req.IntervalS > dirSyncMaxIntervalS {
			bad(fmt.Sprintf("interval_s must be %d to %d seconds", dirSyncMinIntervalS, dirSyncMaxIntervalS))
			return
		}
		next.IntervalS = *req.IntervalS
	}
	if req.MassChangePercent != nil {
		if *req.MassChangePercent < 1 || *req.MassChangePercent > 100 {
			bad("mass_change_percent must be 1 to 100")
			return
		}
		next.MassChangePercent = *req.MassChangePercent
	}
	if req.MassChangeMin != nil {
		if *req.MassChangeMin < 1 || *req.MassChangeMin > dirSyncMaxUsers {
			bad(fmt.Sprintf("mass_change_min must be 1 to %d", dirSyncMaxUsers))
			return
		}
		next.MassChangeMin = *req.MassChangeMin
	}
	if req.DeleteAfterDays != nil {
		if *req.DeleteAfterDays < 0 || *req.DeleteAfterDays > dirSyncMaxDeleteDays {
			bad(fmt.Sprintf("delete_after_days must be 0 (never) to %d", dirSyncMaxDeleteDays))
			return
		}
		v := *req.DeleteAfterDays
		next.DeleteAfterDays = &v
	}
	if req.UserPath != nil {
		p := strings.Trim(strings.TrimSpace(*req.UserPath), "/")
		if p != "" && (len(p) > 256 || !dirUserPathRe.MatchString(p) || strings.Contains("/"+p+"/", "/../") || strings.Contains("/"+p+"/", "/./")) {
			bad("user_path is an Authentik path such as users/takportal (letters, digits, spaces, '.', '_', '-', separated by '/')")
			return
		}
		next.UserPath = p
	}
	if req.PhoneCallsigns != nil {
		switch *req.PhoneCallsigns {
		case phoneCSLogin:
			next.PhoneCallsigns = "" // the default, not written
		case phoneCSAgencyName:
			next.PhoneCallsigns = phoneCSAgencyName
		default:
			bad("phone_callsigns must be \"" + phoneCSLogin + "\" or \"" + phoneCSAgencyName + "\"")
			return
		}
	}

	if req.PortalAdmins != nil {
		next.PortalAdmins = *req.PortalAdmins
	}

	// Everything is checked before anything is written: the token file is
	// written (or removed) only for settings that are then applied.
	fromServer := cur.token != "" || cur.TokenFile != ""
	if req.ClearToken && newToken == "" && fromServer {
		bad("the token is set on the server (MESHRELAY_DIRECTORY_TOKEN or token_file): remove it there")
		return
	}
	if next.Enabled {
		if _, err := validateDirectoryURL(next.AuthentikURL); err != nil {
			bad("the sync cannot be on without an address: " + err.Error())
			return
		}
		switch {
		case newToken != "":
			// Checked above (checkDirToken).
		case req.ClearToken:
			bad("the sync cannot be on without a usable token: " + errNoDirectoryToken.Error())
			return
		default:
			if _, _, err := s.dirSyncToken(next); err != nil {
				bad("the sync cannot be on without a usable token: " + err.Error())
				return
			}
		}
	}
	// The token file: config.json never holds the token.
	tokenPath := s.dirSyncDashboardTokenPath()
	if newToken != "" {
		// Bound to the address in effect with these settings (the
		// environment's, if it sets one): never sent to another.
		if err := writeFileAtomic(tokenPath, dashboardTokenFile(newToken, next.AuthentikURL)); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "the token could not be saved in the data folder")
			return
		}
	} else if req.ClearToken {
		if err := os.Remove(tokenPath); err != nil && !os.IsNotExist(err) {
			writeJSONError(w, http.StatusInternalServerError, "the stored token could not be removed")
			return
		}
	}

	s.mu.Lock()
	if s.config.DirectorySync != nil {
		next.token = s.config.DirectorySync.token // never from a request
	}
	s.config.DirectorySync = next
	s.mu.Unlock()
	s.phoneCallsignsChanged() // phone_callsign.go
	if cur.PortalAdmins != next.PortalAdmins || urlChanged {
		// What was read before does not count for the new setting.
		if err := s.dirSyncUpdate(func(st *dirSyncState) error { st.PortalAdmins = nil; return nil }); err != nil {
			log.Printf("Directory sync: the agency admins read before could not be cleared: %v", err)
		}
	}
	if !next.portalAdminsOn() {
		s.endLostPortalRoles("a super admin turned it off")
	}
	if !next.Enabled {
		s.endLostSSODispatch("a super admin turned the directory sync off")
	}
	saveErr := s.saveConfig()

	by := dirSessionName(r, s)
	what := []string{}
	if cur.Enabled != next.Enabled {
		what = append(what, map[bool]string{true: "turned on", false: "turned off"}[next.Enabled])
	}
	if urlChanged {
		what = append(what, "address set to "+next.AuthentikURL)
	}
	if cur.phoneCallsignMode() != next.phoneCallsignMode() {
		what = append(what, map[bool]string{true: "phone callsigns AGENCY-NAME", false: "phone callsigns: login name"}[next.phoneCallsignMode() == phoneCSAgencyName])
	}
	if cur.PortalAdmins != next.PortalAdmins {
		what = append(what, map[bool]string{true: "TAK Portal agency admins are agency admins here", false: "TAK Portal agency admins no longer get a role here"}[next.PortalAdmins])
	}
	if newToken != "" {
		what = append(what, "API token replaced")
	} else if req.ClearToken {
		what = append(what, "API token removed")
	}
	what = append(what, fmt.Sprintf("interval %ds, guard %d%%/%d, delete after %d days",
		int(next.interval()/time.Second), next.percent(), next.minChanges(), next.deleteAfterDays()))
	log.Printf("Directory sync settings changed by %q: %s", by, strings.Join(what, "; "))
	s.activityLog.Add("directory_sync_settings", by, "Directory sync settings changed: "+strings.Join(what, "; "), "")
	if saveErr != nil {
		log.Printf("Saving the config: %v", saveErr)
		writeJSONError(w, http.StatusInternalServerError, "the settings were applied but could not be saved to config.json")
		return
	}
	if urlChanged {
		// A super admin entered this address (with its token): it is the
		// one the sync reads from now on, nothing to confirm.
		if err := s.dirSyncUpdate(func(st *dirSyncState) error {
			if st.LastURL != "" {
				st.LastURL = dirNormURL(next.AuthentikURL)
			}
			return nil
		}); err != nil {
			log.Printf("Directory sync: the new address could not be noted in its state: %v", err)
		}
	}
	if next.Enabled && (!cur.Enabled || (next.PortalAdmins && !cur.PortalAdmins)) {
		s.kickDirectorySync()
	}
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// handleDirSyncConfirmAddress: a super admin confirms that the sync may
// read the address now in effect (the address changed outside the page:
// the environment's removed or changed, config.json edited). {address}: the
// address the page showed; refused when it is no longer the one in effect.
func (s *Server) handleDirSyncConfirmAddress(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req struct {
		Address string `json:"address"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	cfg := s.dirSyncConfigCopy()
	to := dirNormURL(cfg.address())
	if _, err := validateDirectoryURL(to); err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	if dirNormURL(req.Address) != to {
		writeJSONError(w, http.StatusConflict, "the address in effect is not the one shown: reload the page")
		return
	}
	var from string
	if err := s.dirSyncUpdate(func(st *dirSyncState) error {
		from, st.LastURL = st.LastURL, to
		return nil
	}); err != nil {
		writeJSONError(w, http.StatusConflict, "the sync's state could not be saved: "+err.Error())
		return
	}
	by := dirSessionName(r, s)
	log.Printf("Directory sync: the address %s confirmed by %q (was %s)", to, by, dirAddrLabel(from))
	s.activityLog.Add("directory_sync_settings", by, fmt.Sprintf("Directory sync: the address %s confirmed by %s (the sync last read %s)", to, by, dirAddrLabel(from)), "")
	if cfg.Enabled {
		s.kickDirectorySync()
	}
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// --- test, run, skipped ------------------------------------------------------------

func (s *Server) handleDirSyncTest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	cfg := s.dirSyncConfigCopy()
	if cfg == nil {
		cfg = &DirectorySyncConfig{}
	}
	token, _, err := s.dirSyncToken(cfg)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	rd, err := newDirReader(cfg, token)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	defer rd.close()
	p, err := rd.readPage(r.Context(), 1)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "the directory could not be read: "+err.Error())
		return
	}
	scope := map[string]int{}
	agencies := map[string]bool{}
	in := 0
	for _, u := range *p.Results {
		du := toDirUser(u, rd.userPath)
		if du.OutOfScope != "" {
			scope[du.OutOfScope]++
			continue
		}
		in++
		agencies[du.AgencyID] = true
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "ok", "users": *p.Pagination.Count, "pages": *p.Pagination.TotalPages,
		"first_page": map[string]interface{}{"read": len(*p.Results), "in_scope": in, "out_of_scope": scope, "agencies": len(agencies)},
	})
}

func (s *Server) handleDirSyncRun(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	cfg := s.dirSyncConfigCopy()
	if cfg == nil || !cfg.Enabled {
		writeJSONError(w, http.StatusConflict, "the directory sync is off: turn it on first (Test connection works while it is off)")
		return
	}
	if !s.startDirSyncPass("dashboard (" + dirSessionName(r, s) + ")") {
		writeJSONError(w, http.StatusConflict, errDirSyncBusy.Error())
		return
	}
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(map[string]string{"status": "started"})
}

// startDirSyncPass starts a pass in the background; false when one runs.
func (s *Server) startDirSyncPass(trigger string) bool {
	d := &s.dsync
	d.mu.Lock()
	busy := d.running
	if !busy {
		// Marked now, so that a second click is refused at once.
		d.running, d.runSince = true, time.Now()
	}
	d.mu.Unlock()
	if busy {
		return false
	}
	// Busy can only mean another pass took the run lock first: it clears
	// the flag when it ends.
	go s.runDirectorySync(trigger)
	return true
}

func (s *Server) handleDirSyncSkipped(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	const per = 100
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	kind := r.URL.Query().Get("kind")
	d := &s.dsync
	d.mu.Lock()
	items := make([]dirSkip, 0, per)
	total := 0
	byKind := map[string]int{}
	for _, e := range d.skipped {
		byKind[e.Kind]++
		if kind != "" && e.Kind != kind {
			continue
		}
		if total >= (page-1)*per && len(items) < per {
			items = append(items, e)
		}
		total++
	}
	d.mu.Unlock()
	json.NewEncoder(w).Encode(map[string]interface{}{"items": items, "page": page, "pages": (total + per - 1) / per, "total": total, "by_kind": byKind})
}

// --- agencies ------------------------------------------------------------------------

// dirAgencyFor returns the record of a TAK Portal agency (a copy) or writes
// 404.
func (s *Server) dirAgencyFor(w http.ResponseWriter, r *http.Request) (dirAgencyRec, bool) {
	id := mux.Vars(r)["id"]
	d := &s.dsync
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := s.dirSyncLoadLocked(); err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return dirAgencyRec{}, false
	}
	a := d.state.Agencies[id]
	if a == nil {
		writeJSONError(w, http.StatusNotFound, "no such agency from the directory")
		return dirAgencyRec{}, false
	}
	return *a, true
}

// dirSyncUpdateAgency changes the record of TAK Portal agency id and saves.
func (s *Server) dirSyncUpdateAgency(id string, fn func(a *dirAgencyRec)) error {
	return s.dirSyncUpdate(func(st *dirSyncState) error {
		a := st.Agencies[id]
		if a == nil {
			return errNotFound
		}
		fn(a)
		return nil
	})
}

var dirAgencySlugRe = regexp.MustCompile(`[^a-z0-9_.-]+`)

// proposeAgencyID: a MeshRelay agency ID for a directory agency (its
// TAK Portal token, else abbreviation, else name), not yet in use.
func (s *Server) proposeAgencyID(a dirAgencyRec) string {
	return proposeAgencyIDIn(a, s.LookupAgencyIDTaken)
}

// proposeAgencyIDIn is proposeAgencyID with taken deciding what is in use
// (any letter case). taken must not need d.mu when the caller holds it.
func proposeAgencyIDIn(a dirAgencyRec, taken func(id string) bool) string {
	base := ""
	for _, c := range []string{a.Token, a.Abbr, a.Name} {
		c = strings.Trim(dirAgencySlugRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(c)), "-"), "-._")
		if c != "" && validateAgencyID(c) == nil {
			base = c
			break
		}
	}
	if base == "" {
		base = "agency-" + strings.Trim(dirAgencySlugRe.ReplaceAllString(strings.ToLower(a.AgencyID), ""), "-._")
		if len(base) > 20 {
			base = base[:20]
		}
	}
	if len(base) > 56 {
		base = base[:56]
	}
	id := base
	for i := 2; taken(id); i++ {
		id = fmt.Sprintf("%s-%d", base, i)
	}
	return id
}

// dirApproval is a checked approval: a new MeshRelay agency for a
// directory agency.
type dirApproval struct {
	rec      dirAgencyRec
	ID       string
	Name     string
	MaxUsers int
}

// dirApprovalMaxUsers: room for everyone the directory lists, and some to
// spare.
func dirApprovalMaxUsers(users int) int { return max(100, (users+users/5+49)/50*50) }

// checkDirApproval holds the rules of an approval, for Approve and Approve
// all alike. An empty id is proposed (proposeAgencyIDIn), an empty name is
// the directory's, a max users of 0 or less is dirApprovalMaxUsers. The ID
// must be a valid agency ID and not taken (any letter case), the name a
// valid display name, and the directory agency not linked already. On a
// refusal it returns the HTTP status and the reason.
func checkDirApproval(a dirAgencyRec, id, name string, maxUsers int, taken func(id string) bool) (dirApproval, int, error) {
	if a.State == "linked" {
		return dirApproval{}, http.StatusConflict, errors.New("this agency is linked already")
	}
	if id = strings.TrimSpace(id); id == "" {
		id = proposeAgencyIDIn(a, taken)
	}
	if err := validateAgencyID(id); err != nil {
		return dirApproval{}, http.StatusBadRequest, err
	}
	if name = strings.TrimSpace(name); name == "" {
		if name = a.Name; name == "" {
			name = id
		}
	}
	if err := validateDisplayName("agency name", name); err != nil {
		return dirApproval{}, http.StatusBadRequest, err
	}
	if maxUsers <= 0 {
		maxUsers = dirApprovalMaxUsers(a.Users)
	}
	if taken(id) {
		return dirApproval{}, http.StatusConflict, fmt.Errorf("a MeshRelay agency %s exists already: link to it instead, or choose another ID", id)
	}
	return dirApproval{rec: a, ID: id, Name: name, MaxUsers: maxUsers}, 0, nil
}

// applyDirApproval creates the agency of a checked approval, links it to
// the directory agency, records the decision and logs it. It does not ask
// for a pass. Caller holds s.dsync.approveMu.
func (s *Server) applyDirApproval(r *http.Request, ap dirApproval, by string) (int, string) {
	a := ap.rec
	code, msg := s.dirSyncCall(r.Context(), s.handleCreateAgency, http.MethodPost, "/api/agencies", nil, nil,
		map[string]interface{}{"id": ap.ID, "name": ap.Name, "max_users": ap.MaxUsers}, "")
	if code != http.StatusOK {
		return code, msg
	}
	if err := s.SetAgencyExternalID(ap.ID, dirSyncAgencySource, a.AgencyID, by); err != nil {
		return http.StatusConflict, "agency " + ap.ID + " was created but could not be linked: " + err.Error()
	}
	now := s.dsync.clock().Format(time.RFC3339)
	err := s.dirSyncUpdateAgency(a.AgencyID, func(x *dirAgencyRec) {
		x.State, x.FollowName, x.DecidedBy, x.DecidedAt = "linked", true, by, now
	})
	log.Printf("Directory sync: agency %q (%q) approved by %q as new agency %s", a.Name, a.AgencyID, by, ap.ID)
	s.activityLog.Add("agency_created", by, fmt.Sprintf("Agency %s (%s) created for the directory's agency %q by %s; max users %d",
		ap.ID, ap.Name, a.Name, by, ap.MaxUsers), ap.ID)
	if err != nil {
		return http.StatusInternalServerError, "linked, but the sync's state could not be saved: " + err.Error()
	}
	return http.StatusOK, ""
}

func (s *Server) handleDirSyncApprove(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		MaxUsers int    `json:"max_users"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	s.dsync.approveMu.Lock()
	defer s.dsync.approveMu.Unlock()
	a, ok := s.dirAgencyFor(w, r)
	if !ok {
		return
	}
	ap, code, err := checkDirApproval(a, req.ID, req.Name, req.MaxUsers, s.LookupAgencyIDTaken)
	if err != nil {
		writeJSONError(w, code, err.Error())
		return
	}
	if code, msg := s.applyDirApproval(r, ap, dirSessionName(r, s)); code != http.StatusOK {
		writeJSONError(w, code, msg)
		return
	}
	s.kickDirectorySync()
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "agency": ap.ID, "max_users": ap.MaxUsers})
}

// dirApproveAllMax caps one Approve all: no more agencies can wait for a
// decision (dirSyncMaxPendingAgencies), so a longer list is refused.
const dirApproveAllMax = dirSyncMaxPendingAgencies

// handleDirSyncApproveAll approves several waiting agencies at once:
//
//	{"agencies": [{"directory_id", "id", "name", "max_users"}, ...]}
//
// Every item is checked first with the rules of a single approval
// (checkDirApproval), and must also still wait for a decision ("pending":
// not linked or ignored meanwhile), appear once, and have an ID no other
// item has (any letter case). An empty ID is proposed as for a single
// approval, never one the list gives another item. If any item is refused,
// nothing is changed and the answer lists each refusal by its index and
// directory_id. Then the agencies are created in the list's order, each
// logged like a single approval, followed by one summary entry and one
// request for a pass. A failure while creating (a save error, or the same
// ID created on the Agencies page in between) stops at that item: the
// answer says which ones were approved before it.
func (s *Server) handleDirSyncApproveAll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	type item struct {
		DirectoryID string `json:"directory_id"`
		ID          string `json:"id"`
		Name        string `json:"name"`
		MaxUsers    int    `json:"max_users"`
	}
	var req struct {
		Agencies []item `json:"agencies"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if len(req.Agencies) == 0 {
		writeJSONError(w, http.StatusBadRequest, "agencies (the list to approve) is required")
		return
	}
	if len(req.Agencies) > dirApproveAllMax {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("at most %d agencies can be approved at once", dirApproveAllMax))
		return
	}
	s.dsync.approveMu.Lock()
	defer s.dsync.approveMu.Unlock()

	// The agencies in use, then the directory's records: s.mu is never
	// taken while d.mu is held.
	s.mu.RLock()
	existing := make(map[string]bool, len(s.agencies))
	for id := range s.agencies {
		existing[strings.ToLower(id)] = true
	}
	s.mu.RUnlock()
	recs := make([]*dirAgencyRec, len(req.Agencies))
	d := &s.dsync
	d.mu.Lock()
	if err := s.dirSyncLoadLocked(); err != nil {
		d.mu.Unlock()
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	for i, it := range req.Agencies {
		if a := d.state.Agencies[it.DirectoryID]; a != nil {
			c := *a
			recs[i] = &c
		}
	}
	d.mu.Unlock()

	type refusal struct {
		Index       int    `json:"index"`
		DirectoryID string `json:"directory_id"`
		Error       string `json:"error"`
	}
	var refused []refusal
	refuse := func(i int, msg string) {
		refused = append(refused, refusal{Index: i, DirectoryID: req.Agencies[i].DirectoryID, Error: msg})
	}
	// IDs the list gives (any letter case), and how often.
	given := map[string]int{}
	for _, it := range req.Agencies {
		if id := strings.ToLower(strings.TrimSpace(it.ID)); id != "" {
			given[id]++
		}
	}
	seen := map[string]bool{}
	claimed := map[string]bool{} // IDs proposed for earlier items
	aps := make([]dirApproval, 0, len(req.Agencies))
	for i, it := range req.Agencies {
		a := recs[i]
		switch {
		case a == nil:
			refuse(i, "no such agency from the directory")
			continue
		case seen[it.DirectoryID]:
			refuse(i, "this agency is in the list more than once")
			continue
		case a.State != "pending":
			refuse(i, "this agency no longer waits for a decision (it is "+a.State+" now)")
			continue
		}
		seen[it.DirectoryID] = true
		own := strings.ToLower(strings.TrimSpace(it.ID))
		if own != "" && given[own] > 1 {
			refuse(i, "agency ID "+strings.TrimSpace(it.ID)+" is given to more than one agency in this list")
			continue
		}
		taken := func(id string) bool {
			l := strings.ToLower(id)
			return existing[l] || claimed[l] || (l != own && given[l] > 0)
		}
		ap, _, err := checkDirApproval(*a, it.ID, it.Name, it.MaxUsers, taken)
		if err != nil {
			refuse(i, err.Error())
			continue
		}
		claimed[strings.ToLower(ap.ID)] = true
		aps = append(aps, ap)
	}
	if len(refused) > 0 {
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"error": fmt.Sprintf("%d of %d agencies cannot be approved; nothing was changed", len(refused), len(req.Agencies)),
			"items": refused,
		})
		return
	}

	by := dirSessionName(r, s)
	type done struct {
		DirectoryID string `json:"directory_id"`
		Agency      string `json:"agency"`
		MaxUsers    int    `json:"max_users"`
	}
	approved := make([]done, 0, len(aps))
	for i, ap := range aps {
		if code, msg := s.applyDirApproval(r, ap, by); code != http.StatusOK {
			if len(approved) > 0 {
				log.Printf("Directory sync: Approve all by %q stopped after %d of %d agencies: %q", by, len(approved), len(aps), msg)
				s.activityLog.Add("directory_sync_agency", by, fmt.Sprintf("Approve all: %d of %d agencies from the directory approved by %s, then stopped: %s",
					len(approved), len(aps), by, msg), "")
				s.kickDirectorySync()
			}
			w.WriteHeader(code)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"error":    fmt.Sprintf("stopped at %q after %d of %d agencies were approved: %s", ap.rec.Name, len(approved), len(aps), msg),
				"items":    []refusal{{Index: i, DirectoryID: ap.rec.AgencyID, Error: msg}},
				"approved": approved,
			})
			return
		}
		approved = append(approved, done{DirectoryID: ap.rec.AgencyID, Agency: ap.ID, MaxUsers: ap.MaxUsers})
	}
	log.Printf("Directory sync: Approve all: %d agencies approved by %q", len(approved), by)
	s.activityLog.Add("directory_sync_agency", by, fmt.Sprintf("Approve all: %d agencies from the directory approved by %s", len(approved), by), "")
	s.kickDirectorySync()
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "approved": approved})
}

// LookupAgencyIDTaken: an agency of that ID exists (any letter case).
func (s *Server) LookupAgencyIDTaken(id string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return findKeyFold(s.agencies, id) != ""
}

func (s *Server) handleDirSyncLink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	a, ok := s.dirAgencyFor(w, r)
	if !ok {
		return
	}
	var req struct {
		Agency string `json:"agency"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil || strings.TrimSpace(req.Agency) == "" {
		writeJSONError(w, http.StatusBadRequest, "agency (the MeshRelay agency ID) is required")
		return
	}
	s.mu.RLock()
	ag := s.agencies[req.Agency]
	var curSrc, curID string
	if ag != nil {
		curSrc, curID = ag.ExternalSource, ag.ExternalID
	}
	s.mu.RUnlock()
	if ag == nil {
		writeJSONError(w, http.StatusNotFound, "no such MeshRelay agency")
		return
	}
	if curID != "" && !(curSrc == dirSyncAgencySource && curID == a.AgencyID) {
		writeJSONError(w, http.StatusConflict, fmt.Sprintf("agency %s is linked to %s/%s already: clear its external ID on the Agencies page first", req.Agency, curSrc, curID))
		return
	}
	by := dirSessionName(r, s)
	if err := s.SetAgencyExternalID(req.Agency, dirSyncAgencySource, a.AgencyID, by); err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, errConflict) {
			code = http.StatusConflict
		}
		writeJSONError(w, code, err.Error())
		return
	}
	now := s.dsync.clock().Format(time.RFC3339)
	err := s.dirSyncUpdateAgency(a.AgencyID, func(x *dirAgencyRec) {
		x.State, x.FollowName, x.DecidedBy, x.DecidedAt = "linked", false, by, now
	})
	log.Printf("Directory sync: agency %q (%q) linked to %q by %q", a.Name, a.AgencyID, req.Agency, by)
	s.activityLog.Add("directory_sync_agency", by, fmt.Sprintf("The directory's agency %q linked to agency %s by %s", a.Name, req.Agency, by), req.Agency)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "linked, but the sync's state could not be saved: "+err.Error())
		return
	}
	s.kickDirectorySync()
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// handleDirSyncAgencyState: ignore (remembered: its users are never
// created) or restore to pending.
func (s *Server) handleDirSyncAgencyState(state string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		a, ok := s.dirAgencyFor(w, r)
		if !ok {
			return
		}
		if a.State == "linked" {
			writeJSONError(w, http.StatusConflict, "this agency is linked to a MeshRelay agency: clear that agency's external ID first")
			return
		}
		by := dirSessionName(r, s)
		now := s.dsync.clock().Format(time.RFC3339)
		if err := s.dirSyncUpdateAgency(a.AgencyID, func(x *dirAgencyRec) { x.State, x.DecidedBy, x.DecidedAt = state, by, now }); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "the sync's state could not be saved: "+err.Error())
			return
		}
		verb := map[string]string{"ignored": "ignored", "pending": "set back to pending"}[state]
		s.activityLog.Add("directory_sync_agency", by, fmt.Sprintf("The directory's agency %q %s by %s", a.Name, verb, by), "")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok", "state": state})
	}
}

func (s *Server) handleDirSyncFollowName(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	a, ok := s.dirAgencyFor(w, r)
	if !ok {
		return
	}
	var req struct {
		FollowName *bool `json:"follow_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil || req.FollowName == nil {
		writeJSONError(w, http.StatusBadRequest, "follow_name (true or false) is required")
		return
	}
	if err := s.dirSyncUpdateAgency(a.AgencyID, func(x *dirAgencyRec) { x.FollowName = *req.FollowName }); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "the sync's state could not be saved: "+err.Error())
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "follow_name": *req.FollowName})
}

// --- the paused mass change ------------------------------------------------------------

const dirApplyConfirm = "APPLY"

func (s *Server) handleDirSyncApplyOnce(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req struct {
		Confirm string `json:"confirm"`
		Hash    string `json:"hash"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if strings.TrimSpace(req.Confirm) != dirApplyConfirm {
		writeJSONError(w, http.StatusBadRequest, "type "+dirApplyConfirm+" to confirm")
		return
	}
	by := dirSessionName(r, s)
	errChanged := errors.New("changed")
	count := 0
	err := s.dirSyncUpdate(func(st *dirSyncState) error {
		p := st.Paused
		if p == nil || p.Hash != req.Hash {
			return errChanged
		}
		st.ApprovedHash, st.ApprovedBy = p.Hash, by
		count = p.Count
		return nil
	})
	if errors.Is(err, errChanged) {
		writeJSONError(w, http.StatusConflict, "the paused changes are not the ones shown any more: reload the page and review them again")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "the approval could not be saved: "+err.Error())
		return
	}
	log.Printf("Directory sync: %d paused changes approved once by %q", count, by)
	s.activityLog.Add("directory_sync_approved", by, fmt.Sprintf("Directory sync: %d paused disable/delete/move/rename changes approved once by %s", count, by), "")
	if !s.startDirSyncPass("approved by " + by) {
		s.kickDirectorySync() // a pass is running: the next one applies them
	}
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "started", "changes": count})
}

func (s *Server) handleDirSyncKeepPaused(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	by := dirSessionName(r, s)
	err := s.dirSyncUpdate(func(st *dirSyncState) error {
		if st.Paused == nil {
			return errNotFound
		}
		st.Paused.KeptBy, st.Paused.KeptAt = by, time.Now().Format(time.RFC3339)
		st.ApprovedHash, st.ApprovedBy = "", ""
		return nil
	})
	if errors.Is(err, errNotFound) {
		writeJSONError(w, http.StatusNotFound, "nothing is paused")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "the sync's state could not be saved: "+err.Error())
		return
	}
	s.activityLog.Add("directory_sync_kept_paused", by, "Directory sync: the paused changes are kept paused by "+by, "")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// --- pending moves ---------------------------------------------------------------------

// handleDirSyncMove approves or refuses the move of a synced account into
// the agency the directory now puts it in. Approved: the next pass moves it
// (still counted by the mass-change guard). Refused: it stays where it is
// until its agency changes in the directory again.
func (s *Server) handleDirSyncMove(approve bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		ext := mux.Vars(r)["ext"]
		by := dirSessionName(r, s)
		now := s.dsync.clock().Format(time.RFC3339)
		// The directory username the page showed (optional): the move is
		// approved for that name only.
		var req struct {
			NewUsername *string `json:"new_username"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeJSONError(w, http.StatusBadRequest, "invalid request")
			return
		}
		errChanged := errors.New("changed")
		var m dirPendingMove
		err := s.dirSyncUpdate(func(st *dirSyncState) error {
			pm := st.Moves[ext]
			if pm == nil {
				return errNotFound
			}
			if approve && pm.State == "approved" {
				return errConflict
			}
			if approve && req.NewUsername != nil && *req.NewUsername != pm.NewUsername {
				return errChanged
			}
			pm.State, pm.DecidedBy, pm.DecidedAt = map[bool]string{true: "approved", false: "refused"}[approve], by, now
			pm.ApprovedUsername = ""
			if approve {
				pm.ApprovedUsername = pm.NewUsername
			}
			m = *pm
			return nil
		})
		switch {
		case errors.Is(err, errNotFound):
			writeJSONError(w, http.StatusNotFound, "no such pending move (the directory may have changed: reload the page)")
			return
		case errors.Is(err, errConflict):
			writeJSONError(w, http.StatusConflict, "this move is approved already")
			return
		case errors.Is(err, errChanged):
			writeJSONError(w, http.StatusConflict, "the directory username of this account changed since the page was loaded: reload the page and check the move again")
			return
		case err != nil:
			writeJSONError(w, http.StatusInternalServerError, "the sync's state could not be saved: "+err.Error())
			return
		}
		verb := map[bool]string{true: "approved", false: "refused"}[approve]
		log.Printf("Directory sync: the move of %q [%q] to agency %q (directory username %q) %s by %q", m.Username, m.From, m.To, m.NewUsername, verb, by)
		s.activityLog.Add("directory_sync_move", m.Username, fmt.Sprintf("Directory sync: the move of %s [%s] to agency %s as %s %s by %s", m.Username, m.From, m.To, m.NewUsername, verb, by), m.From)
		if approve {
			s.kickDirectorySync()
		}
		json.NewEncoder(w).Encode(map[string]string{"status": "ok", "state": m.State})
	}
}

// --- notices ------------------------------------------------------------------------

// directorySyncNotices: super-admin banners (security_notices.go) for a
// paused mass change, agencies waiting for approval, and a sync that has
// been failing for 30 minutes.
func (s *Server) directorySyncNotices() []securityNotice {
	cfg := s.dirSyncConfigCopy()
	managed := 0
	s.mu.RLock()
	for _, u := range s.users {
		if dirManaged(u) {
			managed++
		}
	}
	s.mu.RUnlock()
	d := &s.dsync
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.loaded && (cfg == nil || !cfg.Enabled) && managed == 0 {
		return nil
	}
	if s.dirSyncLoadLocked() != nil {
		return []securityNotice{{ID: "directory_sync_state", Title: "The directory sync cannot read its own state",
			Text: d.loadErr.Error()}}
	}
	var out []securityNotice
	if d.state.Restarted != "" && managed > 0 {
		out = append(out, securityNotice{ID: "directory_sync_restarted", Title: "The directory sync started again",
			Text: "The directory sync's own file was missing and was started again: agency approvals, ignored agencies and pending moves must be decided again. " +
				fmt.Sprintf("The %d accounts the directory manages stay its own, and agencies linked here are found again from their external IDs. ", managed) +
				"If the first pass would change anything, it changes nothing until you review it on the Directory sync page (Apply this once); " +
				"if it has nothing to change, this notice ends by itself."})
	}
	if to := dirNormURL(cfg.address()); d.state.LastURL != "" && d.state.LastURL != to {
		out = append(out, securityNotice{ID: "directory_sync_address", Title: "The directory address changed",
			Text: fmt.Sprintf("The directory sync last read %s; the address in effect now is %s. Nothing is read until you confirm the new address on the Directory sync page.",
				d.state.LastURL, dirAddrLabel(to))})
	}
	if p := d.state.Paused; p != nil {
		if p.Reason == "restarted" {
			out = append(out, securityNotice{ID: "directory_sync_paused", Title: "The directory sync waits for you",
				Text: fmt.Sprintf("The first pass after the sync's own file was started again would make %d changes. None were made. "+
					"Review them on the Directory sync page and choose Apply this once or Keep paused.", p.Count)})
		} else {
			out = append(out, securityNotice{ID: "directory_sync_paused", Title: "The directory sync is paused",
				Text: fmt.Sprintf("A pass would disable, delete, move or rename %d accounts which, with the changes of the last 24 hours, is more than the guard allows (%d of %d synced accounts). "+
					"None of those changes were made. Review the list on the Directory sync page and choose Apply this once or Keep paused.",
					p.Count, p.Threshold, p.Base)})
		}
	}
	pendingMoves := 0
	for _, m := range d.state.Moves {
		if m.State == "pending" {
			pendingMoves++
		}
	}
	if pendingMoves > 0 {
		out = append(out, securityNotice{ID: "directory_sync_moves", Title: "Accounts wait to be moved to another agency",
			Text: fmt.Sprintf("The directory puts %d synced accounts in another agency. They stay where they are, enabled, until you approve or refuse each move on the Directory sync page.", pendingMoves)})
	}
	pendingAgency := 0
	for _, u := range d.state.Users {
		if u.PendingSince != "" {
			pendingAgency++
		}
	}
	if pendingAgency > 0 {
		out = append(out, securityNotice{ID: "directory_sync_pending_agency", Title: "Synced accounts wait for an agency decision",
			Text: fmt.Sprintf("The directory puts %d synced accounts in an agency that waits for your decision (approve, link or ignore it on the Directory sync page). "+
				"They stay where they are, as they are, for %d days; after that they are disabled until the agency is decided.", pendingAgency, int(dirSyncPendingDisable/(24*time.Hour)))})
	}
	if n := len(d.handLinks); n > 0 {
		out = append(out, securityNotice{ID: "directory_sync_hand_links", Title: "Directory users already linked by hand",
			Text: fmt.Sprintf("%d directory users are linked by hand (external ID) to an account here. The sync leaves those accounts alone and creates nothing for those users. "+
				"To have the directory manage such an account, use \"Let the directory manage this account\" on the Directory sync page.", n)})
	}
	if d.roleHeld > 0 {
		out = append(out, securityNotice{ID: "directory_sync_role_held", Title: "Admin accounts the directory disabled or removed",
			Text: fmt.Sprintf("%d synced accounts with a dashboard role are disabled in the directory, or no longer listed there, and stay enabled here: the sync never disables an admin. Check them on the Directory sync page (Skipped) and disable them on the Users page if the person left.", d.roleHeld)})
	}
	if cfg == nil || !cfg.Enabled {
		return out
	}
	pending := 0
	for _, a := range d.state.Agencies {
		if a.State == "pending" && a.Users > 0 {
			pending++
		}
	}
	if pending > 0 {
		out = append(out, securityNotice{ID: "directory_sync_agencies", Title: "Agencies from the directory wait for approval",
			Text: fmt.Sprintf("%d agencies in the directory have no MeshRelay agency yet; none of their users are created until you approve, link or ignore them on the Directory sync page.", pending)})
	}
	if n := d.localNameN; n > 0 {
		who := fmt.Sprintf("%d directory users are", n)
		if n == 1 {
			who = "1 directory user is"
		}
		out = append(out, securityNotice{ID: "directory_sync_local_names", Title: "Directory users not managed: a local account has their login name",
			Text: fmt.Sprintf("%s not managed because a local account has their login name (an account whose external ID was cleared, for instance). "+
				"The sync never changes a local account. If that is intended, nothing is needed; otherwise rename or delete the local account. "+
				"The list is under Users not synced in the last pass on the Directory sync page.", who),
			Action: "show_dsync_skipped"})
	}
	if t, err := time.Parse(time.RFC3339, d.state.FailingSince); err == nil && time.Since(t) > 30*time.Minute && d.state.Last != nil {
		out = append(out, securityNotice{ID: "directory_sync_failing", Title: "The directory sync is failing",
			Text: "Since " + t.Format("2006-01-02 15:04") + " every pass has failed and changed nothing: " + d.state.Last.Error})
	}
	return out
}

// --- the Users page --------------------------------------------------------------------

// directoryUserSummaryLocked adds to a Users page entry that the directory
// owns the account, and the callsign it suggests. Caller holds s.mu.
func (s *Server) directoryUserSummaryLocked(m map[string]interface{}, u *UserAccount) {
	if !dirManaged(u) {
		return
	}
	m["directory"] = true
	s.dirSyncLocked(func(d *directorySync) {
		if s.dirSyncLoadLocked() != nil {
			return
		}
		if r := d.state.Users[u.ExternalID]; r != nil && r.Callsign != "" {
			m["directory_callsign"] = r.Callsign
		}
	})
	s.phoneCallsignSummaryLocked(m, u) // phone_callsign.go
}

// --- accounts linked by hand ------------------------------------------------------------

// handleDirSyncHandOver lets the directory manage an account a super admin
// linked by hand (source "sso", or "authentik" without the directory's
// mark) to a directory user the last pass listed as "already linked by
// hand". The account gets the sync's source, the directory user's key and
// the directory_managed mark in one save: from the next pass on the
// directory renames, moves (after approval), disables and deletes it like
// the accounts it created. Never done by the sync on its own.
func (s *Server) handleDirSyncHandOver(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req struct {
		Ext      string `json:"ext"`
		Agency   string `json:"agency"`
		Username string `json:"username"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil || req.Ext == "" || req.Username == "" {
		writeJSONError(w, http.StatusBadRequest, "ext, agency and username are required")
		return
	}
	d := &s.dsync
	// No pass runs meanwhile (it plans from the accounts as they are).
	if !d.runMu.TryLock() {
		writeJSONError(w, http.StatusConflict, errDirSyncBusy.Error()+": try again in a moment")
		return
	}
	defer d.runMu.Unlock()
	var hl *dirHandLink
	var loadErr error
	d.mu.Lock()
	if loadErr = s.dirSyncLoadLocked(); loadErr == nil {
		for i := range d.handLinks {
			e := d.handLinks[i]
			if e.Ext == req.Ext && e.Agency == req.Agency && e.Username == req.Username {
				hl = &e
				break
			}
		}
	}
	d.mu.Unlock()
	if loadErr != nil {
		writeJSONError(w, http.StatusConflict, loadErr.Error())
		return
	}
	if hl == nil {
		writeJSONError(w, http.StatusNotFound, "the last pass did not list this account as linked by hand to that directory user: reload the page")
		return
	}
	if err := validateExternalRef(dirSyncUserSource, hl.Ext); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	by := dirSessionName(r, s)

	// The account, checked under the lock: still the same link as listed
	// (an older hand link of the sync's source may carry the directory
	// user's uid, or its uuid, as listed), and no other account has the
	// directory user's key. Its mark and new key are in one save; the
	// sync's record (bookkeeping) follows.
	s.mu.Lock()
	u := s.users[userKey(hl.Agency, hl.Username)]
	var refusal string
	switch {
	case u == nil:
		refusal = "the account no longer exists"
	case u.ExternalSource != hl.Source || u.ExternalID != hl.ID || !containsString(hl.ids, hl.ID):
		refusal = "the account's external ID changed since the last pass: reload the page"
	case dirManaged(u):
		refusal = "the directory manages this account already"
	default:
		if other := s.userByExternalIDLocked(dirSyncUserSource, hl.Ext); other != nil && other != u {
			refusal = fmt.Sprintf("another account (%s [%s]) is linked to this directory user already", other.Username, other.AgencyID)
		}
	}
	if refusal != "" {
		s.mu.Unlock()
		writeJSONError(w, http.StatusConflict, refusal)
		return
	}
	oldSrc, oldID := u.ExternalSource, u.ExternalID
	u.ExternalSource, u.ExternalID, u.DirectoryManaged = dirSyncUserSource, hl.Ext, true
	if err := s.saveUsers(); err != nil {
		u.ExternalSource, u.ExternalID, u.DirectoryManaged = oldSrc, oldID, false
		s.mu.Unlock()
		writeJSONError(w, http.StatusInternalServerError, "the account could not be saved: "+err.Error())
		return
	}
	s.mu.Unlock()
	var save func() error
	s.dirSyncLocked(func(d *directorySync) {
		if d.state.Users[hl.Ext] == nil {
			d.state.Users[hl.Ext] = &dirUserRec{UUID: hl.uuid, UID: hl.uid, Username: hl.DirUsername, Name: hl.DirName}
		}
		out := d.handLinks[:0]
		for _, e := range d.handLinks {
			if !(e.Agency == hl.Agency && e.Username == hl.Username) {
				out = append(out, e)
			}
		}
		d.handLinks = out
		d.reindexLocked()
		save = s.dirSyncSnapshotLocked()
	})
	if err := save(); err != nil {
		// The account is the directory's (users.json says so); the record
		// is made again by the next pass.
		log.Printf("Directory sync: %s could not be saved after a hand-over: %v", absPath(s.dirSyncStatePath()), err)
	}
	log.Printf("Directory sync: %q [%q] (linked by hand, %q/%q) handed over to the directory (user %q) by %q", hl.Username, hl.Agency, oldSrc, oldID, hl.DirUsername, by)
	s.activityLog.Add("user_external_id", hl.Username, fmt.Sprintf("External ID set to %s/%s by %s: the directory manages this account from now on (it was linked by hand, %s/%s)",
		dirSyncUserSource, hl.Ext, by, oldSrc, oldID), hl.Agency)
	s.kickDirectorySync()
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}
