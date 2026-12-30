// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"net/http"
)

func ccPost(t *testing.T, h http.Handler, tok, body string, want int) (callsignJSON, string) {
	t.Helper()
	rec := doReq(h, "POST", "/api/my-agency/callsign", tok, body)
	if rec.Code != want {
		t.Fatalf("callsign %s as %s: %d %s, want %d", body, tok, rec.Code, rec.Body.String(), want)
	}
	var out callsignJSON
	json.Unmarshal(rec.Body.Bytes(), &out)
	return out, rec.Body.String()
}

func ccSet(t *testing.T, h http.Handler, user, cs, automatic string) {
	t.Helper()
	out, _ := ccPost(t, h, "a1admin", `{"username":"`+user+`","callsign":"`+cs+`"}`, 200)
	if out.Callsign != strings.ToUpper(cs) || out.Automatic != automatic || out.Why != "" {
		t.Fatalf("set %s to %q: %+v, want automatic %q", user, cs, out, automatic)
	}
}

func ccUser(s *Server, agency, name string) map[string]interface{} {
	for _, u := range s.GetUsers(agency, "super_admin", "", "root", "") {
		if u["username"] == name {
			return u
		}
	}
	return nil
}

// An ordinary phone: told, signs in again under the custom callsign, and
// after a clear goes back to its login name, without ever sending a report.
func TestCustomCallsignOrdinaryPhone(t *testing.T) {
	s, sink, h, _ := hsaServer(t)
	p := hsaSignIn(t, s, sink, 8101, "jsmith", "person-password-1", "jsmith", "")
	out, _ := ccPost(t, h, "a1admin", `{"username":"jsmith","callsign":" medic-1 ","preview":true}`, 200)
	if out.Callsign != "MEDIC-1" || out.Automatic != "JSMITH" || out.Phones != 1 || s.users["a1:jsmith"].CustomCallsign != "" || hsaOffer(s, "jsmith") != "" {
		t.Fatalf("preview: %+v", out)
	}
	ccSet(t, h, "jsmith", "medic-1", "JSMITH")
	now := time.Now()
	s.handsetCallsignTick(now)
	if m := revokedNotice(t, sink, p.addr, p); m != "" {
		t.Fatalf("told at once, a call could be on: %q", m)
	}
	now = now.Add(10 * time.Second)
	s.handsetCallsignTick(now)
	if m := revokedNotice(t, sink, p.addr, p); m != phoneSignInAgain {
		t.Fatalf("not told: %q", m)
	}
	// Its LEAVE is lost: the unit under the old name goes all the same.
	p = hsaSignIn(t, s, sink, 8102, "jsmith", "person-password-1", "jsmith", "MEDIC-1")
	if got := hsrUnits(s, "jsmith"); got != "MEDIC-1" {
		t.Fatalf("units: %s", got)
	}
	if u := s.users["a1:jsmith"]; len(u.HandsetNames) != 1 || u.HandsetNames[0] != "MEDIC-1" {
		t.Fatalf("names: %+v", u.HandsetNames)
	}
	// Nobody else may take it.
	q := &secPhone{t: t, s: s, sink: sink, addr: udp(8103)}
	q.signIn("pjones", "a1", "person-password-2")
	join(s, q.addr, "medic-1", 1)
	if s.clients["a1:medic-1"] != nil {
		t.Fatal("another account took the custom callsign")
	}
	// No row on the Handsets page: it is no handset.
	if b := doReq(h, "GET", "/api/my-agency/handsets", "a1admin", "").Body.String(); strings.Contains(b, "jsmith") || strings.Contains(b, "MEDIC-1") {
		t.Fatalf("handsets: %s", b)
	}
	if u := ccUser(s, "a1", "jsmith"); u["custom_callsign"] != "MEDIC-1" || u["phone_callsign"] != "MEDIC-1" || u["callsign_automatic"] != "JSMITH" {
		t.Fatalf("users entry: %v", u)
	}

	ccSet(t, h, "jsmith", "", "JSMITH")
	s.handsetCallsignTick(now.Add(time.Minute))
	if m := revokedNotice(t, sink, p.addr, p); m != phoneSignInAgain {
		t.Fatalf("clear: not told: %q", m)
	}
	p.sendInner([]byte{PacketTypeLeave})
	p = hsaSignIn(t, s, sink, 8104, "jsmith", "person-password-1", "MEDIC-1", "JSMITH")
	if u := s.users["a1:jsmith"]; u.HandsetUserPast || hsaOffer(s, "jsmith") != "" {
		t.Fatalf("after it is back: %+v", u)
	}
	// From here on its own choice counts again.
	p.sendInner([]byte{PacketTypeLeave})
	hsaSignIn(t, s, sink, 8105, "jsmith", "person-password-1", "SMITTY", "")
	s.handsetCallsignTick(now.Add(time.Hour))
	if !activityHas(s, "callsign_changed", "Callsign set to MEDIC-1 by chief") || !activityHas(s, "callsign_changed", "Custom callsign MEDIC-1 removed by chief: automatic again") {
		t.Fatal("no activity entries")
	}

	// Set and cleared before a phone took it: the phone keeps its own.
	ccSet(t, h, "pjones", "RESCUE-1", "PJONES")
	ccSet(t, h, "pjones", "", "")
	hsaSignIn(t, s, sink, 8106, "pjones", "person-password-2", "Patty", "")
}

