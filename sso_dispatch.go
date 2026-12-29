// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Dispatchers chosen in MeshRelay who sign in through single sign-on
// (docs/DIRECTORY_SYNC.md, "Dispatchers chosen here"). Everyone the directory
// sync manages is a plain user: a phone account, no dashboard and no console.
// An agency admin (own agency) or a super admin marks a person as a
// dispatcher on the Users page; no meshrelay-<agency>-dispatch group is
// needed at the identity provider.
//
//	PUT /api/users/{username}/sso-dispatch?agency=ID   {"dispatcher": true}   admins
//
// The choice is kept on the person's phone account (UserAccount.SSODispatch).
// It is for one agency, the account's own, so a person has at most one. It is
// bound to the account's external ID (the person's permanent identifier in
// the directory), never to a name. A single sign-on gives the role only when
//
//   - the token's subject is the uid or uuid of an active, ordinary user the
//     sync read recently (portalAdminsMaxAge), of an agency linked here;
//   - that user's managed account is marked, in that same agency;
//   - the token's groups and TAK Portal give no role (oidc.go looks at those
//     first): it never replaces a stronger role, or an explicit group's.
//
// The login ends with its sessions when the mark is removed, the account is
// deleted, moved or no longer the directory's, the sync is turned off, or a
// good pass no longer finds the person (endLostSSODispatch). sessionFor
// checks the mark on every request as well.

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"
)

// roleSourceChosen: WebAdmin.RoleSource of a dispatch login whose role was
// given on the Users page (roleSourcePortal, "" are the others).
const roleSourceChosen = "chosen"

// ssoDispatch marks a phone account's person as a dispatcher. Replaced, never
// changed in place.
type ssoDispatch struct {
	Agency string `json:"agency"` // the account's agency when it was given
	Ext    string `json:"ext"`    // the account's external ID when it was given
	By     string `json:"by"`
	At     string `json:"at"`
}

// dirPeople: the active, in-scope people of the last good pass by each of
// their identifiers. In memory only: after a restart the first pass fills it.
type dirPeople struct {
	at  time.Time
	url string
	by  map[string]*dirPerson
}

type dirPerson struct{ ext, uuid, uid, agency string }

func dirPeopleFrom(users []dirUser, url string, now time.Time) *dirPeople {
	p := &dirPeople{at: now, url: url, by: map[string]*dirPerson{}}
	for i := range users {
		u := &users[i]
		if !u.Active || u.OutOfScope != "" || u.AgencyID == "" {
			continue
		}
		x := &dirPerson{ext: u.ExtID, uuid: u.UUID, uid: u.UID, agency: u.AgencyID}
		for _, id := range []string{x.ext, x.uuid, x.uid} {
			if id != "" {
				p.by[id] = x
			}
		}
	}
	return p
}

// ssoDispatchOf: u's mark while it is good for the account as it is now.
func ssoDispatchOf(u *UserAccount) *ssoDispatch {
	if !dirManaged(u) || u.SSODispatch == nil || u.SSODispatch.Agency != u.AgencyID || u.SSODispatch.Ext != u.ExternalID {
		return nil
	}
	return u.SSODispatch
}

// dirPeopleLocked: what the last good pass read, or why it does not count.
// Caller holds s.mu and d.mu.
func (s *Server) dirPeopleLocked() (*dirPeople, string) {
	d, cfg := &s.dsync, s.config.DirectorySync
	if cfg == nil || !cfg.Enabled {
		return nil, "the directory sync is off"
	}
	if s.dirSyncLoadLocked() != nil {
		return nil, "the directory sync cannot read its own state"
	}
	if d.people == nil || d.people.url != dirNormURL(cfg.address()) {
		return nil, "the directory has not been read yet"
	}
	if d.clock().Sub(d.people.at) > cfg.portalAdminsMaxAge() {
		return nil, "the directory was last read too long ago"
	}
	return d.people, ""
}

