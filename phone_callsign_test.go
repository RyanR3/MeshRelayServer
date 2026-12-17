// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Phone callsigns assigned to directory-managed accounts (phone_callsign.go).

func TestDerivePhoneCallsign(t *testing.T) {
	for _, c := range []struct{ abbr, login, want string }{
		{"ACFD", "jsmithacfd", "ACFD-JSMITH"},         // abbreviation at the end
		{"ACFD", "acfdjsmith", "ACFD-JSMITH"},         // at the start
		{"ACFD", "acfd.jsmith", "ACFD-JSMITH"},        // punctuation dropped first
		{"ACFD", "jsmith", "ACFD-JSMITH"},             // not in the login: used whole
		{"ACFD", "jsmith-acfd", "ACFD-JSMITH"},        // suffix after punctuation
		{"ACFD", "acfdjsmithacfd", "ACFD-ACFDJSMITH"}, // the end is removed, only once
		{"ACFD", "J. Smith_2", "ACFD-JSMITH2"},
		{"acfd", "JSmithACFD", "ACFD-JSMITH"},        // any letter case
		{" A.C. F|D= ", "jsmithacfd", "ACFD-JSMITH"}, // free text abbreviation
		{"ACFD", "acfd", "ACFD-ACFD"},                // abbreviation equal to the whole login
		{"ACFD", "ACFD", "ACFD-ACFD"},
		{"", "jsmithacfd", ""},     // no abbreviation
		{"--", "jsmithacfd", ""},   // nothing left of it
		{"ÉMS", "jdoe", "MS-JDOE"}, // only A-Z and 0-9 kept
		{"ACFD", "...", ""},        // no name left
		{"ACFD", "élan", "ACFD-LAN"},
		{"ACFD", "abcdefghijklmnopqrstuvwxyz0123456789", "ACFD-ABCDEFGHIJKLMNOPQRSTUVWXYZ0"}, // cut at 32
		{"ABCDEFGHIJKLMNOPQRSTUVWXYZ0123", "jsmith", "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123-J"},
		{"ABCDEFGHIJKLMNOPQRSTUVWXYZ01234", "jsmith", ""}, // no room for a name
		{"ABCDEFGHIJKLMNOPQRSTUVWXYZ012345", "jsmith", ""},
	} {
		got := derivePhoneCallsign(c.abbr, c.login)
		if got != c.want {
			t.Errorf("derive(%q, %q) = %q, want %q", c.abbr, c.login, got, c.want)
		}
		if got != "" && (!validAssignedCallsign(got) || len(got) > phoneCallsignMaxLen) {
			t.Errorf("derive(%q, %q) = %q: not ABBR-NAME", c.abbr, c.login, got)
		}
	}
	for _, bad := range []string{"", "A", "-A", "A-", "A--B", "a-B", "A-B|x", "A-B=x", "A B-C", "ABCDEFGHIJKLMNOPQRSTUVWXYZ012345-X"} {
		if validAssignedCallsign(bad) {
			t.Errorf("%q passed as an assigned callsign", bad)
		}
	}
}

// pcsServer: agencies a1 (linked to TAK Portal agency tp-1, abbreviation
// "ACFD") and a2 (tp-2, "ACSO"), the setting on, and managed accounts made
// with pcsManaged.
func pcsServer(t *testing.T) (*Server, *secSink, http.Handler) {
	t.Helper()
	s, sink, h := identityServer(t)
	s.agencies["a1"].ExternalSource, s.agencies["a1"].ExternalID = dirSyncAgencySource, "tp-1"
	s.agencies["a2"].ExternalSource, s.agencies["a2"].ExternalID = dirSyncAgencySource, "tp-2"
	pcsSetAbbr(s, "tp-1", "ACFD")
	pcsSetAbbr(s, "tp-2", "ACSO")
	pcsSetting(s, phoneCSAgencyName)
	return s, sink, h
}

