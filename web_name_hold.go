// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Login names of admin accounts that an agency admin deleted or renamed are
// held for nameHoldFor.
//
// An agency admin may disable, delete or rename another admin of the same
// agency (agencies need that when someone leaves). But deleting a peer admin
// and creating the same login name again, with a password of one's own
// choosing, let one admin sign in as the other (retest S-C3). Now, after a
// non-super admin deletes or renames an admin account, that login name (in
// any letter case) cannot be created or taken by a rename by anyone but a
// server admin in that agency for 30 days, and the activity log says who
// did it (a separate, marked entry for the server admin when one admin
// disables, deletes or renames another).
//
// The hold is checked on every route an agency admin can give a login name
// out or a dashboard role to: create, bulk create, rename, an LMR bridge's
// gateway login, promotion to admin, and (as a name already taken) an
// in-app guest invite. It also matches names that only look like the held
// one, on the same skeleton as look-alike callsigns (callsign_skeleton.go):
// another script's look-alike letters, full-width forms, combining marks,
// odd spaces, trailing dots or a trailing " (label)".
//
// Kept in held_login_names.json next to web_admins.json (0600); a missing or
// unreadable file holds nothing.

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	nameHoldFor      = 30 * 24 * time.Hour
	nameHoldFileName = "held_login_names.json"
	nameHoldsMax     = 10000
)

type heldLoginName struct {
	AgencyID string `json:"agency_id"`
	Name     string `json:"name"`
	By       string `json:"by"`
	Action   string `json:"action"` // "deleted" or "renamed"
	Until    int64  `json:"until"`  // unix time

	skel string // look-alike skeleton of Name (heldSkeleton), not saved
}

// heldSkeleton: the form a held name is compared on (as an account login
// name in lookalikeOfLocked).
func heldSkeleton(name string) string { return strings.TrimRight(callsignSkeleton(name), ". ") }

type loginNameHolds struct {
	once sync.Once
	mu   sync.Mutex
	path string
	m    map[string]heldLoginName // agency + "\x00" + foldKey(name)
}

func nameHoldKey(agency, name string) string { return agency + "\x00" + foldKey(name) }

func (s *Server) nameHolds() *loginNameHolds {
	h := &s.webNameHolds
	h.once.Do(func() {
		h.m = map[string]heldLoginName{}
		if s.config != nil && s.config.WebAdminsFile != "" {
			h.path = filepath.Join(filepath.Dir(s.config.WebAdminsFile), nameHoldFileName)
		}
		if h.path == "" {
			return
		}
		data, err := os.ReadFile(h.path)
		if err != nil {
			return
		}
		var list []heldLoginName
		if err := json.Unmarshal(data, &list); err != nil {
			log.Printf("%s unreadable (%v): no login names held", nameHoldFileName, err)
			return
		}
		now := time.Now().Unix()
		for _, e := range list {
			if e.Until > now && len(h.m) < nameHoldsMax {
				e.skel = heldSkeleton(e.Name)
				h.m[nameHoldKey(e.AgencyID, e.Name)] = e
			}
		}
	})
	return h
}

// holdLoginName holds agency/name after a non-super admin deleted or renamed
// the admin account that had it.
func (s *Server) holdLoginName(agency, name, by, action string) {
	h := s.nameHolds()
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, e := range h.m {
		if e.Until <= now.Unix() {
			delete(h.m, k)
		}
	}
	if len(h.m) >= nameHoldsMax {
		// Full of live holds: the one that ends first goes.
		first := ""
		for k, e := range h.m {
			if first == "" || e.Until < h.m[first].Until {
				first = k
			}
		}
		delete(h.m, first)
	}
	h.m[nameHoldKey(agency, name)] = heldLoginName{AgencyID: agency, Name: name, By: by, Action: action,
		Until: now.Add(nameHoldFor).Unix(), skel: heldSkeleton(name)}
	if h.path == "" {
		return
	}
	list := make([]heldLoginName, 0, len(h.m))
	for _, e := range h.m {
		list = append(list, e)
	}
	if err := writeJSONFileAtomic(h.path, list); err != nil {
		log.Printf("Saving %s: %v", nameHoldFileName, err)
	}
}

// heldNameLike: the live hold in agency for name or a name it looks like,
// if any.
func (s *Server) heldNameLike(agency, name string) (heldLoginName, bool) {
	h := s.nameHolds()
	now := time.Now().Unix()
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.m[nameHoldKey(agency, name)]; ok && e.Until > now {
		return e, true
	}
	if len(h.m) == 0 {
		return heldLoginName{}, false
	}
	sks := loginSkeletons(name)
	for _, e := range h.m {
		if e.AgencyID != agency || e.Until <= now || e.skel == "" {
			continue
		}
		for _, sk := range sks {
			if sk == e.skel {
				return e, true
			}
		}
	}
	return heldLoginName{}, false
}

// nameHoldRefusal: why the caller may not create (or rename an account to,
// or give a dashboard role to) agency/name now, or "" if it may. A server
// admin always may. A refusal is logged.
func (s *Server) nameHoldRefusal(session *WebSession, agency, name string) string {
	if session == nil || isSuperAdmin(session) {
		return ""
	}
	e, ok := s.heldNameLike(agency, name)
	if !ok {
		return ""
	}
	log.Printf("Refused: admin %q [%s] may not give out login name %q: held (%q, %s by %q) until %s",
		session.Username, session.AgencyID, name, e.Name, e.Action, e.By, time.Unix(e.Until, 0).Format("2006-01-02"))
	like := ""
	if !strings.EqualFold(e.Name, name) {
		like = fmt.Sprintf("%q looks like %q, which ", name, e.Name)
	} else {
		like = fmt.Sprintf("the login name %q ", e.Name)
	}
	return fmt.Sprintf("%sbelonged to an admin account that %s %s; it cannot be given out again until %s except by a server admin",
		like, e.By, e.Action, time.Unix(e.Until, 0).Format("2006-01-02"))
}

// peerAdminAction records an agency admin's disable, delete or rename of
// another admin account: a marked activity entry the server admin sees
// (and, for delete and rename, the login name is held).
func (s *Server) peerAdminAction(session *WebSession, agency, target, action, detail string) {
	if session == nil || isSuperAdmin(session) {
		return
	}
	if action == "deleted" || action == "renamed" {
		s.holdLoginName(agency, target, session.Username, action)
	}
	log.Printf("Admin %q [%s] %s admin account %q [%s]", session.Username, session.AgencyID, action, target, agency)
	s.activityLog.Add("admin_peer_action", target,
		fmt.Sprintf("Admin account %s %s by admin %s%s", target, action, session.Username, detail), agency)
}

// byNote: " by <actor>" for an activity entry, or "" when none is known.
func byNote(by []string) string {
	if len(by) == 0 || by[0] == "" {
		return ""
	}
	return " by " + by[0]
}
