// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// --- helpers -------------------------------------------------------------------

var inviteCodeRe = regexp.MustCompile(`^[abcdefghjkmnpqrstuvwxyz23456789]{5}-[abcdefghjkmnpqrstuvwxyz23456789]{5}$`)

type inviteReply struct {
	Code      string `json:"code"`
	ExpiresAt string `json:"expires_at"`
	Username  string `json:"username"`
	AgencyID  string `json:"agency_id"`
	Hours     int    `json:"hours"`
	Error     string `json:"error"`
}

// makeInvite asks for a setup invite as session token; returns the HTTP
// status and the reply.
func makeInvite(t *testing.T, h http.Handler, token, user, agency, body string) (int, inviteReply) {
	t.Helper()
	rec := doReq(h, "POST", "/api/users/"+user+"/invite?agency="+agency, token, body)
	var r inviteReply
	json.Unmarshal(rec.Body.Bytes(), &r)
	return rec.Code, r
}

func mustInvite(t *testing.T, h http.Handler, token, user, agency string) inviteReply {
	t.Helper()
	code, r := makeInvite(t, h, token, user, agency, `{}`)
	if code != 200 || !inviteCodeRe.MatchString(r.Code) {
		t.Fatalf("invite for %s [%s]: HTTP %d %+v", user, agency, code, r)
	}
	return r
}

// inviteSignIn signs in with the invite code (as typed) from a new address.
func inviteSignIn(t *testing.T, s *Server, sink *secSink, port int, user, agency, code string) (bool, string) {
	t.Helper()
	p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 9), Port: port}}
	st := p.signIn(user, agency, code)
	return st == 1, p.msg
}

func pendingInvite(s *Server, agency, user string) *SetupInvite {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u := s.users[userKey(agency, user)]; u != nil {
		return u.SetupInvite
	}
	return nil
}

// --- the code --------------------------------------------------------------------

// The code: 10 characters from the alphabet without look-alikes, shown as
// xxxxx-xxxxx; every character of the alphabet turns up.
func TestSetupInviteCodeFormat(t *testing.T) {
	seen := map[rune]bool{}
	for i := 0; i < 2000; i++ {
		c, err := newSetupInviteCode()
		if err != nil || len(c) != setupInviteCodeLen {
			t.Fatalf("code %q: %v", c, err)
		}
		if strings.ContainsAny(c, "0o1liI") {
			t.Fatalf("look-alike character in %q", c)
		}
		f := formatSetupInviteCode(c)
		if !inviteCodeRe.MatchString(f) || strings.ReplaceAll(f, "-", "") != c {
			t.Fatalf("shown form %q of %q", f, c)
		}
		for _, r := range c {
			seen[r] = true
		}
	}
	if len(seen) != len(setupInviteAlphabet) {
		t.Fatalf("only %d of %d characters drawn", len(seen), len(setupInviteAlphabet))
	}
}

// --- sign-in -----------------------------------------------------------------------

// The code signs in typed with or without the dash, once: the phone gets its
// own device key (as from a QR code) and the invite is spent.
func TestSetupInviteSignsInOnceWithEitherForm(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	for i, form := range []string{"dashed", "plain"} {
		r := mustInvite(t, h, "super", "alice", "a1")
		if r.Username != "alice" || r.AgencyID != "a1" || r.Hours != setupInviteDefaultHours {
			t.Fatalf("reply: %+v", r)
		}
		exp, _ := time.Parse(time.RFC3339, r.ExpiresAt)
		if d := time.Until(exp); d < 23*time.Hour || d > 24*time.Hour+time.Minute {
			t.Fatalf("default life: expires in %v", d)
		}
		typed := r.Code
		if form == "plain" {
			typed = strings.ReplaceAll(r.Code, "-", "")
		}
		ok, msg := inviteSignIn(t, s, sink, 7000+10*i, "alice", "a1", typed)
		if !ok {
			t.Fatalf("%s code did not sign in: %q", form, msg)
		}
		key := unwrapDeviceKey(t, msg)
		if pendingInvite(s, "a1", "alice") != nil {
			t.Fatalf("%s: invite still pending after its use", form)
		}
		// Used once: the same code (either form) from another phone fails.
		if ok, _ := inviteSignIn(t, s, sink, 7001+10*i, "alice", "a1", r.Code); ok {
			t.Fatalf("%s: the code signed in a second phone", form)
		}
		if ok, _ := inviteSignIn(t, s, sink, 7002+10*i, "alice", "a1", strings.ReplaceAll(r.Code, "-", "")); ok {
			t.Fatalf("%s: the code without its dash signed in a second phone", form)
		}
		// The phone's own key works, and is on disk.
		if ok, msg := inviteSignIn(t, s, sink, 7003+10*i, "alice", "a1", key); !ok {
			t.Fatalf("%s: device key from the invite does not sign in: %q", form, msg)
		}
		if got := activityDetails(s, "setup_invite_used"); len(got) != i+1 {
			t.Fatalf("activity: %v", got)
		}
	}
	if n := len(s.users["a1:alice"].Devices); n != 2 {
		t.Fatalf("device keys: %d", n)
	}
	b, _ := os.ReadFile(s.config.UsersFile)
	if strings.Contains(string(b), "setup_invite") {
		t.Fatal("a spent invite is still in users.json")
	}
}

