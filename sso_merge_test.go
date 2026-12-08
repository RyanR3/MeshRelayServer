// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// mergedServer: single sign-on on, phone account fire:jdoe (a User), and
// the person jdoe signed in as a super admin through single sign-on.
func mergedServer(t *testing.T) (*Server, *fakeIdP, http.Handler) {
	t.Helper()
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	s.oidc = f.provider()
	s.users["fire:jdoe"] = &UserAccount{Username: "jdoe", AgencyID: "fire", Role: "user", Password: tv("jdoe", "jdoe-password-1")}
	if rec := ssoLogin(t, s, f, "meshrelay-super-admins"); sessionCookie(rec) == "" {
		t.Fatalf("SSO super admin refused: %s", ssoErrorOf(rec))
	}
	return s, f, s.webHandler()
}

func merged(s *Server, key string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.isSuperAdminAccountLocked(s.users[key])
}

// The sign-in links the login to the one phone account of the name; the
// phone account's own role and credentials are unchanged and gain nothing.
func TestSSOMergeOnSignIn(t *testing.T) {
	s, _, h := mergedServer(t)
	a := s.webAdmins[":jdoe"]
	if a == nil || a.PhoneAccount != "fire:jdoe" || !merged(s, "fire:jdoe") {
		t.Fatalf("not linked: %+v", a)
	}
	// The phone account gains nothing: its role (which makes a phone an
	// emergency and floor supervisor) is unchanged, it has no dashboard
	// login, and its password opens no dashboard.
	if u := s.users["fire:jdoe"]; u.Role != "user" {
		t.Fatalf("phone role changed to %q", u.Role)
	}
	if p := passwordLoginsNamed(s, "jdoe"); len(p) != 0 {
		t.Fatalf("password login made: %v", p)
	}
	for _, ag := range []string{"fire", ""} {
		if r := doReq(h, "POST", "/api/login", "", `{"username":"jdoe","password":"jdoe-password-1","agency_id":"`+ag+`"}`); r.Code == 200 {
			t.Fatalf("phone password opened the dashboard (agency %q)", ag)
		}
	}
	// The super admin sees one row: super admin through single sign-on.
	row := ssoUsersRow(t, h, "super", "fire", "jdoe")
	if row == nil || row["sso_role"] != "super_admin" || row["role"] != "user" {
		t.Fatalf("row %v", row)
	}
}

// Two phone accounts of the name: nothing is guessed; a super admin links
// one by hand (raising it to Super Admin).
func TestSSOMergeNotWhenNameIsAmbiguous(t *testing.T) {
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	s.oidc = f.provider()
	h := s.webHandler()
	s.users["fire:jdoe"] = &UserAccount{Username: "jdoe", AgencyID: "fire", Role: "user", Password: tv("jdoe", "jdoe-password-1")}
	s.users["ems:JDoe"] = &UserAccount{Username: "JDoe", AgencyID: "ems", Role: "user", Password: tv("JDoe", "jdoe-password-2")}
	ssoLogin(t, s, f, "meshrelay-super-admins")
	if a := s.webAdmins[":jdoe"]; a == nil || a.PhoneAccount != "" || merged(s, "fire:jdoe") || merged(s, "ems:JDoe") {
		t.Fatalf("guessed a link: %+v", a)
	}
	if row := ssoUsersRow(t, h, "super", "fire", "jdoe"); row["sso_role"] != nil {
		t.Fatalf("row %v", row)
	}
	mustCode(t, doReq(h, "PUT", "/api/users/jdoe/role?agency=fire", "super", `{"role":"super_admin"}`), 200, "link by hand")
	if s.webAdmins[":jdoe"].PhoneAccount != "fire:jdoe" || !merged(s, "fire:jdoe") || merged(s, "ems:JDoe") {
		t.Fatal("hand link")
	}
}