// Only an app that connects again by itself is asked to; the others take the
// callsign at their next sign-in.
func TestCustomCallsignAsksOnlyPhonesThatComeBack(t *testing.T) {
	for client, want := range map[string]bool{"android 4.5.0": true, "ios 1.4.0": false, "ios": false, "atak-plugin": false, "": false} {
		s, sink, h, _ := hsaServer(t)
		p := &secPhone{t: t, s: s, sink: sink, addr: udp(8111), client: client}
		p.signIn("jsmith", "a1", "person-password-1")
		join(s, p.addr, "jsmith", 1)
		p.recv(p.addr)
		ccSet(t, h, "jsmith", "MEDIC-1", "JSMITH")
		s.handsetCallsignTick(time.Now().Add(time.Minute))
		if got := revokedNotice(t, sink, p.addr, p) != ""; got != want {
			t.Errorf("%q asked: %v, want %v", client, got, want)
		}
		// Taken, then cleared: the same.
		p.signIn("jsmith", "a1", "person-password-1")
		if got := strings.Join(replyFields(p.msg)["callsign"], ","); got != "MEDIC-1" {
			t.Fatalf("%q offered %q", client, got)
		}
		join(s, p.addr, "MEDIC-1", 1)
		p.recv(p.addr)
		ccSet(t, h, "jsmith", "", "JSMITH")
		s.handsetCallsignTick(time.Now().Add(time.Hour))
		if got := revokedNotice(t, sink, p.addr, p) != ""; got != want {
			t.Errorf("%q asked after a clear: %v, want %v", client, got, want)
		}
	}
}

// An ordinary phone is not interrupted while it talks or is in a call.
func TestCustomCallsignWaitsForACall(t *testing.T) {
	s, sink, h, _ := hsaServer(t)
	p := hsaSignIn(t, s, sink, 8121, "jsmith", "person-password-1", "jsmith", "")
	ccSet(t, h, "jsmith", "MEDIC-1", "JSMITH")
	c := s.clients["a1:jsmith"]
	now := time.Now()
	for i := 0; i < 1000; i++ { // 20 s of a call
		now = now.Add(20 * time.Millisecond)
		c.direct.note(now)
		if i%25 == 0 {
			s.handsetCallsignTick(now)
		}
	}
	if m := revokedNotice(t, sink, p.addr, p); m != "" {
		t.Fatalf("told during a call: %q", m)
	}
	s.handsetCallsignTick(now.Add(time.Minute))
	if m := revokedNotice(t, sink, p.addr, p); m == "" {
		t.Fatal("not told after the call")
	}
}