// pcsSetAbbr sets the directory's abbreviation of a TAK Portal agency in
// the sync's state, as a pass does (saved, so handed to the assignments).
func pcsSetAbbr(s *Server, portal, abbr string) {
	d := &s.dsync
	d.mu.Lock()
	d.loaded = true
	if d.state.Agencies == nil {
		d.state.Agencies = map[string]*dirAgencyRec{}
	}
	if d.state.Users == nil {
		d.state.Users = map[string]*dirUserRec{}
	}
	d.state.Agencies[portal] = &dirAgencyRec{AgencyID: portal, Abbr: abbr, State: "linked"}
	save := s.dirSyncSnapshotLocked()
	d.mu.Unlock()
	save()
}

func pcsSetting(s *Server, mode string) {
	s.mu.Lock()
	c := s.config.DirectorySync.clone()
	if c == nil {
		c = &DirectorySyncConfig{}
	}
	c.PhoneCallsigns = mode
	s.config.DirectorySync = c
	s.mu.Unlock()
	s.phoneCallsignsChanged()
}

// pcsManaged adds an account the directory manages, with a phone password.
func pcsManaged(s *Server, agency, name, password string) {
	addUser(s, agency, name, password)
	u := s.users[userKey(agency, name)]
	u.ExternalSource, u.ExternalID, u.DirectoryManaged = dirSyncUserSource, "ext-"+agency+"-"+name, true
	s.phoneCallsignsChanged()
}

func pcsOf(s *Server, agency, name string) (string, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v := s.phoneCSLocked()
	k := userKey(agency, name)
	if v == nil {
		return "", ""
	}
	return v.byAccount[k], v.why[k]
}

// replyFields: the "|key=value" fields of a sign-in reply.
func replyFields(msg string) map[string][]string {
	out := map[string][]string{}
	for i, p := range strings.Split(msg, "|") {
		if i == 0 {
			continue
		}
		k, v, _ := strings.Cut(p, "=")
		out[k] = append(out[k], v)
	}
	return out
}