// Logins saved before the automatic link are linked at start-up; guests and
// radio gateway logins never are.
func TestSSOMergeAtStart(t *testing.T) {
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	s.users["fire:jdoe"] = &UserAccount{Username: "jdoe", AgencyID: "fire", Role: "user", Password: tv("jdoe", "pw")}
	exp := time.Now().Add(time.Hour)
	s.users["fire:guesty"] = &UserAccount{Username: "guesty", AgencyID: "fire", Role: "user", GuestExpiresAt: &exp, InvitedBy: "chief"}
	s.users["fire:gw9"] = &UserAccount{Username: "gw9", AgencyID: "fire", Role: "user"}
	s.lmrBridges["b9"] = &LMRBridge{ID: "b9", Username: "gw9", OwnerAgencyID: "fire", Agencies: []string{"fire"}}
	for _, n := range []string{"jdoe", "guesty", "gw9"} {
		s.webAdmins[":"+n] = &WebAdmin{Username: n, Role: "super_admin", SSO: true, Subject: "sub-" + n, PasswordHash: "sso:x"}
	}
	s.linkSSOSuperAdmins() // single sign-on off: nothing
	if s.webAdmins[":jdoe"].PhoneAccount != "" {
		t.Fatal("linked while single sign-on is off")
	}
	s.oidc = f.provider()
	s.linkSSOSuperAdmins()
	if s.webAdmins[":jdoe"].PhoneAccount != "fire:jdoe" || !merged(s, "fire:jdoe") {
		t.Fatal("not linked at start-up")
	}
	if s.webAdmins[":guesty"].PhoneAccount != "" || s.webAdmins[":gw9"].PhoneAccount != "" || merged(s, "fire:guesty") || merged(s, "fire:gw9") {
		t.Fatal("a guest or a gateway login was linked")
	}
}

// Out of the super-admin group, the merge ends: a lower role re-keys the
// login (the account is an agency admin's, shown to agency admins again);
// no role at all removes the login and ends its sessions.
func TestSSOMergeEndsWithTheGroup(t *testing.T) {
	s, f, h := mergedServer(t)
	rec := ssoLogin(t, s, f, "meshrelay-fire-admins")
	if sessionCookie(rec) == "" || s.webAdmins[":jdoe"] != nil || merged(s, "fire:jdoe") {
		t.Fatalf("still merged after leaving the group: %s", ssoErrorOf(rec))
	}
	if row := ssoUsersRow(t, h, "fireadmin", "fire", "jdoe"); row == nil || row["sso_role"] != "agency_admin" {
		t.Fatalf("agency admin's row %v", row)
	}
	tok := sessionCookie(ssoLogin(t, s, f, "meshrelay-super-admins"))
	if !merged(s, "fire:jdoe") || s.sessionFor(tok) == nil {
		t.Fatal("not merged again")
	}
	rec = ssoLogin(t, s, f, "unrelated-group")
	if sessionCookie(rec) != "" || s.sessionFor(tok) != nil {
		t.Fatal("no group: signed in, or the old session survived")
	}
	for k, a := range s.webAdmins {
		if a.SSO && a.Subject == "uuid-1" {
			t.Fatalf("login %s kept", k)
		}
	}
	if merged(s, "fire:jdoe") {
		t.Fatal("still merged with no group")
	}
	// A disabled login is kept without a role: the person stays disabled.
	ssoLogin(t, s, f, "meshrelay-super-admins")
	s.webAdmins[":jdoe"].Disabled = &AccountDisabled{At: time.Now().Format(time.RFC3339), By: "root"}
	ssoLogin(t, s, f, "unrelated-group")
	if a := s.webAdmins[":jdoe"]; a == nil || a.Role != "" || merged(s, "fire:jdoe") {
		t.Fatalf("disabled login: %+v", a)
	}
	if rec := ssoLogin(t, s, f, "meshrelay-super-admins"); sessionCookie(rec) != "" {
		t.Fatal("a disabled person came back")
	}
}

