// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Cross-reference review 2026-12-02 (docs/EMERGENCY.md): emergency
// robustness against lost clears, renames, account moves and reconnects.

// Y4: renaming the caller's agency mid-emergency does not relabel it on the
// phones of other agencies (a clear and a new set would ring again and undo
// a Hide). A label that becomes a local name there is still changed.
func TestCrossEmergencyLabelStableOnAgencyRename(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	sink.reset()
	xEmergency(s, medic, "medic", xMA, true)
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].user != "medic [Agency a1]" {
		t.Fatalf("bob: %+v", al)
	}

	// The agency is renamed; another agency takes its old name too.
	s.mu.Lock()
	s.agencies["a1"].Name = "North Fire"
	s.agencies["a3"].Name = "Agency a1"
	s.mu.Unlock()
	s.emergencyMembersChanged()
	sink.reset()
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(bob)); len(al) != 0 {
		t.Fatalf("bob after the rename: %+v, want nothing (no clear, no new set)", al)
	}
	xTalk(s, medic, "medic", 1)
	if fr := parseAudio(sink.take(bob)); len(fr) != 1 || fr[0].sender != "medic [Agency a1]" {
		t.Fatalf("bob audio after the rename: %+v", fr)
	}
	// Someone of a2 who comes onto the channel now gets the same name.
	carol := xPhoneOn(t, s, sink, "a2", "carol", xMA, true)
	sink.reset()
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(carol)); len(al) != 1 || al[0].user != "medic [Agency a1]" {
		t.Fatalf("carol: %+v, want the label the agency already uses", al)
	}
	// A re-send by the caller keeps it too.
	sink.reset()
	xEmergency(s, medic, "medic", xMA, true)
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].user != "medic [Agency a1]" || !al[0].active {
		t.Fatalf("bob after a re-send: %+v", al)
	}

	// The label becomes a real callsign in a2: now it must change there,
	// worked out from the current names as at the start.
	xPhoneOn(t, s, sink, "a2", "medic [Agency a1]", 0, true)
	sink.reset()
	s.reconcileCrossEmergencies()
	al := parseAlerts(sink.take(bob))
	if len(al) != 2 || al[0].active || al[0].user != "medic [Agency a1]" || !al[1].active || al[1].user != "medic [North Fire]" {
		t.Fatalf("bob after a local callsign took the label: %+v, want a clear of the old and a set of the new", al)
	}

	// A new emergency of the same unit starts from the current names.
	xEmergency(s, medic, "medic", xMA, false)
	s.handleLeave(s.clients[userKey("a2", "medic [Agency a1]")].Addr)
	sink.reset()
	xEmergency(s, medic, "medic", xMA, true)
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].user != "medic [North Fire]" {
		t.Fatalf("bob, next emergency: %+v", al)
	}
}

// flushAt runs the clear repeater as if the tick ran d after now.
func flushAt(s *Server, d time.Duration) { s.flushClearRepeats(time.Now().Add(d)) }

// Y1: every clear a phone gets (own agency and other agencies) is sent
// twice more, 1 s and 3 s later, on channel 99; never a set, never to the
// unit's own callsign, and never once the unit has raised again.
func TestEmergencyClearRepeated(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	alice := xPhoneOn(t, s, sink, "a1", "alice", 1, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	xEmergency(s, medic, "medic", xMA, true)
	sink.reset()
	xEmergency(s, medic, "medic", xMA, false)
	if al := parseAlerts(sink.take(alice)); len(al) != 1 || al[0].active || al[0].ch != xMA {
		t.Fatalf("alice, first clear: %+v (the first copy names the working channel, as before)", al)
	}
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].active || al[0].ch != EmergencyChannel {
		t.Fatalf("bob, first clear: %+v", al)
	}
	sink.reset()
	flushAt(s, 500*time.Millisecond)
	if n := len(parseAlerts(sink.take(alice))) + len(parseAlerts(sink.take(bob))); n != 0 {
		t.Fatalf("%d repeats before 1 s", n)
	}
	for i, d := range []time.Duration{1100 * time.Millisecond, 3100 * time.Millisecond} {
		flushAt(s, d)
		want := map[*net.UDPAddr]string{alice: "medic", bob: "medic [Agency a1]"}
		for addr, user := range want {
			al := parseAlerts(sink.take(addr))
			if len(al) != 1 || al[0].active || al[0].ch != EmergencyChannel || al[0].user != user {
				t.Fatalf("repeat %d to %s: %+v, want one clear of %q on 99", i+1, user, al, user)
			}
		}
		if al := parseAlerts(sink.take(medic)); len(al) != 0 {
			t.Fatalf("the unit's own phone got a repeated clear: %+v", al)
		}
	}
	flushAt(s, 10*time.Second)
	if n := len(parseAlerts(sink.take(alice))) + len(parseAlerts(sink.take(bob))); n != 0 || s.clearRepeats.pending() != 0 {
		t.Fatalf("%d more repeats, %d pending: three copies in all", n, s.clearRepeats.pending())
	}
}