// Who gets a callsign and who does not, and why.
func TestPhoneCallsignAssignments(t *testing.T) {
	s, _, _ := pcsServer(t)
	pcsManaged(s, "a1", "jsmithacfd", "jsmith-password-1")
	// Two accounts that derive the same callsign: neither gets it.
	pcsManaged(s, "a1", "tjonesacfd", "tjones-password-1")
	pcsManaged(s, "a1", "acfd.tjones", "tjones-password-2")
	// Same as another account's login (any case), or its look-alike.
	pcsManaged(s, "a1", "bobacfd", "bob-password-123")
	addUser(s, "a1", "acfd-bob", "local-password-1")
	pcsManaged(s, "a1", "kimacfd", "kim-password-123")
	addUser(s, "a1", "АCFD-KIM", "local-password-2") // Cyrillic A
	// A former login of another account.
	pcsManaged(s, "a1", "annacfd", "ann-password-123")
	addUser(s, "a1", "ann2", "local-password-3")
	s.users["a1:ann2"].FormerLogins = []*FormerLogin{{Name: "acfd-ann", AgencyID: "a1", Devices: []string{"d1"}}}
	// Its own former login is no obstacle.
	pcsManaged(s, "a1", "leeacfd", "lee-password-123")
	s.users["a1:leeacfd"].FormerLogins = []*FormerLogin{{Name: "ACFD-LEE", AgencyID: "a1", Devices: []string{"d2"}}}
	// Not the directory's, a gateway, guests: nothing.
	addUser(s, "a1", "localacfd", "local-password-4")
	pcsManaged(s, "a1", "gwacfd", "gw-password-1234")
	s.lmrBridges["b1"] = &LMRBridge{ID: "b1", OwnerAgencyID: "a1", Username: "gwacfd"}
	pcsManaged(s, "a1", "guestacfd", "guest-password-1")
	s.users["a1:guestacfd"].InvitedBy = "jsmithacfd"
	// A reserved name.
	pcsSetAbbr(s, "tp-2", "Dispatch")
	pcsManaged(s, "a2", "center", "center-password-1")
	// An agency the directory has no abbreviation for.
	s.agencies["a3"] = &Agency{ID: "a3", Name: "Agency a3", MaxUsers: 100, ExternalSource: dirSyncAgencySource, ExternalID: "tp-3"}
	pcsManaged(s, "a3", "pat", "pat-password-123")
	s.phoneCallsignsChanged()

	for _, c := range []struct{ agency, name, cs, why string }{
		{"a1", "jsmithacfd", "ACFD-JSMITH", ""},
		{"a1", "tjonesacfd", "", phoneCSWhySame},
		{"a1", "acfd.tjones", "", phoneCSWhySame},
		{"a1", "bobacfd", "", phoneCSWhyLooksLike},
		{"a1", "kimacfd", "", phoneCSWhyLooksLike},
		{"a1", "annacfd", "", phoneCSWhyLooksLike},
		{"a1", "leeacfd", "ACFD-LEE", ""},
		{"a1", "localacfd", "", ""},
		{"a1", "gwacfd", "", ""},
		{"a1", "guestacfd", "", ""},
		{"a2", "center", "", phoneCSWhyReserved},
		{"a3", "pat", "", phoneCSWhyNoAbbr},
	} {
		cs, why := pcsOf(s, c.agency, c.name)
		if cs != c.cs || why != c.why {
			t.Errorf("%s [%s]: %q (%q), want %q (%q)", c.name, c.agency, cs, why, c.cs, c.why)
		}
	}

	// A mutual-aid partner's login counts too.
	pcsSetAbbr(s, "tp-2", "ACSO")
	addUser(s, "a2", "acfd-jsmith", "partner-password-1")
	s.phoneCallsignsChanged()
	if cs, _ := pcsOf(s, "a1", "jsmithacfd"); cs != "ACFD-JSMITH" {
		t.Fatalf("no link yet: %q", cs)
	}
	s.config.MutualAidFile = filepath.Join(t.TempDir(), "mutual_aid.json")
	s.mutualAidLinks["m1"] = &MutualAidLink{ID: "m1", Agencies: []string{"a1", "a2"}, Active: true}
	if err := s.saveMutualAid(); err != nil {
		t.Fatal(err)
	}
	if cs, why := pcsOf(s, "a1", "jsmithacfd"); cs != "" || why != phoneCSWhyLooksLike {
		t.Fatalf("partner login: %q %q", cs, why)
	}

	// Off: nothing at all.
	pcsSetting(s, phoneCSLogin)
	s.mu.RLock()
	off := s.phoneCSLocked()
	s.mu.RUnlock()
	if off != nil {
		t.Fatalf("setting off, assignments: %+v", off)
	}
}

