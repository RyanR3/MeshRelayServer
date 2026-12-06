// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net/http"
	"strings"
	"testing"
)

// T-C1: the hold on a deleted peer admin's login name is also checked for
// an LMR bridge's gateway login and on promotion to admin, and it matches
// names that only look like the held one. Ordinary other names still pass,
// and a server admin still may.
func TestTC1NameHoldBridgePromotionAndLookalikes(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	s.users[userKey("fire", "chief")] = &UserAccount{Username: "chief", AgencyID: "fire", Role: "admin", Password: tv("chief", "x")}
	s.users[userKey("fire", "peer")] = &UserAccount{Username: "peer", AgencyID: "fire", Role: "admin", Password: tv("peer", "x")}
	addTestSession(s, "peersess", "peer", "agency_admin", "fire")
	s.users[userKey("fire", "medic")] = &UserAccount{Username: "medic", AgencyID: "fire", Role: "user", Password: tv("medic", "x")}
	// Created before the hold, looks like the name that will be held.
	s.users[userKey("fire", "Peer.")] = &UserAccount{Username: "Peer.", AgencyID: "fire", Role: "user", Password: tv("Peer.", "x")}

	s.users[userKey("fire", "duty chief")] = &UserAccount{Username: "duty chief", AgencyID: "fire", Role: "admin", Password: tv("duty chief", "x")}
	addTestSession(s, "dutysess", "duty chief", "agency_admin", "fire")
	for _, n := range []string{"peer", "duty%20chief"} {
		if rec := doReq(h, "DELETE", "/api/users/"+n, "fireadmin", ""); rec.Code != http.StatusOK {
			t.Fatalf("delete a peer admin: %d %s", rec.Code, rec.Body.String())
		}
	}

	// The bridge gateway login under the held name.
	for _, name := range []string{"peer", "PEER"} {
		rec := doReq(h, "POST", "/api/my-agency/lmr-bridges", "fireadmin",
			`{"username":"`+name+`","password":"Gateway-Pass-01","name":"Tower"}`)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "server admin") {
			t.Errorf("bridge login %q: %d %s, want 409 with the reason", name, rec.Code, rec.Body.String())
		}
	}
	if len(s.lmrBridges) != 0 {
		t.Fatal("a bridge was created under the held name")
	}

	// Look-alike spellings of the held name, as a new admin account.
	for _, name := range []string{
		"рeer",            // Cyrillic er
		"ｐｅｅｒ",            // full-width
		"peer.",           // trailing dot
		"pee̲r",           // combining mark
		"peer ",           // non-breaking space
		"peer (ops)",      // trailing label
		"duty  chief",     // double space
		"duty\u00a0chief", // non-breaking space
	} {
		rec := doReq(h, "POST", "/api/users", "fireadmin", `{"username":"`+name+`","password":"Chosen-By-Chief-1","role":"admin"}`)
		if rec.Code == http.StatusOK {
			t.Errorf("look-alike %q of the held name was created", name)
		}
		if _, ok := s.users[userKey("fire", name)]; ok {
			t.Errorf("look-alike %q stored", name)
		}
	}
	// ... and as a bridge gateway login.
	if rec := doReq(h, "POST", "/api/my-agency/lmr-bridges", "fireadmin",
		`{"username":"рeer","password":"Gateway-Pass-01","name":"Tower"}`); rec.Code == http.StatusOK {
		t.Errorf("bridge login look-alike: %d %s", rec.Code, rec.Body.String())
	}

	// Promotion of an account whose name looks like the held one.
	if rec := doReq(h, "PUT", "/api/users/Peer./role", "fireadmin", `{"role":"admin","password":"Promoted-Pass-01"}`); rec.Code != http.StatusConflict ||
		!strings.Contains(rec.Body.String(), "server admin") {
		t.Errorf("promote a look-alike of the held name: %d %s", rec.Code, rec.Body.String())
	}
	if s.users[userKey("fire", "Peer.")].Role != "user" {
		t.Fatal("the look-alike account was promoted")
	}
	// The server admin re-creates the held name as a user; an agency admin
	// still cannot promote it within the hold.
	if rec := doReq(h, "POST", "/api/users", "super", `{"username":"peer","agency_id":"fire","password":"Chosen-By-Root-01","role":"user"}`); rec.Code != http.StatusOK {
		t.Fatalf("server admin re-creates the name: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "PUT", "/api/users/peer/role", "fireadmin", `{"role":"admin","password":"Promoted-Pass-01"}`); rec.Code != http.StatusConflict {
		t.Errorf("promote the held name: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "PUT", "/api/users/peer/role?agency=fire", "super", `{"role":"admin","password":"Promoted-Pass-01"}`); rec.Code != http.StatusOK {
		t.Errorf("server admin promotes the held name: %d %s", rec.Code, rec.Body.String())
	}

	// No false refusals: ordinary other names, a bridge and a promotion.
	for _, name := range []string{"peer2", "peers", "pier", "beer", "peer-one"} {
		if rec := doReq(h, "POST", "/api/users", "fireadmin", `{"username":"`+name+`","password":"Chosen-By-Chief-1","role":"admin"}`); rec.Code != http.StatusOK {
			t.Errorf("ordinary name %q: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if rec := doReq(h, "POST", "/api/my-agency/lmr-bridges", "fireadmin",
		`{"username":"gw-north","password":"Gateway-Pass-01","name":"Tower"}`); rec.Code != http.StatusOK {
		t.Fatalf("ordinary bridge: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "PUT", "/api/users/medic/role", "fireadmin", `{"role":"admin","password":"Promoted-Pass-01"}`); rec.Code != http.StatusOK {
		t.Fatalf("ordinary promotion: %d %s", rec.Code, rec.Body.String())
	}

	// The gateway login's "user created" entry names who created it.
	found := false
	for _, e := range s.activityLog.GetRecent(100) {
		if e.Type == "user_created" && e.Username == "gw-north" && strings.Contains(e.Details, "by chief") {
			found = true
		}
	}
	if !found {
		t.Error("the gateway login's creation does not name the admin")
	}
}

// T-C1: an in-app guest invite does not get a held login name (or one that
// looks like it); it gets the next free one, as for a name in use.
func TestTC1GuestInviteSkipsHeldName(t *testing.T) {
	s, addr, sent := guestTestServer(t)
	s.holdLoginName("ag", "guest-john-smith", "chief", "deleted")
	s.handleGuestInviteRequest(inviteRequest(8, "John Smith"), addr)
	resp := decodeInviteResponse(t, sent["alice"][len(sent["alice"])-1])
	if !resp.OK || resp.Username != "guest-john-smith-2" {
		t.Fatalf("invite under a held name: %+v", resp)
	}
	s.handleGuestInviteRequest(inviteRequest(8, "Jane Doe"), addr)
	resp = decodeInviteResponse(t, sent["alice"][len(sent["alice"])-1])
	if !resp.OK || resp.Username != "guest-jane-doe" {
		t.Fatalf("ordinary invite: %+v", resp)
	}
}
