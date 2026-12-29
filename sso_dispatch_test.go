// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

// dispatchServer: portalServer after a pass that made the accounts; lee
// (4, a1) is a plain user.
func dispatchServer(t *testing.T) (*Server, http.Handler, *fakeAuthentik, *testClock, *fakeIdP) {
	t.Helper()
	s, h, fake, clk, idp := portalServer(t)
	if u := syncedUser(s, 4); u == nil || u.AgencyID != "a1" {
		t.Fatalf("lee: %+v", u)
	}
	return s, h, fake, clk, idp
}

func mark(h http.Handler, tok, agency, name string, on bool) *httptest.ResponseRecorder {
	b, _ := json.Marshal(map[string]bool{"dispatcher": on})
	return doReq(h, "PUT", "/api/users/"+name+"/sso-dispatch?agency="+agency, tok, string(b))
}

func wantDispatch(t *testing.T, what string, sess *WebSession, msg, agency string) {
	t.Helper()
	if sess == nil || sess.Role != "dispatch" || sess.AgencyID != agency {
		t.Fatalf("%s: session %+v (%s), want dispatch for %s", what, sess, msg, agency)
	}
}

// wantNoRole: refused with the one text everybody without a role gets.
func wantNoRole(t *testing.T, s *Server, what string, sess *WebSession, name, msg string) {
	t.Helper()
	wantRefused(t, s, what, sess, name)
	if msg != oidcNoRoleText {
		t.Fatalf("%s: told %q", what, msg)
	}
}