// ssoDispatchWhyLocked: why the mark of u gives no role now ("" = it does).
// Caller holds s.mu.
func (s *Server) ssoDispatchWhyLocked(u *UserAccount) (why string) {
	if ssoDispatchOf(u) == nil {
		return "not chosen as a dispatcher"
	}
	s.dirSyncLocked(func(*directorySync) {
		var p *dirPeople
		if p, why = s.dirPeopleLocked(); why != "" {
			return
		}
		x := p.by[u.ExternalID]
		switch {
		case x == nil:
			why = "the directory has no active user for this account"
		case s.portalAgencyLocked(x.agency) != u.AgencyID:
			why = "the directory has this person in another agency, or the agency is not linked"
		}
	})
	return why
}

// ssoDispatchForLocked: the marked account of the person with the token's
// subject sub, when the role counts now; else why not, for the log ("" for a
// person who is not marked). Caller holds s.mu.
func (s *Server) ssoDispatchForLocked(sub string) (u *UserAccount, why string) {
	if sub == "" {
		return nil, ""
	}
	ids := []string{sub}
	s.dirSyncLocked(func(d *directorySync) {
		var p *dirPeople
		if p, why = s.dirPeopleLocked(); why != "" {
			ids = append(ids, d.subjects[sub])
			return
		}
		x := p.by[sub]
		if x == nil || (sub != x.uid && sub != x.uuid) { // a pk is never enough
			ids = nil
			return
		}
		ids = []string{x.ext, x.uuid, x.uid}
	})
	for _, id := range ids {
		if id == "" {
			continue
		}
		a := s.userByExternalIDLocked(dirSyncUserSource, id)
		if ssoDispatchOf(a) == nil {
			continue
		}
		if why == "" {
			why = s.ssoDispatchWhyLocked(a)
		}
		if why != "" {
			return nil, why
		}
		return a, ""
	}
	return nil, ""
}

// chosenLoginLostLocked: a is a dispatch login given by a mark that is gone
// (or no longer good for its account). Caller holds s.mu.
func (s *Server) chosenLoginLostLocked(a *WebAdmin) bool {
	if !a.SSO || a.RoleSource != roleSourceChosen {
		return false
	}
	u := s.linkedUserLocked(a)
	return ssoDispatchOf(u) == nil || a.Role != "dispatch" || a.AgencyID != u.AgencyID
}

// endChosenLoginLocked removes the login at key k with its sessions; a
// disabled one is kept without a role (as in dropSSORoles).
func (s *Server) endChosenLoginLocked(k string) {
	s.revokeWebSessionsLocked(k, "")
	if a := s.webAdmins[k]; a.Disabled != nil {
		a.Role, a.RoleSource = "", ""
		return
	}
	delete(s.webAdmins, k)
}

// dropSSODispatchLocked takes u's mark away and ends the login it gave. The
// caller saves users.json; web_admins.json is saved here. Caller holds s.mu
// for writing. Returns false when u had no mark.
func (s *Server) dropSSODispatchLocked(u *UserAccount) bool {
	if u == nil || u.SSODispatch == nil {
		return false
	}
	u.SSODispatch = nil
	changed := false
	for k, a := range s.webAdmins {
		if a.SSO && a.RoleSource == roleSourceChosen && s.linkedUserLocked(a) == u {
			s.endChosenLoginLocked(k)
			changed = true
		}
	}
	if changed {
		if err := s.saveWebAdmins(); err != nil {
			log.Printf("SSO: saving after a dispatcher role ended: %v", err)
		}
	}
	return true
}

// endLostSSODispatch ends the dispatch logins whose mark is gone or, by the
// last good pass, no longer counts (all of them while the sync is off). While
// the directory has not been read, only the first is known. Takes s.mu, d.mu.
func (s *Server) endLostSSODispatch(why string) {
	type ended struct{ username, agency string }
	var list []ended
	s.mu.Lock()
	off := s.config == nil || s.config.DirectorySync == nil || !s.config.DirectorySync.Enabled
	var people *dirPeople
	s.dirSyncLocked(func(*directorySync) {
		if !off {
			people, _ = s.dirPeopleLocked()
		}
	})
	for k, a := range s.webAdmins {
		if !a.SSO || a.RoleSource != roleSourceChosen {
			continue
		}
		lost := off || s.chosenLoginLostLocked(a)
		if !lost && people != nil {
			u := s.linkedUserLocked(a)
			lost = s.ssoDispatchWhyLocked(u) != "" || people.by[a.Subject] != people.by[u.ExternalID]
		}
		if lost {
			list = append(list, ended{a.Username, a.AgencyID})
			s.endChosenLoginLocked(k)
		}
	}
	if len(list) > 0 {
		if err := s.saveWebAdmins(); err != nil {
			log.Printf("SSO: saving after a dispatcher role ended: %v", err)
		}
	}
	s.mu.Unlock()
	for _, e := range list {
		log.Printf("SSO: %q is no longer a dispatcher of %q (%s): sessions ended", e.username, e.agency, why)
		s.activityLog.Add("sso_role_ended", e.username, fmt.Sprintf("Dispatcher through single sign-on ended (%s); open console sessions ended", why), e.agency)
	}
}

