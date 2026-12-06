// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// --- helpers ------------------------------------------------------------------------

// enrollTestServer: a web test server with single sign-on (the fake
// provider), self-service enrolment on, and phone account fire/jdoe linked
// to the provider's subject "uuid-1".
func enrollTestServer(t *testing.T) (*Server, *fakeIdP, http.Handler) {
	t.Helper()
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	s.oidc = f.provider()
	s.config.SelfEnroll = true
	s.config.PTTPort = 5000
	s.users[userKey("fire", "jdoe")] = &UserAccount{Username: "jdoe", AgencyID: "fire", Role: "user",
		Password: tv("jdoe", "pw"), ExternalSource: "sso", ExternalID: "uuid-1"}
	return s, f, s.webHandler()
}

func cookieNamed(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// startPost is the landing page's sign-in button: a form POST from the
// page itself (hdr adds or overrides headers).
func startPost(h http.Handler, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/enroll/start", strings.NewReader(""))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Origin", "http://example.com") // httptest's own host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// enrollStart presses the landing page's button (POST /enroll/start) and
// returns the state, nonce and the browser's enrolment state cookie.
func enrollStart(t *testing.T, h http.Handler) (state, nonce string, c *http.Cookie) {
	t.Helper()
	rec := startPost(h, nil)
	if rec.Code != http.StatusFound {
		t.Fatalf("/enroll/start = %d %s", rec.Code, rec.Body)
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	q := loc.Query()
	c = cookieNamed(rec, "oidc_enroll_state")
	if c == nil || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/api/oidc/" {
		t.Fatalf("enrolment state cookie %+v", c)
	}
	if cookieNamed(rec, "oidc_state") != nil {
		t.Fatal("an enrolment sign-in set the dashboard's state cookie")
	}
	return q.Get("state"), q.Get("nonce"), c
}

// callback sends the provider's redirect back with the given cookies.
func callback(h http.Handler, state string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/api/oidc/callback?code=good-code&state="+url.QueryEscape(state), nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// enrollSignIn runs a whole enrolment sign-in with the provider's standard
// claims (sub uuid-1, preferred_username jdoe), changed by mod.
func enrollSignIn(t *testing.T, f *fakeIdP, h http.Handler, mod func(map[string]interface{})) *httptest.ResponseRecorder {
	t.Helper()
	state, nonce, c := enrollStart(t, h)
	f.claims = f.baseClaims(nonce)
	if mod != nil {
		mod(f.claims)
	}
	return callback(h, state, c)
}

func enrollCookieOf(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	c := cookieNamed(rec, selfEnrollCookie)
	if c == nil || c.MaxAge <= 0 {
		t.Fatalf("no enrolment session: %d %s", rec.Code, rec.Body)
	}
	if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Path != "/enroll" ||
		c.MaxAge > int(selfEnrollSessionTTL/time.Second) {
		t.Fatalf("enrolment cookie %+v", c)
	}
	return c
}

func get(h http.Handler, path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

var (
	reDataCode = regexp.MustCompile(`data-code="([0-9a-f]+)"`)
	reCSRF     = regexp.MustCompile(`data-csrf="([^"]+)"`)
	rePage     = regexp.MustCompile(`data-page="([a-z_]+)"`)
)

func pageKind(body string) string {
	if m := rePage.FindStringSubmatch(body); m != nil {
		return m[1]
	}
	return ""
}

// codePage loads /enroll/code and returns the code and the page's CSRF
// token. Without a code yet, it presses "Show my code" (the page's POST)
// and loads the page again.
func codePage(t *testing.T, h http.Handler, c *http.Cookie) (code, csrf string) {
	t.Helper()
	rec := get(h, "/enroll/code", c)
	body := rec.Body.String()
	if pageKind(body) == "ready" {
		cm := reCSRF.FindStringSubmatch(body)
		if cm == nil || !strings.Contains(body, `id="enroll-show"`) {
			t.Fatalf("the ready page has no Show my code button: %s", body)
		}
		if pr := enrollPost(h, "/enroll/code/new", c, cm[1], nil); pr.Code != 200 {
			t.Fatalf("Show my code = %d %s", pr.Code, pr.Body)
		}
		rec = get(h, "/enroll/code", c)
		body = rec.Body.String()
	}
	m := reDataCode.FindStringSubmatch(body)
	if rec.Code != 200 || m == nil {
		t.Fatalf("/enroll/code = %d %s", rec.Code, body)
	}
	cm := reCSRF.FindStringSubmatch(body)
	if cm == nil {
		t.Fatal("no CSRF token on the page")
	}
	return m[1], cm[1]
}

func enrollPost(h http.Handler, path string, c *http.Cookie, csrf string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	if csrf != "" {
		req.Header.Set(selfEnrollCSRFHeader, csrf)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if c != nil {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// --- tests ----------------------------------------------------------------------------

// The whole flow ends with a code that the phone sign-in accepts once, as
// it accepts the dashboard's QR code; and nothing on the dashboard changes.
func TestSelfEnrollHappyPathCodeWorksOnce(t *testing.T) {
	s, sink := newSecServer(t)
	f := newFakeIdP(t)
	s.oidc = f.provider()
	s.config.SelfEnroll = true
	s.config.PTTPort = 5000
	s.webSessions = map[string]*WebSession{}
	addUser(s, "a1", "unit1", "pw-unit1")
	s.users[userKey("a1", "unit1")].ExternalSource = "authentik"
	s.users[userKey("a1", "unit1")].ExternalID = "uuid-1"
	h := s.webHandler()

	if rec := get(h, "/enroll"); rec.Code != 200 || pageKind(rec.Body.String()) != "landing" ||
		!strings.Contains(rec.Body.String(), `<form method="post" action="/enroll/start"`) {
		t.Fatalf("landing = %d %s", rec.Code, rec.Body)
	}
	admins := len(s.webAdmins)
	rec := enrollSignIn(t, f, h, func(c map[string]interface{}) {
		c["groups"] = []string{"meshrelay-super-admins"} // groups give nothing here
	})
	if cookieNamed(rec, "session") != nil {
		t.Fatal("an enrolment sign-in set a dashboard session cookie")
	}
	if !strings.Contains(rec.Body.String(), "/enroll/code") {
		t.Fatalf("callback = %d %s", rec.Code, rec.Body)
	}
	ec := enrollCookieOf(t, rec)
	code, _ := codePage(t, h, ec)
	if len(s.webSessions) != 0 || len(s.webAdmins) != admins {
		t.Fatal("an enrolment sign-in created a dashboard session or login")
	}
	et := s.enrollmentTokens[code]
	if et == nil || et.Username != "unit1" || et.AgencyID != "a1" || !et.selfService ||
		time.Until(et.ExpiresAt) > enrollTokenLife || time.Until(et.ExpiresAt) < enrollTokenLife-time.Minute {
		t.Fatalf("token %+v", et)
	}
	// Loading the page again shows the same code; it does not issue another.
	if again, _ := codePage(t, h, ec); again != code {
		t.Fatal("reloading the page issued a new code")
	}

	phone := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 80), Port: 41000}}
	if phone.signIn("unit1", "a1", code) != 1 {
		t.Fatalf("the page's code did not sign in: %q", phone.msg)
	}
	other := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 81), Port: 41000}}
	if other.signIn("unit1", "a1", code) == 1 {
		t.Fatal("the page's code signed in a second phone")
	}
	if n := len(s.users[userKey("a1", "unit1")].Devices); n != 1 {
		t.Fatalf("%d device keys, want 1", n)
	}
	// The page now says the phone is set up.
	if rec := get(h, "/enroll/code", ec); pageKind(rec.Body.String()) != "used" {
		t.Fatalf("after use: %s", rec.Body)
	}
	// Activity log, for the account's agency, with the address.
	found := false
	for _, ev := range s.activityLog.GetRecentForAgency(50, "a1") {
		if ev.Type == "self_enroll" && strings.Contains(ev.Details, "Self-service enrolment code issued for unit1 [a1] from 192.0.2.1") {
			found = true
		}
	}
	if !found {
		t.Fatal("no activity log entry for the code")
	}
}

