// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func switchTo(h http.Handler, tok, agency string) (*httptest.ResponseRecorder, string) {
	b, _ := json.Marshal(map[string]string{"agency": agency})
	rec := doReq(h, "POST", "/api/session/agency", tok, string(b))
	return rec, sessionCookie(rec)
}

// mustSwitch: the new session, which works in agency; the old one is gone.
func mustSwitch(t *testing.T, s *Server, h http.Handler, tok, agency string) string {
	t.Helper()
	rec, next := switchTo(h, tok, agency)
	if rec.Code != 200 || next == "" || next == tok {
		t.Fatalf("switch to %s: %d %s", agency, rec.Code, rec.Body)
	}
	wantAdminOf(t, "switched", s.sessionFor(next), "", agency)
	if s.sessionFor(tok) != nil {
		t.Fatal("the old session outlived the switch")
	}
	return next
}

// sessionAgencies: what /api/session offers, comma-separated IDs.
func sessionAgencies(t *testing.T, h http.Handler, tok string) string {
	t.Helper()
	var out struct {
		Agencies []struct{ ID, Name string }
	}
	if err := json.Unmarshal(doReq(h, "GET", "/api/session", tok, "").Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, a := range out.Agencies {
		ids = append(ids, a.ID)
	}
	return strings.Join(ids, ",")
}

func TestAgencySwitch(t *testing.T) {
	s, h, _, _, idp := portalServer(t)
	sess, tok, msg := portalSignIn(t, s, idp, 2, "sam", gFire, gEMS)
	wantAdminOf(t, "start", sess, msg, "a2")
	if got := sessionAgencies(t, h, tok); got != "a1,a2" && got != "a2,a1" {
		t.Fatalf("offered: %q", got)
	}
	created := s.webSessions[tok].createdAt.Add(-time.Hour)
	s.webSessions[tok].createdAt = created

	rec, next := switchTo(h, tok, "a1")
	if rec.Code != 200 {
		t.Fatalf("switch: %d %s", rec.Code, rec.Body)
	}
	c := rec.Result().Cookies()[0]
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
		t.Fatalf("cookie: %+v", c)
	}
	if s.sessionFor(tok) != nil || doReq(h, "GET", "/api/users", tok, "").Code != 401 {
		t.Fatal("the old session still works")
	}
	if n := s.sessionFor(next); n == nil || n.AgencyID != "a1" || !n.createdAt.Equal(created) {
		t.Fatalf("new session %+v: want a1 with the old session's lifetime", n)
	}
	if a := s.webAdmins[userKey("a1", "sam")]; a.PhoneAccount != userKey("a2", "sam") || a.RoleSource != roleSourcePortal {
		t.Fatalf("login in a1: %+v", a)
	}
	// Everything answers for a1 only, whatever agency is asked for.
	for _, p := range []string{"/api/users", "/api/users?agency=a2", "/api/agencies", "/api/logs", "/api/activity", "/api/clients",
		"/api/channels", "/api/recordings?agency=a2", "/api/setup-invites?agency=a2", "/api/guest-invites", "/api/handsets?agency=a2"} {
		if b := doReq(h, "GET", p, next, "").Body.String(); strings.Contains(b, `"a2"`) {
			t.Errorf("%s in a1 names a2: %.400s", p, b)
		}
	}
	// Recorded for super admins only.
	if d := activityDetails(s, "agency_switch"); len(d) != 1 || d[0] != "Agency switched from a2 to a1" {
		t.Fatalf("activity: %q", d)
	}
	for _, e := range s.activityLog.GetRecent(100) {
		if e.Type == "agency_switch" && e.AgencyID != "" {
			t.Fatalf("entry of agency %q", e.AgencyID)
		}
	}
	// The same agency again changes nothing.
	if rec, n := switchTo(h, next, "a1"); rec.Code != 200 || n != "" || s.sessionFor(next) == nil {
		t.Fatalf("same agency: %d %q", rec.Code, n)
	}
	back := mustSwitch(t, s, h, next, "a2")

	// A sign-in in another browser does not end this one's switched session.
	other := mustSwitch(t, s, h, back, "a1")
	_, second, _ := portalSignIn(t, s, idp, 2, "sam", gFire, gEMS)
	if s.sessionFor(other) == nil || s.sessionFor(second).AgencyID != "a2" {
		t.Fatal("one browser's sign-in ended the other's session")
	}
	// Users page: every agency for a super admin, one's own for the others.
	if r := ssoUsersRow(t, h, "super", "a2", "sam"); r["sso_agency"] != "a2" || r["sso_role_others"] != "a1" {
		t.Fatalf("super admin: %v", r)
	}
	if r := ssoUsersRow(t, h, second, "a2", "sam"); r["sso_agency"] != "a2" || r["sso_role_others"] != nil {
		t.Fatalf("agency admin: %v", r)
	}
	// Only a login in a1 left: the admins of a2 are told nothing of it.
	portalSignIn(t, s, idp, 2, "sam", gFire)
	local := &WebAdmin{Username: "boss", AgencyID: "a2", Role: "agency_admin", PasswordHash: "x"}
	s.webAdmins[userKey("a2", "boss")] = local
	boss := s.createWebSession(userKey("a2", "boss"), local)
	if r := ssoUsersRow(t, h, boss, "a2", "sam"); r == nil || (r["sso_role"] != nil || r["sso_agency"] != nil) {
		t.Fatalf("a2 learns of a1: %v", r)
	}
	if s.sessionFor(second) != nil {
		t.Fatal("a session in an agency the person lost at sign-in")
	}
}

