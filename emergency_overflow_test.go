// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"testing"
	"time"
)

// T-B1: a phone refused a place because its login is full raises its
// emergency anyway: the agency is alerted, the phone gets its confirmation,
// it is not ended as a sign-in that never joined, and after the clear its
// emergency-only unit is taken off and the phone is told.
func TestTB1EmergencyFromSessionRefusedAPlace(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxSessionsPerAccount = 2
	addUser(s, "a1", "crew", "pw-crew-123")
	addUser(s, "a1", "mate", "pw-mate-123")
	m := udp(30201)
	mustLogin(t, s, sink, m, "mate", "a1", "pw-mate-123")
	join(s, m, "mate", 2)
	for i := 0; i < 2; i++ {
		a := udp(30210 + i)
		mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
		join(s, a, "Crew"+itoa(i), 1)
	}
	late := udp(30220)
	mustLogin(t, s, sink, late, "crew", "a1", "pw-crew-123")
	sink.reset()
	join(s, late, "Engine9", 1)
	if s.clients[userKey("a1", "Engine9")] != nil {
		t.Fatal("setup: the third phone got a place at a ceiling of 2")
	}
	if !textWith(sink.take(late), "already in use on 2 devices") {
		t.Fatal("setup: the refused phone was not told why")
	}

	xEmergency(s, late, "Engine9", 1, true)
	if !s.emergencyActiveFor("a1", "Engine9") {
		t.Fatal("the emergency of a phone refused a place was dropped")
	}
	if al := alertsFor(sink.take(late), "Engine9"); len(al) == 0 || !al[0].active {
		t.Fatal("the phone got no confirmation of its emergency")
	}
	if al := alertsFor(sink.take(m), "Engine9"); len(al) == 0 || !al[0].active {
		t.Fatal("the agency was not alerted")
	}
	// Its sign-in is not ended as one that never joined.
	s.mu.Lock()
	as := s.authSessions[late.String()]
	as.at = time.Now().Add(-unjoinedOverCeilingLife - time.Second)
	s.authSessions[late.String()] = as
	s.endUnjoinedOverCeilingLocked(time.Now())
	_, still := s.authenticatedAddrs[late.String()]
	s.mu.Unlock()
	if !still {
		t.Fatal("the phone in emergency was signed out as a sign-in that never joined")
	}
	// Its heartbeat keeps the unit; the place ceiling is still enforced
	// for an ordinary JOIN.
	s.handleHeartbeat(&HeartbeatPacket{Username: "Engine9"}, late)
	if c := s.clients[userKey("a1", "Engine9")]; c == nil || !c.EmergencyOnly {
		t.Fatal("the emergency unit did not stay online")
	}

	// The clear works, the unit made only for it goes, the phone is told.
	sink.reset()
	xEmergency(s, late, "Engine9", 1, false)
	if s.emergencyActiveFor("a1", "Engine9") {
		t.Fatal("the clear did not work")
	}
	if s.clients[userKey("a1", "Engine9")] != nil {
		t.Fatal("the emergency-only unit stayed online after the clear")
	}
	pk := sink.take(late)
	if !textWith(pk, "Your emergency is cleared") {
		t.Fatal("the phone was not told its emergency-only place ended")
	}
	if _, ok := s.authenticatedAddrs[late.String()]; !ok {
		t.Fatal("the clear signed the phone out")
	}
}

// T-B1: a phone that was replaced after going quiet and signs in again
// while the login is full raises its emergency; a callsign held by
// another account is raised under the phone's login name instead.
func TestTB1EmergencyAfterReplacementAndUnderLoginName(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxSessionsPerAccount = 1
	addUser(s, "a1", "crew", "pw-crew-123")
	addUser(s, "a1", "other", "pw-other-123")
	o := udp(30230)
	mustLogin(t, s, sink, o, "other", "a1", "pw-other-123")
	join(s, o, "Taken1", 1)
	p1 := udp(30231)
	mustLogin(t, s, sink, p1, "crew", "a1", "pw-crew-123")
	join(s, p1, "Crew1", 1)
	// The victim, back on a new sign-in, the login still full.
	v := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 77), Port: 30232}
	mustLogin(t, s, sink, v, "crew", "a1", "pw-crew-123")
	join(s, v, "Taken1", 1)
	sink.reset()
	xEmergency(s, v, "Taken1", 1, true)
	if s.emergencyActiveFor("a1", "Taken1") {
		t.Fatal("an emergency was raised in another account's callsign")
	}
	if !s.emergencyActiveFor("a1", "crew") {
		t.Fatal("the emergency was not raised under the phone's login name")
	}
	pk := sink.take(v)
	if al := alertsFor(pk, "crew"); len(al) == 0 || !al[0].active {
		t.Fatal("the phone got no confirmation")
	}
	if !textWith(pk, "raised under the name") {
		t.Fatal("the phone was not told which name its emergency is under")
	}
	if al := alertsFor(sink.take(o), "crew"); len(al) == 0 || !al[0].active {
		t.Fatal("the agency was not alerted")
	}
}

