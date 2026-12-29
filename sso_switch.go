// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// A person who reaches the dashboard through single sign-on, as seen from
// their phone account, and the move from a password dashboard login to
// single sign-on (docs/IDENTITY.md, "Single sign-on and password logins").
//
// A single sign-on sign-in never takes over a password dashboard login of the
// same agency and name (oidc.go): the provider's username alone does not
// prove that the provider's person is the one who holds that password, and
// the password login is the break-glass way in while the provider is down.
// The reverse holds as well: a password login is never written over a
// single sign-on login. So:
//
//   - the Users page shows, on a phone account, the role its person has
//     through single sign-on (the server works it out: GetUsers' sso_role);
//   - raising a phone account whose person has a single sign-on login links
//     the phone account to that login when the role asked for is the one the
//     provider's groups give, and is refused otherwise; it never asks for a
//     password and never makes a password login (UpdateUserRole);
//   - "Switch to single sign-on" is a super admin's deliberate decision that
//     the provider's person of that name is the holder of the password login:
//     it retires the password login, so their next single sign-on is let in
//     with the role their groups give, exactly as on a server where the
//     password login never existed.
//
//	POST /api/users/{username}/switch-to-sso?agency=ID    super admin

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
)

// ssoRank orders dashboard roles; the strongest single sign-on login of a
// person is the one shown.
var ssoRank = map[string]int{"dispatch": 1, "agency_admin": 2, "super_admin": 3}

type ssoRef struct {
	key string
	a   *WebAdmin
}