func TestAgencySwitchRefusals(t *testing.T) {
	s, h, _, clk, idp := portalServer(t)
	_, pat, _ := portalSignIn(t, s, idp, 1, "pat", gFire)
	if got := sessionAgencies(t, h, pat); got != "" {
		t.Fatalf("one agency, offered %q", got)
	}
	_, tok, _ := portalSignIn(t, s, idp, 2, "sam", gFire, gEMS)
	refused := func(what, tok, agency string, code int) {
		t.Helper()
		before := s.sessionFor(tok)
		rec, next := switchTo(h, tok, agency)
		if rec.Code != code || next != "" {
			t.Fatalf("%s: %d %s, want %d", what, rec.Code, rec.Body, code)
		}
		if after := s.sessionFor(tok); before != nil && (after == nil || after.AgencyID != before.AgencyID) {
			t.Fatalf("%s: the session changed: %+v", what, after)
		}
	}
	refused("not on the list", pat, "a2", 403)
	refused("password agency admin", "a1admin", "a2", 403)
	refused("password agency admin, own", "a1admin", "a1", 403)
	refused("super admin", "super", "a1", 403)
	refused("no session", "", "a1", 401)
	refused("unknown session", "nope", "a1", 401)
	for _, a := range []string{"nope", "default", "A1", " a1", "a1:sam", "a1\x00", "../a1", strings.Repeat("x", 3000), pFire} {
		refused("agency "+a[:min(len(a), 20)], tok, a, 403)
	}
	for _, b := range []string{"", "{}", "null", "[]", `{"agency":""}`, `{"agency":1}`, `{"agency":["a1"]}`, `{"agency":"a1","username":"pat"}`,
		`{"agency":"a1","role":"super_admin"}`, `{"agency":"` + strings.Repeat("x", 9000) + `"}`} {
		if rec := doReq(h, "POST", "/api/session/agency", tok, b); rec.Code != 400 {
			t.Fatalf("body %.40q: %d", b, rec.Code)
		}
	}
	for _, m := range []string{"GET", "PUT", "DELETE", "PATCH", "HEAD"} {
		rec := doReq(h, m, "/api/session/agency?agency=a1", tok, `{"agency":"a1"}`)
		if rec.Code < 400 || sessionCookie(rec) != "" {
			t.Fatalf("%s: %d", m, rec.Code)
		}
	}
	// Cross-site: refused by the CSRF guard.
	for k, v := range map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example.org", "Content-Type": "text/plain"} {
		req := httptest.NewRequest("POST", "/api/session/agency", strings.NewReader(`{"agency":"a1"}`))
		req.AddCookie(&http.Cookie{Name: "session", Value: tok})
		req.Header.Set(k, v)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 403 && rec.Code != 415 {
			t.Fatalf("%s %s: %d", k, v, rec.Code)
		}
	}
	wantAdminOf(t, "still", s.sessionFor(tok), "", "a2")

	// A reading that is too old, an agency no longer the directory's, the
	// switch off (without the clean-up having run).
	clk.add(16 * time.Minute)
	refused("old reading", tok, "a1", 403)
	if got := sessionAgencies(t, h, tok); got != "" {
		t.Fatalf("offered with an old reading: %q", got)
	}
	mustPass(t, s, "ok")
	src := s.agencies["a1"].ExternalSource
	s.agencies["a1"].ExternalSource = ""
	refused("unlinked", tok, "a1", 403)
	s.agencies["a1"].ExternalSource = src
	s.config.DirectorySync.PortalAdmins = false
	refused("switch off", tok, "a1", 403)
	s.config.DirectorySync.PortalAdmins = true

	// A password login at the target is not taken over.
	s.webAdmins[userKey("a1", "sam")] = &WebAdmin{Username: "sam", AgencyID: "a1", Role: "agency_admin", PasswordHash: "x"}
	refused("password login there", tok, "a1", 409)
	// Another person's single sign-on login there: replaced, its session ends.
	theirs := &WebAdmin{Username: "sam", AgencyID: "a1", Role: "agency_admin", SSO: true, Subject: "someone else", PasswordHash: "sso:y"}
	s.webAdmins[userKey("a1", "sam")] = theirs
	theirTok := s.createWebSession(userKey("a1", "sam"), theirs)
	tok = mustSwitch(t, s, h, tok, "a1")
	if s.sessionFor(theirTok) != nil || s.webAdmins[userKey("a1", "sam")].Subject != akUID(2) {
		t.Fatal("another person's session lives on in the login")
	}

	// A login that cannot be saved: nothing changes.
	tok = mustSwitch(t, s, h, tok, "a2")
	delete(s.webAdmins, userKey("a1", "sam"))
	file := s.config.WebAdminsFile
	s.config.WebAdminsFile = t.TempDir() + "/none/web_admins.json"
	refused("not saved", tok, "a1", 500)
	if s.webAdmins[userKey("a1", "sam")] != nil {
		t.Fatal("a login was left behind")
	}
	s.config.WebAdminsFile = file

	// Deleted meanwhile.
	delete(s.agencies, "a1")
	refused("deleted", tok, "a1", 403)
}

