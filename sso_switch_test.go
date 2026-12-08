// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// ssoUsersRow is the GET /api/users row of agency:username as caller sees it.
func ssoUsersRow(t *testing.T, h http.Handler, caller, agency, username string) map[string]interface{} {
	t.Helper()
	var list []map[string]interface{}
	if err := json.Unmarshal(doReq(h, "GET", "/api/users", caller, "").Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	for _, u := range list {
		if u["agency_id"] == agency && u["username"] == username && u["role"] != "dispatch" {
			return u
		}
	}
	return nil
}

// passwordLoginsNamed: the password (not single sign-on) dashboard logins
// named name, by key.
func passwordLoginsNamed(s *Server, name string) []string {
	var out []string
	for k, a := range s.webAdmins {
		if !a.SSO && strings.EqualFold(a.Username, name) {
			out = append(out, k)
		}
	}
	return out
}

func ssoErrorOf(rec interface{ Header() http.Header }) string {
	loc, _ := url.Parse(rec.Header().Get("Location"))
	if loc == nil {
		return ""
	}
	return loc.Query().Get("sso_error")
}

// Issue #4, steps 1-4: a single sign-on super admin with a phone account of
// the same name. The Users row shows the role the person has, raising the
// phone account to Super Admin links it without a password, and the next
// single sign-on still works.
func TestSSOSuperAdminPhoneAccount(t *testing.T) {
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	s.oidc = f.provider()
	h := s.webHandler()
	s.users["fire:jdoe"] = &UserAccount{Username: "jdoe", AgencyID: "fire", Role: "user", Password: tv("jdoe", "jdoe-password-1")}

	if rec := ssoLogin(t, s, f, "meshrelay-super-admins"); sessionCookie(rec) == "" {
		t.Fatalf("SSO super admin refused: %d %s", rec.Code, ssoErrorOf(rec))
	}
	row := ssoUsersRow(t, h, "super", "fire", "jdoe")
	if row == nil || row["role"] != "user" || row["sso_role"] != "super_admin" || row["sso_agency"] != "" {
		t.Fatalf("Users row = %v", row)
	}
	if row["can_switch_to_sso"] != nil {
		t.Fatal("switch offered for a person with no password login")
	}

	// Raising to Super Admin: no password asked for, none made.
	rec := doReq(h, "PUT", "/api/users/jdoe/role?agency=fire", "super", `{"role":"super_admin"}`)
	mustCode(t, rec, 200, "raise to super admin")
	if !strings.Contains(rec.Body.String(), `"sso":true`) {
		t.Fatalf("reply %s", rec.Body)
	}
	if p := passwordLoginsNamed(s, "jdoe"); len(p) != 0 {
		t.Fatalf("a password login was made: %v", p)
	}
	a := s.webAdmins[":jdoe"]
	if a == nil || !a.SSO || a.Role != "super_admin" || a.PhoneAccount != "fire:jdoe" || s.users["fire:jdoe"].Role != "super_admin" {
		t.Fatalf("login %+v, phone role %s", a, s.users["fire:jdoe"].Role)
	}
	if d := activityDetails(s, "user_role_changed"); len(d) == 0 || !strings.Contains(d[0], "single sign-on") {
		t.Fatalf("activity %v", d)
	}
	// A password sent along anyway is not used.
	mustCode(t, doReq(h, "PUT", "/api/users/jdoe/role?agency=fire", "super", `{"role":"super_admin","password":"chosen-password-1"}`), 200, "same role with a password")
	if p := passwordLoginsNamed(s, "jdoe"); len(p) != 0 {
		t.Fatalf("a password login was made: %v", p)
	}

	// Step 4 no longer happens: the next single sign-on is let in.
	rec2 := ssoLogin(t, s, f, "meshrelay-super-admins")
	if sessionCookie(rec2) == "" {
		t.Fatalf("SSO refused after the raise: %s", ssoErrorOf(rec2))
	}
	if row := ssoUsersRow(t, h, "super", "fire", "jdoe"); row["role"] != "super_admin" || row["sso_role"] != "super_admin" {
		t.Fatalf("Users row = %v", row)
	}

	// Asking for another role than the groups give is refused, with where
	// the role comes from, and makes no password login.
	rec = doReq(h, "PUT", "/api/users/jdoe/role?agency=fire", "super", `{"role":"admin","password":"chosen-password-1"}`)
	mustCode(t, rec, http.StatusConflict, "admin for an SSO super admin")
	if !strings.Contains(rec.Body.String(), "identity provider") || !strings.Contains(rec.Body.String(), "meshrelay-fire-admins") {
		t.Fatalf("refusal %s", rec.Body)
	}
	if p := passwordLoginsNamed(s, "jdoe"); len(p) != 0 || s.users["fire:jdoe"].Role != "super_admin" {
		t.Fatalf("refused change left %v, role %s", p, s.users["fire:jdoe"].Role)
	}
}

// An agency admin through single sign-on: Admin links, Super Admin is
// refused with the group to use.
func TestSSOAgencyAdminRaise(t *testing.T) {
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	s.oidc = f.provider()
	h := s.webHandler()
	s.users["fire:jdoe"] = &UserAccount{Username: "jdoe", AgencyID: "fire", Role: "user", Password: tv("jdoe", "jdoe-password-1")}
	if rec := ssoLogin(t, s, f, "meshrelay-fire-admins"); sessionCookie(rec) == "" {
		t.Fatal("SSO agency admin refused")
	}
	if row := ssoUsersRow(t, h, "fireadmin", "fire", "jdoe"); row["sso_role"] != "agency_admin" || row["sso_agency"] != "fire" {
		t.Fatalf("agency admin's view %v", row)
	}
	rec := doReq(h, "PUT", "/api/users/jdoe/role?agency=fire", "super", `{"role":"super_admin","password":"chosen-password-1"}`)
	mustCode(t, rec, http.StatusConflict, "super admin for an SSO agency admin")
	if !strings.Contains(rec.Body.String(), "meshrelay-super-admins") {
		t.Fatalf("refusal %s", rec.Body)
	}
	if s.webAdmins[":jdoe"] != nil || len(passwordLoginsNamed(s, "jdoe")) != 0 {
		t.Fatal("refused raise made a login")
	}
	if a := s.webAdmins["fire:jdoe"]; a == nil || !a.SSO || a.Role != "agency_admin" || a.AgencyID != "fire" {
		t.Fatalf("SSO login changed: %+v", a)
	}
	rec = doReq(h, "PUT", "/api/users/jdoe/role?agency=fire", "super", `{"role":"admin"}`)
	mustCode(t, rec, 200, "admin for an SSO agency admin")
	if !strings.Contains(rec.Body.String(), `"sso":true`) || len(passwordLoginsNamed(s, "jdoe")) != 0 {
		t.Fatalf("reply %s, password logins %v", rec.Body, passwordLoginsNamed(s, "jdoe"))
	}
	if rec := ssoLogin(t, s, f, "meshrelay-fire-admins"); sessionCookie(rec) == "" {
		t.Fatal("SSO refused after the raise")
	}
}

// Issue #4, related: a person who had a password login moves to single
// sign-on. Refused until a super admin uses Switch to single sign-on; then
// let in with the role the groups give.
func TestSwitchToSSO(t *testing.T) {
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	s.oidc = f.provider()
	h := s.webHandler()
	s.users["fire:jdoe"] = &UserAccount{Username: "jdoe", AgencyID: "fire", Role: "user", Password: tv("jdoe", "jdoe-password-1")}
	mustCode(t, doReq(h, "PUT", "/api/users/jdoe/role?agency=fire", "super", `{"role":"admin","password":"jdoe-dashboard-1"}`), 200, "password admin")
	pw := s.webAdmins["fire:jdoe"]
	if pw == nil || pw.SSO {
		t.Fatalf("password login %+v", pw)
	}
	addTestSession(s, "jdoesess", "jdoe", "agency_admin", "fire")

	// Not used yet: single sign-on is refused, and says what to do.
	rec := ssoLogin(t, s, f, "meshrelay-fire-admins")
	if sessionCookie(rec) != "" {
		t.Fatal("SSO took over a password login")
	}
	if msg := ssoErrorOf(rec); !strings.Contains(msg, "Switch to single sign-on") || !strings.Contains(msg, "super admin") {
		t.Fatalf("refusal %q", msg)
	}
	if s.webAdmins["fire:jdoe"] != pw {
		t.Fatal("refused SSO changed the password login")
	}

	// Offered to super admins only; agency admins and dispatch cannot.
	if row := ssoUsersRow(t, h, "super", "fire", "jdoe"); row["can_switch_to_sso"] != true || row["sso_role"] != nil {
		t.Fatalf("super admin's row %v", row)
	}
	if row := ssoUsersRow(t, h, "fireadmin", "fire", "jdoe"); row["can_switch_to_sso"] != nil {
		t.Fatalf("agency admin's row %v", row)
	}
	for _, tok := range []string{"fireadmin", "firedispatch", "jdoesess"} {
		mustCode(t, doReq(h, "POST", "/api/users/jdoe/switch-to-sso?agency=fire", tok, ""), http.StatusForbidden, tok)
	}
	if s.webAdmins["fire:jdoe"] != pw {
		t.Fatal("a refused switch removed the login")
	}

	rec2 := doReq(h, "POST", "/api/users/jdoe/switch-to-sso?agency=fire", "super", "")
	mustCode(t, rec2, 200, "switch")
	if !strings.Contains(rec2.Body.String(), `"retired_role":"agency_admin"`) {
		t.Fatalf("reply %s", rec2.Body)
	}
	if s.webAdmins["fire:jdoe"] != nil {
		t.Fatal("password login kept")
	}
	if s.sessionFor("jdoesess") != nil {
		t.Fatal("password session survived")
	}
	if d := activityDetails(s, "dashboard_login_switched_to_sso"); len(d) != 1 || !strings.Contains(d[0], "root") {
		t.Fatalf("activity %v", d)
	}
	if u := s.users["fire:jdoe"]; u.Role != "admin" || u.Password == nil {
		t.Fatalf("phone account changed: %+v", u)
	}
	// The password no longer opens the dashboard.
	if r := doReq(h, "POST", "/api/login", "", `{"username":"jdoe","password":"jdoe-dashboard-1","agency_id":"fire"}`); r.Code == 200 {
		t.Fatal("retired password still signs in")
	}

	// Single sign-on now lets the person in, with the role its groups give.
	rec = ssoLogin(t, s, f, "meshrelay-fire-admins")
	sess := s.sessionFor(sessionCookie(rec))
	if sess == nil || sess.Role != "agency_admin" || sess.AgencyID != "fire" {
		t.Fatalf("SSO after switch: %+v (%s)", sess, ssoErrorOf(rec))
	}
	if row := ssoUsersRow(t, h, "super", "fire", "jdoe"); row["sso_role"] != "agency_admin" || row["can_switch_to_sso"] != nil {
		t.Fatalf("row after switch %v", row)
	}
	// Nothing left to switch.
	mustCode(t, doReq(h, "POST", "/api/users/jdoe/switch-to-sso?agency=fire", "super", ""), http.StatusNotFound, "again")
}

func TestSwitchToSSORefusals(t *testing.T) {
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	h := s.webHandler()

	// Single sign-on off: the password login is the only way in.
	rec := doReq(h, "POST", "/api/users/chief/switch-to-sso?agency=fire", "super", "")
	mustCode(t, rec, http.StatusConflict, "SSO off")
	if !strings.Contains(rec.Body.String(), "not configured") || s.webAdmins["fire:chief"] == nil {
		t.Fatalf("SSO off: %s", rec.Body)
	}
	if row := ssoUsersRow(t, h, "super", "fire", "desk1"); row != nil {
		t.Fatal("dispatch row listed as a phone account")
	}

	s.oidc = f.provider()

	// One's own login.
	rec = doReq(h, "POST", "/api/users/root/switch-to-sso", "super", "")
	mustCode(t, rec, http.StatusForbidden, "own login")
	if s.webAdmins[":root"] == nil {
		t.Fatal("own login removed")
	}

	// The last super admin who can sign in with a password, asked by a
	// single sign-on super admin.
	s.webAdmins[":boss"] = &WebAdmin{Username: "boss", Role: "super_admin", SSO: true, Subject: "uuid-9", PasswordHash: "sso:x"}
	addTestSession(s, "bosssess", "boss", "super_admin", "")
	rec = doReq(h, "POST", "/api/users/root/switch-to-sso", "bosssess", "")
	mustCode(t, rec, http.StatusConflict, "last super admin")
	if !strings.Contains(rec.Body.String(), "last super admin") || s.webAdmins[":root"] == nil {
		t.Fatalf("last super admin: %s", rec.Body)
	}
	// With another password super admin it may go.
	addTestSession(s, "chief2", "chief2", "super_admin", "")
	mustCode(t, doReq(h, "POST", "/api/users/root/switch-to-sso", "bosssess", ""), 200, "not the last")
	if s.webAdmins[":root"] != nil {
		t.Fatal("root kept")
	}

	// A disabled dispatch login keeps its disabled state on itself.
	s.webAdmins["fire:desk1"].Disabled = &AccountDisabled{At: time.Now().Format(time.RFC3339), By: "chief"}
	mustCode(t, doReq(h, "POST", "/api/users/desk1/switch-to-sso?agency=fire", "chief2", ""), http.StatusConflict, "disabled dispatch")
	if s.webAdmins["fire:desk1"] == nil {
		t.Fatal("disabled dispatch login removed")
	}
	s.webAdmins["fire:desk1"].Disabled = nil
	mustCode(t, doReq(h, "POST", "/api/users/desk1/switch-to-sso?agency=fire", "chief2", ""), 200, "dispatch login")

	// No password login.
	s.users["fire:plain"] = &UserAccount{Username: "plain", AgencyID: "fire", Role: "user", Password: tv("plain", "plain-password-1")}
	mustCode(t, doReq(h, "POST", "/api/users/plain/switch-to-sso?agency=fire", "chief2", ""), http.StatusNotFound, "no password login")
	mustCode(t, doReq(h, "POST", "/api/users/nobody/switch-to-sso?agency=fire", "chief2", ""), http.StatusNotFound, "no account")
}

// A server with password logins only (single sign-on not configured) behaves
// as before: a first dashboard role asks for a password and makes a password
// login; nothing about single sign-on is shown or offered.
func TestPasswordOnlyRolesUnchanged(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	s.users["fire:bob"] = &UserAccount{Username: "bob", AgencyID: "fire", Role: "user", Password: tv("bob", "bob-password-11")}
	rec := doReq(h, "PUT", "/api/users/bob/role?agency=fire", "super", `{"role":"admin"}`)
	mustCode(t, rec, http.StatusBadRequest, "needs a password")
	if !strings.Contains(rec.Body.String(), "needs_dashboard_password") {
		t.Fatal(rec.Body.String())
	}
	rec = doReq(h, "PUT", "/api/users/bob/role?agency=fire", "super", `{"role":"admin","password":"bob-dashboard-1"}`)
	mustCode(t, rec, 200, "admin with password")
	if strings.Contains(rec.Body.String(), "sso") {
		t.Fatalf("reply %s", rec.Body)
	}
	if a := s.webAdmins["fire:bob"]; a == nil || a.SSO || a.Role != "agency_admin" || !checkPassword("bob-dashboard-1", a.PasswordHash) {
		t.Fatalf("login %+v", a)
	}
	mustCode(t, doReq(h, "PUT", "/api/users/bob/role?agency=fire", "super", `{"role":"super_admin"}`), 200, "super admin")
	if a := s.webAdmins[":bob"]; a == nil || a.SSO || a.Role != "super_admin" || a.PhoneAccount != "fire:bob" || s.webAdmins["fire:bob"] != nil {
		t.Fatalf("super admin login %+v", a)
	}
	row := ssoUsersRow(t, h, "super", "fire", "bob")
	for _, k := range []string{"sso_role", "sso_agency", "can_switch_to_sso"} {
		if _, ok := row[k]; ok {
			t.Fatalf("%s on a password-only server: %v", k, row)
		}
	}
	mustCode(t, doReq(h, "PUT", "/api/users/bob/role?agency=fire", "super", `{"role":"user"}`), 200, "back to user")
	if s.webAdmins[":bob"] != nil {
		t.Fatal("login kept after demotion")
	}

	// A single sign-on login left in the file while single sign-on is off
	// is replaced by a password login, as before.
	s.users["fire:sue"] = &UserAccount{Username: "sue", AgencyID: "fire", Role: "user", Password: tv("sue", "sue-password-11")}
	s.webAdmins["fire:sue"] = &WebAdmin{Username: "sue", AgencyID: "fire", Role: "agency_admin", SSO: true, Subject: "x", PasswordHash: "sso:y"}
	mustCode(t, doReq(h, "PUT", "/api/users/sue/role?agency=fire", "super", `{"role":"admin"}`), 200, "stale SSO login, as before")
}

// A person who is a super admin through single sign-on counts as one for an
// agency admin's Disable and password rules, whatever the phone account's
// own role: a lower role cannot act on a higher one.
func TestSSOSuperAdminProtectedFromAgencyAdmin(t *testing.T) {
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	s.oidc = f.provider()
	h := s.webHandler()
	s.users["fire:jdoe"] = &UserAccount{Username: "jdoe", AgencyID: "fire", Role: "user", Password: tv("jdoe", "jdoe-password-1")}
	s.webAdmins[":jdoe"] = &WebAdmin{Username: "jdoe", Role: "super_admin", SSO: true, Subject: "uuid-1", PasswordHash: "sso:x", PhoneAccount: "fire:jdoe"}
	mustCode(t, doReq(h, "POST", "/api/users/jdoe/disable?agency=fire", "fireadmin", ""), http.StatusForbidden, "agency admin disables an SSO super admin")
	if s.users["fire:jdoe"].Disabled != nil {
		t.Fatal("disabled")
	}
	mustCode(t, doReq(h, "PUT", "/api/users/jdoe/password?agency=fire", "fireadmin", `{"password":"taken-over-pw-1"}`), http.StatusForbidden, "agency admin resets an SSO super admin's phone")
	// A super admin still can.
	mustCode(t, doReq(h, "POST", "/api/users/jdoe/disable?agency=fire", "super", ""), 200, "super admin disables")
}

// A role change to or from super admin is a server-level entry: an agency
// admin reads its agency's other role changes, never who the super admins are.
func TestSuperAdminRoleChangesAreServerLevelEntries(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	s.users["fire:bob"] = &UserAccount{Username: "bob", AgencyID: "fire", Role: "user", Password: tv("bob", "bob-password-11")}
	for _, body := range []string{
		`{"role":"admin","password":"bob-dashboard-1"}`, `{"role":"super_admin"}`, `{"role":"user"}`,
	} {
		mustCode(t, doReq(h, "PUT", "/api/users/bob/role?agency=fire", "super", body), 200, body)
	}
	agency := doReq(h, "GET", "/api/activity", "fireadmin", "").Body.String()
	if !strings.Contains(agency, "from user to admin") {
		t.Fatalf("the agency admin lost its agency's own role change: %s", agency)
	}
	if strings.Contains(agency, "super_admin") {
		t.Fatalf("the agency admin reads a super admin role change: %s", agency)
	}
	all := doReq(h, "GET", "/api/activity", "super", "").Body.String()
	for _, want := range []string{"from admin to super_admin", "from super_admin to user"} {
		if !strings.Contains(all, want) {
			t.Fatalf("the super admin does not read %q: %s", want, all)
		}
	}
}