// The phone whose reply was lost signs in again from the same socket within
// the retry grace and gets the SAME key; another port behind the same
// address does not.
func TestSetupInviteRetryGrace(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	r := mustInvite(t, h, "super", "alice", "a1")
	phone := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 20), Port: 41000}
	p := &secPhone{t: t, s: s, sink: sink, addr: phone}
	if p.signIn("alice", "a1", r.Code) != 1 {
		t.Fatalf("sign-in: %q", p.msg)
	}
	key := devkeySuffixFromMessage(p.msg)
	other := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: phone.IP, Port: 41001}}
	if other.signIn("alice", "a1", r.Code) == 1 {
		t.Fatalf("another port got the phone's key: %q", other.msg)
	}
	again := &secPhone{t: t, s: s, sink: sink, addr: phone}
	if again.signIn("alice", "a1", r.Code) != 1 || devkeySuffixFromMessage(again.msg) != key {
		t.Fatalf("the phone's own retry: %q", again.msg)
	}
	if n := len(s.users["a1:alice"].Devices); n != 1 {
		t.Fatalf("device keys after the retry: %d", n)
	}
	if got := activityDetails(s, "setup_invite_used"); len(got) != 1 {
		t.Fatalf("a retry was recorded as another use: %v", got)
	}
}

// A device key that cannot be saved: the phone is told to try again and
// the invite is still there, unused.
func TestSetupInviteNotSpentWhenNotSaved(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	r := mustInvite(t, h, "super", "alice", "a1")
	good := s.config.UsersFile
	s.config.UsersFile = t.TempDir() + "/no-such-folder/users.json"
	if ok, msg := inviteSignIn(t, s, sink, 7100, "alice", "a1", r.Code); ok {
		t.Fatalf("confirmed although not saved: %q", msg)
	}
	if pendingInvite(s, "a1", "alice") == nil || len(s.users["a1:alice"].Devices) != 0 {
		t.Fatal("the failed save spent the invite or kept the key")
	}
	s.config.UsersFile = good
	if ok, msg := inviteSignIn(t, s, sink, 7101, "alice", "a1", r.Code); !ok {
		t.Fatalf("after the disk recovered: %q", msg)
	}
}

// --- who may make one ------------------------------------------------------------