// ssoLoginsByUserLocked maps phone accounts to the single sign-on dashboard
// login of their person: a login that belongs to the account (identity.go,
// linkedUserLocked), else a single sign-on super admin login that belongs to
// no account and has the name of exactly one phone account (the person's
// phone account before it was raised to super admin; rule 3 of
// linkedUserLocked covers it from then on). Empty while single sign-on is
// off: such logins cannot be used then. Caller holds s.mu.
func (s *Server) ssoLoginsByUserLocked() map[*UserAccount]ssoRef {
	out := map[*UserAccount]ssoRef{}
	if s.oidc == nil {
		return out
	}
	keys := make([]string, 0, len(s.webAdmins))
	for k, a := range s.webAdmins {
		if a.SSO {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return out
	}
	sort.Strings(keys)
	var unlinked []ssoRef
	for _, k := range keys {
		a := s.webAdmins[k]
		if a.Role == "" {
			continue // left by a sign-in with no MeshRelay group (oidc.go)
		}
		if u := s.linkedUserLocked(a); u != nil {
			if a.Role == "super_admin" && !s.ssoMergeableLocked(u) {
				continue // a guest or a radio gateway is never a person's account
			}
			// The stronger role; at the same one (a person with a login in
			// several agencies, agency_switch.go) the account's own agency.
			if cur, ok := out[u]; !ok || ssoRank[a.Role] > ssoRank[cur.a.Role] ||
				(a.Role == cur.a.Role && a.AgencyID == u.AgencyID && cur.a.AgencyID != u.AgencyID) {
				out[u] = ssoRef{k, a}
			}
			continue
		}
		if a.Role == "super_admin" && a.AgencyID == "" && a.PhoneAccount == "" {
			unlinked = append(unlinked, ssoRef{k, a})
		}
	}
	if len(unlinked) > 0 {
		byName := map[string][]*UserAccount{}
		for _, u := range s.users {
			f := foldKey(u.Username)
			byName[f] = append(byName[f], u)
		}
		for _, r := range unlinked {
			if us := byName[foldKey(r.a.Username)]; len(us) == 1 && s.ssoMergeableLocked(us[0]) {
				if _, ok := out[us[0]]; !ok {
					out[us[0]] = r
				}
			}
		}
	}
	return out
}

// ssoLoginOfUserLocked: the single sign-on login of u's person, or "", nil.
// Caller holds s.mu.
func (s *Server) ssoLoginOfUserLocked(u *UserAccount) (string, *WebAdmin) {
	if u == nil || s.oidc == nil {
		return "", nil
	}
	r := s.ssoLoginsByUserLocked()[u]
	return r.key, r.a
}

// ssoRoleText names a dashboard login's role for a person: "super admin",
// "agency admin of fire", "dispatch for fire".
func ssoRoleText(role, agency string) string {
	switch role {
	case "super_admin":
		return "super admin"
	case "agency_admin":
		return "agency admin of " + agency
	case "dispatch":
		return "dispatch for " + agency
	}
	return role
}

// ssoRoleFits: the single sign-on login a already gives the dashboard role
// that phone role newRole ("admin" or "super_admin") in agency would.
func ssoRoleFits(a *WebAdmin, newRole, agency string) bool {
	switch newRole {
	case "super_admin":
		return a.Role == "super_admin"
	case "admin":
		return a.Role == "agency_admin" && a.AgencyID == agency
	}
	return false
}

// ssoRoleRefusal: why the phone account of a person whose dashboard role
// comes from the provider's groups cannot be given newRole here.
func (s *Server) ssoRoleRefusal(username string, a *WebAdmin, newRole, agency string) error {
	prefix := "meshrelay"
	if s.oidc != nil && s.oidc.cfg.GroupPrefix != "" {
		prefix = s.oidc.cfg.GroupPrefix
	}
	want, group := "agency admin of "+agency, prefix+"-"+agency+"-admins"
	if newRole == "super_admin" {
		want, group = "super admin", prefix+"-super-admins"
	}
	return &httpRefusal{http.StatusConflict, fmt.Sprintf(
		"%s signs in to the dashboard through single sign-on as %s. That role comes from the identity provider's groups, "+
			"so it is not changed here and no password login is made for them. To make them %s, add them to the group %s "+
			"at the identity provider: they get the role at their next single sign-on.",
		username, ssoRoleText(a.Role, a.AgencyID), want, group)}
}

// errSSOBesidePassword: a phone account whose role change would write its
// password login over a single sign-on login.
func errSSOBesidePassword(username string) error {
	return &httpRefusal{http.StatusConflict, fmt.Sprintf(
		"%s has a password dashboard login and a single sign-on login, and this role change would put the password login "+
			"in the single sign-on login's place. Use Switch to single sign-on first if they now sign in through single sign-on.", username)}
}

// --- Switch to single sign-on ------------------------------------------------------

// switchToSSORequest is who asks, for which account.
type switchToSSORequest struct {
	agencyID, username string
	callerKey          string // webAdmins key of the caller (a super admin)
	callerName         string
}

// SwitchToSSO retires the password dashboard login of the account at
// agencyID:username (its phone account's, else a dispatch login at that key,
// else a super admin login of that name with no phone account), so that the
// person's next single sign-on is let in. Refused while single sign-on is
// off, for the caller's own login, for a disabled account, and for the last
// super admin who can sign in with a password. Its password sessions end.
// Returns the retired login's role and agency.
func (s *Server) SwitchToSSO(req switchToSSORequest) (role, agency string, err error) {
	if s.oidc == nil {
		return "", "", &httpRefusal{http.StatusConflict,
			"Single sign-on is not configured on this server, so the password login is the only way this person can sign in. It is kept."}
	}
	s.mu.Lock()
	key := userKey(req.agencyID, req.username)
	var lk string
	var login *WebAdmin
	if u := s.users[key]; u != nil {
		lk, login = s.dashboardLoginLocked(u)
	} else if a := s.webAdmins[key]; a != nil && !a.SSO {
		lk, login = key, a
	} else if sk := userKey("", req.username); s.webAdmins[sk] != nil && !s.webAdmins[sk].SSO &&
		s.webAdmins[sk].Role == "super_admin" && s.linkedUserLocked(s.webAdmins[sk]) == nil {
		lk, login = sk, s.webAdmins[sk]
	}
	if login == nil {
		s.mu.Unlock()
		return "", "", &httpRefusal{http.StatusNotFound, req.username + " has no password dashboard login"}
	}
	if strings.EqualFold(lk, req.callerKey) {
		s.mu.Unlock()
		return "", "", &httpRefusal{http.StatusForbidden,
			"you cannot retire your own password login: another super admin can, once you have made sure your single sign-on works"}
	}
	if s.accountDisabledLocked(lk) {
		// A dispatch-only login keeps its disabled state on itself: retiring
		// it would let the person in through single sign-on.
		s.mu.Unlock()
		return "", "", &httpRefusal{http.StatusConflict,
			"this account is disabled: enable it first if this person should sign in through single sign-on"}
	}
	if login.Role == "super_admin" && s.activeSuperAdminsLocked(lk, nil) == 0 {
		s.mu.Unlock()
		return "", "", errLastSuperAdmin
	}
	delete(s.webAdmins, lk)
	if err := s.saveWebAdmins(); err != nil {
		s.webAdmins[lk] = login
		s.mu.Unlock()
		return "", "", fmt.Errorf("the change could not be saved, so the password login is kept: %w", err)
	}
	ended := s.revokeWebSessionsLocked(lk, "")
	role, agency = login.Role, login.AgencyID
	s.mu.Unlock()

	log.Printf("Password dashboard login %q [%s] (%s) retired by %q: the person signs in through single sign-on now; %d session(s) ended",
		login.Username, agency, role, req.callerName, ended)
	// A super admin's entry is a server-level one: agency admins never see
	// super admins (sso_switch.go).
	logAgency := req.agencyID
	if role == "super_admin" {
		logAgency = ""
	}
	s.activityLog.Add("dashboard_login_switched_to_sso", req.username,
		fmt.Sprintf("Password dashboard login (%s) retired by %s: signs in through single sign-on from now on", ssoRoleText(role, agency), req.callerName),
		logAgency)
	return role, agency, nil
}

// handleSwitchToSSO: super admin only (route wrapper and role table).
func (s *Server) handleSwitchToSSO(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	sess := s.getSession(r)
	if sess == nil || !isSuperAdmin(sess) {
		writeJSONError(w, http.StatusForbidden, "only a super admin can switch a dashboard login to single sign-on")
		return
	}
	agencyID, username := s.identityTarget(r, sess)
	role, agency, err := s.SwitchToSSO(switchToSSORequest{agencyID: agencyID, username: username,
		callerKey: sess.adminKey, callerName: sess.Username})
	if err != nil {
		identityError(w, err)
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "retired_role": role, "retired_agency": agency})
}