func TestSSODispatchSignIn(t *testing.T) {
	s, h, _, _, idp := dispatchServer(t)
	sess, _, msg := portalSignIn(t, s, idp, 4, "lee", "tak_FIRE")
	wantNoRole(t, s, "a plain user", sess, "lee", msg)
	if r := ssoUsersRow(t, h, "a1admin", "a1", "lee"); r["can_sso_dispatch"] != true || r["sso_dispatch"] != nil {
		t.Fatalf("row: %v", r)
	}
	mustCode(t, mark(h, "a1admin", "a1", "lee", true), 200, "mark")
	sess, tok, msg := portalSignIn(t, s, idp, 4, "lee", "tak_FIRE")
	wantDispatch(t, "marked", sess, msg, "a1")
	a := s.webAdmins[userKey("a1", "lee")]
	if a == nil || !a.SSO || a.RoleSource != roleSourceChosen || a.Subject != akUID(4) || len(a.Agencies) != 0 {
		t.Fatalf("login: %+v", a)
	}
	// Dispatch, and nothing of an admin.
	for _, p := range []string{"/api/users", "/api/agencies", "/api/config", "/api/directory-sync"} {
		mustCode(t, doReq(h, "GET", p, tok, ""), 403, p)
	}
	if rec, _ := switchTo(h, tok, "a2"); rec.Code != 403 {
		t.Fatalf("agency switch as a dispatcher: %d", rec.Code)
	}
	mustCode(t, mark(h, tok, "a1", "pat", true), 403, "a dispatcher marks another")

	// Listed for the agency's admins, once, on the person's own account.
	var rows []map[string]interface{}
	json.Unmarshal(doReq(h, "GET", "/api/users", "a1admin", "").Body.Bytes(), &rows)
	n := 0
	for _, r := range rows {
		if r["username"] == "lee" {
			n++
			g, _ := r["sso_dispatch"].(map[string]interface{})
			if g["by"] != "chief" || g["inactive"] != nil || r["role"] != "user" || r["can_sso_dispatch"] != nil {
				t.Fatalf("row: %v", r)
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d rows for one person", n)
	}
	if d := activityDetails(s, "sso_dispatch_added"); len(d) != 1 || !strings.Contains(d[0], "by chief") {
		t.Fatalf("activity: %q", d)
	}
	// The same again changes nothing.
	if rec := mark(h, "super", "a1", "lee", true); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"unchanged":true`) || s.sessionFor(tok) == nil {
		t.Fatalf("marked twice: %d %s", rec.Code, rec.Body)
	}
	// A restart keeps the mark (users.json).
	s.loadUsers()
	if ssoDispatchOf(s.users[userKey("a1", "lee")]) == nil {
		t.Fatal("the mark was not saved")
	}

	// Removed: a plain user again, at once.
	mustCode(t, mark(h, "a1admin", "a1", "lee", false), 200, "unmark")
	if s.sessionFor(tok) != nil || s.webAdmins[userKey("a1", "lee")] != nil {
		t.Fatal("the session outlived the mark")
	}
	if d := activityDetails(s, "sso_dispatch_removed"); len(d) != 1 {
		t.Fatalf("activity: %q", d)
	}
	sess, _, msg = portalSignIn(t, s, idp, 4, "lee", "tak_FIRE")
	wantNoRole(t, s, "unmarked", sess, "lee", msg)
	if u := syncedUser(s, 4); u == nil || u.Role != "user" || u.Disabled != nil {
		t.Fatalf("the phone account changed: %+v", u)
	}
}

func TestSSODispatchWhoMayMark(t *testing.T) {
	s, h, _, _, _ := dispatchServer(t)
	// Another agency's person: an agency admin always means its own agency.
	if rec := mark(h, "a1admin", "a2", "sam", true); rec.Code != 403 {
		t.Fatalf("another agency: %d %s", rec.Code, rec.Body)
	}
	if s.users[userKey("a2", "sam")].SSODispatch != nil {
		t.Fatal("marked across agencies")
	}
	mustCode(t, mark(h, "", "a1", "lee", true), 401, "no session")
	mustCode(t, mark(h, "super", "a1", "nobody", true), 404, "unknown")
	for _, b := range []string{"", "{}", "[]", `{"dispatcher":"yes"}`, `{"dispatcher":true,"role":"super_admin"}`, `{"dispatcher":true,"agency":"a2"}`} {
		mustCode(t, doReq(h, "PUT", "/api/users/lee/sso-dispatch?agency=a1", "a1admin", b), 400, b)
	}
	for _, m := range []string{"GET", "POST", "DELETE"} {
		if rec := doReq(h, m, "/api/users/lee/sso-dispatch?agency=a1", "a1admin", `{"dispatcher":true}`); rec.Code < 400 {
			t.Fatalf("%s: %d", m, rec.Code)
		}
	}
	req := httptest.NewRequest("PUT", "/api/users/lee/sso-dispatch?agency=a1", strings.NewReader(`{"dispatcher":true}`))
	req.AddCookie(&http.Cookie{Name: "session", Value: "a1admin"})
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	mustCode(t, rec, 403, "cross-site")

	refuse := func(what string, change, undo func(u *UserAccount)) {
		t.Helper()
		u := syncedUser(s, 4)
		s.mu.Lock()
		change(u)
		s.mu.Unlock()
		if rec := mark(h, "super", "a1", "lee", true); rec.Code != 409 || u.SSODispatch != nil {
			t.Fatalf("%s: %d %s", what, rec.Code, rec.Body)
		}
		s.mu.Lock()
		undo(u)
		s.mu.Unlock()
	}
	refuse("not the directory's", func(u *UserAccount) { u.DirectoryManaged = false }, func(u *UserAccount) { u.DirectoryManaged = true })
	refuse("an admin", func(u *UserAccount) { u.Role = "admin" }, func(u *UserAccount) { u.Role = "user" })
	refuse("disabled", func(u *UserAccount) { u.Disabled = &AccountDisabled{By: "x"} }, func(u *UserAccount) { u.Disabled = nil })
	src := s.agencies["a1"].ExternalSource
	refuse("agency not linked", func(*UserAccount) { s.agencies["a1"].ExternalSource = "" }, func(*UserAccount) { s.agencies["a1"].ExternalSource = src })
	refuse("sync off", func(*UserAccount) { s.config.DirectorySync.Enabled = false }, func(*UserAccount) { s.config.DirectorySync.Enabled = true })
	oidc := s.oidc
	refuse("no single sign-on", func(*UserAccount) { s.oidc = nil }, func(*UserAccount) { s.oidc = oidc })
	key := userKey("a1", "lee")
	refuse("a password login of that name", func(*UserAccount) {
		s.webAdmins[key] = &WebAdmin{Username: "lee", AgencyID: "a1", Role: "dispatch", PasswordHash: "x"}
	}, func(*UserAccount) { delete(s.webAdmins, key) })
	mustCode(t, mark(h, "super", "a1", "lee", true), 200, "nothing in the way")
}

// An admin role chosen for a dispatcher takes the mark's place: both changes
// or neither.
func TestSSODispatchRaise(t *testing.T) {
	const pw = "a-long-password-1"
	for _, role := range []string{"admin", "super_admin"} {
		t.Run(role, func(t *testing.T) {
			s, h, _, _, idp := dispatchServer(t)
			key := userKey("a1", "lee")
			newKey := key
			if role == "super_admin" {
				newKey = userKey("", "lee")
			}
			mustCode(t, mark(h, "a1admin", "a1", "lee", true), 200, "mark")
			sess, tok, msg := portalSignIn(t, s, idp, 4, "lee")
			wantDispatch(t, "marked", sess, msg, "a1")
			login := s.webAdmins[key]
			raise := func(by, pass string) *httptest.ResponseRecorder {
				return doReq(h, "PUT", "/api/users/lee/role?agency=a1", by, `{"role":"`+role+`","password":"`+pass+`"}`)
			}
			unchanged := func(what string) {
				t.Helper()
				if u := s.users[key]; u.Role != "user" || ssoDispatchOf(u) == nil || s.webAdmins[key] != login ||
					(newKey != key && s.webAdmins[newKey] != nil) || s.webSessions[tok] == nil {
					t.Fatalf("%s left something: %+v %+v", what, u, s.webAdmins[key])
				}
			}
			mustCode(t, raise("a1admin", pw), 403, "an agency admin raises")
			unchanged("agency admin")
			if rec := raise("super", ""); rec.Code != 400 || !strings.Contains(rec.Body.String(), "needs_dashboard_password") {
				t.Fatalf("no password: %d %s", rec.Code, rec.Body)
			}
			unchanged("no password")
			mustCode(t, raise("super", "short"), 400, "weak password")
			unchanged("weak password")
			if role == "super_admin" {
				for _, link := range []string{"", userKey("a1", "pat")} {
					other := &WebAdmin{Username: "lee", Role: "super_admin", PasswordHash: "x", PhoneAccount: link}
					s.webAdmins[newKey] = other
					mustCode(t, raise("super", pw), 409, "name taken")
					if s.webAdmins[newKey] != other || other.PasswordHash != "x" {
						t.Fatal("somebody else's login was changed")
					}
					delete(s.webAdmins, newKey)
					unchanged("name taken")
				}
			}
			login.Disabled = &AccountDisabled{By: "x"}
			mustCode(t, raise("super", pw), 409, "disabled")
			unchanged("disabled")
			login.Disabled = nil

			mustCode(t, raise("super", pw), 200, "raise")
			u, a := s.users[key], s.webAdmins[newKey]
			if u.Role != role || u.SSODispatch != nil || a == nil || a.SSO || a.RoleSource != "" || a.PasswordHash == "" {
				t.Fatalf("after: %+v %+v", u, a)
			}
			if newKey != key && s.webAdmins[key] != nil {
				t.Fatal("the dispatch login is still there")
			}
			if s.webSessions[tok] != nil {
				t.Fatal("the console session goes on")
			}
			// Single sign-on does not take the new password login over.
			if sess, _, _ := portalSignIn(t, s, idp, 4, "lee"); sess != nil {
				t.Fatalf("single sign-on still lets them in: %+v", sess)
			}
			// Back to a plain user: the mark does not come back.
			mustCode(t, doReq(h, "PUT", "/api/users/lee/role?agency=a1", "super", `{"role":"user"}`), 200, "back to user")
			if u.SSODispatch != nil || s.webAdmins[newKey] != nil {
				t.Fatal("something came back")
			}
		})
	}
}

func TestSSODispatchSignInRefusals(t *testing.T) {
	s, h, _, clk, idp := dispatchServer(t)
	mustCode(t, mark(h, "a1admin", "a1", "lee", true), 200, "mark")
	try := func(what string) {
		t.Helper()
		sess, _, msg := portalSignIn(t, s, idp, 4, "lee")
		wantNoRole(t, s, what, sess, "lee", msg)
	}
	// Someone else with the name, and identifiers that are not permanent.
	for _, sub := range []string{"someone", "lee", "4", "pk:4", akUID(1)} {
		idp.sub, idp.username = sub, "lee"
		if sessionCookie(ssoLogin(t, s, idp)) != "" {
			t.Fatalf("signed in with sub %q", sub)
		}
	}
	clk.add(16 * time.Minute)
	try("old reading")
	if r := ssoUsersRow(t, h, "a1admin", "a1", "lee"); r["sso_dispatch"].(map[string]interface{})["inactive"] == nil {
		t.Fatalf("row does not say it is not in effect: %v", r)
	}
	mustPass(t, s, "ok")
	src := s.agencies["a1"].ExternalSource
	s.agencies["a1"].ExternalSource = ""
	try("agency not linked")
	s.agencies["a1"].ExternalSource = src
	s.dsync.mu.Lock()
	people := s.dsync.people
	s.dsync.people = nil
	s.dsync.mu.Unlock()
	try("not read since the start")
	s.dsync.people = people
	s.config.DirectorySync.Enabled = false
	try("sync off")
	s.config.DirectorySync.Enabled = true

	// Disabled here; a password login; another account of the username.
	mustCode(t, doReq(h, "POST", "/api/users/lee/disable?agency=a1", "a1admin", `{"reason":"x"}`), 200, "disable")
	if sess, _, msg := portalSignIn(t, s, idp, 4, "lee"); sess != nil || !strings.Contains(msg, "disabled") {
		t.Fatalf("disabled: %q", msg)
	}
	mustCode(t, doReq(h, "POST", "/api/users/lee/enable?agency=a1", "a1admin", `{}`), 200, "enable")
	key := userKey("a1", "lee")
	pw := &WebAdmin{Username: "lee", AgencyID: "a1", Role: "dispatch", PasswordHash: "x"}
	s.webAdmins[key] = pw
	if sess, _, msg := portalSignIn(t, s, idp, 4, "lee"); sess != nil || !strings.Contains(msg, "password login") || s.webAdmins[key] != pw {
		t.Fatalf("took over a password login: %q", msg)
	}
	delete(s.webAdmins, key)
	sess, _, msg := portalSignIn(t, s, idp, 4, "pat") // the provider calls them by another person's name
	wantNoRole(t, s, "another account's name", sess, "pat", msg)
	sess, _, msg = portalSignIn(t, s, idp, 4, "lee")
	wantDispatch(t, "nothing in the way", sess, msg, "a1")
}

// Other roles come first, and the mark never gives more than dispatch.
func TestSSODispatchOtherRolesWin(t *testing.T) {
	s, h, _, _, idp := dispatchServer(t)
	mustCode(t, mark(h, "super", "a1", "pat", true), 200, "mark an agency admin")
	sess, _, msg := portalSignIn(t, s, idp, 1, "pat", gFire)
	wantAdminOf(t, "agency admin in TAK Portal", sess, msg, "a1")
	mustCode(t, mark(h, "super", "a1", "pat", false), 200, "unmark")
	if s.webAdmins[userKey("a1", "pat")] == nil {
		t.Fatal("removing the mark ended the agency admin login")
	}
	mustCode(t, mark(h, "super", "a1", "lee", true), 200, "mark")
	for _, c := range []struct{ group, role, agency string }{
		{"meshrelay-super-admins", "super_admin", ""}, {"meshrelay-a2-admins", "agency_admin", "a2"}, {"meshrelay-a2-dispatch", "dispatch", "a2"},
	} {
		sess, _, _ := portalSignIn(t, s, idp, 4, "lee", c.group)
		if sess == nil || sess.Role != c.role || sess.AgencyID != c.agency {
			t.Fatalf("%s: %+v", c.group, sess)
		}
	}
	// The group's dispatch login is not the mark's: it stays without it.
	_, tok, _ := portalSignIn(t, s, idp, 4, "lee", "meshrelay-a1-dispatch")
	mustCode(t, mark(h, "super", "a1", "lee", false), 200, "unmark")
	mustPass(t, s, "ok")
	if s.sessionFor(tok) == nil {
		t.Fatal("removing the mark ended a group's dispatch session")
	}
}

func TestSSODispatchEnds(t *testing.T) {
	key := userKey("a1", "lee")
	for _, c := range []struct {
		name string
		do   func(t *testing.T, s *Server, h http.Handler, fake *fakeAuthentik)
	}{
		{"deactivated in the directory", func(t *testing.T, s *Server, h http.Handler, fake *fakeAuthentik) {
			fake.set(func(f *fakeAuthentik) { f.user(4)["is_active"] = false })
			mustPass(t, s, "ok")
		}},
		{"in another agency in the directory", func(t *testing.T, s *Server, h http.Handler, fake *fakeAuthentik) {
			fake.set(func(f *fakeAuthentik) {
				f.user(4)["attributes"] = akUserRec(4, "lee", pEMS, true)["attributes"]
			})
			mustPass(t, s, "ok")
		}},
		{"agency unlinked", func(t *testing.T, s *Server, h http.Handler, fake *fakeAuthentik) {
			s.mu.Lock()
			s.agencies["a1"].ExternalSource = ""
			s.mu.Unlock()
			s.endLostSSODispatch("test")
		}},
		{"sync turned off", func(t *testing.T, s *Server, h http.Handler, fake *fakeAuthentik) {
			s.configFile = t.TempDir() + "/config.json"
			mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"enabled":false}`), 200, "off")
		}},
		{"account disabled here", func(t *testing.T, s *Server, h http.Handler, fake *fakeAuthentik) {
			mustCode(t, doReq(h, "POST", "/api/users/lee/disable?agency=a1", "a1admin", `{"reason":"x"}`), 200, "disable")
		}},
		{"account deleted", func(t *testing.T, s *Server, h http.Handler, fake *fakeAuthentik) {
			if _, err := s.removeUserChecked("a1", "lee", func(*UserAccount) error { return nil }, "test"); err != nil {
				t.Fatal(err)
			}
			if s.webAdmins[key] != nil {
				t.Fatal("the login outlived the account")
			}
		}},
		{"external ID changed", func(t *testing.T, s *Server, h http.Handler, fake *fakeAuthentik) {
			if err := s.SetUserExternalID("a1", "lee", "sso", "x", "root"); err != nil {
				t.Fatal(err)
			}
			if s.users[key].SSODispatch != nil {
				t.Fatal("the mark outlived the link it is bound to")
			}
		}},
		{"mark gone from the account", func(t *testing.T, s *Server, h http.Handler, fake *fakeAuthentik) {
			s.mu.Lock()
			s.users[key].SSODispatch = nil // sessionFor alone
			s.mu.Unlock()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, h, fake, _, idp := dispatchServer(t)
			mustCode(t, mark(h, "a1admin", "a1", "lee", true), 200, "mark")
			sess, tok, msg := portalSignIn(t, s, idp, 4, "lee")
			wantDispatch(t, "signed in", sess, msg, "a1")
			mustPass(t, s, "ok")
			fake.set(func(f *fakeAuthentik) { f.failPage = 2 })
			mustPass(t, s, "failed")
			fake.set(func(f *fakeAuthentik) { f.failPage = 0 })
			if s.sessionFor(tok) == nil {
				t.Fatal("a pass with nothing changed, or a failed one, ended the session")
			}
			c.do(t, s, h, fake)
			if s.sessionFor(tok) != nil {
				t.Fatal("the session goes on")
			}
			sess, _, _ = portalSignIn(t, s, idp, 4, "lee")
			if sess != nil {
				t.Fatalf("signed in again: %+v", sess)
			}
		})
	}
}

