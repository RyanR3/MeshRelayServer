// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"testing"
)

func countRecordsAt(s *Server, addr *net.UDPAddr) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, c := range s.clients {
		if c.Addr != nil && c.Addr.String() == addr.String() {
			n++
		}
	}
	return n
}

// One phone cannot put hundreds of callsigns online: at most
// maxCallsignsPerSession records per address, the quietest replaced.
func TestOneLoginCannotJoinUnlimitedCallsigns(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxClients = 1000
	addUser(s, "a1", "unit1", "pw-unit1")
	a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 40), Port: 41000}
	mustLogin(t, s, sink, a, "unit1", "a1", "pw-unit1")
	for i := 0; i < 50; i++ {
		s.newCallsignRate = nil // this test is about the per-phone count, not the rate
		s.handleJoin(&JoinPacket{Username: "ghost" + itoa(i), Channel: 1}, a)
	}
	if n := countRecordsAt(s, a); n > maxCallsignsPerSession {
		t.Fatalf("%d callsign records from one phone", n)
	}
	if !s.isAuthenticated(a) {
		t.Fatal("making room signed the phone out")
	}
	if s.clients[userKey("a1", "ghost49")] == nil {
		t.Fatal("the newest callsign was not kept")
	}
}

// max_clients is enforced for new callsigns; a unit already online rejoins.
func TestMaxClientsIsEnforced(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxClients = 3
	for i := 0; i < 5; i++ {
		name := "unit" + itoa(i)
		addUser(s, "a1", name, "pw-"+name)
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, byte(50+i)), Port: 41000}
		mustLogin(t, s, sink, a, name, "a1", "pw-"+name)
		s.handleJoin(&JoinPacket{Username: name, Channel: 1}, a)
	}
	if len(s.clients) != 3 {
		t.Fatalf("%d clients with max_clients 3", len(s.clients))
	}
	a0 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 50), Port: 41000}
	s.handleJoin(&JoinPacket{Username: "unit0", Channel: 2}, a0)
	if c := s.clients[userKey("a1", "unit0")]; c == nil || c.Channel != 2 {
		t.Fatal("a unit already online could not change channel on a full server")
	}
}

// "callsign (label)" names act as the callsign itself: one phone cannot
// raise a separate emergency per label, and its emergency belongs to its
// account, so it ends when the account is deleted.
func TestLabelledEmergenciesAreTheUnitsOwn(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "unit1", "pw-unit1")
	addUser(s, "a1", "unit2", "pw-unit2")
	a := udp(6101)
	mustLogin(t, s, sink, a, "unit1", "a1", "pw-unit1")
	s.handleJoin(&JoinPacket{Username: "unit1", Channel: 1}, a)
	for i := 0; i < 20; i++ {
		s.handleEmergencyAlert(&EmergencyAlert{Channel: 1, User: "unit1 (Unit " + itoa(i) + ")", Active: true}, a)
	}
	calls := s.activeEmergencyCalls("a1")
	if len(calls) != 1 || calls[0].User != "unit1" || calls[0].Account == "" {
		t.Fatalf("emergencies: %+v", calls)
	}
	// A second callsign on the same phone does not add a second emergency.
	s.handleJoin(&JoinPacket{Username: "unit1-b", Channel: 1}, a)
	s.handleEmergencyAlert(&EmergencyAlert{Channel: 1, User: "unit1-b", Active: true}, a)
	if n := len(s.activeEmergencyCalls("a1")); n != 1 {
		t.Fatalf("%d emergencies from one phone", n)
	}
	if err := s.RemoveUser("a1", "unit1"); err != nil {
		t.Fatal(err)
	}
	s.endOrphanEmergencies()
	if n := len(s.activeEmergencyCalls("a1")); n != 0 {
		t.Fatalf("%d emergencies survived the account's deletion", n)
	}
}

// New look-alike callsigns are refused; names the server already knows keep
// working.
func TestLookAlikeCallsignsAreRefused(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "unit1", "pw-unit1")
	a := udp(6102)
	mustLogin(t, s, sink, a, "unit1", "a1", "pw-unit1")
	bad := []string{
		"unit2 ", " unit2", "unit​2", "unit2‮", "unit⁦2", "аlpha",
		"unit2 (Agency a1)", "unit2 (agency A2)", "unit2 [a1]", "unit2 x",
	}
	for _, name := range bad {
		s.handleJoin(&JoinPacket{Username: name, Channel: 1}, a)
		if s.clients[userKey("a1", name)] != nil {
			t.Fatalf("look-alike callsign %q accepted", name)
		}
	}
	for _, name := range []string{"Medic 7 (ALS)", "Engine-41", "Équipe 3", "Пожарный 1"} {
		s.handleJoin(&JoinPacket{Username: name, Channel: 1}, a)
		if s.clients[userKey("a1", name)] == nil {
			t.Fatalf("ordinary callsign %q refused", name)
		}
	}
	// A name JOINed before this rule (kept in the last-channel list) still works.
	s.lastChannel[userKey("a1", "old (Agency a2)")] = 1
	s.handleJoin(&JoinPacket{Username: "old (Agency a2)", Channel: 1}, a)
	if s.clients[userKey("a1", "old (Agency a2)")] == nil {
		t.Fatal("a known callsign was refused")
	}
}

// A partner agency's message to "unit2 (Agency a1)" (how its roster shows
// a1's unit2) reaches a1's unit2 every time, never a record whose own name
// is "unit2 (Agency a1)".
func TestRosterFormNameNeverReachesImpostor(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.mutualAidLinks["l"] = &MutualAidLink{ID: "l", Agencies: []string{"a1", "a2"}, Channel: 1, Active: true}
	addUser(s, "a1", "unit2", "pw-unit2")
	addUser(s, "a1", "unit3", "pw-unit3")
	addUser(s, "a2", "peer", "pw-peer")
	real, imp, peer := udp(6201), udp(6202), udp(6203)
	mustLogin(t, s, sink, real, "unit2", "a1", "pw-unit2")
	mustLogin(t, s, sink, imp, "unit3", "a1", "pw-unit3")
	mustLogin(t, s, sink, peer, "peer", "a2", "pw-peer")
	s.handleJoin(&JoinPacket{Username: "unit2", Channel: 1}, real)
	s.lastChannel[userKey("a1", "unit2 (Agency a1)")] = 1 // grandfathered impostor name
	s.handleJoin(&JoinPacket{Username: "unit2 (Agency a1)", Channel: 1}, imp)
	s.handleJoin(&JoinPacket{Username: "peer", Channel: 1}, peer)
	sink.reset()
	for i := 0; i < 40; i++ {
		s.handleTextPacket(&TextMessagePacket{Sender: "peer", Recipient: "unit2 (Agency a1)", Content: "private"}, peer)
	}
	if n := sink.countType(imp, PacketTypeText); n != 0 {
		t.Fatalf("the impostor got %d of 40 private messages", n)
	}
	if n := sink.countType(real, PacketTypeText); n != 40 {
		t.Fatalf("the real unit got %d of 40", n)
	}
}