// Every sign-in path of an account with an assigned callsign carries it;
// with the setting off, or for an account without one, nothing is added.
func TestPhoneCallsignSignInPaths(t *testing.T) {
	s, sink, h := pcsServer(t)
	pcsManaged(s, "a1", "jsmithacfd", "jsmith-password-1")
	pcsManaged(s, "a1", "tjonesacfd", "tjones-password-1")
	pcsManaged(s, "a1", "acfd.tjones", "tjones-password-2") // no callsign for either

	want := func(what, msg, cs string) {
		t.Helper()
		f := replyFields(msg)
		if !strings.HasPrefix(msg, "Authenticated") {
			t.Fatalf("%s: %q", what, msg)
		}
		switch {
		case cs == "" && len(f["callsign"]) != 0:
			t.Fatalf("%s: a callsign was sent: %q", what, msg)
		case cs != "" && (len(f["callsign"]) != 1 || f["callsign"][0] != cs):
			t.Fatalf("%s: want callsign %s in %q", what, cs, msg)
		}
		if len(msg) > phoneSignInReplyMax {
			t.Fatalf("%s: reply %d bytes", what, len(msg))
		}
	}
	// Password.
	ok, msg := loginWith(t, s, sink, udp(7101), "jsmithacfd", "a1", "jsmith-password-1")
	if !ok {
		t.Fatal("password sign-in")
	}
	want("password", msg, "ACFD-JSMITH")
	// One-time QR (issues a device key: devkey and callsign together).
	_, key := enrollSecure(t, s, sink, 7102, "jsmithacfd", "a1")
	// Device key.
	st, msg := secTry(t, s, sink, 7103, "jsmithacfd", "a1", key)
	if st != 1 {
		t.Fatalf("device key sign-in: %d %q", st, msg)
	}
	want("device key", msg, "ACFD-JSMITH")
	s.mu.Lock()
	tok := s.GenerateEnrollmentToken("jsmithacfd", "a1")
	s.mu.Unlock()
	st, msg = secTry(t, s, sink, 7104, "jsmithacfd", "a1", tok)
	if st != 1 || len(replyFields(msg)["devkey"]) != 1 {
		t.Fatalf("QR sign-in: %d %q", st, msg)
	}
	want("QR", msg, "ACFD-JSMITH")
	// Setup invite.
	inv := mustInvite(t, h, "super", "jsmithacfd", "a1")
	ok, msg = inviteSignIn(t, s, sink, 7105, "jsmithacfd", "a1", inv.Code)
	if !ok {
		t.Fatalf("invite sign-in: %q", msg)
	}
	want("setup invite", msg, "ACFD-JSMITH")
	// With a domain and a login hint (a former login), all fields fit.
	s.mu.Lock()
	s.config.McpttDomain = strings.Repeat("d", 60) + ".example.org"
	s.mu.Unlock()
	ok, msg = loginWith(t, s, sink, udp(7106), "jsmithacfd", "a1", "jsmith-password-1")
	if !ok || replyFields(msg)["domain"] == nil {
		t.Fatalf("with domain: %q", msg)
	}
	want("with domain", msg, "ACFD-JSMITH")

	// An account without one, and the setting off: nothing.
	ok, msg = loginWith(t, s, sink, udp(7107), "tjonesacfd", "a1", "tjones-password-1")
	if !ok {
		t.Fatal("tjones")
	}
	want("collision", msg, "")
	pcsSetting(s, phoneCSLogin)
	ok, msg = loginWith(t, s, sink, udp(7108), "jsmithacfd", "a1", "jsmith-password-1")
	if !ok {
		t.Fatal("off")
	}
	want("setting off", msg, "")
	st, msg = secTry(t, s, sink, 7109, "jsmithacfd", "a1", key)
	if st != 1 {
		t.Fatal("off, device key")
	}
	want("setting off, device key", msg, "")
}

// The field is left out rather than make the reply longer than the str
// limit, and nothing that is not ABBR-NAME is ever sent.
func TestPhoneCallsignFieldLimits(t *testing.T) {
	s, _, _ := pcsServer(t)
	pcsManaged(s, "a1", "jsmithacfd", "jsmith-password-1")
	u := s.users["a1:jsmithacfd"]
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.phoneCallsignFieldLocked(u, "Authenticated"); f != "|callsign=ACFD-JSMITH" {
		t.Fatalf("field: %q", f)
	}
	if f := s.phoneCallsignFieldLocked(u, strings.Repeat("x", phoneSignInReplyMax-10)); f != "" {
		t.Fatalf("too long, still sent: %q", f)
	}
	// A value that is not ABBR-NAME (never made, but checked).
	p := &s.phoneCS
	v := s.phoneCSLocked()
	p.mu.Lock()
	bad := *v
	bad.byAccount = map[string]string{"a1:jsmithacfd": "ACFD-J|login=x"}
	p.view = &bad
	p.mu.Unlock()
	if f := s.phoneCallsignFieldLocked(u, "Authenticated"); f != "" {
		t.Fatalf("unchecked value sent: %q", f)
	}
}

