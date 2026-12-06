// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A super admin created from the Users page gets a bcrypt dashboard hash at
// once (it used to keep an unsalted SHA-256 until its first sign-in) and
// must choose its own password at first sign-in.
func TestSuperAdminFromUsersPageGetsBcrypt(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	rec := doReq(h, "POST", "/api/users", "super",
		`{"username":"sa2","password":"Second-Admin-Pass-1","agency_id":"fire","role":"super_admin"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	a := s.webAdmins[userKey("", "sa2")]
	if a == nil {
		t.Fatal("no dashboard login made")
	}
	if !isBcryptHash(a.PasswordHash) {
		t.Fatalf("dashboard hash %q is not bcrypt", a.PasswordHash[:10])
	}
	if !a.MustChangePassword {
		t.Fatal("an admin-set password does not have to be changed")
	}
}

// A dashboard login that still has an old unsalted hash costs a bcrypt on a
// wrong password too, so the response time does not single it out.
func TestLegacyHashLoginCostsABcrypt(t *testing.T) {
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(10, 50, 15*time.Minute, 15*time.Minute)
	var calls int64
	prev := checkDashboardPassword
	checkDashboardPassword = func(pw, hash string) bool {
		if isBcryptHash(hash) {
			atomic.AddInt64(&calls, 1)
		}
		return checkPassword(pw, hash)
	}
	t.Cleanup(func() { checkDashboardPassword = prev })
	// "chief" has an unsalted hash (addTestSession).
	rec := loginFrom(s.webHandler(), "198.51.100.3:1", `{"agency_id":"fire","username":"chief","password":"wrong-guess-123"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("login: %d", rec.Code)
	}
	if atomic.LoadInt64(&calls) != 1 {
		t.Fatalf("%d bcrypt comparisons for a wrong password on an old hash, want 1", calls)
	}
}

// Agency admins: no reset of another admin's password, no reset of their own
// through the admin route (that needs the current password), and a password
// they set for someone else must be changed at the next sign-in.
func TestAdminPasswordResetRules(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	s.users[userKey("fire", "chief")] = &UserAccount{Username: "chief", AgencyID: "fire", Role: "admin", Password: tv("chief", "x")}
	s.users[userKey("fire", "peer")] = &UserAccount{Username: "peer", AgencyID: "fire", Role: "admin", Password: tv("peer", "x")}
	addTestSession(s, "peersess", "peer", "agency_admin", "fire")
	peerHash := s.webAdmins[userKey("fire", "peer")].PasswordHash

	if rec := doReq(h, "PUT", "/api/users/peer/password", "fireadmin", `{"password":"Hijacked-Pass-1"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("agency admin reset a peer admin: %d", rec.Code)
	}
	if s.webAdmins[userKey("fire", "peer")].PasswordHash != peerHash {
		t.Fatal("peer admin's password changed")
	}
	if rec := doReq(h, "PUT", "/api/users/chief/password", "fireadmin", `{"password":"Persisted-Pass-1"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("agency admin reset its own password without the current one: %d", rec.Code)
	}
	if rec := doReq(h, "PUT", "/api/users/CHIEF/password", "fireadmin", `{"password":"Persisted-Pass-1"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("self-reset by another case of the name: %d", rec.Code)
	}

	// Its own agency's dispatch login: allowed, and forced to change.
	addTestSession(s, "d2", "desk2", "dispatch", "fire")
	if rec := doReq(h, "PUT", "/api/users/desk2/password", "fireadmin", `{"password":"Set-By-Chief-1"}`); rec.Code != http.StatusOK {
		t.Fatalf("dispatch reset: %d %s", rec.Code, rec.Body.String())
	}
	if !s.webAdmins[userKey("fire", "desk2")].MustChangePassword {
		t.Fatal("a password set by an admin does not have to be changed")
	}

	// A server admin may reset the peer admin; the peer must then change it.
	if rec := doReq(h, "PUT", "/api/users/peer/password?agency=fire", "super", `{"password":"Set-By-Root-1"}`); rec.Code != http.StatusOK {
		t.Fatalf("super admin reset: %d %s", rec.Code, rec.Body.String())
	}
	if !s.webAdmins[userKey("fire", "peer")].MustChangePassword {
		t.Fatal("peer admin not forced to change the reset password")
	}
}

// An agency's max_users holds on every way an agency admin adds users: one
// at a time, the CSV upload, and (for a server admin) moving one in.
func TestMaxUsersEnforced(t *testing.T) {
	s := newWebTestServer(t)
	s.agencies["fire"].MaxUsers = 3
	// Phone accounts only here: a dispatch login counts too
	// (TestDispatchAccountsCountAgainstMaxUsers).
	delete(s.webAdmins, userKey("fire", "desk1"))
	h := s.webHandler()
	for i := 0; i < 3; i++ {
		rec := doReq(h, "POST", "/api/users", "fireadmin", fmt.Sprintf(`{"username":"u%d","password":"Long-Password-%d"}`, i, i))
		if rec.Code != http.StatusOK {
			t.Fatalf("user %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := doReq(h, "POST", "/api/users", "fireadmin", `{"username":"u9","password":"Long-Password-9"}`); rec.Code == http.StatusOK {
		t.Fatal("a fourth user was created in an agency with max_users 3")
	}
	var csv strings.Builder
	csv.WriteString("username,name,password,agency_id,role\n")
	for i := 10; i < 15; i++ {
		fmt.Fprintf(&csv, "b%d,B,Long-Password-%d,fire,user\n", i, i)
	}
	doReq(h, "POST", "/api/users/bulk", "fireadmin", csv.String())
	n := 0
	for _, u := range s.users {
		if u.AgencyID == "fire" {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("%d users in an agency with max_users 3", n)
	}
	s.users[userKey("ems", "medic")] = &UserAccount{Username: "medic", AgencyID: "ems", Role: "user", Password: tv("medic", "x")}
	if rec := doReq(h, "PUT", "/api/users/medic?agency=ems", "super", `{"new_agency_id":"fire"}`); rec.Code == http.StatusOK {
		t.Fatal("a user was moved into a full agency")
	}
}

// The role table lets an agency admin link a radio to its own shared
// channel (it answered 403 to every agency admin before).
func TestAgencyAdminReachesDirChannelRadio(t *testing.T) {
	if !routeAllowed("agency_admin", "PUT", "/api/my-agency/dir-channels/{id}/radio") {
		t.Fatal("agency admins are refused the radio link of their own shared channels")
	}
	if routeAllowed("dispatch", "PUT", "/api/my-agency/dir-channels/{id}/radio") {
		t.Fatal("dispatch may change a radio link")
	}
}

// The account guard counts Unicode case variants of a name ("ſ" for "s")
// as the account they sign in to.
func TestAccountGuardFoldsUnicodeCase(t *testing.T) {
	if foldKey("fire:ſam") != foldKey("FIRE:SAM") || foldKey("fire:Kim") != foldKey("fire:kim") {
		t.Fatal("case variants fold to different keys")
	}
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(100, 3, 15*time.Minute, 15*time.Minute)
	s.webAdmins[userKey("fire", "sam")] = &WebAdmin{Username: "sam", Role: "agency_admin", AgencyID: "fire", PasswordHash: hashPassword("sams-password-1")}
	h := s.webHandler()
	for i, name := range []string{"ſam", "SAM", "Sam"} {
		loginFrom(h, fmt.Sprintf("198.51.100.%d:1", 10+i), `{"agency_id":"fire","username":"`+name+`","password":"wrong-guess-123"}`)
	}
	rec := loginFrom(h, "198.51.100.40:1", `{"agency_id":"fire","username":"sam","password":"wrong-guess-123"}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after 3 failures under case variants the account is not guarded: %d", rec.Code)
	}
}

// U-C3: an agency admin cannot create or rename a login to a name the
// server uses as a sender (one by one, in a CSV, or as a radio gateway
// login) and is told why; a super admin can; ordinary names pass.
func TestUC3ReservedLoginNamesForAgencyAdmins(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	for _, n := range []string{"Server", "Dispatch (desk)", "Ѕerver", "MeshRelay Server", "Server Notice"} {
		rec := doReq(h, "POST", "/api/users", "fireadmin", `{"username":"`+n+`","password":"Phone-Pass-123"}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "reserved for the server") {
			t.Fatalf("agency admin created %q: %d %s", n, rec.Code, rec.Body.String())
		}
	}
	if rec := doReq(h, "POST", "/api/users", "fireadmin", `{"username":"Dispatch 1","password":"Phone-Pass-123"}`); rec.Code != http.StatusOK {
		t.Fatalf("an ordinary name was refused: %d %s", rec.Code, rec.Body.String())
	}
	rec := doReq(h, "POST", "/api/users/bulk", "fireadmin", "username,password\nSystem,Phone-Pass-123\nEngine 7,Phone-Pass-123\n")
	if !strings.Contains(rec.Body.String(), "reserved for the server") || s.users[userKey("fire", "System")] != nil ||
		s.users[userKey("fire", "Engine 7")] == nil {
		t.Fatalf("bulk: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "PUT", "/api/users/Engine%207", "fireadmin", `{"new_username":"[Dispatch]"}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "reserved for the server") {
		t.Fatalf("agency admin renamed a login to a reserved name: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/my-agency/lmr-bridges", "fireadmin",
		`{"username":"Server","password":"Gateway-Pass-123"}`); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "reserved for the server") {
		t.Fatalf("agency admin made a gateway login with a reserved name: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/users", "super", `{"username":"Dispatch","password":"Phone-Pass-123","agency_id":"fire"}`); rec.Code != http.StatusOK {
		t.Fatalf("a super admin could not create a reserved login: %d %s", rec.Code, rec.Body.String())
	}
}
