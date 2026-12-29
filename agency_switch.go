// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// The agency switcher (docs/IDENTITY.md, "Admins of several agencies"): a
// person who is agency admin of more than one agency through single sign-on
// works in one of them at a time and changes over with a POST.
//
//	GET  /api/session          "agencies": what the person may switch between
//	POST /api/session/agency   {"agency": "<id>"}    agency admins
//
// What a person may administer is kept on their dashboard logins (WebAdmin.
// Agencies: one entry per agency and where it comes from), written at every
// single sign-on and cut by the directory sync. A switch checks it again:
// the agency exists, a TAK Portal entry is still what the sync last read, no
// account of the person is disabled, no password login stands at the target.
//
// The person has one login record (and so one webAdmins key) per agency they
// have worked in, exactly the record a sign-in to that agency makes. A
// session belongs to one record: a switch makes a NEW session (new cookie)
// on the target's record and ends the old one with its sockets. Nothing else
// in the server knows about switching: every handler reads the agency from
// the session, and no session ever changes its agency.
//
// Other tabs of the same browser share the cookie, so a page loaded for the
// old agency would now act on the new one. Pages therefore name the agency
// they were loaded for (agencyHeader, or agencyParam on a WebSocket) and
// agencyPageGuard refuses a request that names another. For a person with
// several agencies a request that changes something must name it.

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	agencyHeader = "X-MeshRelay-Agency"
	agencyParam  = "session_agency"
)

// ssoAgency is one agency a single sign-on person is agency admin of.
type ssoAgency struct {
	ID string `json:"id"`
	// Source: "" for a meshrelay-<agency>-admins group of the ID token at
	// the last sign-in, roleSourcePortal for TAK Portal's.
	Source string `json:"source,omitempty"`
}

func (a *WebAdmin) ssoAgency(id string) (ssoAgency, bool) {
	for _, g := range a.Agencies {
		if g.ID == id {
			return g, true
		}
	}
	return ssoAgency{}, false
}

// otherAgencies: the agencies of a besides the login's own, by ID.
func (a *WebAdmin) otherAgencies() []string {
	var out []string
	for _, g := range a.Agencies {
		if g.ID != a.AgencyID {
			out = append(out, g.ID)
		}
	}
	sort.Strings(out)
	return out
}

