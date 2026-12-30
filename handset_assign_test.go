// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// hsaServer: agency a1 with a handset login SD7U1 and two people, a phone
// signed in on the handset, joined and reported.
func hsaServer(t *testing.T) (*Server, *secSink, http.Handler, *secPhone) {
	t.Helper()
	s, sink, h := identityServer(t)
	addUser(s, "a1", "SD7U1", "handset-password-1")
	addUser(s, "a1", "jsmith", "person-password-1")
	addUser(s, "a1", "pjones", "person-password-2")
	s.users["a1:jsmith"].Name = "Jane Smith"
	s.users["a1:pjones"].Name = "Pat Jones"
	p := hsaSignIn(t, s, sink, 7701, "SD7U1", "handset-password-1", "SD7U1", "")
	hsaReport(s, sink, p)
	return s, sink, h, p
}

// hsaSignIn signs a handset in as login and JOINs as the app would: with the
// callsign offered, or cur when none is; want: the callsign offered.
func hsaSignIn(t *testing.T, s *Server, sink *secSink, port int, login, pw, cur, want string) *secPhone {
	t.Helper()
	p := &secPhone{t: t, s: s, sink: sink, addr: udp(port), client: "android 4.5.0"}
	if st := p.signIn(login, "a1", pw); st != 1 {
		t.Fatalf("sign-in of %s: %d %q", login, st, p.msg)
	}
	got := strings.Join(replyFields(p.msg)["callsign"], ",")
	if got != want {
		t.Fatalf("sign-in of %s offered %q, want %q (%q)", login, got, want, p.msg)
	}
	if got != "" {
		cur = got
	}
	join(s, p.addr, cur, 1)
	if s.clients[userKey("a1", cur)] == nil {
		t.Fatalf("JOIN as %s refused", cur)
	}
	p.recv(p.addr)
	return p
}

func hsaReport(s *Server, sink *secSink, p *secPhone) {
	s.mu.Lock()
	if c, _ := s.findClientByAddr(p.addr); c != nil {
		c.handsetAt = time.Time{}
	}
	s.mu.Unlock()
	p.sendInner(SerializeHandsetReport(hsReport(0)))
}

func hsaPost(t *testing.T, h http.Handler, tok, body string, want int) (handsetAssignJSON, string) {
	t.Helper()
	rec := doReq(h, "POST", "/api/my-agency/handsets/assign", tok, body)
	if rec.Code != want {
		t.Fatalf("assign %s as %s: %d %s, want %d", body, tok, rec.Code, rec.Body.String(), want)
	}
	var out handsetAssignJSON
	json.Unmarshal(rec.Body.Bytes(), &out)
	return out, rec.Body.String()
}

