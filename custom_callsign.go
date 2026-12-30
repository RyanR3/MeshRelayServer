// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// A callsign an admin chooses for one account (docs/IDENTITY.md, "Custom
// callsign"; the Users page's Edit dialog and the Handsets page). The server
// offers it to the account's phones at sign-in like the automatic callsigns
// (phone_callsign.go), before all of them: the directory's AGENCY-NAME and a
// handset's LOGIN-LASTNAME. The rules are the same: A-Z, 0-9 and '-', at most
// phoneCallsignMaxLen, reserved for its account, and refused when it is, or
// looks like, another account's callsign or login in the agency or a
// mutual-aid partner.
//
// Stored on the account (CustomCallsign), so it follows a rename and a move,
// and the directory sync, which owns other fields, never touches it. When it
// collides later (a move, a new login name) it is kept but not offered, the
// pages say why, and the account is offered its automatic callsign: its
// phones would otherwise stay on a callsign the server refuses at JOIN.
//
// Cleared, the account is back on its automatic callsign. A phone keeps the
// callsign it has when a sign-in offers none, so an account that has none is
// offered its login name until a phone was back under it (HandsetUserPast,
// handset_assign.go), unless no phone ever took the custom one.
//
// Delivery is that of an assignment (handsetCallsignTick) with one
// difference: only the Android app connects again by itself after the notice.
// An iPhone or the ATAK plugin would stay signed out, so they are never sent
// one and take the callsign at their next sign-in (signsInAgain).
//
// It is the account's: every phone signed in with the login gets it.

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
)

const phoneSignInAgain = "The callsign of this phone was changed. Signing in again."

// signsInAgain: a phone that named itself client at its sign-in connects
// again by itself after a "session ended" notice.
func signsInAgain(client string) bool {
	kind, _ := parseClientName(client)
	return kind == "android"
}

// customCallsignLocked: account has a custom callsign. Caller holds s.mu.
func (s *Server) customCallsignLocked(account string) bool {
	u := s.users[account]
	return u != nil && u.CustomCallsign != ""
}

// setCustomCallsignLocked gives u the callsign cs ("" clears). The caller
// saves the users. Caller holds s.mu for writing.
func (s *Server) setCustomCallsignLocked(u *UserAccount, cs string) {
	old := u.CustomCallsign
	u.CustomCallsign = cs
	if old == "" || cs != "" || u.HandsetUser != "" {
		return
	}
	taken := len(u.HandsetNames) > 0
	key := userKey(u.AgencyID, u.Username)
	for addr, sess := range s.authSessions {
		taken = taken || sess.offered == old && s.authAccounts[addr] == key
	}
	u.HandsetUserPast = u.HandsetUserPast || taken
}

type callsignJSON struct {
	AgencyID string `json:"agency_id"`
	Username string `json:"username"`
	// Callsign: the custom callsign, "" none; Automatic: what the account is
	// offered without one, "" nothing (its phones keep their own).
	Callsign  string `json:"callsign"`
	Automatic string `json:"automatic"`
	// Why: why Callsign can't be used; Phones: how many phones are signed in
	// with the login now.
	Why    string `json:"why"`
	Phones int    `json:"phones"`
}

// handleSetCallsign:
// POST /api/my-agency/callsign {agency_id (super admin), username, callsign, preview}
// callsign: "" for the automatic one; preview: true changes nothing.
func (s *Server) handleSetCallsign(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	agencyID, isSuper := s.callerAgency(r)
	by := ""
	if sess := s.getSession(r); sess != nil {
		by = sess.Username
	}
	var req struct {
		AgencyID string `json:"agency_id"` // super admin only
		Username string `json:"username"`
		Callsign string `json:"callsign"`
		Preview  bool   `json:"preview"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if isSuper && req.AgencyID != "" {
		agencyID = req.AgencyID
	}
	cs := strings.ToUpper(strings.TrimSpace(req.Callsign))
	if cs != "" && !validHandsetCallsign(cs) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("a callsign is 1 to %d letters A-Z, digits and -, not starting or ending with -", phoneCallsignMaxLen))
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	key := userKey(agencyID, req.Username)
	u := s.users[key]
	if u == nil || u.AgencyID != agencyID || !isSuper && s.isSuperAdminAccountLocked(u) {
		writeJSONError(w, http.StatusNotFound, "user not found")
		return
	}
	if !s.handsetPickableLocked(key, u, s.gatewayKeysLocked()) {
		writeJSONError(w, http.StatusBadRequest, "a guest or radio gateway login can't have a custom callsign")
		return
	}

	// Try it, as handleAssignHandset does.
	old, oldPast := u.CustomCallsign, u.HandsetUserPast
	undo := func() {
		u.CustomCallsign, u.HandsetUserPast = old, oldPast
		s.phoneCallsignsChanged()
	}
	if cs != old {
		s.setCustomCallsignLocked(u, cs)
		s.phoneCallsignsChanged()
	}
	v := s.phoneCSLocked()
	out := callsignJSON{AgencyID: agencyID, Username: u.Username, Callsign: cs}
	if cs == "" {
		out.Automatic = v.of(key)
	} else {
		out.Automatic = v.automatic(key)
		out.Why = handsetWhyText(cs, v.customWhy[key])
	}
	phones := map[string]bool{}
	s.eachClientOfLocked(map[string]bool{agencyID: true}, func(c *Client) {
		switch {
		case c.Account == key:
			if c.Addr != nil && !isConsoleAddr(c.Addr) {
				phones[c.Addr.String()] = true
			}
		case cs != "" && out.Why == "" && strings.EqualFold(c.Username, cs):
			out.Why = "another unit is online as " + cs + " now"
		}
	})
	out.Phones = len(phones)
	if req.Preview || cs == old {
		undo()
		json.NewEncoder(w).Encode(out)
		return
	}
	if out.Why != "" {
		undo()
		writeJSONError(w, http.StatusConflict, "callsign not changed: "+out.Why)
		return
	}
	if err := s.saveUsers(); err != nil {
		undo()
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	// A call that is on now is seen from its next packets: it counts as
	// talking until then.
	s.eachClientOfLocked(map[string]bool{agencyID: true}, func(c *Client) {
		if c.Account == key && c.direct == nil && c.Addr != nil && !isConsoleAddr(c.Addr) {
			c.direct = &handsetTalk{}
			c.direct.talk.Store(time.Now().UnixNano())
		}
	})
	what := fmt.Sprintf("Callsign set to %s by %s", cs, by)
	if cs == "" {
		what = fmt.Sprintf("Custom callsign %s removed by %s: automatic again", old, by)
	} else if old != "" {
		what = fmt.Sprintf("Callsign changed from %s to %s by %s", old, cs, by)
	}
	s.activityLog.Add("callsign_changed", u.Username, what, agencyID)
	log.Printf("Custom callsign of %q [%s]: %q (was %q) by %q", u.Username, agencyID, cs, old, by)
	json.NewEncoder(w).Encode(out)
}