// Matching: the directory's subject lookup, then the external ID; never a
// name or an e-mail address (SE-1: matching by login name was removed), and
// whatever the reason nothing matched, the same "not set up" page (SE-6).
func TestSelfEnrollMatching(t *testing.T) {
	s, f, h := enrollTestServer(t)
	notSetUp := func(what string, mod func(map[string]interface{})) string {
		t.Helper()
		rec := enrollSignIn(t, f, h, mod)
		if pageKind(rec.Body.String()) != "not_set_up" || cookieNamed(rec, selfEnrollCookie) != nil {
			t.Fatalf("%s: %d %s", what, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	matched := func(what string, mod func(map[string]interface{})) (agency, name string) {
		t.Helper()
		rec := enrollSignIn(t, f, h, mod)
		ec := enrollCookieOf(t, rec)
		code, _ := codePage(t, h, ec)
		et := s.enrollmentTokens[code]
		return et.AgencyID, et.Username
	}
	sub := func(v string) func(map[string]interface{}) {
		return func(c map[string]interface{}) { c["sub"] = v }
	}

	// By subject (external ID of source "sso").
	if a, n := matched("sub", nil); a != "fire" || n != "jdoe" {
		t.Fatalf("sub match: %s/%s", a, n)
	}
	// Through the directory lookup, which wins.
	s.users[userKey("ems", "medic1")] = &UserAccount{Username: "medic1", AgencyID: "ems", Role: "user"}
	old := directorySubjectLookup
	directorySubjectLookup = func(_ *Server, sub string) (string, string, bool) {
		if sub == "dir-7" {
			return "ems", "medic1", true
		}
		return "", "", false
	}
	if a, n := matched("directory", sub("dir-7")); a != "ems" || n != "medic1" {
		t.Fatalf("directory match: %s/%s", a, n)
	}
	directorySubjectLookup = old

	// An unlinked person whose provider username is an account's login name
	// (even in the same letter case) is never matched by it.
	s.users[userKey("ems", "rsmith")] = &UserAccount{Username: "rsmith", AgencyID: "ems", Role: "user"}
	unknown := notSetUp("username", func(c map[string]interface{}) { c["sub"] = "uuid-2"; c["preferred_username"] = "rsmith" })
	// Never by e-mail.
	notSetUp("email", func(c map[string]interface{}) {
		c["sub"], c["preferred_username"], c["email"] = "uuid-4", "", "rsmith"
	})
	// A subject linked to an account that is gone: the same page as an
	// unknown person.
	directorySubjectLookup = func(_ *Server, sub string) (string, string, bool) { return "ems", "deleted", true }
	defer func() { directorySubjectLookup = old }()
	if body := notSetUp("linked to a deleted account", sub("uuid-5")); body != unknown {
		t.Fatal("the page for a link to a deleted account differs from the unknown-person page")
	}
	directorySubjectLookup = old
	// The unknown-person page names nobody.
	if strings.Contains(unknown, "rsmith") || strings.Contains(unknown, "ems") {
		t.Fatalf("the not-set-up page shows account data: %s", unknown)
	}
}

// Each refusal: its own page, no session, no code, and a log line.
func TestSelfEnrollRefusals(t *testing.T) {
	buf := captureLog(t) // safe while other goroutines log

	s, f, h := enrollTestServer(t)
	u := s.users[userKey("fire", "jdoe")]
	refused := func(kind string) {
		t.Helper()
		tokens := len(s.enrollmentTokens)
		rec := enrollSignIn(t, f, h, nil)
		if got := pageKind(rec.Body.String()); got != kind || rec.Code < 400 || cookieNamed(rec, selfEnrollCookie) != nil {
			t.Fatalf("want %s, got %s (%d) %s", kind, got, rec.Code, rec.Body)
		}
		if len(s.enrollmentTokens) != tokens {
			t.Fatalf("%s: a code was issued", kind)
		}
		if !strings.Contains(buf.String(), "("+kind+")") {
			t.Fatalf("%s: no log line: %s", kind, buf.String())
		}
	}

	u.Disabled = &AccountDisabled{At: "now", By: "chief"}
	refused("disabled")
	u.Disabled = nil

	exp := time.Now().Add(time.Hour)
	u.GuestExpiresAt = &exp
	refused("guest")
	// A guest whose inviter is disabled is disabled itself.
	s.users[userKey("fire", "host")] = &UserAccount{Username: "host", AgencyID: "fire", Role: "user", Disabled: &AccountDisabled{At: "now"}}
	u.InvitedBy = "host"
	refused("disabled")
	u.GuestExpiresAt, u.InvitedBy = nil, ""

	s.guestEvents["ev1"] = &GuestEvent{ID: "ev1", Username: "jdoe", AgencyID: "fire"}
	refused("guest")
	delete(s.guestEvents, "ev1")

	s.lmrBridges["b1"] = &LMRBridge{ID: "b1", Username: "jdoe", OwnerAgencyID: "fire"}
	refused("gateway")
	delete(s.lmrBridges, "b1")

	u.Role = "super_admin"
	refused("server_admin")
	u.Role = "user"

	s.agencies["fire"].NoSelfEnroll = true
	refused("agency_off")
	s.agencies["fire"].NoSelfEnroll = false

	// Server switch off: the landing page, the start and a sign-in already
	// under way are all refused.
	state, nonce, c := enrollStart(t, h)
	s.config.SelfEnroll = false
	for _, p := range []string{"/enroll", "/enroll/start"} {
		if rec := get(h, p); pageKind(rec.Body.String()) != "off" || rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s with the switch off: %d %s", p, rec.Code, rec.Body)
		}
	}
	f.claims = f.baseClaims(nonce)
	if rec := callback(h, state, c); pageKind(rec.Body.String()) != "off" || cookieNamed(rec, selfEnrollCookie) != nil {
		t.Fatalf("callback with the switch off: %s", rec.Body)
	}

	// No single sign-on: the page explains, and nothing starts.
	s.config.SelfEnroll = true
	s.oidc = nil
	for _, p := range []string{"/enroll", "/enroll/start"} {
		if rec := get(h, p); pageKind(rec.Body.String()) != "no_sso" {
			t.Fatalf("%s without SSO: %d %s", p, rec.Code, rec.Body)
		}
	}
}

// A session ends when its account is refused later (disabled, agency or
// server switched off), and after selfEnrollSessionTTL.
func TestSelfEnrollSessionRechecked(t *testing.T) {
	s, f, h := enrollTestServer(t)
	ec := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	_, csrf := codePage(t, h, ec)
	s.users[userKey("fire", "jdoe")].Disabled = &AccountDisabled{At: "now"}
	if rec := get(h, "/enroll/code", ec); pageKind(rec.Body.String()) != "disabled" {
		t.Fatalf("disabled after sign-in: %s", rec.Body)
	}
	if rec := enrollPost(h, "/enroll/code/new", ec, csrf, nil); rec.Code == 200 {
		t.Fatal("ended session got a new code")
	}
	s.users[userKey("fire", "jdoe")].Disabled = nil

	ec = enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	codePage(t, h, ec)
	s.selfEnroll.mu.Lock()
	for _, es := range s.selfEnroll.sessions {
		es.created = time.Now().Add(-selfEnrollSessionTTL - time.Second)
	}
	s.selfEnroll.mu.Unlock()
	if rec := get(h, "/enroll/code", ec); rec.Code != http.StatusFound || rec.Header().Get("Location") != "/enroll" {
		t.Fatalf("expired session: %d %s", rec.Code, rec.Header().Get("Location"))
	}
}

// An enrolment sign-in can never end as a dashboard session, and a dashboard
// sign-in never as an enrolment session, whatever the browser sends.
func TestSelfEnrollPurposeConfusion(t *testing.T) {
	s, f, h := enrollTestServer(t)
	sessions := len(s.webSessions)

	// Enrolment state presented in the dashboard's cookie.
	state, nonce, c := enrollStart(t, h)
	f.claims = f.baseClaims(nonce, "meshrelay-super-admins")
	rec := callback(h, state, &http.Cookie{Name: "oidc_state", Value: c.Value})
	if cookieNamed(rec, "session") != nil || cookieNamed(rec, selfEnrollCookie) != nil {
		t.Fatal("enrolment state in the dashboard cookie signed in")
	}
	// A query parameter cannot change the purpose either.
	req := httptest.NewRequest("GET", "/api/oidc/callback?code=good-code&purpose=dashboard&next=/&state="+url.QueryEscape(state), nil)
	req.AddCookie(c)
	out := httptest.NewRecorder()
	h.ServeHTTP(out, req)
	if cookieNamed(out, "session") != nil {
		t.Fatal("an enrolment sign-in gave a dashboard session")
	}
	if cookieNamed(out, selfEnrollCookie) == nil {
		t.Fatalf("the enrolment sign-in itself failed: %s", out.Body)
	}

	// Dashboard state presented in the enrolment cookie.
	lrec := doReq(h, "GET", "/api/oidc/login", "", "")
	loc, _ := url.Parse(lrec.Header().Get("Location"))
	dstate := loc.Query().Get("state")
	dcookie := cookieNamed(lrec, "oidc_state")
	if cookieNamed(lrec, "oidc_enroll_state") != nil {
		t.Fatal("a dashboard sign-in set the enrolment state cookie")
	}
	f.claims = f.baseClaims(loc.Query().Get("nonce"), "meshrelay-fire-admins")
	rec = callback(h, dstate, &http.Cookie{Name: "oidc_enroll_state", Value: dstate})
	if cookieNamed(rec, "session") != nil || cookieNamed(rec, selfEnrollCookie) != nil {
		t.Fatal("dashboard state in the enrolment cookie signed in")
	}
	// The dashboard sign-in with its own cookie (and a forged enrolment
	// cookie beside it) gives a dashboard session only.
	rec = callback(h, dstate, dcookie, &http.Cookie{Name: "oidc_enroll_state", Value: dstate})
	if cookieNamed(rec, "session") == nil || cookieNamed(rec, selfEnrollCookie) != nil {
		t.Fatalf("dashboard sign-in: %d %s", rec.Code, rec.Body)
	}
	s.selfEnroll.mu.Lock()
	n := len(s.selfEnroll.sessions)
	s.selfEnroll.mu.Unlock()
	if n != 1 { // the one enrolment sign-in above
		t.Fatalf("%d enrolment sessions", n)
	}
	if len(s.webSessions) != sessions+1 {
		t.Fatalf("dashboard sessions %d -> %d", sessions, len(s.webSessions))
	}
}

// The enrolment cookie opens nothing on the dashboard: every /api route,
// the sockets and the pages refuse it.
func TestSelfEnrollCookieRefusedOnEveryDashboardRoute(t *testing.T) {
	s, f, h := enrollTestServer(t)
	ec := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	public := map[string]bool{"/api/login": true, "/api/session": true, "/api/oidc/config": true,
		"/api/oidc/login": true, "/api/oidc/callback": true, "/api/managed/tak": true}
	vars := regexp.MustCompile(`\{[^}]+\}`)
	walkAPIRoutes(t, s, func(method, tmpl string) {
		if public[tmpl] {
			return
		}
		p := vars.ReplaceAllString(tmpl, "x")
		req := httptest.NewRequest(method, p, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(ec)
		// The same value as a dashboard cookie is no dashboard session either.
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with the enrolment cookie = %d", method, p, rec.Code)
		}
		req2 := httptest.NewRequest(method, p, strings.NewReader("{}"))
		req2.Header.Set("Content-Type", "application/json")
		req2.AddCookie(&http.Cookie{Name: "session", Value: ec.Value})
		rec2 := httptest.NewRecorder()
		h.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with the enrolment token as a dashboard cookie = %d", method, p, rec2.Code)
		}
	})
	if rec := get(h, "/api/session", ec); strings.Contains(rec.Body.String(), `"role"`) &&
		!strings.Contains(rec.Body.String(), `"role":""`) {
		t.Fatalf("/api/session with the enrolment cookie: %s", rec.Body)
	}
	for _, p := range []string{"/ws", "/ws/dispatch"} {
		rec := get(h, p, ec)
		if rec.Code != http.StatusUnauthorized && !(rec.Code == http.StatusFound && strings.HasPrefix(rec.Header().Get("Location"), "/login.html")) {
			t.Errorf("%s = %d", p, rec.Code)
		}
	}
	for _, p := range []string{"/", "/index.html", "/app.js"} {
		if rec := get(h, p, ec); rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), "/login.html") {
			t.Errorf("%s = %d %s", p, rec.Code, rec.Header().Get("Location"))
		}
	}
}