// oidcAdminAgencies: every agency the explicit groups make the person agency
// admin of, in the spelling of the stores (agencies), sorted.
func oidcAdminAgencies(prefix string, groups []string, agencies map[string]*Agency) []string {
	p := strings.ToLower(prefix) + "-"
	var out []string
	for id := range agencies {
		for _, g := range groups {
			if strings.EqualFold(strings.TrimSpace(g), p+id+"-admins") {
				out = append(out, id)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// mergeSSOAgencies: the explicit agencies and TAK Portal's, each once (the
// explicit group counts when both name it).
func mergeSSOAgencies(explicit, portal []string) []ssoAgency {
	var out []ssoAgency
	seen := map[string]bool{}
	add := func(ids []string, source string) {
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				out = append(out, ssoAgency{ID: id, Source: source})
			}
		}
	}
	add(explicit, "")
	add(portal, roleSourcePortal)
	return out
}

// portalAgenciesNowLocked: the MeshRelay agencies subject sub is agency
// admin of in TAK Portal as last read, by the rules of a sign-in (the switch
// and the sync on, a recent reading of the address in effect, the agency
// still linked). Caller holds s.mu.
func (s *Server) portalAgenciesNowLocked(sub string) map[string]bool {
	out := map[string]bool{}
	if sub == "" || s.config == nil || !s.config.DirectorySync.portalAdminsOn() {
		return out
	}
	s.dirSyncLocked(func(d *directorySync) {
		if s.dirSyncLoadLocked() != nil || s.portalReadingLocked() != "" {
			return
		}
		for id, a := range d.state.PortalAdmins.Agencies {
			if a != nil && hasSorted(a.Subjects, sub) {
				if mr := s.portalAgencyLocked(id); mr != "" {
					out[mr] = true
				}
			}
		}
	})
	return out
}

// switchableAgenciesLocked: the agencies the person of login a administers
// now, the login's own among them. Caller holds s.mu.
func (s *Server) switchableAgenciesLocked(a *WebAdmin) []ssoAgency {
	if a == nil || !a.SSO || a.Role != "agency_admin" || s.oidc == nil {
		return nil
	}
	var portal map[string]bool
	var out []ssoAgency
	for _, g := range a.Agencies {
		if s.agencies[g.ID] == nil {
			continue
		}
		if g.Source == roleSourcePortal && g.ID != a.AgencyID {
			if portal == nil {
				portal = s.portalAgenciesNowLocked(a.Subject)
			}
			if !portal[g.ID] {
				continue
			}
		}
		out = append(out, g)
	}
	return out
}

// sessionAgenciesLocked is what /api/session offers: id and name of each
// agency, by name; nil unless there are two. Caller holds s.mu.
func (s *Server) sessionAgenciesLocked(a *WebAdmin) []map[string]string {
	list := s.switchableAgenciesLocked(a)
	if len(list) < 2 {
		return nil
	}
	out := make([]map[string]string, 0, len(list))
	for _, g := range list {
		name := s.agencies[g.ID].Name
		if name == "" {
			name = g.ID
		}
		out = append(out, map[string]string{"id": g.ID, "name": name})
	}
	sort.Slice(out, func(i, j int) bool {
		if x, y := strings.ToLower(out[i]["name"]), strings.ToLower(out[j]["name"]); x != y {
			return x < y
		}
		return out[i]["id"] < out[j]["id"]
	})
	return out
}

// ssoSiblingDisabledLocked: another login of the person of a (one per agency
// they have worked in) belongs to a disabled account. The person is one: a
// disable in any of their agencies holds in all, as it does at a sign-in.
// Caller holds s.mu.
func (s *Server) ssoSiblingDisabledLocked(a *WebAdmin) bool {
	if !a.SSO || len(a.Agencies) < 2 || a.Subject == "" {
		return false
	}
	for _, g := range a.Agencies {
		if g.ID == a.AgencyID {
			continue
		}
		k := userKey(g.ID, a.Username)
		if b := s.webAdmins[k]; b != nil && b.SSO && b.Subject == a.Subject && s.accountDisabledLocked(k) {
			return true
		}
	}
	return false
}

// ssoLoginLocked returns the single sign-on login record at key for subject
// sub, made when there is none. A record left by another person of that
// username is not taken over: it goes, with its sessions. The caller has
// checked that no password login is there. Caller holds s.mu for writing.
func (s *Server) ssoLoginLocked(key, username, sub string) *WebAdmin {
	a := s.webAdmins[key]
	if a != nil && a.Subject != sub {
		s.revokeWebSessionsLocked(key, "")
		a = nil
	}
	if a == nil {
		a = &WebAdmin{Username: username, SSO: true, Subject: sub,
			// Unusable for password sign-in; also the session binding (sessionFor).
			PasswordHash: "sso:" + randomURLToken(24)}
		s.webAdmins[key] = a
	}
	return a
}

// dropSSOAgencyLocked takes a deleted agency off every person's list, so an
// agency made later under the same ID is not theirs. Caller holds s.mu for
// writing; returns true when something changed.
func (s *Server) dropSSOAgencyLocked(id string) bool {
	return s.filterSSOAgenciesLocked(func(_ *WebAdmin, g ssoAgency) bool { return g.ID != id })
}

// filterSSOAgenciesLocked keeps the entries keep says. The lists are
// replaced, never changed in place (copies of a login share them).
func (s *Server) filterSSOAgenciesLocked(keep func(a *WebAdmin, g ssoAgency) bool) bool {
	changed := false
	for _, a := range s.webAdmins {
		var left []ssoAgency
		for _, g := range a.Agencies {
			if keep(a, g) {
				left = append(left, g)
			}
		}
		if len(left) != len(a.Agencies) {
			a.Agencies, changed = left, true
		}
	}
	return changed
}

// SwitchAgency moves the session token to agency target. Returns the token
// of the new session (the same one when it works there already).
func (s *Server) SwitchAgency(token, target string) (newToken, from string, err error) {
	refuse := func(code int, msg string) (string, string, error) { return "", "", &httpRefusal{code, msg} }
	sess := s.sessionFor(token)
	if sess == nil {
		return refuse(http.StatusUnauthorized, "unauthorized")
	}
	const notYours = "you are not an agency admin of that agency (sign in again if this changed just now)"
	s.mu.RLock()
	sub := ""
	if a := s.webAdmins[sess.adminKey]; a != nil && a.SSO {
		sub = a.Subject
	}
	s.mu.RUnlock()
	// The person's synced account, by the permanent subject (takes s.mu).
	own := ""
	if sub != "" {
		if ag, u, ok := s.LookupUserByDirectorySubject(sub); ok {
			own = userKey(ag, u)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.webSessions[token]
	cur := s.webAdmins[sess.adminKey]
	// As in sessionFor, now under the lock the switch is made under.
	if old == nil || cur == nil || old.expired(time.Now()) || old.adminKey != sess.adminKey || cur.PasswordHash != old.pwHash ||
		cur.Role != old.Role || cur.AgencyID != old.AgencyID || cur.Subject != sub ||
		s.accountDisabledLocked(sess.adminKey) || s.ssoSiblingDisabledLocked(cur) {
		return refuse(http.StatusUnauthorized, "unauthorized")
	}
	if !cur.SSO || cur.Role != "agency_admin" || sub == "" {
		return refuse(http.StatusForbidden, notYours)
	}
	var grant *ssoAgency
	for _, g := range s.switchableAgenciesLocked(cur) {
		if g.ID == target {
			g := g
			grant = &g
		}
	}
	if grant == nil {
		return refuse(http.StatusForbidden, notYours)
	}
	if target == cur.AgencyID {
		return token, cur.AgencyID, nil
	}
	key := userKey(target, cur.Username)
	if s.accountDisabledLocked(key) || (own != "" && s.userDisabledLocked(s.users[own])) {
		return refuse(http.StatusForbidden, "your account in that agency is disabled: contact its administrator")
	}
	before := s.webAdmins[key]
	if before != nil && !before.SSO {
		return refuse(http.StatusConflict, "a password dashboard login with your name exists in that agency, so single sign-on does not take it over: "+
			"ask a super admin to use Switch to single sign-on for it on the Users page")
	}

	// The record a sign-in to that agency makes (oidc.go), linked to the
	// same phone account unless one sits at its own key.
	var undo WebAdmin
	if before != nil {
		undo = *before
	}
	a := s.ssoLoginLocked(key, cur.Username, sub)
	a.Role, a.AgencyID, a.MustChangePassword = "agency_admin", target, false
	a.RoleSource, a.Agencies = grant.Source, cur.Agencies
	if a.PhoneAccount == "" && s.users[key] == nil {
		if u := s.linkedUserLocked(cur); u != nil {
			a.PhoneAccount = userKey(u.AgencyID, u.Username)
		} else if s.users[own] != nil {
			a.PhoneAccount = own
		}
	}
	if err := s.saveWebAdmins(); err != nil {
		if before != nil {
			*before = undo
			s.webAdmins[key] = before
		} else {
			delete(s.webAdmins, key)
		}
		log.Printf("Agency switch of %q: the login could not be saved: %v", cur.Username, err)
		return refuse(http.StatusInternalServerError, "the switch could not be saved, so nothing changed")
	}

	// A new session with what is left of the old one's lifetime; the old one
	// ends with its sockets.
	newToken = s.generateSessionToken()
	next := &WebSession{Username: a.Username, Role: a.Role, AgencyID: a.AgencyID, adminKey: key, pwHash: a.PasswordHash,
		createdAt: old.createdAt, ended: make(chan struct{})}
	next.lastSeen.Store(time.Now().UnixNano())
	delete(s.webSessions, token)
	s.makeRoomForWebSessionLocked(key)
	s.webSessions[newToken] = next
	if old.ended != nil {
		close(old.ended)
	}
	for _, dc := range s.dispatchConns {
		if dc.token == token {
			dc.end("switched")
		}
	}
	return newToken, cur.AgencyID, nil
}

// handleSwitchAgency: agency admins (role table). The body names the agency,
// the cookie the session; nothing else is accepted.
func (s *Server) handleSwitchAgency(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req struct {
		Agency string `json:"agency"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Agency == "" {
		writeJSONError(w, http.StatusBadRequest, "agency is required")
		return
	}
	sess := s.getSession(r)
	token := sessionToken(r)
	next, from, err := s.SwitchAgency(token, req.Agency)
	if err != nil {
		if sess != nil {
			log.Printf("Agency switch of %q [%q] to %.80q refused: %v", sess.Username, sess.AgencyID, req.Agency, err)
		}
		identityError(w, err)
		return
	}
	if next != token {
		setSessionCookie(w, next)
		log.Printf("Agency switch: %q now works in %q (was %q) from %s", sess.Username, req.Agency, from, s.clientIP(r))
		// Which agencies one person administers is a super admin's to see:
		// the switch is a server-level entry, the agency's own reads like
		// any sign-in.
		s.activityLog.Add("agency_switch", sess.Username, fmt.Sprintf("Agency switched from %s to %s", from, req.Agency), "")
		s.activityLog.Add("admin_login", sess.Username, "Web dashboard login via SSO (role: agency_admin)", req.Agency)
	}
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "agency_id": req.Agency})
}

// setSessionCookie: the cookie of a single sign-on session (oidc.go).
func setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{Name: "session", Value: token, Path: "/", HttpOnly: true,
		MaxAge: int(webSessionMaxLifetime / time.Second), Secure: true, SameSite: http.SameSiteStrictMode})
}

// agencyPageGuard says why a request of session sess comes from a page of
// another agency ("" = it does not). Only agency admins have it checked.
func (s *Server) agencyPageGuard(sess *WebSession, r *http.Request) string {
	if sess.Role != "agency_admin" || r.URL.Path == "/api/logout" {
		return "" // signing out is right from any page
	}
	page := r.Header.Get(agencyHeader)
	if page == "" {
		page = r.URL.Query().Get(agencyParam)
	}
	if page != "" {
		if page != sess.AgencyID {
			return "this page was opened for another agency: reload it"
		}
		return ""
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return ""
	}
	switch r.URL.Path {
	case "/api/session/agency", "/api/admin/change-password":
		return ""
	}
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if a := s.webAdmins[sess.adminKey]; a != nil && len(a.Agencies) > 1 {
		return "you administer several agencies: name the one this is for in the " + agencyHeader + " header (reload the page)"
	}
	return ""
}