// A rename keeps the mark and the session; a move to another agency ends both.
func TestSSODispatchRenameAndMove(t *testing.T) {
	s, h, fake, _, idp := dispatchServer(t)
	mustCode(t, mark(h, "a1admin", "a1", "lee", true), 200, "mark")
	_, tok, _ := portalSignIn(t, s, idp, 4, "lee")
	fake.set(func(f *fakeAuthentik) { f.user(4)["username"] = "leela" })
	mustPass(t, s, "ok")
	if s.users[userKey("a1", "leela")] == nil || s.sessionFor(tok) == nil {
		t.Fatal("the rename ended the session")
	}
	sess, tok, msg := portalSignIn(t, s, idp, 4, "leela")
	wantDispatch(t, "renamed", sess, msg, "a1")

	fake.set(func(f *fakeAuthentik) { f.user(4)["attributes"] = akUserRec(4, "leela", pEMS, true)["attributes"] })
	mustPass(t, s, "ok")
	if s.sessionFor(tok) != nil {
		t.Fatal("still a dispatcher of the agency they left")
	}
	mustCode(t, doReq(h, "POST", "/api/directory-sync/moves/"+akUUID(4)+"/approve", "super", `{}`), 200, "approve the move")
	mustPass(t, s, "ok")
	u := s.users[userKey("a2", "leela")]
	if u == nil || u.SSODispatch != nil {
		t.Fatalf("after the move: %+v", u)
	}
	sess, _, msg = portalSignIn(t, s, idp, 4, "leela")
	wantNoRole(t, s, "after the move", sess, "leela", msg)
}