// errSSOLoginOfAnother: the single sign-on login a role change would use
// belongs to another phone account.
func errSSOLoginOfAnother(username string, other *UserAccount) error {
	return &httpRefusal{http.StatusConflict, fmt.Sprintf(
		"the single sign-on login %s belongs to another account (%s [%s])", username, other.Username, other.AgencyID)}
}

// --- one person: a single sign-on super admin and the phone account ---------------
//
// A super admin through single sign-on and the phone account of the same
// name are one person. The link is the login's phone_account, stored
// automatically when exactly one phone account (any agency, any letter case)
// has the name: at the person's single sign-on and at start-up. With two or
// more, nothing is guessed: a super admin links one by hand (raising it to
// Super Admin). Guests and radio gateway logins are never linked.
//
// "The account is a super admin's" is derived from that link and the login's
// role, never stored on the phone account: its Role stays what it was, so
// the phone gains nothing (Role "admin"/"super_admin" makes a phone an
// emergency and floor supervisor, emergency_overflow.go and floor.go). When
// the provider's groups stop making the person a super admin, their login is
// re-keyed or dropped at the next sign-in and the account is an ordinary one
// again.
//
// Such an account is managed by super admins only (every route that deletes,
// disables, renames, moves, sets the role, password, QR code or phone keys of
// an account checks isSuperAdminAccountLocked), the directory sync leaves it
// alone (hasDashboardRoleLocked), and an agency admin never sees it: the
// Users list leaves it out as it leaves out super admins' phone accounts,
// and a direct request gets the same answers as for those.

// ssoMergeableLocked: u can be a person's own phone account: not a guest
// and not a radio gateway's login. Caller holds s.mu.
func (s *Server) ssoMergeableLocked(u *UserAccount) bool {
	return u != nil && u.GuestExpiresAt == nil && s.lmrBridgeByUsername(u.AgencyID, u.Username) == nil
}