// On a handset: before the assigned person's name, who stays assigned.
func TestCustomCallsignOnAHandset(t *testing.T) {
	s, sink, h, p := hsaServer(t)
	again := func(port int, cur, want string) {
		t.Helper()
		p.sendInner([]byte{PacketTypeLeave})
		p = hsaSignIn(t, s, sink, port, "SD7U1", "handset-password-1", cur, want)
		hsaReport(s, sink, p)
	}
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	again(8131, "SD7U1", "SD7U1-SMITH")
	ccSet(t, h, "SD7U1", "ENGINE-7", "SD7U1-SMITH")
	s.handsetCallsignTick(time.Now())
	if m := revokedNotice(t, sink, p.addr, p); m != handsetSignInAgain {
		t.Fatalf("not told: %q", m)
	}
	again(8132, "SD7U1-SMITH", "ENGINE-7")
	r := hsrRow(t, h, "SD7U1")
	if r.Callsign != "ENGINE-7" || r.Assigned == nil || r.Assigned.Username != "jsmith" || r.AssignedWhy != "" || r.Custom != "ENGINE-7" || r.Automatic != "SD7U1-SMITH" {
		t.Fatalf("row: %+v", r)
	}
	// Another person: the custom callsign stays, the automatic name follows.
	if out, _ := hsaPost(t, h, "a1admin", `{"login":"SD7U1","user":"pjones"}`, 200); out.Callsign != "ENGINE-7" || out.Custom != "ENGINE-7" || out.Automatic != "SD7U1-JONES" || out.Why != "" {
		t.Fatalf("assign under a custom callsign: %+v", out)
	}
	s.handsetCallsignTick(time.Now().Add(time.Hour))
	if m := revokedNotice(t, sink, p.addr, p); m != "" {
		t.Fatalf("told although nothing it shows changed: %q", m)
	}
	// A packet with one of its former names is still from this unit.
	if got := hsrUnits(s, "SD7U1"); got != "ENGINE-7" {
		t.Fatalf("units: %s", got)
	}
	s.mu.Lock()
	if c := s.handsetOldNameLocked("a1", "SD7U1-SMITH", p.addr); c == nil || c.Username != "ENGINE-7" {
		t.Fatalf("former name: %+v", c)
	}
	s.mu.Unlock()
	// Cleared: the person's name; then nobody: the login name.
	ccSet(t, h, "SD7U1", "", "SD7U1-JONES")
	again(8133, "ENGINE-7", "SD7U1-JONES")
	ccSet(t, h, "SD7U1", "ENGINE-7", "SD7U1-JONES")
	again(8134, "SD7U1-JONES", "ENGINE-7")
	hsaAssign(t, h, "", "ENGINE-7")
	ccSet(t, h, "SD7U1", "", "SD7U1")
	again(8135, "ENGINE-7", "SD7U1")
	again(8136, "SD7U1", "")
	// Its plain login name as the custom one hides the person's name.
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	ccSet(t, h, "SD7U1", "sd7u1", "SD7U1-SMITH")
	again(8137, "SD7U1-SMITH", "SD7U1")
	if u := s.users["a1:SD7U1"]; hasString(u.HandsetNames, "SD7U1") {
		t.Fatalf("its login name kept as a given one: %+v", u.HandsetNames)
	}
}