// JOIN: the assigned callsign is its account's, like a login.
func TestPhoneCallsignJoinReservation(t *testing.T) {
	s, sink, _ := pcsServer(t)
	pcsManaged(s, "a1", "jsmithacfd", "jsmith-password-1")
	addUser(s, "a1", "bob", "bob-password-123")
	addUser(s, "a1", "carol", "carol-password-1")

	// The account itself: its login first (an app that ignores the
	// field), then the assigned callsign on the same session, then a
	// reconnect from a new address under the assigned callsign.
	own := udp(7201)
	mustLogin(t, s, sink, own, "jsmithacfd", "a1", "jsmith-password-1")
	join(s, own, "jsmithacfd", 0)
	if c := s.clients["a1:jsmithacfd"]; c == nil || c.Account != "a1:jsmithacfd" {
		t.Fatalf("own login refused: %+v", c)
	}
	join(s, own, "ACFD-JSMITH", 0)
	if c := s.clients["a1:ACFD-JSMITH"]; c == nil || c.Account != "a1:jsmithacfd" {
		t.Fatalf("own assigned callsign refused: %+v", c)
	}
	moved := udp(7202)
	mustLogin(t, s, sink, moved, "jsmithacfd", "a1", "jsmith-password-1")
	join(s, moved, "ACFD-JSMITH", 1)
	if c := s.clients["a1:ACFD-JSMITH"]; c == nil || c.Addr.String() != moved.String() || c.Channel != 1 {
		t.Fatalf("reconnect under the assigned callsign: %+v", c)
	}

	// Another account: refused in any case, and a look-alike too.
	bob := udp(7203)
	mustLogin(t, s, sink, bob, "bob", "a1", "bob-password-123")
	sink.take(bob)
	for _, cs := range []string{"ACFD-JSMITH", "acfd-jsmith", "Acfd-JSmith", "АCFD-JSMITH", "ACFD–JSMITH"} {
		join(s, bob, cs, 0)
		if c := s.clients[userKey("a1", cs)]; c != nil && c.Account == "a1:bob" {
			t.Fatalf("bob joined as %q", cs)
		}
	}
	// It is not online now: refused as someone else's name all the same.
	s.mu.Lock()
	s.dropClientLocked("a1:ACFD-JSMITH")
	s.mu.Unlock()
	join(s, bob, "ACFD-JSMITH", 0)
	if c := s.clients["a1:ACFD-JSMITH"]; c != nil {
		t.Fatalf("bob joined as the offline account's assigned callsign: %+v", c)
	}
	acts := strings.Join(activityDetails(s, "join_refused"), "\n")
	if !strings.Contains(acts, "Callsign belongs to another account") {
		t.Fatalf("no refusal in the activity log: %s", acts)
	}

	// The setting off: the reservation is gone.
	pcsSetting(s, phoneCSLogin)
	join(s, bob, "ACFD-JSMITH", 0)
	if c := s.clients["a1:ACFD-JSMITH"]; c == nil || c.Account != "a1:bob" {
		t.Fatalf("setting off, still reserved: %+v", c)
	}
	// And so is the exemption: the account's phone now meets bob there.
	pcsSetting(s, phoneCSAgencyName)
	carol := udp(7204)
	mustLogin(t, s, sink, carol, "carol", "a1", "carol-password-1")
	join(s, carol, "acfd-jsmith", 0)
	if c := s.clients["a1:acfd-jsmith"]; c != nil {
		t.Fatalf("carol took it: %+v", c)
	}
	// The edge: bob is online under it from before. He is not cut off; the
	// account's phone is refused while he is ("in use by another account"),
	// and bob's next JOIN under it (another channel) is refused.
	join(s, moved, "ACFD-JSMITH", 2)
	if c := s.clients["a1:ACFD-JSMITH"]; c == nil || c.Account != "a1:bob" || c.Channel != 0 {
		t.Fatalf("while bob holds it: %+v", c)
	}
	join(s, bob, "ACFD-JSMITH", 3)
	if c := s.clients["a1:ACFD-JSMITH"]; c == nil || c.Account != "a1:bob" || c.Channel != 0 {
		t.Fatalf("bob's next JOIN under it: %+v", c)
	}
	s.mu.Lock()
	s.dropClientLocked("a1:ACFD-JSMITH") // bob's record ends (timed out, or he left)
	s.mu.Unlock()
	join(s, moved, "ACFD-JSMITH", 2)
	if c := s.clients["a1:ACFD-JSMITH"]; c == nil || c.Account != "a1:jsmithacfd" || c.Channel != 2 {
		t.Fatalf("the account's phone after bob left: %+v", c)
	}
}

