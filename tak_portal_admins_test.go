// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Names of TAK Portal's admin groups in these tests.
const (
	gFire  = "authentik-EX-FIRE-AgencyAdmin"
	gEMS   = "authentik-EX-EMS-AgencyAdmin"
	gOther = "authentik-RESCUE-AgencyAdmin"
)

// akGroup: a group as Authentik puts it in groups_obj; portal "" = not
// stamped with an agency_id.
func akGroup(name, portal string) map[string]interface{} {
	attrs := map[string]interface{}{"description": "x", "list": []int{1}}
	if portal != "" {
		attrs["agency_id"], attrs["agency_suffix"] = portal, "x"
	}
	return map[string]interface{}{"pk": "g-" + name, "num_pk": 7, "name": name, "is_superuser": false, "attributes": attrs}
}

func withGroups(u map[string]interface{}, groups ...map[string]interface{}) map[string]interface{} {
	u["groups_obj"] = groups
	return u
}

// portalServer: agency a1 is linked to pFire and a2 to pEMS, pOther waits;
// pat (1, of fire) is agency admin of fire, sam (2, of ems) of ems and fire,
// kim (3, of rescue) of the waiting agency, lee (4) of none. The switch is on.
func portalServer(t *testing.T) (*Server, http.Handler, *fakeAuthentik, *testClock, *fakeIdP) {
	t.Helper()
	s, _, h, fake, clk := dirSyncSetup(t,
		withGroups(akUserRec(1, "pat", pFire, true), akGroup("tak_FIRE", ""), akGroup(gFire, strings.ToUpper(pFire))),
		withGroups(akUserRec(2, "sam", pEMS, true), akGroup(gFire, pFire), akGroup(gEMS, pEMS)),
		withGroups(akUserRec(3, "kim", pOther, true), akGroup(gOther, pOther)),
		withGroups(akUserRec(4, "lee", pFire, true)))
	s.agencies["a1"].ExternalSource, s.agencies["a1"].ExternalID = dirSyncAgencySource, pFire
	s.agencies["a2"].ExternalSource, s.agencies["a2"].ExternalID = dirSyncAgencySource, pEMS
	s.config.DirectorySync.PortalAdmins = true
	mustPass(t, s, "ok")
	idp := newFakeIdP(t)
	s.oidc = idp.provider()
	return s, h, fake, clk, idp
}

// portalSignIn signs the directory user pk in with an RS256 token; the
// session's role and agency, or the message of the refusal.
func portalSignIn(t *testing.T, s *Server, idp *fakeIdP, pk int, name string, groups ...string) (*WebSession, string, string) {
	t.Helper()
	idp.sub, idp.username = akUID(pk), name
	rec := ssoLogin(t, s, idp, groups...)
	tok := sessionCookie(rec)
	if tok == "" {
		loc, _ := url.Parse(rec.Header().Get("Location"))
		msg := loc.Query().Get("sso_error")
		if msg == "" {
			t.Fatalf("neither signed in nor refused: %d %s", rec.Code, rec.Header().Get("Location"))
		}
		return nil, "", msg
	}
	return s.sessionFor(tok), tok, ""
}

func wantAdminOf(t *testing.T, what string, sess *WebSession, msg, agency string) {
	t.Helper()
	if sess == nil || sess.Role != "agency_admin" || sess.AgencyID != agency {
		t.Fatalf("%s: session %+v (%s), want agency admin of %s", what, sess, msg, agency)
	}
}

func wantRefused(t *testing.T, s *Server, what string, sess *WebSession, name string) {
	t.Helper()
	if sess != nil {
		t.Fatalf("%s: signed in as %s of %q", what, sess.Role, sess.AgencyID)
	}
	for k, a := range s.webAdmins {
		if a.SSO && a.Username == name {
			t.Fatalf("%s: a login was made: %s %+v", what, k, a)
		}
	}
}