func TestSetupInvitePermissions(t *testing.T) {
	s, _, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	addUser(s, "a2", "bob", "bob-password-123")
	addUser(s, "a1", "boss", "boss-password-12")
	s.users["a1:boss"].Role = "admin"
	addUser(s, "a1", "gw", "gw-password-1234")
	s.lmrBridges["b1"] = &LMRBridge{ID: "b1", Username: "gw", OwnerAgencyID: "a1", Agencies: []string{"a1"}, Channel: 100, Enabled: true}
	addUser(s, "a1", "guest-gina", "guest-password-1")
	exp := time.Now().Add(time.Hour)
	s.users["a1:guest-gina"].GuestExpiresAt = &exp
	s.users["a1:guest-gina"].InvitedBy = "alice"
	addUser(s, "event-x", "guest-x", "event-password-1")
	s.guestEvents["x"] = &GuestEvent{ID: "x", AgencyID: "event-x", Username: "guest-x"}
	addUser(s, "a1", "dora", "dora-password-12")
	s.users["a1:dora"].Disabled = &AccountDisabled{At: time.Now().Format(time.RFC3339), By: "root"}
	addTestSession(s, "a1desk", "desk", "dispatch", "a1")

	cases := []struct {
		token, user, agency string
		want                int
	}{
		{"a1admin", "alice", "a1", 200},      // own agency
		{"a1admin", "bob", "a2", 404},        // another agency: named or not
		{"a1admin", "boss", "a1", 403},       // another admin: server admins only
		{"super", "boss", "a1", 200},         // a server admin may
		{"a1admin", "chief", "a1", 200},      // one's own phone
		{"super", "bob", "a2", 200},          // any agency
		{"super", "gw", "a1", 409},           // a radio gateway login
		{"super", "guest-gina", "a1", 409},   // a guest invited from the app
		{"super", "guest-x", "event-x", 409}, // a guest event login
		{"super", "dora", "a1", 409},         // disabled
		{"a1desk", "alice", "a1", 403},       // dispatch: not an admin
		{"", "alice", "a1", 401},             // no session
		{"super", "nobody", "a1", 404},
	}
	for _, c := range cases {
		before := pendingInvite(s, c.agency, c.user)
		got, r := makeInvite(t, h, c.token, c.user, c.agency, `{}`)
		if got != c.want {
			t.Errorf("%s -> %s [%s]: HTTP %d (%s), want %d", c.token, c.user, c.agency, got, r.Error, c.want)
		}
		if got != 200 && pendingInvite(s, c.agency, c.user) != before {
			t.Errorf("%s -> %s [%s]: refused but an invite was stored", c.token, c.user, c.agency)
		}
	}
	// An agency admin naming another agency still gets only its own.
	if got, _ := makeInvite(t, h, "a1admin", "bob", "a2", `{}`); got != 404 {
		t.Fatalf("agency admin reached another agency: %d", got)
	}
	// Cancelling follows the same scope.
	if rec := doReq(h, "DELETE", "/api/users/bob/invite?agency=a2", "a1admin", ""); rec.Code != 404 || pendingInvite(s, "a2", "bob") == nil {
		t.Fatalf("agency admin cancelled another agency's invite: %d", rec.Code)
	}
}

// Life: default 24 h, chosen in hours, never more than the server maximum
// (72 by default; config and environment change it).
func TestSetupInviteHoursCap(t *testing.T) {
	s, _, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	for _, c := range []struct {
		body string
		want int
	}{{`{"hours":1}`, 200}, {`{"hours":72}`, 200}, {`{"hours":73}`, 400}, {`{"hours":0}`, 400}, {`{"hours":-5}`, 400}, {`{"hours":"x"}`, 400}, {``, 200}} {
		if got, r := makeInvite(t, h, "super", "alice", "a1", c.body); got != c.want {
			t.Errorf("body %q: HTTP %d (%s), want %d", c.body, got, r.Error, c.want)
		}
	}
	s.mu.Lock()
	s.config.SetupInviteMaxHours = 100
	s.mu.Unlock()
	got, r := makeInvite(t, h, "super", "alice", "a1", `{"hours":100}`)
	exp, _ := time.Parse(time.RFC3339, r.ExpiresAt)
	if got != 200 || time.Until(exp) < 99*time.Hour {
		t.Fatalf("100 h with a maximum of 100: %d, expires %v", got, r.ExpiresAt)
	}
	if got, _ := makeInvite(t, h, "super", "alice", "a1", `{"hours":101}`); got != 400 {
		t.Fatalf("101 h with a maximum of 100: %d", got)
	}
	// The setting through the config API, and the environment.
	rec := doReq(h, "POST", "/api/config", "super", `{"setup_invite_max_hours":721}`)
	mustCode(t, rec, 400, "max hours over the ceiling")
	rec = doReq(h, "POST", "/api/config", "super", `{"setup_invite_max_hours":12}`)
	if rec.Code != 200 && rec.Code != 500 { // 500: the test server has no config file to save to
		t.Fatalf("config: %d %s", rec.Code, rec.Body.String())
	}
	if got, _ := makeInvite(t, h, "super", "alice", "a1", `{"hours":13}`); got != 400 {
		t.Fatalf("13 h with a maximum of 12: %d", got)
	}
	var c Config
	t.Setenv("MESHRELAY_SETUP_INVITE_MAX_HOURS", "48")
	applyEnvOverrides(&c)
	if c.SetupInviteMaxHours != 48 {
		t.Fatalf("environment: %d", c.SetupInviteMaxHours)
	}
	t.Setenv("MESHRELAY_SETUP_INVITE_MAX_HOURS", "9999")
	c = Config{}
	applyEnvOverrides(&c)
	if c.SetupInviteMaxHours != 0 {
		t.Fatalf("an out-of-range environment value was taken: %d", c.SetupInviteMaxHours)
	}
	// The session tells the dashboard the maximum.
	rec = doReq(h, "GET", "/api/session", "a1admin", "")
	if !strings.Contains(rec.Body.String(), `"setup_invite_max_hours":12`) {
		t.Fatalf("session: %s", rec.Body.String())
	}
}