// The account's own assigned callsign is never held back by the limit on
// new callsigns per session.
func TestPhoneCallsignNotHeldBackAsNew(t *testing.T) {
	s, sink, _ := pcsServer(t)
	pcsManaged(s, "a1", "jsmithacfd", "jsmith-password-1")
	own := udp(7301)
	mustLogin(t, s, sink, own, "jsmithacfd", "a1", "jsmith-password-1")
	for i := 0; i < newCallsignSessionBurst; i++ {
		join(s, own, "unit"+itoa(i), 0)
	}
	join(s, own, "unitx", 0)
	if s.clients["a1:unitx"] != nil {
		t.Fatal("the new-callsign limit did not apply (test is void)")
	}
	join(s, own, "ACFD-JSMITH", 0)
	if c := s.clients["a1:ACFD-JSMITH"]; c == nil || c.Account != "a1:jsmithacfd" {
		t.Fatalf("assigned callsign held back as new: %+v", c)
	}
}

// A changed abbreviation in the directory changes the callsign; the old one
// is free.
func TestPhoneCallsignFollowsTheAbbreviation(t *testing.T) {
	s, sink, _ := pcsServer(t)
	pcsManaged(s, "a1", "jsmithacfd", "jsmith-password-1")
	addUser(s, "a1", "bob", "bob-password-123")
	if cs, _ := pcsOf(s, "a1", "jsmithacfd"); cs != "ACFD-JSMITH" {
		t.Fatalf("before: %q", cs)
	}
	if err := s.dirSyncUpdate(func(st *dirSyncState) error {
		st.Agencies["tp-1"].Abbr = "Example Co. FD"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// "EXAMPLECOFD": not in the login, which is used whole.
	if cs, _ := pcsOf(s, "a1", "jsmithacfd"); cs != "EXAMPLECOFD-JSMITHACFD" {
		t.Fatalf("after: %q", cs)
	}
	ok, msg := loginWith(t, s, sink, udp(7401), "jsmithacfd", "a1", "jsmith-password-1")
	if !ok || replyFields(msg)["callsign"][0] != "EXAMPLECOFD-JSMITHACFD" {
		t.Fatalf("sign-in after the change: %q", msg)
	}
	bob := udp(7402)
	mustLogin(t, s, sink, bob, "bob", "a1", "bob-password-123")
	join(s, bob, "ACFD-JSMITH", 0)
	if c := s.clients["a1:ACFD-JSMITH"]; c == nil || c.Account != "a1:bob" {
		t.Fatalf("the old callsign is still reserved: %+v", c)
	}
	// A new login taking the callsign ends the assignment (both directions
	// of the rule hold after the save).
	addUser(s, "a1", "examplecofd-jsmithacfd", "local-password-1")
	if err := s.saveUsers(); err != nil {
		t.Fatal(err)
	}
	if cs, why := pcsOf(s, "a1", "jsmithacfd"); cs != "" || why != phoneCSWhyLooksLike {
		t.Fatalf("login made later: %q %q", cs, why)
	}
}

// The setting: super admins only, checked values, saved in config.json with
// the other directory sync settings (default not written), shown on the
// status page; the Users page shows the callsign or the reason.
func TestPhoneCallsignSettingAndUsersPage(t *testing.T) {
	s, _, h := identityServer(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	s.configFile = cfgPath
	s.agencies["a1"].ExternalSource, s.agencies["a1"].ExternalID = dirSyncAgencySource, "tp-1"
	pcsSetAbbr(s, "tp-1", "ACFD")
	pcsManaged(s, "a1", "jsmithacfd", "jsmith-password-1")
	pcsManaged(s, "a1", "tjonesacfd", "tjones-password-1")
	pcsManaged(s, "a1", "acfdtjones", "tjones-password-2")

	if s.phoneCallsignsOnLocked() {
		t.Fatal("on by default")
	}
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "a1admin", `{"phone_callsigns":"agency_name"}`), http.StatusForbidden, "agency admin")
	rec := doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"phone_callsigns":"ACFD"}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "phone_callsigns") {
		t.Fatalf("bad value: %d %s", rec.Code, rec.Body.String())
	}
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"phone_callsigns":"agency_name"}`), 200, "on")
	if !s.phoneCallsignsOnLocked() || s.config.DirectorySync.PhoneCallsigns != phoneCSAgencyName {
		t.Fatalf("not on: %+v", s.config.DirectorySync)
	}
	b, err := os.ReadFile(cfgPath)
	if err != nil || !strings.Contains(string(b), `"phone_callsigns": "agency_name"`) {
		t.Fatalf("config.json: %v %s", err, b)
	}
	var st struct {
		Settings map[string]interface{} `json:"settings"`
	}
	rec = doReq(h, "GET", "/api/directory-sync", "super", "")
	json.Unmarshal(rec.Body.Bytes(), &st)
	if st.Settings["phone_callsigns"] != phoneCSAgencyName {
		t.Fatalf("status: %v", st.Settings)
	}
	if acts := strings.Join(activityDetails(s, "directory_sync_settings"), "\n"); !strings.Contains(acts, "phone callsigns AGENCY-NAME") {
		t.Fatalf("activity: %s", acts)
	}

	// Read back as the server reads config.json at start.
	loaded, err := LoadConfig(cfgPath)
	if err != nil || loaded.DirectorySync == nil || loaded.DirectorySync.phoneCallsignMode() != phoneCSAgencyName {
		t.Fatalf("loaded: %v %+v", err, loaded)
	}

	// The Users page.
	var users []map[string]interface{}
	rec = doReq(h, "GET", "/api/users", "super", "")
	json.Unmarshal(rec.Body.Bytes(), &users)
	got := map[string]string{}
	for _, u := range users {
		if u["agency_id"] == "a1" {
			got[u["username"].(string)] = strings.TrimSpace(asString(u["phone_callsign"]) + " " + asString(u["phone_callsign_none"]))
		}
	}
	if got["jsmithacfd"] != "ACFD-JSMITH" || got["tjonesacfd"] != phoneCSWhySame || got["acfdtjones"] != phoneCSWhySame || got["chief"] != "" {
		t.Fatalf("Users page: %v", got)
	}

	// Back to the login name: the default is not written.
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"phone_callsigns":"login"}`), 200, "off")
	b, _ = os.ReadFile(cfgPath)
	if s.phoneCallsignsOnLocked() || strings.Contains(string(b), "phone_callsigns") {
		t.Fatalf("off: %s", b)
	}
	rec = doReq(h, "GET", "/api/users", "super", "")
	if strings.Contains(rec.Body.String(), "phone_callsign") {
		t.Fatalf("Users page with the setting off: %s", rec.Body.String())
	}
}

