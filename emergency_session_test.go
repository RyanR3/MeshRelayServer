// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"strings"
	"testing"
	"time"
)

// textWith: a text packet containing want was among pk.
func textWith(pk [][]byte, want string) bool {
	for _, p := range pk {
		if len(p) > 0 && p[0] == PacketTypeText && strings.Contains(string(p), want) {
			return true
		}
	}
	return false
}

// alertFor: the alerts in pk naming user.
func alertsFor(pk [][]byte, user string) []xAlert {
	var out []xAlert
	for _, a := range parseAlerts(pk) {
		if a.user == user {
			out = append(out, a)
		}
	}
	return out
}

// victimEmergencyWorks: the phone at v (callsign user, channel 1) raises its
// emergency with a position; it is raised, the agency (colleague at mate)
// is alerted, the phone gets its confirmation; a position update reaches
// the colleague; the clear works.
func victimEmergencyWorks(t *testing.T, s *Server, sink *secSink, v, mate *net.UDPAddr, user string) {
	t.Helper()
	sink.reset()
	s.handleEmergencyAlert(&EmergencyAlert{Channel: 1, User: user, Active: true, HasFix: true, Lat: 41, Lon: -74}, v)
	if !s.emergencyActiveFor("a1", user) {
		t.Fatalf("the colleague's emergency was not raised")
	}
	if al := alertsFor(sink.take(v), user); len(al) == 0 || !al[0].active {
		t.Fatalf("the phone got no confirmation: %+v", al)
	}
	if al := alertsFor(sink.take(mate), user); len(al) == 0 || !al[0].active {
		t.Fatalf("the agency was not alerted: %+v", al)
	}
	s.handleEmergencyAlert(&EmergencyAlert{Channel: 1, User: user, Active: true, HasFix: true, Lat: 41.01, Lon: -74}, v)
	if al := alertsFor(sink.take(mate), user); len(al) == 0 || !al[0].active || !al[0].fix {
		t.Fatalf("the position update did not reach the agency: %+v", al)
	}
	s.handleEmergencyAlert(&EmergencyAlert{Channel: 1, User: user, Active: false}, v)
	if s.emergencyActiveFor("a1", user) {
		t.Fatalf("the colleague's clear did not work")
	}
	if al := alertsFor(sink.take(mate), user); len(al) == 0 || al[0].active {
		t.Fatalf("the agency did not get the clear: %+v", al)
	}
}

// S-B2: whatever another holder of a shared login does, a colleague's
// first emergency on that login is raised, alerts the agency, is confirmed
// to the phone, and its position updates and clear work.
func TestSB2SharedLoginCannotSuppressEmergency(t *testing.T) {
	states := map[string]func(t *testing.T, s *Server, sink *secSink){
		// Emergencies raised from three sessions, the callsigns moved onto
		// a fourth, the three sessions ended: more emergencies than
		// sessions on the account.
		"consolidated": func(t *testing.T, s *Server, sink *secSink) {
			d := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 9), Port: 9000}
			var ab []*net.UDPAddr
			for i := 0; i < 3; i++ {
				a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 9), Port: 9001 + i}
				ab = append(ab, a)
				mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
				join(s, a, "X"+itoa(i), 1)
				xEmergency(s, a, "X"+itoa(i), 1, true)
			}
			mustLogin(t, s, sink, d, "crew", "a1", "pw-crew-123")
			for i := 0; i < 3; i++ {
				join(s, d, "X"+itoa(i), 1)
			}
			for i, a := range ab {
				join(s, a, "T"+itoa(i), 1)
				s.handleLeave(a)
			}
			if n := len(s.activeEmergencyCalls("a1")); n != 3 {
				t.Fatalf("setup: %d emergencies", n)
			}
		},
		// Many emergencies from sessions that have since ended.
		"ended sessions": func(t *testing.T, s *Server, sink *secSink) {
			for i := 0; i < 20; i++ {
				a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 9100 + i}
				mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
				join(s, a, "E"+itoa(i), 1)
				xEmergency(s, a, "E"+itoa(i), 1, true)
				s.handleLeave(a)
			}
		},
		// One session rotating callsigns and raising each time.
		"rotation": func(t *testing.T, s *Server, sink *secSink) {
			a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 11), Port: 9200}
			mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
			for i := 0; i < 12; i++ {
				join(s, a, "R"+itoa(i), 1)
				xEmergency(s, a, "R"+itoa(i), 1, true)
			}
		},
		// Raise/clear cycles until the attacker's own limit is spent, and a
		// flood of re-sends.
		"cycles and re-sends": func(t *testing.T, s *Server, sink *secSink) {
			a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 12), Port: 9300}
			mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
			join(s, a, "C1", 1)
			for i := 0; i < 200; i++ {
				xEmergency(s, a, "C1", 1, true)
				xEmergency(s, a, "C1", 1, false)
			}
			for i := 0; i < 500; i++ {
				xEmergency(s, a, "C1", 1, true)
			}
		},
		// Many sessions of the login online, each in emergency.
		"many sessions": func(t *testing.T, s *Server, sink *secSink) {
			for i := 0; i < 30; i++ {
				a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 13), Port: 9400 + i}
				mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
				join(s, a, "M"+itoa(i), 1)
				xEmergency(s, a, "M"+itoa(i), 1, true)
			}
		},
	}
	for name, attack := range states {
		t.Run(name, func(t *testing.T) {
			s, sink := newSecTestServer(t)
			addUser(s, "a1", "crew", "pw-crew-123")
			addUser(s, "a1", "mate", "pw-mate-123")
			v, m := udp(7501), udp(7502)
			mustLogin(t, s, sink, v, "crew", "a1", "pw-crew-123")
			join(s, v, "Engine7", 1)
			mustLogin(t, s, sink, m, "mate", "a1", "pw-mate-123")
			join(s, m, "mate", 2)
			attack(t, s, sink)
			victimEmergencyWorks(t, s, sink, v, m, "Engine7")
		})
	}
}