// A new invite replaces the pending one: the old code no longer signs in.
func TestSetupInviteReplacedByNewOne(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	old := mustInvite(t, h, "super", "alice", "a1")
	nu := mustInvite(t, h, "a1admin", "alice", "a1")
	if old.Code == nu.Code {
		t.Fatal("the same code twice")
	}
	if ok, _ := inviteSignIn(t, s, sink, 7200, "alice", "a1", old.Code); ok {
		t.Fatal("the replaced code signed in")
	}
	if ok, msg := inviteSignIn(t, s, sink, 7201, "alice", "a1", nu.Code); !ok {
		t.Fatalf("the new code: %q", msg)
	}
	if d := activityDetails(s, "setup_invite_created"); len(d) != 2 || !strings.Contains(d[0]+d[1], "replaces") {
		t.Fatalf("activity: %v", d)
	}
}

// --- ending early ---------------------------------------------------------------

// Every way an invite ends before its use: the code no longer signs in.
func TestSetupInviteEndsEarly(t *testing.T) {
	type step struct {
		name, method, path, body string
		user, agency             string // the account afterwards
	}
	for _, c := range []step{
		{"cancel", "DELETE", "/api/users/alice/invite?agency=a1", "", "alice", "a1"},
		{"disable", "POST", "/api/users/alice/disable?agency=a1", `{"reason":"left"}`, "alice", "a1"},
		{"delete", "DELETE", "/api/users/alice?agency=a1", "", "", ""},
		{"rename", "PUT", "/api/users/alice?agency=a1", `{"new_username":"alice2"}`, "alice2", "a1"},
		{"move", "PUT", "/api/users/alice?agency=a1", `{"new_agency_id":"a2"}`, "alice", "a2"},
		{"password reset", "PUT", "/api/users/alice/password?agency=a1", `{"password":"a-new-password-1"}`, "alice", "a1"},
		{"password in edit", "PUT", "/api/users/alice?agency=a1", `{"password":"a-new-password-2"}`, "alice", "a1"},
		{"sign out phones", "POST", "/api/users/alice/sign-out-phones?agency=a1", "", "alice", "a1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, sink, h := identityServer(t)
			addUser(s, "a1", "alice", "alice-password-1")
			r := mustInvite(t, h, "super", "alice", "a1")
			rec := doReq(h, c.method, c.path, "super", c.body)
			if rec.Code != 200 {
				t.Fatalf("%s: HTTP %d %s", c.name, rec.Code, rec.Body.String())
			}
			if c.user != "" && pendingInvite(s, c.agency, c.user) != nil {
				t.Fatalf("%s: the invite is still pending", c.name)
			}
			for i, name := range []string{"alice", "alice2"} {
				for j, ag := range []string{"a1", "a2"} {
					if ok, _ := inviteSignIn(t, s, sink, 7300+2*i+j, name, ag, r.Code); ok {
						t.Fatalf("%s: the code still signs in as %s [%s]", c.name, name, ag)
					}
				}
			}
			if d := activityDetails(s, "setup_invite_cancelled"); len(d) != 1 {
				t.Fatalf("%s: activity %v", c.name, d)
			}
			b, _ := os.ReadFile(s.config.UsersFile)
			if strings.Contains(string(b), "setup_invite") {
				t.Fatalf("%s: the invite is still in users.json", c.name)
			}
		})
	}
}