func hsaAssign(t *testing.T, h http.Handler, user, wantCS string) {
	t.Helper()
	if out, _ := hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"`+user+`"}`, 200); out.Callsign != wantCS || out.Why != "" {
		t.Fatalf("assign %q: %+v, want %s", user, out, wantCS)
	}
}

func hsaOffer(s *Server, login string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.phoneCSLocked().of(userKey("a1", login))
}

func TestHandsetCallsignDerivation(t *testing.T) {
	for _, c := range []struct{ login, name, person, abbr, want string }{
		{"SD7U1", "Jane Smith", "jsmith", "", "SD7U1-SMITH"},
		{"sd7u1", "Jane Smith", "jsmith", "", "SD7U1-SMITH"},
		{"SD7U1", "Smith, Jane", "jsmith", "", "SD7U1-SMITH"},
		{"SD7U1", "Jane Smith Jr.", "jsmith", "", "SD7U1-SMITH"},
		{"SD7U1", "Jane Smith, Jr.", "jsmith", "", "SD7U1-SMITH"},
		{"SD7U1", "Jane Smith III (Fire)", "jsmith", "", "SD7U1-SMITH"},
		{"SD7U1", "Pat O'Hara-Jones", "x", "", "SD7U1-OHARAJONES"},
		{"SD7U1", "José Núñez", "x", "", "SD7U1-NUNEZ"},
		{"SD7U1", "Smith", "x", "", "SD7U1-SMITH"},
		{"SD7U1", "", "jsmith", "", "SD7U1-JSMITH"},
		{"SD7U1", "Иван Петров", "ipetrovacfd", "ACFD", "SD7U1-IPETROV"},
		{"sd7-u.1", "Jane Smith", "x", "", "SD7-U1-SMITH"},
		{"SD7U1", "Jane " + strings.Repeat("Long", 10), "x", "", "SD7U1-LONGLONGLONGLONGLONGLONGLO"},
		{strings.Repeat("A", 31), "Jane Smith", "x", "", ""},
		{"Ж", "Jane Smith", "x", "", ""},
		{"SD7U1", "", "Ж", "", ""},
	} {
		got, why := deriveHandsetCallsign(c.login, c.name, c.person, c.abbr)
		if got != c.want || (got == "") != (why != "") || got != "" && !validHandsetCallsign(got) {
			t.Errorf("%q + %q/%q: %q (%q), want %q", c.login, c.name, c.person, got, why, c.want)
		}
	}
	for cs, ok := range map[string]bool{"SD7U1": true, "SD7-U1-SMITH": true, "sd7u1": false, "-A": false, "A-": false, "": false, "A B": false, strings.Repeat("A", 33): false} {
		if validHandsetCallsign(cs) != ok {
			t.Errorf("validHandsetCallsign(%q) = %v", cs, !ok)
		}
	}
}

// Assign: preview changes nothing, the handset is told once, signs in again
// and is SD7U1-SMITH; clear brings it back to SD7U1, then it is free again.
func TestHandsetAssignAndClear(t *testing.T) {
	s, sink, h, p := hsaServer(t)
	if out, _ := hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"jsmith","preview":true}`, 200); out.Callsign != "SD7U1-SMITH" || out.Name != "Jane Smith" || out.Why != "" {
		t.Fatalf("preview: %+v", out)
	}
	if hsaOffer(s, "SD7U1") != "" || s.users["a1:SD7U1"].HandsetUser != "" || s.users["a1:SD7U1"].HandsetUserPast {
		t.Fatal("a preview changed something")
	}
	now := time.Now()
	s.handsetCallsignTick(now)
	if m := revokedNotice(t, sink, p.addr, p); m != "" {
		t.Fatalf("told without a change: %q", m)
	}

	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	s.handsetCallsignTick(now)
	if m := revokedNotice(t, sink, p.addr, p); m != handsetSignInAgain {
		t.Fatalf("not told: %q", m)
	}
	if s.clients["a1:SD7U1"] == nil || !s.isAuthenticated(p.addr) {
		t.Fatal("the server ended the session itself")
	}
	// Once: again only after a while, and not for ever.
	told := 0
	for i := 1; i < 600; i++ {
		s.handsetCallsignTick(now.Add(time.Duration(i) * time.Second))
		if revokedNotice(t, sink, p.addr, p) != "" {
			told++
		}
	}
	if told != handsetTellMax-1 {
		t.Fatalf("told %d more times, want %d", told, handsetTellMax-1)
	}
	// The app leaves and signs in again.
	p.sendInner([]byte{PacketTypeLeave})
	p = hsaSignIn(t, s, sink, 7702, "SD7U1", "handset-password-1", "SD7U1", "SD7U1-SMITH")
	hsaReport(s, sink, p)
	s.handsetCallsignTick(now.Add(time.Hour))
	if m := revokedNotice(t, sink, p.addr, p); m != "" {
		t.Fatalf("told although it has the callsign: %q", m)
	}
	// Handsets page and console unit list.
	rec := doReq(h, "GET", "/api/my-agency/handsets", "a1admin", "")
	if b := rec.Body.String(); !strings.Contains(b, `"callsign":"SD7U1-SMITH"`) || !strings.Contains(b, `"assigned":{"username":"jsmith","name":"Jane Smith"}`) {
		t.Fatalf("handsets: %s", b)
	}
	found := false
	for _, c := range s.GetClients("a1") {
		if a, _ := c["assigned"].(*handsetPersonJSON); a != nil {
			found = c["username"] == "SD7U1-SMITH" && c["account"] == "SD7U1" && a.Username == "jsmith" && a.Name == "Jane Smith"
		}
	}
	if !found {
		t.Fatal("console unit list without the person")
	}
	if !activityHas(s, "handset_assigned", "jsmith assigned to this handset by chief, shown as SD7U1-SMITH") {
		t.Fatal("no activity entry for the assignment")
	}

	// Clear: back to the login name, offered until it was seen under it.
	hsaAssign(t, h, "", "SD7U1")
	s.handsetCallsignTick(now.Add(2 * time.Hour))
	if m := revokedNotice(t, sink, p.addr, p); m != handsetSignInAgain {
		t.Fatalf("clear: not told: %q", m)
	}
	hsaReport(s, sink, p) // still under the old callsign
	if !s.users["a1:SD7U1"].HandsetUserPast {
		t.Fatal("mark gone before the handset was back")
	}
	p.sendInner([]byte{PacketTypeLeave})
	p = hsaSignIn(t, s, sink, 7703, "SD7U1", "handset-password-1", "SD7U1-SMITH", "SD7U1")
	hsaReport(s, sink, p)
	if u := s.users["a1:SD7U1"]; u.HandsetUserPast || u.HandsetUser != "" || hsaOffer(s, "SD7U1") != "" {
		t.Fatalf("after it is back: %+v", u)
	}
	hsaSignIn(t, s, sink, 7704, "SD7U1", "handset-password-1", "SD7U1", "")
	if !activityHas(s, "handset_unassigned", "jsmith is no longer assigned to this handset: cleared by chief") {
		t.Fatal("no activity entry for the clear")
	}
}