// Every route that deletes, disables, renames, moves, or sets the role,
// password, QR code or phone keys of an account: an agency admin is refused
// on a merged account (with the answers it gets for any super admin's
// account, which never say why), a super admin is not.
func TestSSOMergedAccountProtected(t *testing.T) {
	s, _, h := mergedServer(t)
	s.users["fire:jdoe"].FormerLogins = []*FormerLogin{{Name: "jd", AgencyID: "fire", ChangedAt: time.Now().Format(time.RFC3339)}}
	pw := s.users["fire:jdoe"].Password
	type call struct{ method, path, body string }
	calls := []call{
		{"PUT", "/api/users/jdoe?agency=fire", `{"new_username":"jdoe2"}`},
		{"PUT", "/api/users/jdoe?agency=fire", `{"name":"Other"}`},
		{"PUT", "/api/users/jdoe?agency=fire", `{"password":"taken-over-pw-1"}`},
		{"PUT", "/api/users/jdoe/password?agency=fire", `{"password":"taken-over-pw-1"}`},
		{"PUT", "/api/users/jdoe/role?agency=fire", `{"role":"admin","password":"taken-over-pw-1"}`},
		{"POST", "/api/users/jdoe/enroll?agency=fire", ``},
		{"POST", "/api/users/jdoe/sign-out-phones?agency=fire", ``},
		{"POST", "/api/users/jdoe/disable?agency=fire", `{"reason":"x"}`},
		{"POST", "/api/users/jdoe/enable?agency=fire", ``},
		{"POST", "/api/users/jdoe/former-logins/release?agency=fire", `{"agency_id":"fire","name":"jd"}`},
		{"DELETE", "/api/users/jdoe?agency=fire", ``},
	}
	for _, c := range calls {
		rec := doReq(h, c.method, c.path, "fireadmin", c.body)
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
			t.Errorf("agency admin %s %s %s = %d %s", c.method, c.path, c.body, rec.Code, rec.Body)
		}
		if b := strings.ToLower(rec.Body.String()); strings.Contains(b, "super") || strings.Contains(b, "single sign-on") {
			t.Errorf("refusal tells why: %s", b)
		}
	}
	u := s.users["fire:jdoe"]
	if s.users["fire:jdoe"] == nil || u.Disabled != nil || u.Name != "" || u.Role != "user" || len(u.FormerLogins) != 1 || u.Password != pw {
		t.Fatalf("account changed by an agency admin: %+v", u)
	}
	// A super admin may.
	mustCode(t, doReq(h, "POST", "/api/users/jdoe/former-logins/release?agency=fire", "super", `{"agency_id":"fire","name":"jd"}`), 200, "super release")
	mustCode(t, doReq(h, "PUT", "/api/users/jdoe/password?agency=fire", "super", `{"password":"new-phone-pw-1"}`), 200, "super password")
	mustCode(t, doReq(h, "POST", "/api/users/jdoe/enroll?agency=fire", "super", ``), 200, "super enroll")
	mustCode(t, doReq(h, "POST", "/api/users/jdoe/sign-out-phones?agency=fire", "super", ``), 200, "super sign out")
	mustCode(t, doReq(h, "POST", "/api/users/jdoe/disable?agency=fire", "super", ``), 200, "super disable")
	mustCode(t, doReq(h, "POST", "/api/users/jdoe/enable?agency=fire", "super", ``), 200, "super enable")
	mustCode(t, doReq(h, "PUT", "/api/users/jdoe?agency=fire", "super", `{"name":"J Doe"}`), 200, "super edit")
	mustCode(t, doReq(h, "DELETE", "/api/users/jdoe?agency=fire", "super", ``), 200, "super delete")
}

// An agency admin never sees a super admin: not in the Users list, not in
// the activity log; a dispatcher's console list carries no role.
func TestSSOMergedAccountInvisibleToAgencyAdmins(t *testing.T) {
	s, _, h := mergedServer(t)
	s.users["fire:amy"] = &UserAccount{Username: "amy", AgencyID: "fire", Role: "user", Password: tv("amy", "amy-password-11")}
	mustCode(t, doReq(h, "PUT", "/api/users/jdoe/role?agency=fire", "super", `{"role":"super_admin"}`), 200, "hand link")
	rec := doReq(h, "GET", "/api/users", "fireadmin", "")
	b := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(b, `"amy"`) || strings.Contains(b, "jdoe") || strings.Contains(b, "sso_") || strings.Contains(b, "super") {
		t.Fatalf("agency admin's list: %s", b)
	}
	if b := doReq(h, "GET", "/api/activity", "fireadmin", "").Body.String(); strings.Contains(strings.ToLower(b), "super") || strings.Contains(b, "single sign-on") {
		t.Fatalf("agency admin's activity: %s", b)
	}
	mustCode(t, doReq(h, "GET", "/api/users", "firedispatch", ""), http.StatusForbidden, "dispatcher's Users list")
	if b := doReq(h, "GET", "/api/dispatch/clients", "firedispatch", "").Body.String(); strings.Contains(b, "super") || strings.Contains(b, "sso") {
		t.Fatalf("dispatcher's units: %s", b)
	}
}