// 20 failed sign-ins for the login name while the invite is pending end it
// (logged, and in the activity log). Fewer do not.
func TestSetupInviteEndsAfterWrongTries(t *testing.T) {
	s, sink, h := identityServer(t)
	s.pttAuthLimit = newSignInGuard(10, 50, 5*time.Minute, 5*time.Minute) // the address lockout as in production
	addUser(s, "a1", "alice", "alice-password-1")
	lb := captureLog(t)
	r := mustInvite(t, h, "super", "alice", "a1")
	for i := 0; i < setupInviteMaxWrongTries-1; i++ {
		if ok, _ := inviteSignIn(t, s, sink, 7400+i, "alice", "a1", "wrong-code-"+string(rune('a'+i))); ok {
			t.Fatal("a wrong code signed in")
		}
	}
	if inv := pendingInvite(s, "a1", "alice"); inv == nil || inv.wrongTries != setupInviteMaxWrongTries-1 {
		t.Fatalf("after %d wrong tries: %+v", setupInviteMaxWrongTries-1, inv)
	}
	// The address is locked out by now: the invite's code is still let
	// through that lock, like a QR token, and a wrong one still counts.
	if locked, _, _ := s.pttAuthLimit.blocked("198.51.100.9"); !locked {
		t.Fatal("the address lockout did not apply")
	}
	if ok, _ := inviteSignIn(t, s, sink, 7450, "alice", "a1", "wrong-code-last"); ok {
		t.Fatal("a wrong code signed in")
	}
	if pendingInvite(s, "a1", "alice") != nil {
		t.Fatal("the invite survived 20 wrong tries")
	}
	if ok, _ := inviteSignIn(t, s, sink, 7451, "alice", "a1", r.Code); ok {
		t.Fatal("the code signed in after the invite ended")
	}
	if d := activityDetails(s, "setup_invite_wrong_tries"); len(d) != 1 || !strings.Contains(d[0], "20 failed sign-ins") {
		t.Fatalf("activity: %v", d)
	}
	if !strings.Contains(lb.String(), "Setup invite for \"alice\" [a1] ended: 20 failed sign-ins") {
		t.Fatal("not logged")
	}
}

// The code works while the address is locked out for wrong passwords (the
// QR rule), and the per-address lockout still counts its wrong tries.
func TestSetupInviteThroughAddressLockout(t *testing.T) {
	s, sink, h := identityServer(t)
	s.pttAuthLimit = newSignInGuard(10, 50, 5*time.Minute, 5*time.Minute)
	addUser(s, "a1", "alice", "alice-password-1")
	addUser(s, "a1", "zed", "zed-password-123")
	for i := 0; i < 10; i++ {
		inviteSignIn(t, s, sink, 7500+i, "zed", "a1", "wrong-password-x")
	}
	if locked, _, _ := s.pttAuthLimit.blocked("198.51.100.9"); !locked {
		t.Fatal("not locked")
	}
	if ok, _ := inviteSignIn(t, s, sink, 7520, "alice", "a1", "alice-password-1"); ok {
		t.Fatal("a password went through the lockout")
	}
	r := mustInvite(t, h, "super", "alice", "a1")
	if ok, msg := inviteSignIn(t, s, sink, 7521, "alice", "a1", r.Code); !ok {
		t.Fatalf("invite through the lockout: %q", msg)
	}
}

// Expired: no sign-in, and the cleanup removes it with an activity entry.
func TestSetupInviteExpiry(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	r := mustInvite(t, h, "super", "alice", "a1")
	s.mu.Lock()
	s.users["a1:alice"].SetupInvite.ExpiresAt = time.Now().Add(-time.Second)
	s.mu.Unlock()
	if ok, _ := inviteSignIn(t, s, sink, 7600, "alice", "a1", r.Code); ok {
		t.Fatal("an expired invite signed in")
	}
	rec := doReq(h, "GET", "/api/users", "super", "")
	if strings.Contains(rec.Body.String(), "setup_invite") {
		t.Fatal("an expired invite is listed as pending")
	}
	s.cleanupExpiredTokens()
	if pendingInvite(s, "a1", "alice") != nil {
		t.Fatal("the cleanup kept an expired invite")
	}
	if d := activityDetails(s, "setup_invite_expired"); len(d) != 1 {
		t.Fatalf("activity: %v", d)
	}
}