// Before the directory's AGENCY-NAME, on an account the directory manages;
// a pass leaves it alone, and it settles a collision of automatic names.
func TestCustomCallsignOnADirectoryAccount(t *testing.T) {
	s, sink, h := pcsServer(t)
	pcsManaged(s, "a1", "jsmithacfd", "person-password-1")
	pcsManaged(s, "a1", "acfdjsmith", "person-password-2")
	if cs, _ := pcsOf(s, "a1", "jsmithacfd"); cs != "" {
		t.Fatalf("a collision gave %q", cs)
	}
	ccSet(t, h, "jsmithacfd", "MEDIC-1", "JSMITHACFD")
	if cs, _ := pcsOf(s, "a1", "jsmithacfd"); cs != "MEDIC-1" {
		t.Fatalf("offered %q", cs)
	}
	if cs, _ := pcsOf(s, "a1", "acfdjsmith"); cs != "ACFD-JSMITH" {
		t.Fatalf("the other account: %q", cs)
	}
	hsaSignIn(t, s, sink, 8141, "jsmithacfd", "person-password-1", "jsmithacfd", "MEDIC-1")
	s.mu.Lock()
	delete(s.users, "a1:acfdjsmith")
	s.mu.Unlock()
	s.phoneCallsignsChanged()
	ccSet(t, h, "jsmithacfd", "", "ACFD-JSMITH")
	hsaSignIn(t, s, sink, 8142, "jsmithacfd", "person-password-1", "MEDIC-1", "ACFD-JSMITH")
	if u := s.users["a1:jsmithacfd"]; u.HandsetUserPast {
		t.Fatal("mark left")
	}
	// The setting off: back to the login name, from the AGENCY-NAME too.
	ccSet(t, h, "jsmithacfd", "ACFD-JSMITH", "ACFD-JSMITH")
	hsaSignIn(t, s, sink, 8143, "jsmithacfd", "person-password-1", "MEDIC-1", "ACFD-JSMITH")
	pcsSetting(s, phoneCSLogin)
	ccSet(t, h, "jsmithacfd", "", "JSMITHACFD")
	hsaSignIn(t, s, sink, 8144, "jsmithacfd", "person-password-1", "ACFD-JSMITH", "JSMITHACFD")
}

func TestCustomCallsignSurvivesASyncPass(t *testing.T) {
	s, _, h, _, _ := dirSyncSetup(t, akUserRec(2101, "2101fire", pFire, true))
	approve(t, s, h, pFire, "fire")
	mustPass(t, s, "ok")
	ccPost(t, h, "super", `{"agency_id":"fire","username":"2101fire","callsign":"MEDIC-1"}`, 200)
	mustPass(t, s, "ok")
	if u := s.users["fire:2101fire"]; u.CustomCallsign != "MEDIC-1" {
		t.Fatalf("after a pass: %q", u.CustomCallsign)
	}
	// The directory still owns the login name.
	if rec := doReq(h, "PUT", "/api/users/2101fire?agency=fire", "super", `{"new_username":"other"}`); rec.Code != 409 {
		t.Fatalf("rename: %d", rec.Code)
	}
}

func TestCustomCallsignRefusals(t *testing.T) {
	s, sink, h, _ := hsaServer(t)
	hsaSignIn(t, s, sink, 8151, "pjones", "person-password-2", "LADDER-9", "")
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	ccSet(t, h, "pjones", "MEDIC-1", "PJONES")
	for cs, want := range map[string]string{
		"MEDIC-1":         "MEDIC-1 is already another account's callsign",
		"SD7U1-SMITH":     "already another account's callsign",
		"PJONES":          "is, or looks like, another account's login name",
		"SERVER-NOTICE":   "is a reserved name",
		"DISPATCH-CENTER": "is a reserved name",
		"LADDER-9":        "another unit is online as LADDER-9 now",
	} {
		_, b := ccPost(t, h, "a1admin", `{"username":"jsmith","callsign":"`+cs+`"}`, 409)
		if !strings.Contains(b, want) {
			t.Errorf("%s: %s, want %q", cs, b, want)
		}
	}
	for _, cs := range []string{"-A", "A-", "A B", "A_B", "É1", "A|B", strings.Repeat("A", 33)} {
		ccPost(t, h, "a1admin", `{"username":"jsmith","callsign":"`+cs+`"}`, 400)
	}
	if u := s.users["a1:jsmith"]; u.CustomCallsign != "" || u.HandsetUserPast || hsaOffer(s, "jsmith") != "" {
		t.Fatalf("a refusal changed it: %+v", u)
	}
	// Who.
	addUser(s, "a2", "mlee", "person-password-3")
	ccPost(t, h, "a1admin", `{"agency_id":"a2","username":"mlee","callsign":"MEDIC-2"}`, 404)
	ccPost(t, h, "super", `{"agency_id":"a2","username":"mlee","callsign":"MEDIC-2"}`, 200)
	s.mu.Lock()
	s.users["a1:jsmith"].Role = "super_admin"
	s.mu.Unlock()
	ccPost(t, h, "a1admin", `{"username":"jsmith","callsign":"MEDIC-3"}`, 404)
	soon := time.Now().Add(time.Hour)
	s.mu.Lock()
	s.users["a1:jsmith"].Role, s.users["a1:jsmith"].GuestExpiresAt = "user", &soon
	s.mu.Unlock()
	ccPost(t, h, "a1admin", `{"username":"jsmith","callsign":"MEDIC-3"}`, 400)
	if rec := doReq(h, "POST", "/api/my-agency/callsign", "", `{"username":"pjones","callsign":""}`); rec.Code != 401 {
		t.Fatalf("not signed in: %d", rec.Code)
	}
}