func asString(v interface{}) string {
	s, _ := v.(string)
	return s
}

// Through a real pass: the accounts the sync makes get ABBR-NAME from the
// abbreviation the directory holds for their agency.
func TestPhoneCallsignFromASyncPass(t *testing.T) {
	s, sink, h, _, _ := dirSyncSetup(t, akUserRec(2101, "2101fire", pFire, true), akUserRec(2102, "fire2102", pFire, true))
	approve(t, s, h, pFire, "fire")
	mustPass(t, s, "ok")
	mustCode(t, doReq(h, "PUT", "/api/directory-sync/settings", "super", `{"phone_callsigns":"agency_name"}`), 200, "on")
	// Both derive FIRE-2101 and FIRE-2102 (suffix, prefix).
	for name, want := range map[string]string{"2101fire": "FIRE-2101", "fire2102": "FIRE-2102"} {
		if cs, why := pcsOf(s, "fire", name); cs != want {
			t.Fatalf("%s: %q (%q), want %s", name, cs, why, want)
		}
	}
	_, key := enrollSecure(t, s, sink, 7501, "2101fire", "fire")
	st, msg := secTry(t, s, sink, 7502, "2101fire", "fire", key)
	if st != 1 || !strings.HasSuffix(msg, "|callsign=FIRE-2101") {
		t.Fatalf("sign-in: %d %q", st, msg)
	}
}