// T-B1: a session that has a unit online raises under that unit when its
// alert names another callsign; no unit record is ever made for a name
// it sends.
func TestTB1EmergencyNamingUnknownCallsignUsesOwnUnit(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "crew", "pw-crew-123")
	a := udp(30233)
	mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
	join(s, a, "Unit1", 1)
	before := len(s.clients)
	for i := 0; i < 50; i++ {
		xEmergency(s, a, "Made"+itoa(i), 1, i%2 == 0)
	}
	if len(s.clients) != before {
		t.Fatalf("%d unit records were made for names a phone sent", len(s.clients)-before)
	}
	xEmergency(s, a, "Other", 1, true)
	if !s.emergencyActiveFor("a1", "Unit1") {
		t.Fatal("the emergency was not raised under the phone's own unit")
	}
}

// emergOnlyRecords counts the emergency-only unit records of account.
func emergOnlyRecords(s *Server, account string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, c := range s.clients {
		if c.EmergencyOnly && c.Account == account {
			n++
		}
	}
	return n
}

// U-B1: 300 sign-ins of one login that never JOIN, each raising under a
// new name, make at most 3 emergency-only units and 3 emergencies; every
// phone is still confirmed and told under which name its emergency went
// out, and the agency is alerted. A guest invited from the app has 1.
func TestUB1EmergencyOnlyRecordsBoundedPerLogin(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "crew", "pw-crew-123")
	addUser(s, "a1", "mate", "pw-mate-123")
	m := udp(30290)
	mustLogin(t, s, sink, m, "mate", "a1", "pw-mate-123")
	join(s, m, "mate", 1)
	clients0 := len(s.clients)
	for i := 0; i < 300; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, byte(1+i/100)), Port: 30200 + i%100}
		mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
		sink.reset()
		xEmergency(s, a, "Unit"+itoa(100+i), 1, true)
		pk := sink.take(a)
		if i == 0 {
			if al := alertsFor(sink.take(m), "Unit100"); len(al) == 0 || !al[0].active {
				t.Fatal("the agency was not alerted")
			}
		}
		confirmed := false
		for _, p := range pk {
			if len(p) > 0 && p[0] == PacketTypeEmergencyAlert {
				confirmed = true
			}
		}
		if !confirmed {
			t.Fatalf("sign-in %d got no confirmation of its emergency", i)
		}
		if i >= emergencyOnlyPerAccount && !textWith(pk, "Your emergency went out under the name") {
			t.Fatalf("sign-in %d was not told under which name its emergency went out", i)
		}
	}
	if n := emergOnlyRecords(s, userKey("a1", "crew")); n != emergencyOnlyPerAccount {
		t.Fatalf("%d emergency-only units for one login, want %d", n, emergencyOnlyPerAccount)
	}
	if n := len(s.activeEmergencyCalls("a1")); n != emergencyOnlyPerAccount {
		t.Fatalf("%d emergencies active, want %d", n, emergencyOnlyPerAccount)
	}
	if n := len(s.clients) - clients0; n != emergencyOnlyPerAccount {
		t.Fatalf("units online +%d, want +%d", n, emergencyOnlyPerAccount)
	}
	// The attached phones are spread over the records.
	s.mu.RLock()
	for _, c := range s.clients {
		if c.EmergencyOnly && (len(c.emergAttached) < 90 || len(c.emergAttached) > 110) {
			t.Errorf("record %q has %d attached phones; not spread", c.Username, len(c.emergAttached))
		}
	}
	s.mu.RUnlock()

	// A clear from an attached phone leaves the record's emergency and
	// says why.
	last := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 3), Port: 30299}
	sink.reset()
	xEmergency(s, last, "Unit399", 1, false)
	if n := len(s.activeEmergencyCalls("a1")); n != emergencyOnlyPerAccount {
		t.Fatalf("a clear from an attached phone changed the emergencies: %d active", n)
	}
	if !textWith(sink.take(last), "only dispatch can clear it") {
		t.Fatal("the attached phone's clear was refused without a reason")
	}

	// A guest invited from the app: one record.
	addUser(s, "a1", "guest1", "pw-guest-123")
	exp := time.Now().Add(time.Hour)
	g := s.users[userKey("a1", "guest1")]
	g.GuestExpiresAt, g.InvitedBy = &exp, "mate"
	for i := 0; i < 3; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 9), Port: 30200 + i}
		mustLogin(t, s, sink, a, "guest1", "a1", "pw-guest-123")
		xEmergency(s, a, "Guest"+itoa(i), 1, true)
	}
	if n := emergOnlyRecords(s, userKey("a1", "guest1")); n != emergencyOnlyPerGuest {
		t.Fatalf("%d emergency-only units for a guest, want %d", n, emergencyOnlyPerGuest)
	}
}