// The sync takes a lost agency off the list; losing the one worked in ends
// the session.
func TestAgencySwitchRoleLoss(t *testing.T) {
	s, h, fake, _, idp := portalServer(t)
	_, tok, _ := portalSignIn(t, s, idp, 2, "sam", gFire, gEMS)
	setGroups := func(g ...map[string]interface{}) {
		fake.set(func(f *fakeAuthentik) { f.user(2)["groups_obj"] = g })
		mustPass(t, s, "ok")
	}
	setGroups(akGroup(gEMS, pEMS))
	if s.sessionFor(tok) == nil {
		t.Fatal("losing another agency ended the session")
	}
	if got := sessionAgencies(t, h, tok); got != "" {
		t.Fatalf("still offered: %q", got)
	}
	if rec, _ := switchTo(h, tok, "a1"); rec.Code != 403 {
		t.Fatalf("switch to a lost agency: %d", rec.Code)
	}
	setGroups(akGroup(gEMS, pEMS), akGroup(gFire, pFire))
	_, tok, _ = portalSignIn(t, s, idp, 2, "sam", gFire, gEMS)
	tok = mustSwitch(t, s, h, tok, "a1")
	setGroups(akGroup(gEMS, pEMS))
	if s.sessionFor(tok) != nil {
		t.Fatal("the session outlived the role in its agency")
	}
	if a := s.webAdmins[userKey("a2", "sam")]; a == nil || len(a.Agencies) != 1 {
		t.Fatalf("the other login: %+v", a)
	}
}