func TestPortalAdminSignsInAsAgencyAdmin(t *testing.T) {
	s, h, _, _, idp := portalServer(t)
	sess, _, msg := portalSignIn(t, s, idp, 1, "pat", "tak_FIRE", gFire)
	wantAdminOf(t, "pat", sess, msg, "a1")
	a := s.webAdmins[userKey("a1", "pat")]
	if a == nil || !a.SSO || a.RoleSource != roleSourcePortal || len(a.otherAgencies()) != 0 {
		t.Fatalf("login: %+v", a)
	}
	if d := strings.Join(activityDetails(s, "admin_login"), "\n"); !strings.Contains(d, "role: agency_admin, from TAK Portal") {
		t.Fatalf("activity: %s", d)
	}
	row := ssoUsersRow(t, h, "super", "a1", "pat")
	if row["sso_role"] != "agency_admin" || row["sso_agency"] != "a1" || row["sso_role_source"] != "takportal" || row["role"] != "user" {
		t.Fatalf("Users page row: %v", row)
	}
	// The user_uuid subject mode works too; a username or pk never does.
	idp.sub, idp.username = akUUID(1), "pat"
	if sessionCookie(ssoLogin(t, s, idp, gFire)) == "" {
		t.Fatal("subject mode user_uuid refused")
	}
	for _, sub := range []string{"pat", "1", "pk:1"} {
		idp.sub = sub
		if sessionCookie(ssoLogin(t, s, idp, gFire)) != "" {
			t.Fatalf("signed in with sub %q", sub)
		}
	}
}

func TestPortalAdminRefusals(t *testing.T) {
	s, h, fake, clk, idp := portalServer(t)

	sess, _, msg := portalSignIn(t, s, idp, 3, "kim", gOther)
	wantRefused(t, s, "agency not approved", sess, "kim")
	if !strings.Contains(msg, "TAK Portal agency admin") {
		t.Fatalf("message: %q", msg)
	}
	mustCode(t, doReq(h, "POST", "/api/directory-sync/agencies/"+pOther+"/ignore", "super", "{}"), 200, "ignore")
	mustPass(t, s, "ok")
	sess, _, _ = portalSignIn(t, s, idp, 3, "kim", gOther)
	wantRefused(t, s, "agency ignored", sess, "kim")

	// The token names the group, the directory does not have the person in it.
	sess, _, _ = portalSignIn(t, s, idp, 4, "lee", gFire)
	wantRefused(t, s, "claim only", sess, "lee")
	// The directory has the person in it, the token does not name it.
	sess, _, _ = portalSignIn(t, s, idp, 1, "pat", "tak_FIRE")
	wantRefused(t, s, "directory only", sess, "pat")

	// Lookalikes: no agency_id on the group; an agency_id on a group that is
	// not an admin group; an agency_id that is no UUID; an agency_id TAK
	// Portal's directory users do not have; a MeshRelay agency's own ID.
	for name, g := range map[string]map[string]interface{}{
		"authentik-A1-AgencyAdmin":    akGroup("authentik-A1-AgencyAdmin", ""),
		"tak_FIRE-AgencyAdmin":        akGroup("tak_FIRE-AgencyAdmin", pFire),
		"tak_FIRE":                    akGroup("tak_FIRE", pFire),
		"authentik-X-AgencyAdmin":     akGroup("authentik-X-AgencyAdmin", "a1"),
		"authentik-Y-AgencyAdmin":     akGroup("authentik-Y-AgencyAdmin", "0a1b2c3d-0000-4000-8000-0000000000ff"),
		"authentik-FIRE-AgencyAdmins": akGroup("authentik-FIRE-AgencyAdmins", pFire),
	} {
		fake.set(func(f *fakeAuthentik) { f.user(4)["groups_obj"] = []map[string]interface{}{g} })
		mustPass(t, s, "ok")
		sess, _, _ = portalSignIn(t, s, idp, 4, "lee", name)
		wantRefused(t, s, name, sess, "lee")
	}
	// One name with two agency ids in one read: not used for either.
	fake.set(func(f *fakeAuthentik) {
		f.user(4)["groups_obj"] = []map[string]interface{}{akGroup("authentik-Z-AgencyAdmin", pFire)}
		f.user(3)["groups_obj"] = []map[string]interface{}{akGroup("authentik-Z-AgencyAdmin", pEMS)}
	})
	mustPass(t, s, "ok")
	sess, _, _ = portalSignIn(t, s, idp, 4, "lee", "authentik-Z-AgencyAdmin")
	wantRefused(t, s, "ambiguous group", sess, "lee")

	// An old reading does not count (the sync has failed since).
	clk.add(16 * time.Minute)
	sess, _, _ = portalSignIn(t, s, idp, 1, "pat", gFire)
	wantRefused(t, s, "old reading", sess, "pat")
	mustPass(t, s, "ok")
	sess, _, msg = portalSignIn(t, s, idp, 1, "pat", gFire)
	wantAdminOf(t, "read again", sess, msg, "a1")

	// The external ID of a1 cleared: not the directory's agency any more.
	s.mu.Lock()
	s.agencies["a1"].ExternalSource, s.agencies["a1"].ExternalID = "", ""
	s.mu.Unlock()
	sess, _, _ = portalSignIn(t, s, idp, 1, "pat", gFire)
	wantRefused(t, s, "agency not from the directory", sess, "pat")
}