// uniquePhoneNamedLocked: the one phone account named name (any agency, any
// letter case) when exactly one has it and it can be a person's own; else
// nil. Caller holds s.mu.
func (s *Server) uniquePhoneNamedLocked(name string) *UserAccount {
	f := foldKey(name)
	var found *UserAccount
	n := 0
	for _, u := range s.users {
		if foldKey(u.Username) == f {
			found = u
			n++
		}
	}
	if n != 1 || !s.ssoMergeableLocked(found) {
		return nil
	}
	return found
}

// autoLinkSSOLocked stores the phone-account link of a single sign-on super
// admin login that has none, when exactly one phone account has its name.
// Returns true when it changed. Caller holds s.mu for writing.
func (s *Server) autoLinkSSOLocked(a *WebAdmin) bool {
	if a == nil || !a.SSO || a.Role != "super_admin" || a.PhoneAccount != "" {
		return false
	}
	u := s.uniquePhoneNamedLocked(a.Username)
	if u == nil {
		return false
	}
	a.PhoneAccount = userKey(u.AgencyID, u.Username)
	log.Printf("SSO: super admin %q linked to the phone account %q [%s] of the same name", a.Username, u.Username, u.AgencyID)
	return true
}

// linkSSOSuperAdmins runs autoLinkSSOLocked on every login, at start-up once
// single sign-on is configured (logins saved before the automatic link).
func (s *Server) linkSSOSuperAdmins() {
	if s.oidc == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for _, a := range s.webAdmins {
		if s.autoLinkSSOLocked(a) {
			changed = true
		}
	}
	if changed {
		if err := s.saveWebAdmins(); err != nil {
			log.Printf("SSO: saving the phone account links: %v", err)
		}
	}
}

// ssoSuperAdminOfLocked: the single sign-on super admin login of u's
// person, or nil. Caller holds s.mu.
func (s *Server) ssoSuperAdminOfLocked(u *UserAccount) *WebAdmin {
	if u == nil || s.oidc == nil {
		return nil
	}
	if r, ok := s.ssoLoginsByUserLocked()[u]; ok && r.a.Role == "super_admin" {
		return r.a
	}
	return nil
}

// isSuperAdminAccountLocked: u is a super admin's phone account, by its own
// role or as the account of a single sign-on super admin. Only a super
// admin manages it, and agency admins do not see it. Caller holds s.mu.
func (s *Server) isSuperAdminAccountLocked(u *UserAccount) bool {
	return u != nil && (u.Role == "super_admin" || s.ssoSuperAdminOfLocked(u) != nil)
}

// ssoNameRefusalLocked: why a non-super-admin caller may not give out the
// login name name: a single sign-on super admin of that name has no phone
// account yet, and a new one would become theirs (it would be managed by
// super admins only from then on). Neutral: it does not say why. Caller
// holds s.mu.
func (s *Server) ssoNameRefusalLocked(session *WebSession, name string) string {
	if session == nil || isSuperAdmin(session) || s.oidc == nil {
		return ""
	}
	f := foldKey(name)
	for _, a := range s.webAdmins {
		if a.SSO && a.Role == "super_admin" && foldKey(a.Username) == f && s.linkedUserLocked(a) == nil {
			log.Printf("Refused: admin %q [%s] may not give out login name %q: a single sign-on super admin of that name has no phone account yet",
				session.Username, session.AgencyID, name)
			return fmt.Sprintf("the login name %q is not available; a server admin can create it", name)
		}
	}
	return ""
}

// dropSSORoles: the provider gave the person with subject sub no
// MeshRelay role. Their single sign-on logins end: removed, or, when
// disabled, kept without a role so the disabled state stays with the
// person (oidc.go checks it by subject). Their sessions end. Takes s.mu.
func (s *Server) dropSSORoles(sub string) {
	s.mu.Lock()
	changed := false
	for k, a := range s.webAdmins {
		if !a.SSO || a.Subject != sub || sub == "" {
			continue
		}
		s.revokeWebSessionsLocked(k, "")
		if a.Disabled != nil {
			if a.Role != "" {
				a.Role, a.Agencies = "", nil
				changed = true
			}
			continue
		}
		delete(s.webAdmins, k)
		changed = true
	}
	if changed {
		if err := s.saveWebAdmins(); err != nil {
			log.Printf("SSO: saving after a sign-in with no MeshRelay group: %v", err)
		}
	}
	s.mu.Unlock()
}