// A callsign the handset does not take (set by its device management): asked
// once per change, never again after it signed in with the offer.
func TestHandsetThatKeepsItsCallsignIsNotAskedAgain(t *testing.T) {
	s, sink, h, _ := hsaServer(t)
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	p := &secPhone{t: t, s: s, sink: sink, addr: udp(7710)}
	p.signIn("SD7U1", "a1", "handset-password-1")
	join(s, p.addr, "SD7U1", 1)
	hsaReport(s, sink, p)
	p.recv(p.addr)
	for i := 0; i < 5; i++ {
		s.handsetCallsignTick(time.Now().Add(time.Duration(i) * time.Hour))
	}
	if m := revokedNotice(t, sink, p.addr, p); m != "" {
		t.Fatalf("asked again: %q", m)
	}
}

// The notice waits for a transmission, a call, an emergency and (a minute at
// most) for the others on the channel.
func TestHandsetSignInAgainWaits(t *testing.T) {
	s, sink, h, p := hsaServer(t)
	other := hsaSignIn(t, s, sink, 7720, "pjones", "person-password-2", "pjones", "")
	c, o := s.clients["a1:SD7U1"], s.clients["a1:pjones"]
	_ = other
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	now := time.Now()
	quiet := func(what string, at time.Time) {
		t.Helper()
		s.handsetCallsignTick(at)
		if m := revokedNotice(t, sink, p.addr, p); m != "" {
			t.Fatalf("%s: told: %q", what, m)
		}
	}
	s.noteSeen(c, now)
	quiet("transmitting", now)
	now = now.Add(3 * time.Second)
	for i := 0; i < 4; i++ {
		c.direct.note(now.Add(time.Duration(i) * 20 * time.Millisecond))
	}
	quiet("in a call", now.Add(time.Second))
	now = now.Add(10 * time.Second)
	c.direct.note(now) // one packet alone is a message, not audio
	s.emergMu.Lock()
	if s.emergCalls == nil {
		s.emergCalls = map[string]map[string]*emergencyCall{}
	}
	s.emergCalls["a1"] = map[string]*emergencyCall{"SD7U1": {}}
	s.emergMu.Unlock()
	quiet("emergency", now)
	s.emergMu.Lock()
	delete(s.emergCalls, "a1")
	s.emergMu.Unlock()
	start := now
	for now.Sub(start) < handsetListenWait-2*time.Second {
		now = now.Add(time.Second)
		s.noteSeen(o, now)
		quiet("listening", now)
	}
	now = start.Add(handsetListenWait + time.Second)
	s.noteSeen(o, now)
	s.handsetCallsignTick(now)
	if m := revokedNotice(t, sink, p.addr, p); m != handsetSignInAgain {
		t.Fatalf("never told on a busy channel: %q", m)
	}
}