// Y1: a late repeat must never clear a NEW emergency of the same unit (the
// apps match a clear by user only).
func TestEmergencyClearRepeatNotAfterReraise(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	alice := xPhoneOn(t, s, sink, "a1", "alice", 1, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	xEmergency(s, medic, "medic", xMA, true)
	xEmergency(s, medic, "medic", xMA, false)
	xEmergency(s, medic, "medic", xMA, true) // raised again within the window
	sink.reset()
	for _, d := range []time.Duration{1100 * time.Millisecond, 3100 * time.Millisecond} {
		flushAt(s, d)
		for _, addr := range []*net.UDPAddr{alice, bob} {
			if al := parseAlerts(sink.take(addr)); len(al) != 0 {
				t.Fatalf("a repeat of the old clear followed the new set: %+v", al)
			}
		}
	}
	// Even when the queue was not cancelled (a raise racing the tick), the
	// check at send time drops it.
	xEmergency(s, medic, "medic", xMA, false)
	s.emergMu.Lock()
	s.emergCalls["a1"]["medic"] = &emergencyCall{User: "medic", WorkingChannel: xMA, Since: time.Now(), LastActive: time.Now()}
	s.emergMu.Unlock()
	sink.reset()
	flushAt(s, 1100*time.Millisecond)
	if al := parseAlerts(sink.take(alice)); len(al) != 0 {
		t.Fatalf("alice: %+v, the unit is active again", al)
	}
}

// Y1: a phone of another agency that leaves the common channel gets the
// clear three times; one that comes back within the window is sent the set
// and no later clear.
func TestCrossEmergencyLeaveClearRepeated(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	far := xPhoneOn(t, s, sink, "a2", "far", xMA, true)
	near := xPhoneOn(t, s, sink, "a2", "near", xMA, true)
	xEmergency(s, medic, "medic", xMA, true)
	join(s, far, "far", 0)
	join(s, near, "near", 0)
	sink.reset()
	s.reconcileCrossEmergencies()
	for _, a := range []*net.UDPAddr{far, near} {
		if al := parseAlerts(sink.take(a)); len(al) != 1 || al[0].active {
			t.Fatalf("leave clear: %+v", al)
		}
	}
	join(s, near, "near", xMA) // back at once
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(near)); len(al) != 1 || !al[0].active {
		t.Fatalf("near back on the channel: %+v", al)
	}
	for _, d := range []time.Duration{1100 * time.Millisecond, 3100 * time.Millisecond} {
		flushAt(s, d)
		if al := parseAlerts(sink.take(far)); len(al) != 1 || al[0].active || al[0].ch != EmergencyChannel {
			t.Fatalf("far, repeat: %+v", al)
		}
		if al := parseAlerts(sink.take(near)); len(al) != 0 {
			t.Fatalf("near got a repeated clear after its new set: %+v", al)
		}
	}
	// Position re-sends by the caller (raises) leave far's repeats alone and
	// never re-send far a set.
	if !s.emergencyActiveFor("a1", "medic") {
		t.Fatal("still active")
	}
}