// It follows a rename and a move, a restart and an export; one that collides
// where the account goes is kept, not offered, and said to be so.
func TestCustomCallsignFollowsTheAccount(t *testing.T) {
	s, _, h, _ := hsaServer(t)
	addUser(s, "a2", "mlee", "person-password-3")
	ccPost(t, h, "super", `{"agency_id":"a2","username":"mlee","callsign":"MEDIC-1"}`, 200)
	ccSet(t, h, "jsmith", "MEDIC-1", "JSMITH")
	mustCode(t, doReq(h, "PUT", "/api/users/jsmith?agency=a1", "super", `{"new_username":"jsmyth"}`), 200, "rename")
	if hsaOffer(s, "jsmyth") != "MEDIC-1" {
		t.Fatal("lost by a rename")
	}
	mustCode(t, doReq(h, "PUT", "/api/users/jsmyth?agency=a1", "super", `{"new_agency_id":"a2"}`), 200, "move")
	u := ccUser(s, "a2", "jsmyth")
	if u["custom_callsign"] != "MEDIC-1" || u["custom_callsign_why"] != "MEDIC-1 is already another account's callsign" || u["phone_callsign"] != "JSMYTH" || u["callsign_automatic"] != "JSMYTH" {
		t.Fatalf("moved into a collision: %v", u)
	}
	if cs, _ := pcsOf(s, "a2", "mlee"); cs == "MEDIC-1" {
		t.Fatal("one of two accounts with the same callsign got it")
	}
	ccPost(t, h, "super", `{"agency_id":"a2","username":"mlee","callsign":""}`, 200)
	if cs, _ := pcsOf(s, "a2", "jsmyth"); cs != "MEDIC-1" {
		t.Fatalf("free again: %q", cs)
	}
	b, _ := json.Marshal(s.users["a2:jsmyth"])
	var back UserAccount
	if json.Unmarshal(b, &back); back.CustomCallsign != "MEDIC-1" {
		t.Fatalf("stored: %s", b)
	}

	p, err := s.buildExport("a2", false, "root")
	if err != nil {
		t.Fatal(err)
	}
	dst, _ := newSecTestServer(t)
	delete(dst.agencies, "a2")
	if _, _, err := dst.applyImport(p, allOn, "", "admin"); err != nil {
		t.Fatal(err)
	}
	if cs, _ := pcsOf(dst, "a2", "jsmyth"); cs != "MEDIC-1" {
		t.Fatalf("imported: %q", cs)
	}
	for _, bad := range []string{"medic", "A|callsign=B", "A-"} {
		x := *p.Users[0]
		x.CustomCallsign = bad
		if _, err := checkImportUser(&x); err == nil {
			t.Errorf("import took %q", bad)
		}
	}
}