// ssoDispatchRefusalLocked: why the person of account u cannot be marked as a
// dispatcher (nil = they can). Caller holds s.mu.
func (s *Server) ssoDispatchRefusalLocked(u *UserAccount) error {
	no := func(msg string) error { return &httpRefusal{http.StatusConflict, msg} }
	switch {
	case s.oidc == nil:
		return no("single sign-on is not configured on this server: create a dispatch login with a password instead")
	case !dirManaged(u) || u.GuestExpiresAt != nil:
		return no("only a person the directory sync manages can be a dispatcher through single sign-on: create a dispatch login with a password instead")
	case s.config.DirectorySync == nil || !s.config.DirectorySync.Enabled:
		return no("the directory sync is off, so single sign-on cannot tell who this person is")
	case u.Role == "admin" || s.isSuperAdminAccountLocked(u):
		return no("this person already has the dashboard as an admin")
	case s.userDisabledLocked(u):
		return no("this account is disabled: enable it first")
	case s.lmrBridgeByUsername(u.AgencyID, u.Username) != nil:
		return no("this account is a radio gateway's login")
	}
	if a := s.webAdmins[userKey(u.AgencyID, u.Username)]; a != nil && !a.SSO {
		return no("a password dashboard login with this name exists, and single sign-on does not take it over: a super admin can retire it with Switch to single sign-on")
	}
	linked := false
	s.dirSyncLocked(func(*directorySync) {
		if ag := s.agencies[u.AgencyID]; ag != nil && ag.ExternalSource == dirSyncAgencySource && s.dirSyncLoadLocked() == nil {
			linked = s.portalAgencyLocked(ag.ExternalID) == u.AgencyID
		}
	})
	if !linked {
		return no("this agency is not linked to the directory")
	}
	return nil
}

// replaceSSODispatchLocked takes u's mark and the login it gave out of the
// way of an admin role chosen for the account (updateUserRole). The caller
// calls done with the outcome: on success the login's sessions end, on an
// error (no dashboard password given yet, a name taken) the mark, the role
// and the login are put back, so nobody ends up with half of the change. A
// disabled account is refused: its disabled login must not be replaced by a
// new one. Caller holds s.mu for writing until done returns.
func (s *Server) replaceSSODispatchLocked(u *UserAccount) (done func(error), refusal error) {
	disabled := s.userDisabledLocked(u)
	var keys []string
	for k, a := range s.webAdmins {
		if a.SSO && a.RoleSource == roleSourceChosen && s.linkedUserLocked(a) == u {
			keys = append(keys, k)
			disabled = disabled || a.Disabled != nil
		}
	}
	if disabled {
		return nil, &httpRefusal{http.StatusConflict, "this account is disabled: enable it first"}
	}
	mark, role := u.SSODispatch, u.Role
	// What the change can write over: these keys, and those of an agency
	// admin's and a super admin's login.
	before := map[string]*WebAdmin{userKey(u.AgencyID, u.Username): nil, userKey("", u.Username): nil}
	for _, k := range keys {
		before[k] = nil
	}
	for k := range before {
		before[k] = s.webAdmins[k]
	}
	u.SSODispatch = nil
	for _, k := range keys {
		delete(s.webAdmins, k)
	}
	return func(err error) {
		if err == nil {
			for _, k := range keys {
				s.revokeWebSessionsLocked(k, "")
			}
			if len(keys) > 0 {
				if err := s.saveWebAdmins(); err != nil {
					log.Printf("SSO: saving after a dispatcher role ended: %v", err)
				}
			}
			log.Printf("SSO: %q [%q] is no longer a dispatcher through single sign-on (given role %s): sessions ended", u.Username, u.AgencyID, u.Role)
			s.activityLog.Add("sso_dispatch_removed", u.Username, "No longer a dispatcher through single sign-on (another role was given)", u.AgencyID)
			return
		}
		u.SSODispatch, u.Role = mark, role
		changed := false
		for k, a := range before {
			if s.webAdmins[k] == a {
				continue
			}
			if a == nil {
				delete(s.webAdmins, k)
				changed = true
				continue
			}
			s.webAdmins[k] = a
			changed = true
		}
		if changed {
			if err := s.saveWebAdmins(); err != nil {
				log.Printf("SSO: saving after a refused role change: %v", err)
			}
		}
	}, nil
}