// y5Server: xServer with the dashboard API.
func y5Server(t *testing.T) (*Server, *secSink, http.Handler) {
	t.Helper()
	s, sink := xServer(t)
	s.webSessions = map[string]*WebSession{}
	addTestSession(s, "super", "root", "super_admin", "")
	return s, sink, s.webHandler()
}

func activeConsoleEmergency(agency, user string) bool {
	for _, m := range activeEmergencies(agency) {
		if m["user"] == user {
			return true
		}
	}
	return false
}

// Y5: moving, deleting or disabling the account that raised an emergency
// ends it in the old agency at once, like any clear: its phones (and the
// repeats), its consoles, other agencies' recipients, the floor and the
// radio. Another account with the same callsign elsewhere is not touched.
func TestEmergencyEndsWhenAccountLeaves(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, body string
	}{
		{"move", "PUT", "/api/users/alice?agency=a1", `{"new_agency_id":"a3"}`},
		{"rename and move", "PUT", "/api/users/alice?agency=a1", `{"new_username":"al","new_agency_id":"a3"}`},
		{"delete", "DELETE", "/api/users/alice?agency=a1", ""},
		{"disable", "POST", "/api/users/alice/disable?agency=a1", `{"reason":"test"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sink, h := y5Server(t)
			alice := xPhoneOn(t, s, sink, "a1", "alice", xMA, true)
			bob := xPhoneOn(t, s, sink, "a1", "bob", 1, true)
			far := xPhoneOn(t, s, sink, "a2", "far", xMA, true)   // another agency, on the common channel
			other := xPhoneOn(t, s, sink, "a2", "alice", 1, true) // a different account, same callsign
			xEmergency(s, alice, "alice", xMA, true)
			xEmergency(s, other, "alice", 1, true)
			// The emergency holds a radio.
			s.lmrTalk.take("b1", lmrTalkSlot{id: lmrTalkerID("a1", "a1:alice", "alice"), callsign: "alice", agency: "a1", emergency: true}, time.Now())
			if !activeConsoleEmergency("a1", "alice") || len(s.crossEmergencyFor("a1", "alice")) != 1 {
				t.Fatal("setup: the emergency is not up")
			}
			sink.reset()
			mustCode(t, doReq(h, tc.method, tc.path, "super", tc.body), 200, tc.name)
			if s.emergencyActiveFor("a1", "alice") {
				t.Fatal("the old agency's emergency is still up")
			}
			if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].active || al[0].user != "alice" {
				t.Fatalf("bob: %+v, want the clear", al)
			}
			if al := parseAlerts(sink.take(far)); len(al) != 1 || al[0].active || al[0].user != "alice [Agency a1]" {
				t.Fatalf("far (a2): %+v, want the clear", al)
			}
			if activeConsoleEmergency("a1", "alice") {
				t.Fatal("consoles still list it")
			}
			if s.floor.HasFloor(channelKey("a1", EmergencyChannel), "alice") {
				t.Fatal("the EMERGENCY channel floor was not released")
			}
			if ok, holder := s.lmrTalk.take("b1", lmrTalkSlot{id: "someone", callsign: "x", agency: "a1"}, time.Now()); !ok {
				t.Fatalf("the radio is still held by %q", holder)
			}
			if !s.emergencyActiveFor("a2", "alice") {
				t.Fatal("a2's alice (another account) lost its emergency")
			}
			flushAt(s, 1100*time.Millisecond)
			if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].active {
				t.Fatalf("bob, repeat: %+v", al)
			}
		})
	}
}

// Y5: a rename within the agency keeps the emergency (the phone stays on,
// or signs in again under its callsign); a later move still ends it.
func TestEmergencyFollowsAccountRename(t *testing.T) {
	s, sink, h := y5Server(t)
	alice := xPhoneOn(t, s, sink, "a1", "alice", 1, true)
	xEmergency(s, alice, "alice", 1, true)
	mustCode(t, doReq(h, "PUT", "/api/users/alice?agency=a1", "super", `{"new_username":"alice2"}`), 200, "rename")
	s.emergencyTick()
	if e := s.emergencyFor("a1", "alice"); e == nil || e.Account != "a1:alice2" {
		t.Fatalf("after a rename: %+v, want it kept, with the new account", e)
	}
	mustCode(t, doReq(h, "PUT", "/api/users/alice2?agency=a1", "super", `{"new_agency_id":"a2"}`), 200, "move")
	if s.emergencyActiveFor("a1", "alice") {
		t.Fatal("still up after the move")
	}
}

// Y5: the server's tick ends it too (an account removed some other way).
func TestEmergencyEndsWhenAccountGoneTick(t *testing.T) {
	s, sink := xServer(t)
	alice := xPhoneOn(t, s, sink, "a1", "alice", 1, true)
	xEmergency(s, alice, "alice", 1, true)
	s.emergencyTick()
	if !s.emergencyActiveFor("a1", "alice") {
		t.Fatal("ended with its account in place")
	}
	s.mu.Lock()
	delete(s.users, userKey("a1", "alice"))
	s.mu.Unlock()
	s.emergencyTick()
	if s.emergencyActiveFor("a1", "alice") {
		t.Fatal("the tick did not end it")
	}
}

// signInAgain: the phone at addr signs in again (a new session) and JOINs.
func signInAgain(t *testing.T, s *Server, sink *secSink, addr *net.UDPAddr, agency, name string, ch int) {
	t.Helper()
	if ok, msg, _ := loginWith(t, s, sink, addr, name, agency, name+"-password-123", 0); !ok {
		t.Fatalf("login %s: %s", name, msg)
	}
	join(s, addr, name, ch)
}

// ageSync makes the sign-in send log d older.
func ageSync(s *Server, d time.Duration) {
	s.emergencySync.mu.Lock()
	for _, p := range s.emergencySync.m {
		for k, v := range p {
			p[k] = v.Add(-d)
		}
	}
	s.emergencySync.mu.Unlock()
}

// Y6: a phone that signs in during its agency's emergency is sent it once
// (first JOIN of the session only; once per 5 minutes per emergency);
// never its own, never a cleared one, never to a gateway login.
func TestEmergencySentOnSignIn(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", 1, true)
	xEmergency(s, medic, "medic", 1, true)

	// alice was offline at the raise.
	aliceAddr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 200), Port: 30001}
	addUser(s, "a1", "alice", "alice-password-123")
	sink.reset()
	signInAgain(t, s, sink, aliceAddr, "a1", "alice", 2)
	if al := parseAlerts(sink.take(aliceAddr)); len(al) != 1 || !al[0].active || al[0].user != "medic" || al[0].ch != 1 {
		t.Fatalf("alice on sign-in: %+v, want medic's set once", al)
	}
	// Channel switches in the same session: nothing.
	join(s, aliceAddr, "alice", 3)
	join(s, aliceAddr, "alice", 2)
	if al := parseAlerts(sink.take(aliceAddr)); len(al) != 0 {
		t.Fatalf("alice on a channel switch: %+v", al)
	}
	// A reconnect loop: new sessions within 5 minutes send nothing more.
	for i := 0; i < 5; i++ {
		signInAgain(t, s, sink, aliceAddr, "a1", "alice", 2)
		if al := parseAlerts(sink.take(aliceAddr)); len(al) != 0 {
			t.Fatalf("alice in a reconnect loop: %+v", al)
		}
	}
	// After 5 minutes the next sign-in gets it once more.
	ageSync(s, emergencySyncQuiet)
	signInAgain(t, s, sink, aliceAddr, "a1", "alice", 2)
	if al := parseAlerts(sink.take(aliceAddr)); len(al) != 1 || !al[0].active {
		t.Fatalf("alice after 5 minutes: %+v", al)
	}
	signInAgain(t, s, sink, aliceAddr, "a1", "alice", 2)
	if al := parseAlerts(sink.take(aliceAddr)); len(al) != 0 {
		t.Fatalf("alice right after that: %+v", al)
	}

	// The unit itself, signing in again: not its own emergency.
	sink.reset()
	signInAgain(t, s, sink, medic, "a1", "medic", 1)
	if al := parseAlerts(sink.take(medic)); len(al) != 0 {
		t.Fatalf("medic was sent its own emergency: %+v", al)
	}

	// A gateway login never.
	s.lmrBridges["b1"] = &LMRBridge{ID: "b1", Username: "gw", OwnerAgencyID: "a1", Agencies: []string{"a1"}, Channel: 100, Enabled: true}
	gw := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 201), Port: 30002}
	addUser(s, "a1", "gw", "gw-password-123")
	signInAgain(t, s, sink, gw, "a1", "gw", 100)
	if al := parseAlerts(sink.take(gw)); len(al) != 0 {
		t.Fatalf("gateway: %+v", al)
	}

	// Cleared: nobody signing in gets it.
	xEmergency(s, medic, "medic", 1, false)
	bobAddr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 202), Port: 30003}
	addUser(s, "a1", "bob", "bob-password-123")
	sink.reset()
	signInAgain(t, s, sink, bobAddr, "a1", "bob", 1)
	if al := parseAlerts(sink.take(bobAddr)); len(al) != 0 {
		t.Fatalf("bob after the clear: %+v", al)
	}
	// Raised again: a new emergency, sent again on the next sign-in.
	xEmergency(s, medic, "medic", 1, true)
	sink.reset()
	signInAgain(t, s, sink, aliceAddr, "a1", "alice", 2)
	if al := parseAlerts(sink.take(aliceAddr)); len(al) != 1 || !al[0].active {
		t.Fatalf("alice, new emergency: %+v", al)
	}
}

// Y6: another agency's emergency on sign-in, by the usual cross-agency rule,
// once per session within the same bound; the same phone at a new address
// or on a new session is not sent it over and over.
func TestCrossEmergencySentOnSignIn(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	xEmergency(s, medic, "medic", xMA, true)

	farAddr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 210), Port: 30010}
	addUser(s, "a2", "far", "far-password-123")
	signInAgain(t, s, sink, farAddr, "a2", "far", xMA)
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(farAddr)); len(al) != 1 || !al[0].active || al[0].user != "medic [Agency a1]" {
		t.Fatalf("far on sign-in: %+v", al)
	}
	// Not on the common channel: not eligible, nothing.
	offAddr := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 211), Port: 30011}
	addUser(s, "a2", "off", "off-password-123")
	signInAgain(t, s, sink, offAddr, "a2", "off", 0)
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(offAddr)); len(al) != 0 {
		t.Fatalf("off the channel: %+v", al)
	}
	// far signs in again (same address, a new session): once ...
	signInAgain(t, s, sink, farAddr, "a2", "far", xMA)
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(farAddr)); len(al) != 1 || !al[0].active {
		t.Fatalf("far, new session: %+v", al)
	}
	// ... then a loop of sessions and address changes sends nothing more.
	for i := 0; i < 4; i++ {
		a := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 212), Port: 30020 + i}
		signInAgain(t, s, sink, a, "a2", "far", xMA)
		s.reconcileCrossEmergencies()
		farAddr = a
		if al := parseAlerts(sink.take(farAddr)); len(al) != 0 {
			t.Fatalf("far in a reconnect loop: %+v", al)
		}
	}
	if r := s.crossEmergencyFor("a1", "medic"); len(r) != 1 || r[0].addr != farAddr.String() {
		t.Fatalf("far must still be a recipient at its new address: %+v", r)
	}
	xTalk(s, medic, "medic", 1)
	if fr := parseAudio(sink.take(farAddr)); len(fr) != 1 {
		t.Fatalf("far audio at its new address: %+v", fr)
	}
}

// bridgeViews: the bridge views the server admin and agency a1's admin get.
func bridgeViews(t *testing.T, s *Server) (super []map[string]interface{}, agency []map[string]interface{}) {
	t.Helper()
	if s.webSessions == nil {
		s.webSessions = map[string]*WebSession{}
	}
	addTestSession(s, "super", "root", "super_admin", "")
	addTestSession(s, "a1admin", "chief", "agency_admin", "a1")
	h := s.webHandler()
	for _, c := range []struct {
		tok, path string
		out       *[]map[string]interface{}
	}{{"super", "/api/lmr-bridges", &super}, {"a1admin", "/api/my-agency/lmr-bridges", &agency}} {
		rec := doReq(h, "GET", c.path, c.tok, "")
		mustCode(t, rec, 200, c.path)
		if err := json.Unmarshal(rec.Body.Bytes(), c.out); err != nil {
			t.Fatal(err)
		}
	}
	return
}

func gwOnShared(views []map[string]interface{}, id string) map[string]interface{} {
	for _, v := range views {
		if v["id"] == id {
			m, _ := v["gateway_on_shared"].(map[string]interface{})
			return m
		}
	}
	return nil
}

// Y3: a gateway login someone tuned to a shared channel hears nothing there
// (since v4.14). The bridge's card says so, with the channel and how to do it
// properly, and the activity log says it once a day per gateway.
func TestGatewayOnSharedChannelShown(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	f.link(t, "", false) // not linked: the gateway was pointed there by hand
	countEntries := func() int {
		n := 0
		for _, e := range s.activityLog.GetRecent(500) {
			if e.Type == "gateway_on_shared" {
				n++
				if !strings.Contains(e.Details, "bridge channel 100") || !strings.Contains(e.Details, "link the bridge") {
					t.Fatalf("activity entry: %q", e.Details)
				}
			}
		}
		return n
	}
	if sv, av := bridgeViews(t, s); gwOnShared(sv, "b1") != nil || gwOnShared(av, "b1") != nil {
		t.Fatal("shown while the gateway is on its own channel")
	}
	join(s, f.ph["gw"], "gw", f.d.Number)
	sv, av := bridgeViews(t, s)
	for _, g := range []map[string]interface{}{gwOnShared(sv, "b1"), gwOnShared(av, "b1")} {
		if g == nil || int(g["number"].(float64)) != f.d.Number || g["id"] != f.d.ID || g["name"] != f.d.Name {
			t.Fatalf("gateway_on_shared = %+v", g)
		}
	}
	if n := countEntries(); n != 1 {
		t.Fatalf("%d activity entries, want 1", n)
	}
	// Again within the day: no second entry.
	join(s, f.ph["gw"], "gw", 100)
	join(s, f.ph["gw"], "gw", f.d.Number)
	if n := countEntries(); n != 1 {
		t.Fatalf("%d activity entries within a day, want 1", n)
	}
	s.mu.Lock()
	s.gwOnSharedLogged[userKey("a1", "gw")] = time.Now().Add(-25 * time.Hour)
	s.mu.Unlock()
	join(s, f.ph["gw"], "gw", f.d.Number)
	if n := countEntries(); n != 2 {
		t.Fatalf("%d activity entries a day later, want 2", n)
	}
	// Back on its bridge channel: gone.
	join(s, f.ph["gw"], "gw", 100)
	if sv, _ := bridgeViews(t, s); gwOnShared(sv, "b1") != nil {
		t.Fatal("still shown after the gateway went back to its channel")
	}
	// A normal phone on the shared channel is not a gateway: nothing.
	if n := countEntries(); n != 2 {
		t.Fatal("unexpected entry")
	}
}

// Y2: the console's words for the transmit limit match the server's limit
// and the name the server preempts with (phones get the same packet).
func TestConsoleTransmitLimitText(t *testing.T) {
	js, err := os.ReadFile(filepath.Join("web", "dispatch.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(js)
	want := fmt.Sprintf("Transmit limit: %d seconds on a radio channel. Release, wait %d seconds and key again.",
		int(bridgeMaxTx/time.Second), int(bridgeTxGap/time.Second))
	if !strings.Contains(src, "const TX_LIMIT_TEXT = '"+want+"';") {
		t.Fatalf("dispatch.js TX_LIMIT_TEXT does not say %q", want)
	}
	if !strings.Contains(src, "const TX_LIMIT_BY = 'Transmit limit';") {
		t.Fatal("dispatch.js TX_LIMIT_BY must match the server's preempt name")
	}
	// The server's side (FLOOR_PREEMPTED "Transmit limit" to the console,
	// unchanged for phones): TestRadioLinkConsoleTransmitLimit.
}