// --- persistence, export, listing -------------------------------------------------

// An invite survives a restart (it is in users.json, as verifiers only).
func TestSetupInviteSurvivesRestart(t *testing.T) {
	s, _, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	s.mu.Lock()
	s.saveUsers()
	s.mu.Unlock()
	r := mustInvite(t, h, "a1admin", "alice", "a1")

	s2, sink2, _ := identityServer(t)
	s2.config.UsersFile = s.config.UsersFile
	s2.users = map[string]*UserAccount{}
	s2.loadUsers()
	inv := pendingInvite(s2, "a1", "alice")
	if inv == nil || inv.CreatedBy != "chief" || inv.CreatedByAgency != "a1" || len(inv.Verifiers) != 2 {
		t.Fatalf("after the restart: %+v", inv)
	}
	if ok, msg := inviteSignIn(t, s2, sink2, 7700, "alice", "a1", r.Code); !ok {
		t.Fatalf("after the restart: %q", msg)
	}
}

// Export leaves the invite out, and an import never brings one in.
func TestSetupInviteNotExportedOrImported(t *testing.T) {
	s, _, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	mustInvite(t, h, "super", "alice", "a1")
	p, err := s.buildExport("", false, "root")
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range p.Users {
		if u.SetupInvite != nil {
			t.Fatalf("exported with its invite: %s", u.Username)
		}
	}
	b, _ := json.Marshal(p)
	if strings.Contains(string(b), "setup_invite") {
		t.Fatal("the export holds an invite")
	}
	in := *s.users["a1:alice"]
	in.Devices = nil
	in.SetupInvite = &SetupInvite{Verifiers: []*Verifier{tv("alice", "x")}, ExpiresAt: time.Now().Add(time.Hour)}
	cp, err := checkImportUser(&in)
	if err != nil || cp.SetupInvite != nil {
		t.Fatalf("import kept an invite: %v", err)
	}
}

// The user list shows a pending invite's expiry and creator, never the code
// or its verifiers; the code is in no file and no log line.
func TestSetupInviteCodeNeverStoredOrLogged(t *testing.T) {
	s, sink, h := identityServer(t)
	lb := captureLog(t)
	addUser(s, "a1", "alice", "alice-password-1")
	r := mustInvite(t, h, "super", "alice", "a1")
	plain := strings.ReplaceAll(r.Code, "-", "")

	rec := doReq(h, "GET", "/api/users?agency=a1", "a1admin", "")
	var list []map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &list)
	var row map[string]interface{}
	for _, u := range list {
		if u["username"] == "alice" {
			row = u
		}
	}
	inv, _ := row["setup_invite"].(map[string]interface{})
	if inv == nil || inv["created_by"] != "root" || inv["expires_at"] != r.ExpiresAt {
		t.Fatalf("user list: %v", row["setup_invite"])
	}
	if strings.Contains(rec.Body.String(), "stored_key") || strings.Contains(rec.Body.String(), "verifiers") {
		t.Fatal("the user list carries the verifiers")
	}

	if ok, msg := inviteSignIn(t, s, sink, 7800, "alice", "a1", r.Code); !ok {
		t.Fatalf("sign-in: %q", msg)
	}
	mustInvite(t, h, "super", "alice", "a1")
	mustCode(t, doReq(h, "DELETE", "/api/users/alice/invite?agency=a1", "super", ""), 200, "cancel")
	s.activityLog.Save()

	places := map[string]string{"log": lb.String(), "user list": rec.Body.String()}
	for _, f := range []string{s.config.UsersFile, s.config.WebAdminsFile} {
		b, _ := os.ReadFile(f)
		places[f] = string(b)
	}
	acts, _ := json.Marshal(s.activityLog.GetRecent(1000))
	places["activity"] = string(acts)
	for where, text := range places {
		if strings.Contains(text, r.Code) || strings.Contains(text, plain) {
			t.Fatalf("the code is in the %s", where)
		}
	}
	if !strings.Contains(lb.String(), "Setup invite created for \"alice\" [a1]") {
		t.Fatal("creation not logged")
	}
}