// At most selfEnrollPerHour codes per hour and selfEnrollPerDay per day;
// each new code ends the previous unused one from the page, but not a QR
// code shown on the dashboard, nor the account's enrolled phones.
func TestSelfEnrollLimitsAndReplacement(t *testing.T) {
	s, f, h := enrollTestServer(t)
	key := userKey("fire", "jdoe")
	s.users[key].Devices = []*DeviceKey{{ID: "phone-1"}}
	s.mu.Lock()
	dash := s.GenerateEnrollmentToken("jdoe", "fire")
	s.mu.Unlock()

	ec := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	first, csrf := codePage(t, h, ec)
	if first == dash {
		t.Fatal("the page showed the dashboard's code")
	}
	if rec := enrollPost(h, "/enroll/code/new", ec, csrf, nil); rec.Code != 200 {
		t.Fatalf("second code: %d %s", rec.Code, rec.Body)
	}
	second, _ := codePage(t, h, ec)
	if second == first || s.enrollmentTokens[first] != nil {
		t.Fatal("the previous code was not ended")
	}
	if s.enrollmentTokens[dash] == nil || len(s.users[key].Devices) != 1 {
		t.Fatal("a new code touched the dashboard's QR code or the enrolled phones")
	}
	s.mu.Lock()
	if again := s.GenerateEnrollmentToken("jdoe", "fire"); again != dash {
		t.Fatal("the dashboard now hands out the page's code")
	}
	s.mu.Unlock()
	// A new sign-in (another browser) counts against the same account.
	ec2 := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	third, csrf2 := codePage(t, h, ec2)
	if s.enrollmentTokens[second] != nil || s.enrollmentTokens[third] == nil {
		t.Fatal("the code from the other browser was not ended")
	}
	if rec := get(h, "/enroll/code", ec); pageKind(rec.Body.String()) != "expired" {
		t.Fatalf("the first browser's page: %s", rec.Body)
	}
	// Fourth within the hour: refused.
	rec := enrollPost(h, "/enroll/code/new", ec2, csrf2, nil)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "Try again in") {
		t.Fatalf("fourth code in an hour: %d %s", rec.Code, rec.Body)
	}
	if s.enrollmentTokens[third] == nil {
		t.Fatal("a refused request ended the live code")
	}
	// A new sign-in does not reset the count either.
	ec3 := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	if rec := get(h, "/enroll/code", ec3); rec.Code != http.StatusTooManyRequests || pageKind(rec.Body.String()) != "limit" {
		t.Fatalf("limit after a new sign-in: %d %s", rec.Code, rec.Body)
	}

	// The daily limit: nine codes earlier today, none in the last hour.
	s.selfEnroll.mu.Lock()
	var day []time.Time
	for i := 9; i >= 1; i-- {
		day = append(day, time.Now().Add(-time.Duration(i)*2*time.Hour))
	}
	s.selfEnroll.issued[key] = day
	s.selfEnroll.mu.Unlock()
	if rec := enrollPost(h, "/enroll/code/new", ec2, csrf2, nil); rec.Code != 200 {
		t.Fatalf("tenth code today: %d %s", rec.Code, rec.Body)
	}
	if rec := enrollPost(h, "/enroll/code/new", ec2, csrf2, nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("eleventh code today: %d %s", rec.Code, rec.Body)
	}
}

