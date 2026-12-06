// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net/http"
	"strings"
	"testing"
)

// R-C3 / C-10: one rule on every route that can hand over an account. An
// agency admin cannot set a peer admin's password (password route, user edit,
// demote-then-promote with a new dashboard password) or get a QR code for it,
// and cannot set its own password without the current one. A server admin
// can; ordinary users stay manageable by their agency admin.
func TestAgencyAdminCannotTakeOverPeerAdmin(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	s.users[userKey("fire", "chief")] = &UserAccount{Username: "chief", AgencyID: "fire", Role: "admin", Password: tv("chief", "x")}
	s.users[userKey("fire", "peer")] = &UserAccount{Username: "peer", AgencyID: "fire", Role: "admin", Password: tv("peer", "x")}
	s.users[userKey("fire", "medic")] = &UserAccount{Username: "medic", AgencyID: "fire", Role: "user", Password: tv("medic", "x")}
	addTestSession(s, "peersess", "peer", "agency_admin", "fire")
	peerHash := s.webAdmins[userKey("fire", "peer")].PasswordHash
	chiefHash := s.webAdmins[userKey("fire", "chief")].PasswordHash

	refused := []struct{ what, method, path, body string }{
		{"edit with password on a peer admin", "PUT", "/api/users/peer", `{"password":"Hijacked-Pass-01"}`},
		{"edit with password on itself", "PUT", "/api/users/chief", `{"password":"Persisted-Pass-01"}`},
		{"edit with password on itself, other case", "PUT", "/api/users/CHIEF", `{"password":"Persisted-Pass-01"}`},
		{"password route on a peer admin", "PUT", "/api/users/peer/password", `{"password":"Hijacked-Pass-01"}`},
		{"demote a peer admin", "PUT", "/api/users/peer/role", `{"role":"user"}`},
		{"QR code for a peer admin", "POST", "/api/users/peer/enroll", ``},
	}
	for _, c := range refused {
		if rec := doReq(h, c.method, c.path, "fireadmin", c.body); rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s, want 403", c.what, rec.Code, rec.Body.String())
		}
	}
	if s.webAdmins[userKey("fire", "peer")].PasswordHash != peerHash || s.users[userKey("fire", "peer")].Role != "admin" {
		t.Fatal("the peer admin's password or role changed")
	}
	if s.webAdmins[userKey("fire", "chief")].PasswordHash != chiefHash {
		t.Fatal("the caller's own password changed without the current one")
	}
	for tok := range s.enrollmentTokens {
		if et := s.enrollmentTokens[tok]; et.Username == "peer" {
			t.Fatal("an enrolment code was made for the peer admin")
		}
	}

	// Still allowed for an agency admin: an ordinary user's password, role
	// and QR code; its own QR code (its own phone); a name edit of a peer.
	if rec := doReq(h, "PUT", "/api/users/medic", "fireadmin", `{"password":"Set-By-Chief-01"}`); rec.Code != http.StatusOK {
		t.Fatalf("user password by edit: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/users/medic/enroll", "fireadmin", ``); rec.Code != http.StatusOK {
		t.Fatalf("user QR code: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/users/chief/enroll", "fireadmin", ``); rec.Code != http.StatusOK {
		t.Fatalf("own QR code: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "PUT", "/api/users/peer", "fireadmin", `{"name":"Second Chief"}`); rec.Code != http.StatusOK {
		t.Fatalf("name edit of a peer: %d %s", rec.Code, rec.Body.String())
	}
	// Promoting an ordinary user with a dashboard password is not a
	// takeover; once it is an admin, a second password is refused.
	if rec := doReq(h, "PUT", "/api/users/medic/role", "fireadmin", `{"role":"admin","password":"Promoted-Pass-01"}`); rec.Code != http.StatusOK {
		t.Fatalf("promote a user: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "PUT", "/api/users/medic", "fireadmin", `{"password":"Second-Pass-0001"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("password of the promoted admin: %d", rec.Code)
	}

	// A server admin may; the account must then choose its own password.
	if rec := doReq(h, "PUT", "/api/users/peer?agency=fire", "super", `{"password":"Set-By-Root-0001"}`); rec.Code != http.StatusOK {
		t.Fatalf("super admin edit: %d %s", rec.Code, rec.Body.String())
	}
	if !s.webAdmins[userKey("fire", "peer")].MustChangePassword {
		t.Fatal("a password set by edit does not have to be changed")
	}
	if rec := doReq(h, "POST", "/api/users/peer/enroll?agency=fire", "super", ``); rec.Code != http.StatusOK {
		t.Fatalf("super admin QR code: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "PUT", "/api/users/peer/role?agency=fire", "super", `{"role":"user"}`); rec.Code != http.StatusOK {
		t.Fatalf("super admin demote: %d %s", rec.Code, rec.Body.String())
	}
}

// S-C3: an agency admin may still disable, delete or rename a peer admin,
// but the activity log names who did it (and marks it for the server
// admin), and the peer's old login name cannot be created again or taken
// by a rename by an agency admin for 30 days; a server admin can.
func TestSC3PeerAdminNameHeldAndActorLogged(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	s.users[userKey("fire", "chief")] = &UserAccount{Username: "chief", AgencyID: "fire", Role: "admin", Password: tv("chief", "x")}
	for _, n := range []string{"peer", "aide", "third"} {
		s.users[userKey("fire", n)] = &UserAccount{Username: n, AgencyID: "fire", Role: "admin", Password: tv(n, "x")}
		addTestSession(s, n+"sess", n, "agency_admin", "fire")
	}
	s.users[userKey("fire", "medic")] = &UserAccount{Username: "medic", AgencyID: "fire", Role: "user", Password: tv("medic", "x")}

	if rec := doReq(h, "POST", "/api/users/third/disable", "fireadmin", `{"reason":"left"}`); rec.Code != http.StatusOK {
		t.Fatalf("disable a peer admin: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "DELETE", "/api/users/peer", "fireadmin", ""); rec.Code != http.StatusOK {
		t.Fatalf("delete a peer admin: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "PUT", "/api/users/aide", "fireadmin", `{"new_username":"aide-old"}`); rec.Code != http.StatusOK {
		t.Fatalf("rename a peer admin: %d %s", rec.Code, rec.Body.String())
	}
	for _, c := range []struct{ what, method, path, body string }{
		{"re-create the deleted admin's name", "POST", "/api/users", `{"username":"peer","password":"Chosen-By-Chief-1","role":"admin"}`},
		{"re-create it in another letter case", "POST", "/api/users", `{"username":"PEER","password":"Chosen-By-Chief-1","role":"user"}`},
		{"re-create the renamed admin's name", "POST", "/api/users", `{"username":"aide","password":"Chosen-By-Chief-1","role":"admin"}`},
		{"rename a user to the deleted admin's name", "PUT", "/api/users/medic", `{"new_username":"peer"}`},
	} {
		rec := doReq(h, c.method, c.path, "fireadmin", c.body)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "server admin") {
			t.Errorf("%s: %d %s, want 409 with the reason", c.what, rec.Code, rec.Body.String())
		}
	}
	if rec := doReq(h, "POST", "/api/users/bulk", "fireadmin", "username,password,name,role\npeer,Chosen-By-Chief-1,Peer,admin\n"); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"created"`) && !strings.Contains(rec.Body.String(), `"created":0`) {
		t.Errorf("bulk re-create of a held name: %d %s", rec.Code, rec.Body.String())
	}
	if _, ok := s.users[userKey("fire", "peer")]; ok {
		t.Fatal("the held name was created")
	}
	// Ordinary names are not held; a server admin may give the name out.
	if rec := doReq(h, "DELETE", "/api/users/medic", "fireadmin", ""); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	if rec := doReq(h, "POST", "/api/users", "fireadmin", `{"username":"medic","password":"Chosen-By-Chief-1","role":"user"}`); rec.Code != http.StatusOK {
		t.Fatalf("re-create an ordinary user's name: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/users", "super", `{"username":"peer","agency_id":"fire","password":"Chosen-By-Root-01","role":"admin"}`); rec.Code != http.StatusOK {
		t.Fatalf("server admin re-creates the name: %d %s", rec.Code, rec.Body.String())
	}

	log := ""
	for _, e := range s.activityLog.GetRecent(100) {
		log += e.Type + "|" + e.Username + "|" + e.Details + "\n"
	}
	for _, want := range []string{
		"admin_peer_action|third|Admin account third disabled by admin chief",
		"admin_peer_action|peer|Admin account peer deleted by admin chief",
		"admin_peer_action|aide|Admin account aide renamed by admin chief (now aide-old)",
		"user_deleted|peer|Removed from agency fire by chief",
		"user_created|medic|Created in agency fire with role user by chief",
		"user_created|peer|Created in agency fire with role admin by root",
		"user_disabled|third|",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("activity log lacks %q:\n%s", want, log)
		}
	}
}