func TestSSODispatchNotExportedOrImported(t *testing.T) {
	s, h, _, _, idp := dispatchServer(t)
	mustCode(t, mark(h, "super", "a1", "lee", true), 200, "mark")
	portalSignIn(t, s, idp, 4, "lee")
	p, err := s.buildExport("", false, "test")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(p)
	if !strings.Contains(string(b), `"username":"lee"`) || strings.Contains(string(b), "sso_dispatch") || strings.Contains(string(b), roleSourceChosen) {
		t.Fatal("exported")
	}
	u := *s.users[userKey("a1", "pat")]
	u.Password = nil
	u.PasswordHash = strings.Repeat("ab", 32)
	u.SSODispatch = &ssoDispatch{Agency: "a1", Ext: u.ExternalID, By: "x"}
	if cp, err := checkImportUser(&u); err != nil || cp.SSODispatch != nil {
		t.Fatalf("imported: %v", err)
	}
}

// Someone the identity provider signs in and MeshRelay gives no role: the
// same answer for all, no session, and nothing to read afterwards.
func TestSSONoRoleSeesNothing(t *testing.T) {
	s, h, _, _, idp := dispatchServer(t)
	s.config.SelfEnroll = false
	answers := map[string]bool{}
	for _, c := range []struct {
		sub, name string
		groups    []string
	}{
		{akUID(4), "lee", []string{"tak_FIRE"}},             // synced here
		{"unknown-subject", "zed", nil},                     // never read by the sync
		{akUID(3), "kim", nil},                              // of an agency that waits
		{"other", "yan", []string{"meshrelay-nope-admins"}}, // an agency that does not exist
	} {
		idp.sub, idp.username = c.sub, c.name
		rec := ssoLogin(t, s, idp, c.groups...)
		if rec.Code != http.StatusFound || sessionCookie(rec) != "" {
			t.Fatalf("%s: %d %v", c.name, rec.Code, rec.Result().Cookies())
		}
		cleared := false
		for _, k := range rec.Result().Cookies() {
			cleared = cleared || (k.Name == "session" && k.MaxAge < 0)
		}
		if !cleared {
			t.Fatalf("%s: a session of someone else stays in this browser", c.name)
		}
		if b := rec.Body.String(); strings.Contains(b, "a1") || strings.Contains(b, "a2") {
			t.Fatalf("%s: body %s", c.name, b)
		}
		answers[rec.Header().Get("Location")] = true
	}
	if len(answers) != 1 {
		t.Fatalf("different answers: %v", answers)
	}
	for loc := range answers {
		u, _ := url.Parse(loc)
		if u.Path != "/login.html" || u.Query().Get("no_role") != "1" || u.Query().Get("enroll") != "" || u.Query().Get("sso_error") != oidcNoRoleText {
			t.Fatalf("location %s", loc)
		}
	}
	s.config.SelfEnroll = true
	idp.sub, idp.username = akUID(4), "lee"
	if loc := ssoLogin(t, s, idp).Header().Get("Location"); !strings.Contains(loc, "&enroll=1") {
		t.Fatalf("no link to the phone setup: %s", loc)
	}
	s.config.SelfEnroll = false

	// Every route without a session: no data, no agency.
	n := 0
	s.webRouter().Walk(func(rt *mux.Route, _ *mux.Router, _ []*mux.Route) error {
		tmpl, err := rt.GetPathTemplate()
		if err != nil || !(strings.HasPrefix(tmpl, "/api/") || strings.HasPrefix(tmpl, "/ws")) {
			return nil
		}
		methods, _ := rt.GetMethods()
		if len(methods) == 0 {
			methods = []string{"GET"}
		}
		p := strings.NewReplacer("{username}", "lee", "{id}", "a1").Replace(tmpl)
		if strings.Contains(p, "{") {
			p = p[:strings.Index(p, "{")] + "x"
		}
		for _, m := range methods {
			rec := doReq(h, m, p, "", "")
			n++
			if b := rec.Body.String(); strings.Contains(b, `"a1"`) || strings.Contains(b, `"a2"`) || strings.Contains(b, s.agencies["a1"].Name) {
				t.Errorf("%s %s without a session: %d %.200s", m, p, rec.Code, b)
			}
			if rec.Code == 200 {
				t.Logf("open without a session: %s %s: %.120s", m, p, rec.Body)
			}
		}
		return nil
	})
	if n < 100 {
		t.Fatalf("only %d routes walked", n)
	}
}