func TestPortalAdminSwitchOffIsAsBefore(t *testing.T) {
	s, h, fake, _, idp := portalServer(t)
	s.configFile = filepath.Join(t.TempDir(), "config.json")
	_, tok, _ := portalSignIn(t, s, idp, 1, "pat", gFire)
	if s.sessionFor(tok) == nil {
		t.Fatal("not signed in")
	}
	// A login from an explicit group is not touched by the switch.
	idp.sub, idp.username = "someone", "ann"
	annTok := sessionCookie(ssoLogin(t, s, idp, "meshrelay-a1-admins"))

	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "a1admin", `{"takportal_agency_admins":true}`), http.StatusForbidden, "agency admin")
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"takportal_agency_admins":false}`), 200, "off")
	if s.sessionFor(tok) != nil || s.webAdmins[userKey("a1", "pat")] != nil {
		t.Fatal("the role outlived the switch")
	}
	if s.sessionFor(annTok) == nil {
		t.Fatal("the switch ended an explicit group's session")
	}
	b, err := os.ReadFile(s.configFile)
	if err != nil || strings.Contains(string(b), "takportal_agency_admins") {
		t.Fatalf("config.json: %v %s", err, b)
	}
	before := 0
	fake.set(func(f *fakeAuthentik) { before = f.withGroups })
	mustPass(t, s, "ok")
	fake.set(func(f *fakeAuthentik) {
		if f.withGroups != before {
			t.Error("groups are read with the switch off")
		}
	})
	s.dsync.mu.Lock()
	left := s.dsync.state.PortalAdmins
	s.dsync.mu.Unlock()
	if left != nil {
		t.Fatalf("still kept: %+v", left)
	}
	sess, _, msg := portalSignIn(t, s, idp, 1, "pat", gFire)
	wantRefused(t, s, "switch off", sess, "pat")
	if strings.Contains(msg, "TAK Portal") {
		t.Fatalf("message with the switch off: %q", msg)
	}

	// On again: saved, shown, and nothing counts before a new read.
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"takportal_agency_admins":true}`), 200, "on")
	if b, _ := os.ReadFile(s.configFile); !strings.Contains(string(b), `"takportal_agency_admins": true`) {
		t.Fatalf("config.json: %s", b)
	}
	sess, _, _ = portalSignIn(t, s, idp, 1, "pat", gFire)
	wantRefused(t, s, "before a read", sess, "pat")
	mustPass(t, s, "ok")
	sess, tok, msg = portalSignIn(t, s, idp, 1, "pat", gFire)
	wantAdminOf(t, "on again", sess, msg, "a1")
	var st struct {
		Settings map[string]interface{}   `json:"settings"`
		Agencies []map[string]interface{} `json:"agencies"`
	}
	body := doReq(h, "GET", "/api/directory-sync", "super", "").Body.String()
	json.Unmarshal([]byte(body), &st)
	if st.Settings["takportal_agency_admins"] != true || strings.Contains(body, akUID(1)) {
		t.Fatalf("status: %s", body)
	}
	for _, a := range st.Agencies {
		if a["agency_id"] == pFire && a["portal_admins"] != 2.0 {
			t.Fatalf("agency row: %v", a)
		}
	}
	// The whole sync off ends it too.
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"enabled":false}`), 200, "sync off")
	if s.sessionFor(tok) != nil {
		t.Fatal("the role outlived the sync")
	}
	sess, _, _ = portalSignIn(t, s, idp, 1, "pat", gFire)
	wantRefused(t, s, "sync off", sess, "pat")
}

func TestPortalAdminWithExplicitGroups(t *testing.T) {
	s, _, _, _, idp := portalServer(t)
	idp.sub, idp.username = akUID(1), "pat"
	for _, c := range []struct {
		groups               []string
		role, agency, source string
	}{
		{[]string{gFire, "meshrelay-super-admins"}, "super_admin", "", ""},
		{[]string{gFire, "meshrelay-a2-admins"}, "agency_admin", "a2", ""},
		{[]string{gFire, "meshrelay-a1-admins"}, "agency_admin", "a1", ""},
		{[]string{gFire, "meshrelay-a2-dispatch"}, "agency_admin", "a1", roleSourcePortal},
		{[]string{"meshrelay-a2-dispatch"}, "dispatch", "a2", ""},
	} {
		sess := s.sessionFor(sessionCookie(ssoLogin(t, s, idp, c.groups...)))
		if sess == nil || sess.Role != c.role || sess.AgencyID != c.agency {
			t.Fatalf("%v: %+v", c.groups, sess)
		}
		if a := s.webAdmins[userKey(c.agency, "pat")]; a == nil || a.RoleSource != c.source {
			t.Fatalf("%v: login %+v, want source %q", c.groups, a, c.source)
		}
	}
}

func TestPortalAdminOfTwoAgencies(t *testing.T) {
	s, h, fake, _, idp := portalServer(t)
	// sam's own account is in a2: that one, although a1 sorts first.
	for _, order := range [][]string{{gFire, gEMS}, {gEMS, gFire}} {
		sess, _, msg := portalSignIn(t, s, idp, 2, "sam", order...)
		wantAdminOf(t, "own agency first", sess, msg, "a2")
	}
	if a := s.webAdmins[userKey("a2", "sam")]; strings.Join(a.otherAgencies(), ",") != "a1" {
		t.Fatalf("others: %+v", a)
	}
	if row := ssoUsersRow(t, h, "super", "a2", "sam"); row["sso_role_others"] != "a1" {
		t.Fatalf("row: %v", row)
	}
	d := strings.Join(activityDetails(s, "admin_login"), "\n")
	if !strings.Contains(d, "role: agency_admin, from TAK Portal)") || strings.Contains(d, "other") || strings.Contains(d, "a1") {
		t.Fatalf("activity: %s", d)
	}
	// Only the group of the other agency: that agency, linked to the
	// person's phone account in their own.
	sess, tok, msg := portalSignIn(t, s, idp, 2, "sam", gFire)
	wantAdminOf(t, "other agency only", sess, msg, "a1")
	if a := s.webAdmins[userKey("a1", "sam")]; a.PhoneAccount != userKey("a2", "sam") {
		t.Fatalf("not linked to the person's account: %+v", a)
	}
	// Disabled here in their own agency: not let in as admin of another.
	mustCode(t, doReq(h, "POST", "/api/users/sam/disable?agency=a2", "super", `{"reason":"x"}`), 200, "disable")
	if s.sessionFor(tok) != nil {
		t.Fatal("session outlived the disable")
	}
	s.mu.Lock()
	delete(s.webAdmins, userKey("a1", "sam"))
	s.mu.Unlock()
	sess, _, msg = portalSignIn(t, s, idp, 2, "sam", gFire)
	wantRefused(t, s, "disabled in the own agency", sess, "sam")
	if !strings.Contains(msg, "disabled") {
		t.Fatalf("message: %q", msg)
	}
	// No account of their own here: the first agency ID.
	fake.set(func(f *fakeAuthentik) {
		f.users = append(f.users, withGroups(akUserRec(5, "max", "", true), akGroup(gEMS, pEMS), akGroup(gFire, pFire)))
	})
	mustPass(t, s, "ok")
	sess, _, msg = portalSignIn(t, s, idp, 5, "max", gEMS, gFire)
	wantAdminOf(t, "no own account", sess, msg, "a1")
}

// Leaving the group in TAK Portal ends the open session at the next pass;
// so does being deactivated or removed. The explicit groups' logins stay.
func TestPortalAdminLostEndsSessions(t *testing.T) {
	s, _, fake, _, idp := portalServer(t)
	signIn := func() string {
		t.Helper()
		sess, tok, msg := portalSignIn(t, s, idp, 1, "pat", gFire)
		wantAdminOf(t, "pat", sess, msg, "a1")
		return tok
	}
	tok := signIn()
	mustPass(t, s, "ok")
	if s.sessionFor(tok) == nil {
		t.Fatal("a pass with nothing changed ended the session")
	}
	// Renamed in place (the agency's abbreviation changed): still theirs.
	fake.set(func(f *fakeAuthentik) {
		f.user(1)["groups_obj"] = []map[string]interface{}{akGroup("authentik-EX-FD-AgencyAdmin", pFire)}
		f.user(2)["groups_obj"] = []map[string]interface{}{akGroup("authentik-EX-FD-AgencyAdmin", pFire)}
	})
	mustPass(t, s, "ok")
	if s.sessionFor(tok) == nil {
		t.Fatal("a renamed group ended the session")
	}
	if sess, _, _ := portalSignIn(t, s, idp, 1, "pat", gFire); sess != nil {
		t.Fatal("the old group name still counts")
	}
	fake.set(func(f *fakeAuthentik) { f.user(1)["groups_obj"] = []map[string]interface{}{akGroup(gFire, pFire)} })
	mustPass(t, s, "ok")
	tok = signIn()

	// A failed read, and one with no groups at all, end nothing.
	fake.set(func(f *fakeAuthentik) { f.failPage = 2 })
	mustPass(t, s, "failed")
	fake.set(func(f *fakeAuthentik) { f.failPage, f.noGroups = 0, true })
	mustPass(t, s, "ok")
	if s.sessionFor(tok) == nil {
		t.Fatal("a read that could not tell ended the session")
	}
	fake.set(func(f *fakeAuthentik) { f.noGroups = false })

	fake.set(func(f *fakeAuthentik) { f.user(1)["groups_obj"] = []map[string]interface{}{} })
	mustPass(t, s, "ok")
	if s.sessionFor(tok) != nil || s.webAdmins[userKey("a1", "pat")] != nil {
		t.Fatal("the session outlived the membership")
	}
	if d := activityDetails(s, "sso_role_ended"); len(d) != 1 || !strings.Contains(d[0], "TAK Portal") {
		t.Fatalf("activity: %q", d)
	}
	if u := syncedUser(s, 1); u == nil || u.Disabled != nil || u.Role != "user" {
		t.Fatalf("the phone account changed: %+v", u)
	}
	sess, _, _ := portalSignIn(t, s, idp, 1, "pat", gFire)
	wantRefused(t, s, "left the group", sess, "pat")

	// Deactivated in the directory.
	fake.set(func(f *fakeAuthentik) { f.user(1)["groups_obj"] = []map[string]interface{}{akGroup(gFire, pFire)} })
	mustPass(t, s, "ok")
	tok = signIn()
	fake.set(func(f *fakeAuthentik) { f.user(1)["is_active"] = false })
	mustPass(t, s, "ok")
	if s.sessionFor(tok) != nil {
		t.Fatal("the session outlived the deactivation")
	}
}

// The existing guards hold for these sign-ins as well.
func TestPortalAdminExistingGuards(t *testing.T) {
	s, h, fake, _, idp := portalServer(t)
	hash, _ := hashPasswordSecure("a-password-of-pat")
	s.mu.Lock()
	s.webAdmins[userKey("a1", "pat")] = &WebAdmin{Username: "pat", AgencyID: "a1", Role: "agency_admin", PasswordHash: hash}
	s.mu.Unlock()
	sess, _, msg := portalSignIn(t, s, idp, 1, "pat", gFire)
	if sess != nil || !strings.Contains(msg, "Switch to single sign-on") {
		t.Fatalf("took over a password login: %+v %q", sess, msg)
	}
	mustCode(t, doReq(h, "POST", "/api/users/pat/switch-to-sso?agency=a1", "super", "{}"), 200, "switch")
	sess, _, msg = portalSignIn(t, s, idp, 1, "pat", gFire)
	wantAdminOf(t, "after the switch", sess, msg, "a1")

	// The directory still manages the phone account (its role is "user"): a
	// rename in the directory is followed and the login stays the person's.
	fake.set(func(f *fakeAuthentik) { f.user(1)["username"] = "patricia" })
	mustPass(t, s, "ok")
	if u := syncedUser(s, 1); u == nil || u.Username != "patricia" || u.AgencyID != "a1" {
		t.Fatalf("rename not followed: %+v", u)
	}
	if a := s.webAdmins[userKey("a1", "pat")]; a == nil || a.PhoneAccount != userKey("a1", "patricia") {
		t.Fatalf("the login lost its account: %+v", a)
	}
	sess, _, msg = portalSignIn(t, s, idp, 1, "patricia", gFire)
	wantAdminOf(t, "renamed", sess, msg, "a1")
	if s.webAdmins[userKey("a1", "pat")] != nil {
		t.Fatal("two logins for one person")
	}
	mustCode(t, doReq(h, "POST", "/api/users/patricia/disable?agency=a1", "super", `{"reason":"x"}`), 200, "disable")
	if sess, _, msg = portalSignIn(t, s, idp, 1, "patricia", gFire); sess != nil || !strings.Contains(msg, "disabled") {
		t.Fatalf("a disabled account signed in: %q", msg)
	}
}

// What was read survives a restart (the file), and the switch is off unless
// config.json has it.
func TestPortalAdminStateOnDisk(t *testing.T) {
	s, _, _, _, idp := portalServer(t)
	s.dsync.mu.Lock()
	s.dsync.loaded, s.dsync.state, s.dsync.subjects = false, dirSyncState{}, nil
	s.dsync.mu.Unlock()
	sess, _, msg := portalSignIn(t, s, idp, 1, "pat", gFire)
	wantAdminOf(t, "after a restart", sess, msg, "a1")
	var c DirectorySyncConfig
	if err := json.Unmarshal([]byte(`{"enabled":true}`), &c); err != nil || c.portalAdminsOn() {
		t.Fatal("on by default")
	}
}