// Starting sign-ins is limited per address.
func TestSelfEnrollStartLimitedPerAddress(t *testing.T) {
	_, _, h := enrollTestServer(t)
	for i := 0; i < selfEnrollStartsPerAddr; i++ {
		if rec := startPost(h, nil); rec.Code != http.StatusFound {
			t.Fatalf("start %d = %d", i, rec.Code)
		}
	}
	if rec := startPost(h, nil); rec.Code != http.StatusTooManyRequests || pageKind(rec.Body.String()) != "too_many_starts" {
		t.Fatalf("start over the limit = %d %s", rec.Code, rec.Body)
	}
}

// A callback is good once: replaying it (same code, state and cookie) is
// refused and opens no second session.
func TestSelfEnrollCallbackReplayRefused(t *testing.T) {
	s, f, h := enrollTestServer(t)
	state, nonce, c := enrollStart(t, h)
	f.claims = f.baseClaims(nonce)
	enrollCookieOf(t, callback(h, state, c))
	rec := callback(h, state, c)
	if cookieNamed(rec, selfEnrollCookie) != nil || pageKind(rec.Body.String()) != "signin_failed" ||
		rec.Header().Get("Referrer-Policy") != "no-referrer" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("replayed callback: %d %v %s", rec.Code, rec.Header(), rec.Body)
	}
	// And a callback without the browser's state cookie is refused, without
	// using up the sign-in of the browser that has it.
	state, nonce, c = enrollStart(t, h)
	f.claims = f.baseClaims(nonce)
	if rec := callback(h, state); cookieNamed(rec, selfEnrollCookie) != nil {
		t.Fatal("callback without the state cookie signed in")
	}
	enrollCookieOf(t, callback(h, state, c))
	s.selfEnroll.mu.Lock()
	n := len(s.selfEnroll.sessions)
	s.selfEnroll.mu.Unlock()
	if n != 2 {
		t.Fatalf("%d sessions, want 2", n)
	}
}

// The pages are not stored, framed or sent on as a referrer; the code is
// never in an address.
func TestSelfEnrollHeaders(t *testing.T) {
	_, f, h := enrollTestServer(t)
	cb := enrollSignIn(t, f, h, nil)
	ec := enrollCookieOf(t, cb)
	pages := map[string]*httptest.ResponseRecorder{
		"/enroll":           get(h, "/enroll"),
		"/enroll/code":      get(h, "/enroll/code", ec),
		"callback":          cb,
		"/enroll/enroll.js": get(h, "/enroll/enroll.js"),
	}
	for name, rec := range pages {
		hd := rec.Header()
		csp := hd.Get("Content-Security-Policy")
		// The landing page sends its own origin on the sign-in POST (and
		// nothing to other sites); every other page sends no referrer.
		ref := "no-referrer"
		if name == "/enroll" {
			ref = "same-origin"
		}
		if hd.Get("Cache-Control") != "no-store" || hd.Get("Referrer-Policy") != ref ||
			hd.Get("X-Frame-Options") != "DENY" || !strings.Contains(csp, "frame-ancestors 'none'") ||
			!strings.Contains(csp, "script-src 'self';") || hd.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s headers: %v", name, hd)
		}
		if strings.Contains(rec.Body.String(), "<script>") {
			t.Errorf("%s has an inline script", name)
		}
	}
	if rec := get(h, "/enroll/qrcode.js"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "QRCode") {
		t.Fatalf("QR library = %d", rec.Code)
	}
	if rec := get(h, "/enroll/nothing"); rec.Code != http.StatusNotFound {
		t.Fatalf("/enroll/nothing = %d", rec.Code)
	}
}