// S-B2: a refused emergency is explained to the phone at once.
func TestSB2RefusedEmergencyIsExplained(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "crew", "pw-crew-123")
	a := udp(7511)
	mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
	join(s, a, "Unit1", 1)
	xEmergency(s, a, "Unit1", 1, true)
	join(s, a, "Unit2", 1)
	sink.reset()
	xEmergency(s, a, "Unit2", 1, true)
	if s.emergencyActiveFor("a1", "Unit2") {
		t.Fatal("a second emergency of one session was raised")
	}
	if !textWith(sink.take(a), "already active") {
		t.Fatal("the phone was not told why its emergency was not raised")
	}
}

// S-B4: raise/clear cycles are limited per session before anything is sent
// to the agency or a partner agency; past the limit the emergency stays
// active and the phone is told; a real user's raise, accidental clear,
// raise and clear all go through.
func TestSB4EmergencyCyclesLimitedPerSession(t *testing.T) {
	s, sink := xServer(t)
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	alice := xPhoneOn(t, s, sink, "a1", "alice", 0, true)
	bob := xPhoneOn(t, s, sink, "a2", "bob", xMA, true)
	real := xPhoneOn(t, s, sink, "a1", "real", 1, true)
	sink.reset()

	// A real user first: raise, accidental clear, raise, clear.
	for _, on := range []bool{true, false, true, false} {
		xEmergency(s, real, "real", 1, on)
		if s.emergencyActiveFor("a1", "real") != on {
			t.Fatalf("a real user's change to %v did not go through", on)
		}
	}
	sink.reset()

	for i := 0; i < 2000; i++ {
		xEmergency(s, medic, "medic", xMA, true)
		xEmergency(s, medic, "medic", xMA, false)
	}
	s.flushClearRepeats(time.Now().Add(5 * time.Second))
	if n := len(parseAlerts(sink.take(bob))); n > 4*crossChangeBurst {
		t.Fatalf("the partner unit was sent %d alerts for 2000 raise/clear cycles", n)
	}
	if n := len(alertsFor(sink.take(alice), "medic")); n > 4*emergencyChangeBurst {
		t.Fatalf("a colleague was sent %d alerts for 2000 raise/clear cycles", n)
	}
	if !s.emergencyActiveFor("a1", "medic") {
		t.Fatal("past the limit the emergency must stay active")
	}
	pk := sink.take(medic)
	if !textWith(pk, "still active") {
		t.Fatal("the phone was not told why its clear was refused")
	}
	if al := alertsFor(pk, "medic"); len(al) == 0 || !al[len(al)-1].active {
		t.Fatal("the phone was not sent its emergency again after a refused clear")
	}
	// The real user is not affected by the other session's limit.
	xEmergency(s, real, "real", 1, true)
	if !s.emergencyActiveFor("a1", "real") {
		t.Fatal("another session's limit held back a real emergency")
	}
}