// An agency admin cannot give out the name of a single sign-on super admin
// who has no phone account yet (a new account would become theirs, and be
// managed by super admins only from then on). The answer does not say why.
// A super admin can, and the new account is that person's.
func TestSSOSuperAdminNameNotGivenOutByAgencyAdmin(t *testing.T) {
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	s.oidc = f.provider()
	h := s.webHandler()
	s.webAdmins[":boss"] = &WebAdmin{Username: "boss", Role: "super_admin", SSO: true, Subject: "uuid-7", PasswordHash: "sso:x"}
	rec := doReq(h, "POST", "/api/users", "fireadmin", `{"username":"Boss","password":"Long-Password-1"}`)
	mustCode(t, rec, http.StatusConflict, "agency admin creates the name")
	if strings.Contains(strings.ToLower(rec.Body.String()), "super") || s.users["fire:Boss"] != nil {
		t.Fatalf("create: %s", rec.Body)
	}
	rec = doReq(h, "POST", "/api/users/bulk", "fireadmin", "username,password\nboss,Long-Password-1\n")
	if s.users["fire:boss"] != nil || strings.Contains(strings.ToLower(rec.Body.String()), "super") {
		t.Fatalf("bulk: %d %s", rec.Code, rec.Body)
	}
	s.users["fire:amy"] = &UserAccount{Username: "amy", AgencyID: "fire", Role: "user", Password: tv("amy", "amy-password-11")}
	mustCode(t, doReq(h, "PUT", "/api/users/amy?agency=fire", "fireadmin", `{"new_username":"boss"}`), http.StatusConflict, "agency admin renames into the name")
	mustCode(t, doReq(h, "POST", "/api/users", "super", `{"username":"boss","password":"Long-Password-1","agency_id":"fire"}`), 200, "super admin creates it")
	if !merged(s, "fire:boss") {
		t.Fatal("the new account is not the person's")
	}
	// Without single sign-on the name is free.
	s.oidc = nil
	mustCode(t, doReq(h, "POST", "/api/users", "fireadmin", `{"username":"boss2","password":"Long-Password-1"}`), 200, "other name")
}

// The directory sync never disables, deletes, renames or moves a single
// sign-on super admin's phone account: it is reported as skipped.
func TestDirSyncLeavesSSOSuperAdminAccount(t *testing.T) {
	s, _, h, fake, clk := dirSyncSetup(t, akUserRec(701, "701fire", pFire, true), akUserRec(702, "702fire", pFire, true))
	approve(t, s, h, pFire, "county-fire")
	mustPass(t, s, "ok")
	f := newFakeIdP(t)
	s.oidc = f.provider()
	s.webAdmins[":701fire"] = &WebAdmin{Username: "701fire", Role: "super_admin", SSO: true, Subject: "uuid-701", PasswordHash: "sso:x"}
	s.linkSSOSuperAdmins()
	if !merged(s, "county-fire:701fire") {
		t.Fatal("not merged")
	}
	fake.set(func(f *fakeAuthentik) { f.user(701)["is_active"] = false })
	mustPass(t, s, "ok")
	if u := syncedUser(s, 701); u == nil || u.Disabled != nil {
		t.Fatalf("sync disabled it: %+v", u)
	}
	if r := skippedReasons(s); !strings.Contains(r, "701fire") || !strings.Contains(r, "does not disable") {
		t.Fatalf("not reported: %s", r)
	}
	fake.set(func(f *fakeAuthentik) { f.remove(701) })
	mustPass(t, s, "ok")
	clk.add(400 * 24 * time.Hour)
	mustPass(t, s, "ok")
	if u := syncedUser(s, 701); u == nil || u.Disabled != nil {
		t.Fatalf("sync removed or disabled it: %+v", u)
	}
}
