// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"testing"
)

// R-B5 / B-08: one phone cannot hold several emergencies by JOINing new
// callsigns, an account holds at most one per phone signed in, and a
// flood of re-sends of one emergency is not copied to the agency per packet.
func TestRB5EmergencyLimitsPerSessionAndAccount(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "evil", "pw-evil")
	addUser(s, "a1", "mate", "pw-mate")
	a := udp(7301)
	mustLogin(t, s, sink, a, "evil", "a1", "pw-evil")
	s.handleJoin(&JoinPacket{Username: "evil", Channel: 1}, a)
	s.handleEmergencyAlert(&EmergencyAlert{Channel: 1, User: "evil", Active: true}, a)
	for i := 0; i < 12; i++ {
		name := "EV-" + itoa(i)
		s.handleJoin(&JoinPacket{Username: name, Channel: 1}, a)
		s.handleEmergencyAlert(&EmergencyAlert{Channel: 1, User: name, Active: true}, a)
	}
	if n := len(s.activeEmergencyCalls("a1")); n != 1 {
		t.Fatalf("one session holds %d emergencies", n)
	}
	// Five more sessions of the same account: one emergency per phone.
	for i := 0; i < 5; i++ {
		b := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 30), Port: 7400 + i}
		mustLogin(t, s, sink, b, "evil", "a1", "pw-evil")
		for j := 0; j < 4; j++ {
			name := "S" + itoa(i) + "-" + itoa(j)
			s.handleJoin(&JoinPacket{Username: name, Channel: 1}, b)
			s.handleEmergencyAlert(&EmergencyAlert{Channel: 1, User: name, Active: true}, b)
		}
	}
	if n := len(s.activeEmergencyCalls("a1")); n > 6 {
		t.Fatalf("an account with 6 phones holds %d emergencies", n)
	}

	// Re-sends of one emergency: a colleague gets a bounded number, the
	// caller always gets its confirmation.
	addUser(s, "a1", "obs", "pw-obs")
	m, o := udp(7302), udp(7303)
	mustLogin(t, s, sink, m, "mate", "a1", "pw-mate")
	s.handleJoin(&JoinPacket{Username: "mate", Channel: 1}, m)
	mustLogin(t, s, sink, o, "obs", "a1", "pw-obs")
	s.handleJoin(&JoinPacket{Username: "obs", Channel: 2}, o)
	sink.reset()
	for i := 0; i < 2000; i++ {
		s.handleEmergencyAlert(&EmergencyAlert{Channel: 1, User: "mate", Active: true, HasFix: true,
			Lat: 41 + float64(i)/1000, Lon: -74}, m)
	}
	if n := len(parseAlerts(sink.take(o))); n > emergencyRepeatBurst+2 {
		t.Fatalf("a colleague was sent %d alerts for one emergency re-sent 2000 times", n)
	}
	if n := len(parseAlerts(sink.take(m))); n != 2000 {
		t.Fatalf("the caller got %d of 2000 confirmations", n)
	}
	// A clear always goes out.
	s.handleEmergencyAlert(&EmergencyAlert{Channel: 1, User: "mate", Active: false}, m)
	al := parseAlerts(sink.take(o))
	if len(al) == 0 || al[0].active {
		t.Fatalf("colleague did not get the clear: %+v", al)
	}
}

// A real emergency on a login shared by two phones: the second phone's
// emergency is raised while the first is active.
func TestRB5SharedLoginTwoEmergencies(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "crew", "pw-crew")
	p1, p2 := udp(7311), udp(7312)
	mustLogin(t, s, sink, p1, "crew", "a1", "pw-crew")
	s.handleJoin(&JoinPacket{Username: "Engine1", Channel: 1}, p1)
	mustLogin(t, s, sink, p2, "crew", "a1", "pw-crew")
	s.handleJoin(&JoinPacket{Username: "Engine2", Channel: 1}, p2)
	s.handleEmergencyAlert(&EmergencyAlert{Channel: 1, User: "Engine1", Active: true}, p1)
	s.handleEmergencyAlert(&EmergencyAlert{Channel: 1, User: "Engine2", Active: true}, p2)
	if n := len(s.activeEmergencyCalls("a1")); n != 2 {
		t.Fatalf("%d of 2 emergencies raised on a shared login", n)
	}
}