// SetSSODispatch marks (on) or unmarks the account as a dispatcher through
// single sign-on. changed is false when it was so already.
func (s *Server) SetSSODispatch(agencyID, username string, on bool, by string) (changed bool, err error) {
	s.mu.Lock()
	u := s.users[userKey(agencyID, username)]
	if u == nil {
		s.mu.Unlock()
		return false, errNotFound
	}
	old := u.SSODispatch
	if on {
		if err := s.ssoDispatchRefusalLocked(u); err != nil {
			s.mu.Unlock()
			return false, err
		}
		if ssoDispatchOf(u) != nil {
			s.mu.Unlock()
			return false, nil
		}
		u.SSODispatch = &ssoDispatch{Agency: u.AgencyID, Ext: u.ExternalID, By: by, At: time.Now().Format(time.RFC3339)}
	} else {
		if old == nil {
			s.mu.Unlock()
			return false, nil
		}
		u.SSODispatch = nil
	}
	if err := s.saveUsers(); err != nil {
		u.SSODispatch = old
		s.mu.Unlock()
		return false, fmt.Errorf("the change could not be saved, so nothing changed: %w", err)
	}
	if !on {
		u.SSODispatch = old
		s.dropSSODispatchLocked(u)
	}
	s.mu.Unlock()
	if on {
		log.Printf("SSO: %q [%q] made a dispatcher through single sign-on by %q", username, agencyID, by)
		s.activityLog.Add("sso_dispatch_added", username, "Made a dispatcher (signs in through single sign-on) by "+by, agencyID)
	} else {
		log.Printf("SSO: %q [%q] is no longer a dispatcher through single sign-on (by %q): sessions ended", username, agencyID, by)
		s.activityLog.Add("sso_dispatch_removed", username, "No longer a dispatcher through single sign-on, by "+by+"; open console sessions ended", agencyID)
	}
	return true, nil
}

// handleSSODispatch: admins; an agency admin for its own agency's accounts.
func (s *Server) handleSSODispatch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	sess := s.getSession(r)
	if sess == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var req struct {
		Dispatcher *bool `json:"dispatcher"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || req.Dispatcher == nil {
		writeJSONError(w, http.StatusBadRequest, "dispatcher (true or false) is required")
		return
	}
	agencyID, username := s.identityTarget(r, sess)
	if !isSuperAdmin(sess) && !s.agencyAdminMayManage(sess.AgencyID, username) {
		writeJSONError(w, http.StatusForbidden, "cannot edit this user")
		return
	}
	changed, err := s.SetSSODispatch(agencyID, username, *req.Dispatcher, sess.Username)
	if err != nil {
		identityError(w, err)
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "dispatcher": *req.Dispatcher, "unchanged": !changed})
}

// ssoDispatchSummaryLocked adds to a Users page entry whether the person is
// a dispatcher through single sign-on, or can be made one. Caller holds s.mu.
func (s *Server) ssoDispatchSummaryLocked(m map[string]interface{}, u *UserAccount) {
	if g := ssoDispatchOf(u); g != nil {
		x := map[string]interface{}{"by": g.By, "at": g.At}
		if s.oidc == nil {
			x["inactive"] = "single sign-on is not configured"
		} else if why := s.ssoDispatchWhyLocked(u); why != "" {
			x["inactive"] = why
		}
		m["sso_dispatch"] = x
	} else if s.ssoDispatchRefusalLocked(u) == nil {
		m["can_sso_dispatch"] = true
	}
}