// Explicit groups: every -admins group counts, together with TAK Portal's;
// a super admin and a dispatcher have no list.
func TestAgencySwitchExplicitGroups(t *testing.T) {
	s, h, _, _, idp := portalServer(t)
	idp.sub, idp.username = "someone", "ann"
	tok := sessionCookie(ssoLogin(t, s, idp, "MeshRelay-a2-admins", "meshrelay-a1-admins", "meshrelay-gone-admins", "meshrelay-default-dispatch"))
	wantAdminOf(t, "ann", s.sessionFor(tok), "", "a2")
	if got := sessionAgencies(t, h, tok); len(got) != 5 || !strings.Contains(got, "a1") {
		t.Fatalf("offered: %q", got)
	}
	// A pass, or the TAK Portal switch going off, does not touch them.
	mustPass(t, s, "ok")
	s.config.DirectorySync.PortalAdmins = false
	s.endLostPortalRoles("off")
	tok = mustSwitch(t, s, h, tok, "a1")
	s.config.DirectorySync.PortalAdmins = true

	_, pat, _ := portalSignIn(t, s, idp, 1, "pat", gFire, "meshrelay-a2-admins")
	wantAdminOf(t, "explicit first", s.sessionFor(pat), "", "a2")
	pat = mustSwitch(t, s, h, pat, "a1")
	if a := s.webAdmins[userKey("a1", "pat")]; a.RoleSource != roleSourcePortal {
		t.Fatalf("source: %+v", a)
	}
	for _, g := range []string{"meshrelay-super-admins", "meshrelay-a1-dispatch"} {
		idp.sub, idp.username = "someone", "ann"
		k := sessionCookie(ssoLogin(t, s, idp, g, "meshrelay-a2-dispatch"))
		if got := sessionAgencies(t, h, k); got != "" {
			t.Fatalf("%s: offered %q", g, got)
		}
	}
	if s.sessionFor(tok) != nil {
		t.Fatal("ann's agency admin session outlived the sign-in without the role")
	}
}

// A disable in any of the person's agencies ends and refuses all of it.
func TestAgencySwitchDisabled(t *testing.T) {
	s, h, _, _, idp := portalServer(t)
	_, tok, _ := portalSignIn(t, s, idp, 2, "sam", gFire, gEMS)
	tok = mustSwitch(t, s, h, tok, "a1")
	mustCode(t, doReq(h, "POST", "/api/users/sam/disable?agency=a2", "super", `{"reason":"x"}`), 200, "disable")
	if s.sessionFor(tok) != nil {
		t.Fatal("session in a1 outlived the disable in a2")
	}
	if rec, _ := switchTo(h, tok, "a2"); rec.Code != 401 {
		t.Fatalf("switch while disabled: %d", rec.Code)
	}
}