// T-B3: on a shared login a holder raising an emergency in a colleague's
// name is charged for it, not the colleague: the colleague's clears are
// never refused, the spoofer's raises are refused past its own limit, the
// spoofer cannot clear the colleague's own emergency, and the colleague's
// real emergency still works afterwards.
func TestTB3SpoofedEmergencyChargedToSender(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "crew", "pw-crew-123")
	addUser(s, "a1", "mate", "pw-mate-123")
	v, h, m := udp(30260), udp(30261), udp(30262)
	mustLogin(t, s, sink, v, "crew", "a1", "pw-crew-123")
	join(s, v, "Engine7", 1)
	mustLogin(t, s, sink, h, "crew", "a1", "pw-crew-123")
	join(s, h, "Hostile", 1)
	mustLogin(t, s, sink, m, "mate", "a1", "pw-mate-123")
	join(s, m, "mate", 2)

	refusedRaise := false
	for i := 0; i < 20; i++ {
		s.handleHeartbeat(&HeartbeatPacket{Username: "Engine7"}, v)
		sink.reset()
		xEmergency(s, h, "Engine7", 1, true)
		if !s.emergencyActiveFor("a1", "Engine7") {
			if !refusedRaise && !textWith(sink.take(h), "not raised") {
				t.Fatalf("round %d: the spoofer's refused raise was not explained", i)
			}
			refusedRaise = true
			continue
		}
		xEmergency(s, v, "Engine7", 1, false)
		if s.emergencyActiveFor("a1", "Engine7") {
			t.Fatalf("round %d: the colleague's own clear was refused", i)
		}
	}
	if !refusedRaise {
		t.Fatal("raises in a colleague's name were never refused")
	}
	// The colleague raises its own; the spoofer cannot clear it.
	xEmergency(s, v, "Engine7", 1, true)
	sink.reset()
	xEmergency(s, h, "Engine7", 1, false)
	if !s.emergencyActiveFor("a1", "Engine7") {
		t.Fatal("another phone of the login cleared the colleague's emergency")
	}
	if !textWith(sink.take(h), "only that phone") {
		t.Fatal("the refused clear was not explained")
	}
	xEmergency(s, v, "Engine7", 1, false)
	victimEmergencyWorks(t, s, sink, v, m, "Engine7")
}

// S-B4 (remainder): the repeats of every emergency of one login share one
// budget toward each recipient, however many sessions send them; the
// first alert of each distinct emergency always reaches the colleague.
func TestSB4LoginRepeatsBoundedFirstAlertsNot(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "crew", "pw-crew-123")
	addUser(s, "a1", "mate", "pw-mate-123")
	m := udp(30263)
	mustLogin(t, s, sink, m, "mate", "a1", "pw-mate-123")
	join(s, m, "mate", 2)
	var ph []*net.UDPAddr
	for i := 0; i < 20; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 20), Port: 30000 + i}
		mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
		join(s, a, "C"+itoa(i), 1)
		ph = append(ph, a)
	}
	sink.reset()
	for i, a := range ph {
		xEmergency(s, a, "C"+itoa(i), 1, true)
	}
	first := map[string]bool{}
	for _, al := range parseAlerts(sink.take(m)) {
		first[al.user] = true
	}
	if len(first) != 20 {
		t.Fatalf("the colleague got the first alert of %d of 20 emergencies", len(first))
	}
	for r := 0; r < 50; r++ {
		for i, a := range ph {
			xEmergency(s, a, "C"+itoa(i), 1, true)
		}
	}
	if n := len(parseAlerts(sink.take(m))); n > 2*emergencyLoginRepeatBurst {
		t.Fatalf("the colleague got %d repeats of one login's emergencies in an instant", n)
	}
	// Each sender still got its confirmation.
	for i, a := range ph {
		if len(alertsFor(sink.take(a), "C"+itoa(i))) == 0 {
			t.Fatalf("phone %d got no confirmation of its re-send", i)
		}
	}
}