// A phone set up with an invite on an account that already had an enrolled
// phone raises the dashboard notice for super admins and that agency's
// admins (not another agency's).
func TestSetupInviteNoticeForAnotherPhone(t *testing.T) {
	s, sink, h := identityServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	addTestSession(s, "a2admin", "boss2", "agency_admin", "a2")
	enrollSecure(t, s, sink, 7900, "alice", "a1")
	r := mustInvite(t, h, "super", "alice", "a1")
	if ok, msg := inviteSignIn(t, s, sink, 7901, "alice", "a1", r.Code); !ok {
		t.Fatalf("sign-in: %q", msg)
	}
	for tok, want := range map[string]bool{"super": true, "a1admin": true, "a2admin": false} {
		body := doReq(h, "GET", "/api/self-enroll/notices", tok, "").Body.String()
		if got := strings.Contains(body, setupInviteNoticeID); got != want {
			t.Errorf("%s sees the notice: %v (%s)", tok, got, body)
		}
		if strings.Contains(body, selfEnrollNoticeID) {
			t.Errorf("%s: an invite shows as a self-service page entry", tok)
		}
	}
	mustCode(t, doReq(h, "POST", "/api/self-enroll/notices/dismiss", "a1admin", `{"id":"`+setupInviteNoticeID+`"}`), 200, "dismiss")
	if strings.Contains(doReq(h, "GET", "/api/self-enroll/notices", "super", "").Body.String(), setupInviteNoticeID) {
		t.Fatal("still shown after dismissing")
	}
	// A first phone raises no notice.
	addUser(s, "a1", "fred", "fred-password-12")
	r = mustInvite(t, h, "super", "fred", "a1")
	if ok, _ := inviteSignIn(t, s, sink, 7902, "fred", "a1", r.Code); !ok {
		t.Fatal("fred's sign-in")
	}
	if strings.Contains(doReq(h, "GET", "/api/self-enroll/notices", "super", "").Body.String(), "fred") {
		t.Fatal("a first phone raised the notice")
	}
}

// --- the /setup page ------------------------------------------------------------------

// /setup is public, static and served with the strict headers; nothing else
// under /setup exists.
func TestSetupPageIsPublicAndStrict(t *testing.T) {
	_, _, h := identityServer(t)
	for _, p := range []string{"/setup", "/setup/setup.js", "/setup/setup.css", "/setup/qrcode.js", "/setup/logo.png"} {
		rec := doReq(h, "GET", p, "", "")
		if rec.Code != 200 {
			t.Fatalf("%s: HTTP %d", p, rec.Code)
		}
		hd := rec.Header()
		if hd.Get("Content-Security-Policy") != setupCSP || hd.Get("Referrer-Policy") != "no-referrer" ||
			hd.Get("Cache-Control") != "no-store" || hd.Get("X-Frame-Options") != "DENY" {
			t.Fatalf("%s headers: %v", p, hd)
		}
	}
	if !strings.Contains(setupCSP, "script-src 'self';") || strings.Contains(setupCSP, "unsafe-inline") {
		t.Fatal("the policy allows inline code")
	}
	if rec := doReq(h, "GET", "/setup/../users.json", "", ""); rec.Code == 200 {
		t.Fatal("served something outside the page")
	}
	if rec := doReq(h, "GET", "/setup/other", "", ""); rec.Code != 404 {
		t.Fatalf("/setup/other: %d", rec.Code)
	}
	if rec := doReq(h, "POST", "/setup", "", ""); rec.Code == 200 {
		t.Fatal("POST /setup answered")
	}
	// The page has no inline script or style.
	b, err := os.ReadFile("web/setup.html")
	if err != nil {
		t.Fatal(err)
	}
	page := string(b)
	if regexp.MustCompile(`<script(?:\s[^>]*)?>\s*[^<\s]`).MatchString(page) || strings.Contains(page, "<style") ||
		strings.Contains(page, " style=") || strings.Contains(page, " on") && regexp.MustCompile(`\son[a-z]+=`).MatchString(page) {
		t.Fatal("setup.html has inline script or style")
	}
}