// The page's POSTs: the dashboard's cross-site rules plus the session's own
// token.
func TestSelfEnrollCSRF(t *testing.T) {
	s, f, h := enrollTestServer(t)
	ec := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	code, csrf := codePage(t, h, ec)
	bad := map[string]*httptest.ResponseRecorder{
		"no token":    enrollPost(h, "/enroll/code/new", ec, "", nil),
		"wrong token": enrollPost(h, "/enroll/code/new", ec, csrf+"x", nil),
		"cross-site":  enrollPost(h, "/enroll/code/new", ec, csrf, map[string]string{"Sec-Fetch-Site": "cross-site"}),
		"same-site":   enrollPost(h, "/enroll/code/new", ec, csrf, map[string]string{"Sec-Fetch-Site": "same-site"}),
		"origin":      enrollPost(h, "/enroll/code/new", ec, csrf, map[string]string{"Origin": "https://evil.example"}),
		"form":        enrollPost(h, "/enroll/code/new", ec, csrf, map[string]string{"Content-Type": "application/x-www-form-urlencoded"}),
		"signout":     enrollPost(h, "/enroll/signout", ec, "", nil),
	}
	for name, rec := range bad {
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if s.enrollmentTokens[code] == nil {
		t.Fatal("a refused request changed the code")
	}
	// The right request works; signing out ends the session and its code.
	if rec := enrollPost(h, "/enroll/code/new", ec, csrf, map[string]string{"Sec-Fetch-Site": "same-origin"}); rec.Code != 200 {
		t.Fatalf("good request: %d %s", rec.Code, rec.Body)
	}
	code, _ = codePage(t, h, ec)
	rec := enrollPost(h, "/enroll/signout", ec, csrf, nil)
	if rec.Code != 200 || cookieNamed(rec, selfEnrollCookie) == nil || cookieNamed(rec, selfEnrollCookie).MaxAge >= 0 {
		t.Fatalf("sign out: %d %s", rec.Code, rec.Body)
	}
	if s.enrollmentTokens[code] != nil {
		t.Fatal("signing out left the code usable")
	}
	if rec := get(h, "/enroll/code", ec); rec.Code != http.StatusFound {
		t.Fatal("session survived sign-out")
	}
}

// A browser with a dashboard session can use the page, and keeps its
// dashboard session.
func TestSelfEnrollAlongsideDashboardSession(t *testing.T) {
	s, f, h := enrollTestServer(t)
	dash := &http.Cookie{Name: "session", Value: "fireadmin"}
	state, nonce, c := enrollStart(t, h)
	f.claims = f.baseClaims(nonce)
	rec := callback(h, state, c, dash)
	ec := enrollCookieOf(t, rec)
	if cookieNamed(rec, "session") != nil {
		t.Fatal("the enrolment sign-in touched the dashboard cookie")
	}
	codePage(t, h, ec)
	r2 := get(h, "/enroll/code", ec, dash)
	if pageKind(r2.Body.String()) != "code" || cookieNamed(r2, "session") != nil {
		t.Fatalf("code page with a dashboard session: %s", r2.Body)
	}
	if sess := s.sessionFor("fireadmin"); sess == nil || sess.Role != "agency_admin" {
		t.Fatal("the dashboard session ended")
	}
	if rec := doReq(h, "GET", "/api/users", "fireadmin", ""); rec.Code != 200 {
		t.Fatalf("dashboard after enrolment = %d", rec.Code)
	}
}

// The code appears only in the page body: never in an address, a cookie, a
// log line or the activity log.
func TestSelfEnrollCodeNeverInURLOrLog(t *testing.T) {
	buf := captureLog(t) // safe while other goroutines log
	s, f, h := enrollTestServer(t)
	var locations []string
	cb := enrollSignIn(t, f, h, nil)
	locations = append(locations, cb.Header().Get("Location"))
	ec := enrollCookieOf(t, cb)
	code, csrf := codePage(t, h, ec)
	enrollPost(h, "/enroll/code/new", ec, csrf, nil)
	code2, _ := codePage(t, h, ec)
	locations = append(locations, get(h, "/enroll").Header().Get("Location"))
	for _, c := range []string{code, code2} {
		if strings.Contains(buf.String(), c) {
			t.Fatal("a code is in the log")
		}
		for _, l := range locations {
			if strings.Contains(l, c) {
				t.Fatal("a code is in an address")
			}
		}
		if strings.Contains(ec.Value, c) || strings.Contains(cb.Body.String(), c) {
			t.Fatal("a code is in a cookie or the redirect page")
		}
		for _, ev := range s.activityLog.GetRecentForAgency(100, "") {
			if strings.Contains(ev.Details, c) {
				t.Fatal("a code is in the activity log")
			}
		}
	}
	if !strings.Contains(buf.String(), `Self-service enrolment code issued for "jdoe" [fire]`) {
		t.Fatalf("no log line for the code: %s", buf.String())
	}
}

// The switches: the agency's for its admin (only their own agency), the
// server's for a super admin only.
func TestSelfEnrollSwitches(t *testing.T) {
	s, _, h := enrollTestServer(t)
	rec := doReq(h, "GET", "/api/my-agency/self-enroll", "fireadmin", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"enabled":true`) || !strings.Contains(rec.Body.String(), `"server_enabled":true`) {
		t.Fatalf("get = %d %s", rec.Code, rec.Body)
	}
	put := func(tok, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("PUT", "/api/my-agency/self-enroll", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "session", Value: tok})
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		return out
	}
	// An agency admin naming another agency changes their own.
	if rec := put("fireadmin", `{"enabled":false,"agency_id":"ems"}`); rec.Code != 200 {
		t.Fatalf("put = %d %s", rec.Code, rec.Body)
	}
	if !s.agencies["fire"].NoSelfEnroll || s.agencies["ems"].NoSelfEnroll {
		t.Fatal("the agency admin's switch went to the wrong agency")
	}
	if rec := put("firedispatch", `{"enabled":true}`); rec.Code != http.StatusForbidden {
		t.Fatalf("dispatch put = %d", rec.Code)
	}
	if rec := put("super", `{"enabled":false,"agency_id":"ems"}`); rec.Code != 200 || !s.agencies["ems"].NoSelfEnroll {
		t.Fatalf("super put = %d", rec.Code)
	}
	cfg := func(tok, body string) int {
		req := httptest.NewRequest("POST", "/api/config", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "session", Value: tok})
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		return out.Code
	}
	if code := cfg("fireadmin", `{"self_enroll":false}`); code != http.StatusForbidden || !s.config.SelfEnroll {
		t.Fatalf("agency admin changed the server switch: %d", code)
	}
	if code := cfg("super", `{"self_enroll":false}`); code != 200 || s.config.SelfEnroll {
		t.Fatalf("super admin server switch: %d", code)
	}
}

// --- regression tests for the security review ------------------------------------

// SE-2: a link from another site cannot start a sign-in, and no page load
// issues a code: a forced sign-in neither ends the person's own code nor
// uses up their allowance.
func TestSelfEnrollNoCodeFromCrossSiteLink(t *testing.T) {
	s, f, h := enrollTestServer(t)
	own := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	code0, _ := codePage(t, h, own)

	// A cross-site link to the start address: the landing page, no sign-in.
	req := httptest.NewRequest("GET", "/enroll/start", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || pageKind(rec.Body.String()) != "landing" || cookieNamed(rec, "oidc_enroll_state") != nil {
		t.Fatalf("cross-site GET /enroll/start = %d %s", rec.Code, pageKind(rec.Body.String()))
	}
	// A POST that is not from the page itself is refused.
	for name, hdr := range map[string]map[string]string{
		"cross-site":         {"Sec-Fetch-Site": "cross-site"},
		"same-site":          {"Sec-Fetch-Site": "same-site"},
		"foreign origin":     {"Sec-Fetch-Site": "", "Origin": "https://evil.example"},
		"null origin, no SF": {"Sec-Fetch-Site": "", "Origin": "null"},
	} {
		rec := startPost(h, hdr)
		if rec.Code != http.StatusForbidden || pageKind(rec.Body.String()) != "cross_site" || cookieNamed(rec, "oidc_enroll_state") != nil {
			t.Errorf("%s POST /enroll/start = %d %s", name, rec.Code, pageKind(rec.Body.String()))
		}
	}
	// The page's own button works, also from a page that sends no referrer.
	if rec := startPost(h, map[string]string{"Origin": "null"}); rec.Code != http.StatusFound {
		t.Fatalf("same-origin POST with Origin null = %d", rec.Code)
	}

	// Even a sign-in completed without the person (an old browser) ends on
	// a page that issues nothing until its own button is pressed.
	tokens := len(s.enrollmentTokens)
	for i := 0; i < 3; i++ {
		c := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
		for j := 0; j < 2; j++ {
			if k := pageKind(get(h, "/enroll/code", c).Body.String()); k != "ready" {
				t.Fatalf("code page after a forced sign-in: %s", k)
			}
		}
	}
	s.mu.RLock()
	_, alive := s.enrollmentTokens[code0]
	n := len(s.enrollmentTokens)
	s.mu.RUnlock()
	if !alive || n != tokens {
		t.Fatalf("page loads changed the codes: own code alive %v, %d -> %d codes", alive, tokens, n)
	}
	// The person's allowance is untouched: two more codes this hour.
	c := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	if _, csrf := codePage(t, h, c); enrollPost(h, "/enroll/code/new", c, csrf, nil).Code != 200 {
		t.Fatal("the person's own codes were used up")
	}
	// "Show my code" is a checked POST like the other buttons.
	c = enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	body := get(h, "/enroll/code", c).Body.String()
	csrf := reCSRF.FindStringSubmatch(body)[1]
	if rec := enrollPost(h, "/enroll/code/new", c, csrf, map[string]string{"Sec-Fetch-Site": "cross-site"}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site Show my code = %d", rec.Code)
	}
	if rec := enrollPost(h, "/enroll/code/new", c, "", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("Show my code without the page's token = %d", rec.Code)
	}
}

// SE-1: matching by login name is gone. A provider user whose username is
// an admin's login name gets nothing for that account, and an old config
// key for it is ignored.
func TestSelfEnrollNoUsernameMatch(t *testing.T) {
	s, f, h := enrollTestServer(t)
	s.users[userKey("fire", "chief")] = &UserAccount{Username: "chief", AgencyID: "fire", Role: "admin",
		Password: tv("chief", "pw"), Devices: []*DeviceKey{{ID: "d1"}}}
	for _, name := range []string{" Chief ", "chief"} {
		rec := enrollSignIn(t, f, h, func(c map[string]interface{}) {
			c["sub"] = "someone-else"
			c["preferred_username"] = name
		})
		if pageKind(rec.Body.String()) != "not_set_up" || cookieNamed(rec, selfEnrollCookie) != nil {
			t.Fatalf("%q: %d %s", name, rec.Code, pageKind(rec.Body.String()))
		}
	}
	if _, ok := configEditable["self_enroll_match_username"]; ok {
		t.Fatal("the name-matching setting is still editable")
	}
	// An old config.json with the key loads, and the start-up clean-up
	// removes it.
	file := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(file, []byte(`{"self_enroll": true, "self_enroll_match_username": true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(file)
	if err != nil || !cfg.SelfEnroll {
		t.Fatalf("old config: %v %+v", err, cfg)
	}
	if err := dropRetiredConfigKeys(file); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(file); strings.Contains(string(data), "self_enroll_match_username") || !strings.Contains(string(data), "self_enroll") {
		t.Fatalf("config after clean-up: %s", data)
	}
}

// SE-6: whatever name the provider sends, an unlinked person sees the one
// "not set up" page; nothing tells whether an account of that name exists.
func TestSelfEnrollNoEnumeration(t *testing.T) {
	s, f, h := enrollTestServer(t)
	s.users[userKey("fire", "off1")] = &UserAccount{Username: "off1", AgencyID: "fire", Role: "user", Disabled: &AccountDisabled{At: "x"}}
	s.users[userKey("fire", "boss")] = &UserAccount{Username: "boss", AgencyID: "fire", Role: "super_admin"}
	var first string
	for _, n := range []string{"nobody", "off1", "boss", "jdoe"} {
		rec := enrollSignIn(t, f, h, func(c map[string]interface{}) { c["sub"] = "x"; c["preferred_username"] = n })
		body := rec.Body.String()
		if pageKind(body) != "not_set_up" || rec.Code != http.StatusForbidden {
			t.Fatalf("%s: %d %s", n, rec.Code, pageKind(body))
		}
		if first == "" {
			first = body
		} else if body != first {
			t.Fatalf("%s: the page differs from an unknown person's", n)
		}
	}
}

// SE-4: switching the page off (agency or server) ends the unused codes it
// gave; a refused session ends its code; a dashboard QR code is left alone.
func TestSelfEnrollSwitchOffEndsCodes(t *testing.T) {
	s, f, h := enrollTestServer(t)
	s.users[userKey("ems", "medic1")] = &UserAccount{Username: "medic1", AgencyID: "ems", Role: "user",
		ExternalSource: "authentik", ExternalID: "uuid-9"}
	s.mu.Lock()
	dash := s.GenerateEnrollmentToken("jdoe", "fire")
	s.mu.Unlock()
	alive := func(code string) bool {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return s.enrollmentTokens[code] != nil
	}
	put := func(tok, body string) int {
		req := httptest.NewRequest("PUT", "/api/my-agency/self-enroll", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "session", Value: tok})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	fireC := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	fireCode, _ := codePage(t, h, fireC)
	emsC := enrollCookieOf(t, enrollSignIn(t, f, h, func(c map[string]interface{}) { c["sub"] = "uuid-9" }))
	emsCode, _ := codePage(t, h, emsC)

	// The agency's switch off: its codes end, the other agency's stay.
	if code := put("fireadmin", `{"enabled":false}`); code != 200 {
		t.Fatalf("agency off = %d", code)
	}
	if alive(fireCode) || !alive(emsCode) || !alive(dash) {
		t.Fatalf("after agency off: fire %v ems %v dashboard %v", alive(fireCode), alive(emsCode), alive(dash))
	}
	if k := pageKind(get(h, "/enroll/code", fireC).Body.String()); k != "agency_off" {
		t.Fatalf("fire page after agency off: %s", k)
	}
	put("fireadmin", `{"enabled":true}`)

	// The server's switch off: every code from the page ends.
	fireC = enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	fireCode, _ = codePage(t, h, fireC)
	req := httptest.NewRequest("POST", "/api/config", strings.NewReader(`{"self_enroll":false}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "session", Value: "super"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || alive(fireCode) || alive(emsCode) || !alive(dash) {
		t.Fatalf("after server off (%d): fire %v ems %v dashboard %v", rec.Code, alive(fireCode), alive(emsCode), alive(dash))
	}
	s.mu.Lock()
	s.config.SelfEnroll = true
	s.mu.Unlock()

	// A session refused later (account disabled) ends its code.
	fireC = enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	fireCode, _ = codePage(t, h, fireC)
	s.mu.Lock()
	s.users[userKey("fire", "jdoe")].Disabled = &AccountDisabled{At: "now"}
	s.mu.Unlock()
	if k := pageKind(get(h, "/enroll/code", fireC).Body.String()); k != "disabled" || alive(fireCode) {
		t.Fatalf("disabled: page %s, code alive %v", k, alive(fireCode))
	}
}

// SE-5: a phone account whose dashboard login is a super admin's (single
// sign-on or password) is a server admin's, whatever its own role.
func TestSelfEnrollSuperAdminDashboardLogin(t *testing.T) {
	s, f, h := enrollTestServer(t)
	s.webAdmins[userKey("", "jdoe")] = &WebAdmin{Username: "jdoe", Role: "super_admin", SSO: true, Subject: "uuid-1",
		PhoneAccount: userKey("fire", "jdoe")}
	if rec := enrollSignIn(t, f, h, nil); pageKind(rec.Body.String()) != "server_admin" || cookieNamed(rec, selfEnrollCookie) != nil {
		t.Fatalf("SSO super admin login: %s", pageKind(rec.Body.String()))
	}
	delete(s.webAdmins, userKey("", "jdoe"))
	s.webAdmins[userKey("fire", "jdoe")] = &WebAdmin{Username: "jdoe", AgencyID: "fire", Role: "super_admin"}
	if rec := enrollSignIn(t, f, h, nil); pageKind(rec.Body.String()) != "server_admin" {
		t.Fatalf("password super admin login: %s", pageKind(rec.Body.String()))
	}
	// An agency admin's dashboard login does not refuse the phone.
	s.webAdmins[userKey("fire", "jdoe")].Role = "agency_admin"
	enrollCookieOf(t, enrollSignIn(t, f, h, nil))
}

// SE-8: signing out without a session takes the cross-site checks too.
func TestSelfEnrollSignOutCrossSiteWithoutSession(t *testing.T) {
	_, _, h := enrollTestServer(t)
	req := httptest.NewRequest("POST", "/enroll/signout", strings.NewReader("a=b"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || rec.Header().Get("Set-Cookie") != "" {
		t.Fatalf("cross-site sign-out = %d %q", rec.Code, rec.Header().Get("Set-Cookie"))
	}
}

// SE-7: the session keeps the subject and matches it again on every
// request: removing or moving the link ends the session and its code.
func TestSelfEnrollSessionEndsWhenLinkChanges(t *testing.T) {
	s, f, h := enrollTestServer(t)
	u := s.users[userKey("fire", "jdoe")]
	ec := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	code, csrf := codePage(t, h, ec)
	s.mu.Lock()
	u.ExternalID = "uuid-other"
	s.mu.Unlock()
	rec := get(h, "/enroll/code", ec)
	if pageKind(rec.Body.String()) != "not_set_up" || s.enrollmentTokens[code] != nil {
		t.Fatalf("link removed: %s, code alive %v", pageKind(rec.Body.String()), s.enrollmentTokens[code] != nil)
	}
	if c := cookieNamed(rec, selfEnrollCookie); c == nil || c.MaxAge >= 0 {
		t.Fatal("the session cookie was not cleared")
	}
	if rec := enrollPost(h, "/enroll/code/new", ec, csrf, nil); rec.Code == 200 {
		t.Fatal("the ended session got a code")
	}

	// The subject now linked to another account: the old session ends.
	s.mu.Lock()
	u.ExternalID = "uuid-1"
	s.mu.Unlock()
	ec = enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	_, csrf = codePage(t, h, ec)
	s.mu.Lock()
	u.ExternalSource, u.ExternalID = "", ""
	s.users[userKey("ems", "other")] = &UserAccount{Username: "other", AgencyID: "ems", Role: "user",
		ExternalSource: "authentik", ExternalID: "uuid-1"}
	s.mu.Unlock()
	if rec := enrollPost(h, "/enroll/code/new", ec, csrf, nil); rec.Code == 200 {
		t.Fatal("a session whose subject now names another account got a code")
	}
	if rec := get(h, "/enroll/code", ec); rec.Code != http.StatusFound {
		t.Fatalf("session after the link moved = %d", rec.Code)
	}
}

// SE-9: starts are counted per IPv6 /64, and a full table makes room by
// forgetting the address heard from least recently.
func TestSelfEnrollStartKeyAndEviction(t *testing.T) {
	var st selfEnrollState
	now := time.Now()
	for i := 0; i < selfEnrollStartsPerAddr; i++ {
		if !st.allowStart(fmt.Sprintf("2001:db8:1:2::%x", i+1), now) {
			t.Fatalf("start %d refused", i)
		}
	}
	if st.allowStart("2001:db8:1:2:ffff::1", now) {
		t.Fatal("another address in the same /64 was not counted with it")
	}
	if !st.allowStart("2001:db8:1:3::1", now) || !st.allowStart("192.0.2.1", now) {
		t.Fatal("another /64 or an IPv4 address was refused")
	}
	// Fill the table with recent addresses.
	var st2 selfEnrollState
	for i := 0; i < selfEnrollAddrsMax; i++ {
		st2.allowStart(fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255), now.Add(time.Duration(i)*time.Millisecond))
	}
	later := now.Add(time.Minute)
	if !st2.allowStart("198.51.100.1", later) {
		t.Fatal("a new address was refused when the table was full")
	}
	st2.mu.Lock()
	_, oldest := st2.starts["10.0.0.0"]
	_, newest := st2.starts[fmt.Sprintf("10.0.%d.%d", (selfEnrollAddrsMax-1)>>8&255, (selfEnrollAddrsMax-1)&255)]
	n := len(st2.starts)
	st2.mu.Unlock()
	if oldest || !newest || n != selfEnrollAddrsMax {
		t.Fatalf("eviction: oldest kept %v, newest kept %v, %d entries", oldest, newest, n)
	}
}

// SE-12: a failed dashboard sign-in clears its state cookie with the
// attributes it was set with.
func TestOIDCFailClearsStateCookieLikeItWasSet(t *testing.T) {
	_, _, h := enrollTestServer(t)
	rec := callback(h, "")
	c := cookieNamed(rec, "oidc_state")
	if c == nil || c.MaxAge >= 0 || c.SameSite != http.SameSiteLaxMode || !c.HttpOnly || !c.Secure || c.Path != "/api/oidc/" {
		t.Fatalf("cleared state cookie %+v", c)
	}
}

// R8: an enrolment callback's headers; an enrolment state presented in the
// dashboard's cookie signs nobody in and does not use up the sign-in.
func TestSelfEnrollCallbackStateNotBurned(t *testing.T) {
	_, f, h := enrollTestServer(t)
	rec := enrollSignIn(t, f, h, nil)
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Referrer-Policy") != "no-referrer" ||
		!strings.HasPrefix(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Fatalf("callback headers %v", rec.Header())
	}
	state, nonce, c := enrollStart(t, h)
	rec = callback(h, state, &http.Cookie{Name: "oidc_state", Value: c.Value})
	if cookieNamed(rec, "session") != nil || cookieNamed(rec, selfEnrollCookie) != nil {
		t.Fatal("an enrolment state in the dashboard cookie signed in")
	}
	f.claims = f.baseClaims(nonce)
	enrollCookieOf(t, callback(h, state, c))
}

// R4: addresses around the page's prefix never reach a dashboard page or
// route without a dashboard session.
func TestSelfEnrollPathsStayInside(t *testing.T) {
	_, _, h := enrollTestServer(t)
	for _, p := range []string{"/enroll/../api/users", "/enroll/%2e%2e/api/users", "/enroll/..%2fapi%2fusers",
		"/enrollX", "/enroll/../index.html", "/enroll/../app.js", "/enroll.js", "/enroll/enroll.js/../../api/stats",
		"//enroll/../api/users", "/enroll/vendor/qrcodejs/qrcode.min.js"} {
		req := httptest.NewRequest("GET", "http://x"+p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		switch rec.Code {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusUnauthorized, http.StatusNotFound:
		default:
			t.Errorf("%s = %d", p, rec.Code)
		}
	}
}

// SE-3: a code from the page that sets up another phone for an account
// tells the account's phones that are online, and the dashboard lists it.
func TestSelfEnrollNewPhoneToldAndListed(t *testing.T) {
	s, sink := newSecServer(t)
	f := newFakeIdP(t)
	s.oidc = f.provider()
	s.config.SelfEnroll = true
	s.config.PTTPort = 5000
	s.webSessions = map[string]*WebSession{}
	addUser(s, "a1", "unit1", "pw-unit1")
	s.users[userKey("a1", "unit1")].ExternalSource = "authentik"
	s.users[userKey("a1", "unit1")].ExternalID = "uuid-1"
	h := s.webHandler()

	// The person's phone is online (signed in with the password).
	online := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 70), Port: 41000}
	mustLogin(t, s, sink, online, "unit1", "a1", "pw-unit1")
	s.handleJoin(&JoinPacket{Username: "unit1", Channel: 1}, online)
	sink.reset()

	ec := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	code, _ := codePage(t, h, ec)
	phone := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 80), Port: 41000}}
	if phone.signIn("unit1", "a1", code) != 1 {
		t.Fatalf("the page's code did not sign in: %q", phone.msg)
	}
	told := false
	for _, p := range sink.take(online) {
		if len(p) > 0 && p[0] == PacketTypeText && bytes.Contains(p, []byte(selfEnrollPhoneText)) && bytes.Contains(p, []byte("Server")) {
			told = true
		}
	}
	if !told {
		t.Fatal("the phone online was not told about the new phone")
	}
	for _, p := range sink.take(phone.addr) {
		if bytes.Contains(p, []byte(selfEnrollPhoneText)) {
			t.Fatal("the new phone was sent the warning")
		}
	}
	n := s.selfEnrollNoticeFor("a1", false)
	if n == nil || len(n.Paths) != 1 || !strings.Contains(n.Paths[0], "unit1 [a1], from 198.51.100.80") {
		t.Fatalf("notice %+v", n)
	}
	if s.selfEnrollNoticeFor("a2", false) != nil {
		t.Fatal("another agency's admins see the notice")
	}
}

// SE-3: a first phone set up through the page raises no notice.
func TestSelfEnrollFirstPhoneNoNotice(t *testing.T) {
	s, sink := newSecServer(t)
	f := newFakeIdP(t)
	s.oidc = f.provider()
	s.config.SelfEnroll = true
	s.webSessions = map[string]*WebSession{}
	addUser(s, "a1", "unit1", "pw-unit1")
	s.users[userKey("a1", "unit1")].ExternalSource = "authentik"
	s.users[userKey("a1", "unit1")].ExternalID = "uuid-1"
	h := s.webHandler()
	ec := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	code, _ := codePage(t, h, ec)
	phone := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 80), Port: 41000}}
	if phone.signIn("unit1", "a1", code) != 1 {
		t.Fatalf("sign-in: %q", phone.msg)
	}
	if n := s.selfEnrollNoticeFor("", true); n != nil {
		t.Fatalf("a first phone raised a notice: %+v", n)
	}
	// A second phone (the account has one now) does.
	_, csrf := reCSRFPage(t, h, ec)
	if rec := enrollPost(h, "/enroll/code/new", ec, csrf, nil); rec.Code != 200 {
		t.Fatalf("new code: %d %s", rec.Code, rec.Body)
	}
	code2, _ := codePage(t, h, ec)
	p2 := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 81), Port: 41000}}
	if p2.signIn("unit1", "a1", code2) != 1 {
		t.Fatalf("second sign-in: %q", p2.msg)
	}
	if n := s.selfEnrollNoticeFor("a1", false); n == nil || !strings.Contains(n.Paths[0], "it had 1 phone set up") {
		t.Fatalf("second phone notice %+v", n)
	}
}

// reCSRFPage loads /enroll/code and returns its kind and CSRF token.
func reCSRFPage(t *testing.T, h http.Handler, c *http.Cookie) (kind, csrf string) {
	t.Helper()
	body := get(h, "/enroll/code", c).Body.String()
	m := reCSRF.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no CSRF token: %s", body)
	}
	return pageKind(body), m[1]
}

// SE-3: the notice API: super admins see every agency's entries, an
// agency's admins their own; dispatchers nothing; dismissing removes what
// the caller sees; entries end after 7 days and at most 50 are kept.
func TestSelfEnrollNoticesAPI(t *testing.T) {
	s, _, h := enrollTestServer(t)
	addr := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 4000}
	s.mu.Lock()
	s.selfEnrollCodeUsedLocked(&UserAccount{Username: "jdoe", AgencyID: "fire"}, addr, 1)
	s.selfEnrollCodeUsedLocked(&UserAccount{Username: "medic1", AgencyID: "ems"}, addr, 2)
	s.selfEnrollCodeUsedLocked(&UserAccount{Username: "first", AgencyID: "ems"}, addr, 0) // first phone: nothing
	s.mu.Unlock()
	list := func(tok string) (int, string) {
		rec := doReq(h, "GET", "/api/self-enroll/notices", tok, "")
		return rec.Code, rec.Body.String()
	}
	if code, body := list("super"); code != 200 || !strings.Contains(body, "jdoe [fire]") || !strings.Contains(body, "medic1 [ems]") ||
		strings.Contains(body, "first [ems]") || !strings.Contains(body, `"action":"dismiss_self_enroll"`) {
		t.Fatalf("super: %d %s", code, body)
	}
	if code, body := list("fireadmin"); code != 200 || !strings.Contains(body, "jdoe [fire]") || strings.Contains(body, "medic1") {
		t.Fatalf("fire admin: %d %s", code, body)
	}
	if code, _ := list("firedispatch"); code != http.StatusForbidden {
		t.Fatalf("dispatch: %d", code)
	}
	dismiss := func(tok string) int {
		req := httptest.NewRequest("POST", "/api/self-enroll/notices/dismiss", strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "session", Value: tok})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if dismiss("fireadmin") != 200 {
		t.Fatal("fire admin dismiss")
	}
	if _, body := list("super"); strings.Contains(body, "jdoe [fire]") || !strings.Contains(body, "medic1 [ems]") {
		t.Fatalf("after the fire admin dismissed: %s", body)
	}
	if _, body := list("fireadmin"); !strings.Contains(body, `"notices":[]`) {
		t.Fatalf("fire admin after dismissing: %s", body)
	}
	// Old entries end; at most 50 are kept.
	s.selfEnroll.mu.Lock()
	for i := range s.selfEnroll.notices {
		s.selfEnroll.notices[i].at = time.Now().Add(-selfEnrollNoticeTTL - time.Minute)
	}
	s.selfEnroll.mu.Unlock()
	if s.selfEnrollNoticeFor("", true) != nil {
		t.Fatal("an entry older than 7 days is still shown")
	}
	s.mu.Lock()
	for i := 0; i < selfEnrollNoticesMax+10; i++ {
		s.selfEnrollCodeUsedLocked(&UserAccount{Username: fmt.Sprintf("u%d", i), AgencyID: "fire"}, addr, 1)
	}
	s.mu.Unlock()
	if n := s.selfEnrollNoticeFor("", true); n == nil || len(n.Paths) != selfEnrollNoticesMax || !strings.Contains(n.Paths[0], "u59 [fire]") {
		t.Fatalf("kept entries: %+v", n)
	}
	if dismiss("super") != 200 || s.selfEnrollNoticeFor("", true) != nil {
		t.Fatal("super admin dismiss")
	}
}

// SE-3: with the agency's first-phone-only option, an account that already
// has a phone is sent to its administrator; the agency admin sets it.
func TestSelfEnrollFirstPhoneOnly(t *testing.T) {
	s, f, h := enrollTestServer(t)
	put := func(tok, body string) int {
		req := httptest.NewRequest("PUT", "/api/my-agency/self-enroll", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: "session", Value: tok})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if rec := doReq(h, "GET", "/api/my-agency/self-enroll", "fireadmin", ""); !strings.Contains(rec.Body.String(), `"first_phone_only":false`) ||
		strings.Contains(rec.Body.String(), "match_username") {
		t.Fatalf("get: %s", rec.Body)
	}
	if put("fireadmin", `{"first_phone_only":true,"agency_id":"ems"}`) != 200 || !s.agencies["fire"].SelfEnrollFirstPhoneOnly ||
		s.agencies["ems"].SelfEnrollFirstPhoneOnly || s.agencies["fire"].NoSelfEnroll {
		t.Fatal("the agency admin's first-phone-only switch")
	}
	if put("firedispatch", `{"first_phone_only":false}`) != http.StatusForbidden {
		t.Fatal("dispatch changed the switch")
	}
	if put("fireadmin", `{}`) != http.StatusBadRequest {
		t.Fatal("an empty request was taken")
	}
	if rec := doReq(h, "GET", "/api/my-agency/self-enroll", "fireadmin", ""); !strings.Contains(rec.Body.String(), `"first_phone_only":true`) {
		t.Fatalf("get after: %s", rec.Body)
	}

	// No phone yet: a code.
	ec := enrollCookieOf(t, enrollSignIn(t, f, h, nil))
	code, csrf := codePage(t, h, ec)
	// Its phone set up (the code used): the page offers no new code, and
	// the request for one is refused.
	s.mu.Lock()
	u := s.users[userKey("fire", "jdoe")]
	u.Devices = []*DeviceKey{{ID: "d1"}}
	s.enrollmentTokens[code].UsedAt = time.Now()
	s.mu.Unlock()
	body := get(h, "/enroll/code", ec).Body.String()
	if pageKind(body) != "used" || strings.Contains(body, `id="enroll-new"`) || !strings.Contains(body, "ask your administrator for a new code") {
		t.Fatalf("used page: %s", body)
	}
	rec := enrollPost(h, "/enroll/code/new", ec, csrf, nil)
	if rec.Code == 200 || !strings.Contains(rec.Body.String(), "ask your administrator for a new code") {
		t.Fatalf("new code with a phone: %d %s", rec.Code, rec.Body)
	}
	// A new sign-in: refused on the page.
	rec = enrollSignIn(t, f, h, nil)
	if pageKind(rec.Body.String()) != "has_phone" || cookieNamed(rec, selfEnrollCookie) != nil ||
		!strings.Contains(rec.Body.String(), "ask your administrator for a new code") {
		t.Fatalf("sign-in with a phone: %s", pageKind(rec.Body.String()))
	}
	// The option off: allowed again.
	if put("fireadmin", `{"first_phone_only":false}`) != 200 {
		t.Fatal("switch off")
	}
	enrollCookieOf(t, enrollSignIn(t, f, h, nil))
}