// The callsign is the handset account's own: nobody else may JOIN with it or
// a look-alike; one that is taken is refused with the reason.
func TestHandsetCallsignOwnershipAndCollisions(t *testing.T) {
	s, sink, h, _ := hsaServer(t)
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	q := &secPhone{t: t, s: s, sink: sink, addr: udp(7730)}
	q.signIn("pjones", "a1", "person-password-2")
	for _, cs := range []string{"SD7U1-SMITH", "sd7u1-smith", "SD7U1-ＳMITH"} {
		join(s, q.addr, cs, 1)
		if s.clients[userKey("a1", cs)] != nil {
			t.Fatalf("another account took %q", cs)
		}
	}
	// The handset's account may still use its login.
	hsaSignIn(t, s, sink, 7731, "SD7U1", "handset-password-1", "SD7U1", "SD7U1-SMITH")
	r := &secPhone{t: t, s: s, sink: sink, addr: udp(7732)}
	r.signIn("SD7U1", "a1", "handset-password-1")
	join(s, r.addr, "SD7U1", 1)
	if c := s.clients["a1:SD7U1"]; c == nil || c.Addr.String() != r.addr.String() {
		t.Fatal("the handset may not use its login")
	}

	// Taken: another account's login; its look-alike; a unit online under it.
	hsaAssign(t, h, "", "SD7U1")
	addUser(s, "a1", "sd7u1-jones", "other-password-1")
	s.phoneCallsignsChanged()
	if out, _ := hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"pjones","preview":true}`, 200); !strings.Contains(out.Why, "SD7U1-JONES is, or looks like, another account's login name") {
		t.Fatalf("preview of a taken name: %+v", out)
	}
	if _, b := hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"pjones"}`, 409); !strings.Contains(b, "another account's login name") {
		t.Fatalf("refusal: %s", b)
	}
	if u := s.users["a1:SD7U1"]; u.HandsetUser != "" || !u.HandsetUserPast {
		t.Fatalf("a refusal changed the account: %+v", u)
	}
	delete(s.users, "a1:sd7u1-jones")
	s.phoneCallsignsChanged()
	join(s, q.addr, "SD7U1-JONES", 1)
	if s.clients["a1:SD7U1-JONES"] == nil {
		t.Fatal("test: free name refused")
	}
	if _, b := hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"pjones"}`, 409); !strings.Contains(b, "another unit is online as SD7U1-JONES") {
		t.Fatalf("online elsewhere: %s", b)
	}
	// Taken later (the person's name changes): the login is offered, the page says why.
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	addUser(s, "a1", "SD7U1-BROWN", "other-password-1")
	s.users["a1:jsmith"].Name = "Jane Brown"
	s.phoneCallsignsChanged()
	if cs := hsaOffer(s, "SD7U1"); cs != "SD7U1" {
		t.Fatalf("offered %q", cs)
	}
	if b := doReq(h, "GET", "/api/my-agency/handsets", "a1admin", "").Body.String(); !strings.Contains(b, "SD7U1-BROWN is, or looks like, another account's login name") {
		t.Fatalf("the page does not say why: %s", b)
	}
}

// With the directory's AGENCY-NAME setting on, the assignment wins; cleared,
// the handset gets its AGENCY-NAME callsign back. Other accounts are not
// touched either way.
func TestHandsetAssignmentWinsOverAgencyName(t *testing.T) {
	s, _, h := pcsServer(t)
	pcsManaged(s, "a1", "sd7u1acfd", "handset-password-1")
	pcsManaged(s, "a1", "jsmithacfd", "person-password-1")
	u := s.users["a1:sd7u1acfd"]
	s.handsets.put("a1", &handsetEntry{Login: "sd7u1acfd", Callsign: "ACFD-SD7U1", Report: *hsReport(0), At: time.Now()})
	if cs, _ := pcsOf(s, "a1", "sd7u1acfd"); cs != "ACFD-SD7U1" {
		t.Fatalf("before: %q", cs)
	}
	// No display name: the login name without the agency's abbreviation.
	out, _ := hsaPost(t, h, "a1admin", `{"login":"sd7u1acfd","user":"jsmithacfd"}`, 200)
	if out.Callsign != "SD7U1ACFD-JSMITH" {
		t.Fatalf("assigned: %+v", out)
	}
	if cs, _ := pcsOf(s, "a1", "jsmithacfd"); cs != "ACFD-JSMITH" {
		t.Fatalf("the person's own phone: %q", cs)
	}
	hsaPost(t, h, "a1admin", `{"login":"sd7u1acfd","user":""}`, 200)
	if cs, _ := pcsOf(s, "a1", "sd7u1acfd"); cs != "ACFD-SD7U1" || !u.HandsetUserPast {
		t.Fatalf("cleared: %q", cs)
	}
	// The setting off: only the handset with a mark is offered anything.
	pcsSetting(s, phoneCSLogin)
	if cs, _ := pcsOf(s, "a1", "sd7u1acfd"); cs != "SD7U1ACFD" {
		t.Fatalf("setting off: %q", cs)
	}
	if cs, why := pcsOf(s, "a1", "jsmithacfd"); cs != "" || why != "" {
		t.Fatalf("setting off, another account: %q %q", cs, why)
	}
	u.HandsetUserPast = false
	s.phoneCallsignsChanged()
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.phoneCSLocked() != nil {
		t.Fatal("assignments worked out with nothing to work out")
	}
}

// Renames keep the link, a move or delete ends it, a disabled person stays.
func TestHandsetAssignmentFollowsAccounts(t *testing.T) {
	s, _, h, _ := hsaServer(t)
	put := func(name, body string) {
		t.Helper()
		mustCode(t, doReq(h, "PUT", "/api/users/"+name+"?agency=a1", "super", body), 200, name+" "+body)
	}
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	put("jsmith", `{"new_username":"jsmith2"}`)
	if u := s.users["a1:SD7U1"]; u.HandsetUser != "jsmith2" || hsaOffer(s, "SD7U1") != "SD7U1-SMITH" {
		t.Fatalf("person renamed: %+v", u)
	}
	put("jsmith2", `{"name":"Jane Brown"}`)
	if cs := hsaOffer(s, "SD7U1"); cs != "SD7U1-BROWN" {
		t.Fatalf("display name changed: %q", cs)
	}
	put("SD7U1", `{"new_username":"SD7U9"}`)
	if u := s.users["a1:SD7U9"]; u == nil || u.HandsetUser != "jsmith2" || hsaOffer(s, "SD7U9") != "SD7U9-BROWN" {
		t.Fatalf("handset renamed: %+v", u)
	}
	// Disabled: still assigned.
	s.mu.Lock()
	s.users["a1:jsmith2"].Disabled = &AccountDisabled{At: time.Now().UTC().Format(time.RFC3339)}
	s.saveUsers()
	s.mu.Unlock()
	if cs := hsaOffer(s, "SD7U9"); cs != "SD7U9-BROWN" {
		t.Fatalf("person disabled: %q", cs)
	}
	// Listed although no handset of that login reported since the start.
	if b := doReq(h, "GET", "/api/my-agency/handsets", "a1admin", "").Body.String(); !strings.Contains(b, `"name":"Jane Brown","disabled":true`) || !strings.Contains(b, `"no_report":true`) {
		t.Fatalf("list: %s", b)
	}
	// The person moves: still theirs.
	s.users["a1:jsmith2"].Disabled = nil
	put("jsmith2", `{"new_agency_id":"a2"}`)
	if s.users["a2:jsmith2"] == nil {
		t.Fatal("test: the person did not move")
	}
	if u := s.users["a1:SD7U9"]; u.HandsetUser != "jsmith2" || u.HandsetUserAgency != "a2" || hsaOffer(s, "SD7U9") != "SD7U9-BROWN" {
		t.Fatalf("person moved: %+v", u)
	}
	// The person is deleted.
	hsaPost(t, h, "a1admin", `{"login":"SD7U9","user":"pjones"}`, 200)
	mustCode(t, doReq(h, "DELETE", "/api/users/pjones?agency=a1", "super", ""), 200, "delete")
	if u := s.users["a1:SD7U9"]; u.HandsetUser != "" || !u.HandsetUserPast {
		t.Fatalf("person deleted: %+v", u)
	}
	if !activityHas(s, "handset_unassigned", "pjones is no longer assigned to this handset: the account was deleted") {
		t.Fatal("delete not logged")
	}
	// Saved: a restart reads the same.
	s2, _ := newSecTestServer(t)
	s2.config.UsersFile = s.config.UsersFile
	s2.loadUsers()
	if u := s2.users["a1:SD7U9"]; u == nil || !u.HandsetUserPast {
		t.Fatalf("after a restart: %+v", u)
	}
}

func TestHandsetAssignPermissions(t *testing.T) {
	s, _, h, _ := hsaServer(t)
	addTestSession(s, "desk", "desk1", "dispatch", "a1")
	addTestSession(s, "a2admin", "other", "agency_admin", "a2")
	s.users["a1:bigboss"] = &UserAccount{Username: "bigboss", Name: "Big Boss", AgencyID: "a1", Role: "super_admin"}
	exp := time.Now().Add(time.Hour)
	s.users["a1:guest7"] = &UserAccount{Username: "guest7", AgencyID: "a1", InvitedBy: "jsmith", GuestExpiresAt: &exp}
	body := `{"login":"SD7U1","user":"jsmith"}`
	if rec := doReq(h, "POST", "/api/my-agency/handsets/assign", "desk", body); rec.Code < 400 {
		t.Fatalf("a dispatcher may assign: %d", rec.Code)
	}
	hsaPost(t, h, "a2admin", body, 404)
	hsaPost(t, h, "a2admin", `{"agency_id":"a1","login":"SD7U1","user":"jsmith"}`, 404) // its own agency only
	hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"nobody"}`, 404)
	hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"jsmith","user_agency":"a2"}`, 404)
	hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"bigboss"}`, 404) // not shown to agency admins
	hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"SD7U1"}`, 400)
	hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"guest7"}`, 400)
	hsaPost(t, h, "a1admin", `{"login":"pjones","user":"jsmith"}`, 404) // no handset
	if s.users["a1:SD7U1"].HandsetUser != "" || s.users["a1:pjones"].HandsetUser != "" {
		t.Fatal("a refused request changed something")
	}
	if out, _ := hsaPost(t, h, "super", `{"agency_id":"a1","login":"SD7U1","user":"bigboss"}`, 200); out.Callsign != "SD7U1-BOSS" {
		t.Fatalf("super admin: %+v", out)
	}
	// One person, two handsets.
	addUser(s, "a1", "SD7U2", "handset-password-2")
	s.handsets.put("a1", &handsetEntry{Login: "SD7U2", Callsign: "SD7U2", Report: *hsReport(0), At: time.Now()})
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	if out, _ := hsaPost(t, h, "a1admin", `{"login":"SD7U2","user":"jsmith"}`, 200); out.Callsign != "SD7U2-SMITH" {
		t.Fatalf("second handset: %+v", out)
	}
}

func TestHandsetAssignmentExportImport(t *testing.T) {
	s, _, h, _ := hsaServer(t)
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	for _, drop := range []bool{false, true} {
		p, err := s.buildExport("a1", false, "root")
		if err != nil {
			t.Fatal(err)
		}
		if drop { // the file came without the person
			var keep []*UserAccount
			for _, u := range p.Users {
				if u.Username != "jsmith" {
					keep = append(keep, u)
				}
			}
			p.Users = keep
		}
		dst, _ := newSecTestServer(t)
		delete(dst.agencies, "a1")
		if _, _, err := dst.applyImport(p, allOn, "", "admin"); err != nil {
			t.Fatal(err)
		}
		u := dst.users["a1:SD7U1"]
		want, cs := "jsmith", "SD7U1-SMITH"
		if drop {
			want, cs = "", "SD7U1"
		}
		if u == nil || u.HandsetUser != want || u.HandsetUserPast != drop || hsaOffer(dst, "SD7U1") != cs {
			t.Fatalf("drop %v: %+v, offers %q", drop, u, hsaOffer(dst, "SD7U1"))
		}
	}
	if s.users["a1:SD7U1"].HandsetUser != "jsmith" {
		t.Fatal("the export changed the server")
	}
}