// A page of the old agency does not act on the new one.
func TestAgencyPageGuard(t *testing.T) {
	s, h, _, _, idp := portalServer(t)
	_, tok, _ := portalSignIn(t, s, idp, 2, "sam", gFire, gEMS)
	tok = mustSwitch(t, s, h, tok, "a1")
	do := func(method, path, page, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.AddCookie(&http.Cookie{Name: "session", Value: tok})
		if page != "" {
			req.Header.Set(agencyHeader, page)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, c := range []struct {
		method, path, page string
		refused            bool
	}{
		{"GET", "/api/users", "a2", true},
		{"GET", "/api/users", "a1", false},
		{"GET", "/api/users", "", false},
		{"POST", "/api/users/pat/disable", "a2", true},
		{"POST", "/api/users/pat/disable", "", true},
		{"POST", "/api/session/agency", "a2", true},
		{"GET", "/ws?session_agency=a2", "", true},
		{"GET", "/ws/dispatch?session_agency=a2", "", true},
	} {
		rec := do(c.method, c.path, c.page, tok)
		if got := rec.Code == 409 && strings.Contains(rec.Body.String(), "agency_changed"); got != c.refused {
			t.Errorf("%s %s from a page of %q: %d %s", c.method, c.path, c.page, rec.Code, rec.Body)
		}
	}
	if u := s.users[userKey("a1", "pat")]; u == nil || u.Disabled != nil {
		t.Fatal("a refused request changed an account")
	}
	// One agency, no header (a script, an older page): as before.
	if rec := do("POST", "/api/users/nobody/disable", "", "a1admin"); rec.Code == 409 {
		t.Fatalf("password agency admin: %d %s", rec.Code, rec.Body)
	}
	if rec := do("POST", "/api/logout", "a2", tok); rec.Code != 200 || s.sessionFor(tok) != nil {
		t.Fatalf("sign out from an old page: %d", rec.Code)
	}
}

// Every open socket of the session closes at the switch, not at its next
// check.
func TestAgencySwitchClosesSockets(t *testing.T) {
	s, h, _, _, idp := portalServer(t)
	srv := httptest.NewServer(h)
	defer srv.Close()
	_, tok, _ := portalSignIn(t, s, idp, 2, "sam", gFire, gEMS)
	dial := func(path string) *websocket.Conn {
		t.Helper()
		c, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+path, http.Header{"Cookie": {"session=" + tok}, "Origin": {srv.URL}})
		if err != nil {
			t.Fatalf("%s: %v %v", path, err, resp)
		}
		return c
	}
	dash, console := dial("/ws?session_agency=a2"), dial("/ws/dispatch?session_agency=a2")
	defer dash.Close()
	defer console.Close()
	tok = mustSwitch(t, s, h, tok, "a1")
	for name, c := range map[string]*websocket.Conn{"dashboard": dash, "console": console} {
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		last := ""
		for {
			kind, b, err := c.ReadMessage()
			if err != nil {
				if strings.Contains(err.Error(), "timeout") {
					t.Fatalf("%s still open", name)
				}
				break
			}
			if kind == websocket.TextMessage {
				last = string(b)
			}
		}
		if name == "console" && !strings.Contains(last, `"switched"`) {
			t.Fatalf("console's last message: %s", last)
		}
	}
}

// The body cam relay closes the same way (its own check is far off here).
func TestAgencySwitchClosesBodycam(t *testing.T) {
	r := newBrRig(t, true)
	bodycamRecheck = time.Hour
	ended := make(chan struct{})
	r.s.webSessions["tok-d1"].ended = ended
	c, code := r.dial(t, "tok-d1", "?unit=alice")
	if code != 101 {
		t.Fatalf("dial: %d", code)
	}
	brStart(t, c)
	close(ended)
	if e := brError(t, c); e != bcErrAccess {
		t.Fatalf("error %q", e)
	}
}

// The person's account may move to an agency where they have a single
// sign-on login; someone else's login there still keeps it out.
func TestAgencySwitchAccountMoves(t *testing.T) {
	s, h, _, _, idp := portalServer(t)
	_, tok, _ := portalSignIn(t, s, idp, 2, "sam", gFire, gEMS)
	mustSwitch(t, s, h, tok, "a1")
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accountNameTakenLocked("a1", "sam", userKey("a2", "sam")) {
		t.Fatal("the person's own login keeps their account out")
	}
	if !s.accountNameTakenLocked("a1", "sam", userKey("a1", "pat")) || !s.accountNameTakenLocked("a1", "sam", "") {
		t.Fatal("another account may take the name")
	}
}

// Two switches with one cookie: one session comes out of it.
func TestAgencySwitchTwiceAtOnce(t *testing.T) {
	s, h, _, _, idp := portalServer(t)
	_, tok, _ := portalSignIn(t, s, idp, 2, "sam", gFire, gEMS)
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, next := switchTo(h, tok, "a1"); next != "" {
				mu.Lock()
				won++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if won != 1 {
		t.Fatalf("%d sessions from one", won)
	}
}

// An agency made later under a deleted one's ID is not the person's.
func TestAgencySwitchDeletedAgency(t *testing.T) {
	s, h, _, _, idp := portalServer(t)
	idp.sub, idp.username = "someone", "ann"
	s.agencies["a9"] = &Agency{ID: "a9", Name: "Nine"}
	tok := sessionCookie(ssoLogin(t, s, idp, "meshrelay-a1-admins", "meshrelay-a9-admins"))
	mustCode(t, doReq(h, "DELETE", "/api/agencies/a9", "super", ""), 200, "delete")
	s.agencies["a9"] = &Agency{ID: "a9", Name: "Another"}
	if rec, _ := switchTo(h, tok, "a9"); rec.Code != 403 || sessionAgencies(t, h, tok) != "" {
		t.Fatalf("switch to the new a9: %d", rec.Code)
	}
}
