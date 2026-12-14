// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/binary"
	"net"
	"strings"
	"testing"
	"time"
)

// oldRosterNames reads the names of the last 0x11 in pkts (nil: none).
func oldRosterNames(t *testing.T, pkts [][]byte) []string {
	t.Helper()
	var last []byte
	for _, p := range pkts {
		if len(p) > 0 && p[0] == PacketTypeRoster {
			last = p
		}
	}
	if last == nil {
		return nil
	}
	n := int(binary.BigEndian.Uint16(last[1:3]))
	names := []string{}
	off := 3
	for i := 0; i < n; i++ {
		l := int(binary.BigEndian.Uint16(last[off : off+2]))
		names = append(names, string(last[off+2:off+2+l]))
		off += 2 + l
	}
	return names
}

// heardHeartbeatOf: is a relayed heartbeat of user among pkts?
func heardHeartbeatOf(pkts [][]byte, user string) bool {
	for _, p := range pkts {
		if len(p) > 0 && p[0] == PacketTypeHeartbeat {
			if hb, err := ParseHeartbeatPacket(p[1:]); err == nil && hb.Username == user {
				return true
			}
		}
	}
	return false
}

// A radio gateway is not a unit: it is left out of its own agency's roster
// and of a mutual-aid partner's, in the old 0x11 and in roster v2, while
// ordinary units (one with the same callsign in another agency included)
// are listed as before. Its heartbeats are not relayed as presence, it is
// not invited to an ad-hoc group, its name stays reserved, and it still
// gets a roster and other units' heartbeats itself.
func TestRosterLeavesOutRadioGateways(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.mutualAidLinks["l1"] = &MutualAidLink{ID: "l1", Agencies: []string{"a1", "a2"}, Channel: 15, Active: true}
	addUser(s, "a1", "medic1", "medic1-password-1")
	addUser(s, "a1", "unit9", "unit9-password-1")
	addUser(s, "a1", "bob", "bob-password-123")
	addUser(s, "a1", "gw1", "gateway-password-1")
	addUser(s, "a2", "engine7", "engine7-password-1")
	addUser(s, "a2", "gw1", "a2-gw1-password-1") // an ordinary unit of a2
	addUser(s, "a2", "gw2", "gateway-password-2")
	s.lmrBridges["b1"] = &LMRBridge{ID: "b1", Name: "Radio A", Username: "gw1", OwnerAgencyID: "a1", Agencies: []string{"a1"}, Channel: 100, Enabled: true}
	s.lmrBridges["b2"] = &LMRBridge{ID: "b2", Name: "Radio B", Username: "gw2", OwnerAgencyID: "a2", Agencies: []string{"a2"}, Channel: 101, Enabled: true}
	s.ensureLMRChannel("a1", 100, "Radio A")
	s.ensureLMRChannel("a2", 101, "Radio B")

	medic, unit9, bob := udp(7301), udp(7302), udp(7303)
	gw1 := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 9), Port: 7304}
	engine, a2gw1 := udp(7305), udp(7306)
	gw2 := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 9), Port: 7307}
	mustLogin(t, s, sink, medic, "medic1", "a1", "medic1-password-1")
	mustLogin(t, s, sink, unit9, "unit9", "a1", "unit9-password-1")
	mustLogin(t, s, sink, gw1, "gw1", "a1", "gateway-password-1")
	mustLogin(t, s, sink, engine, "engine7", "a2", "engine7-password-1")
	mustLogin(t, s, sink, a2gw1, "gw1", "a2", "a2-gw1-password-1")
	mustLogin(t, s, sink, gw2, "gw2", "a2", "gateway-password-2")
	join(s, medic, "medic1", 100)
	join(s, unit9, "unit9", 1)
	join(s, gw1, "gw1", 100)
	join(s, engine, "engine7", 1)
	join(s, a2gw1, "gw1", 1)
	join(s, gw2, "gw2", 101)
	if s.clients[userKey("a1", "gw1")] == nil || !s.isGatewayLogin(s.clients[userKey("a1", "gw1")]) {
		t.Fatal("the gateway did not join as the bridge's gateway")
	}

	// Old roster (0x11), own agency and partner.
	for _, a := range []*net.UDPAddr{medic, unit9, gw1, engine, a2gw1, gw2} {
		sink.take(a)
	}
	s.sendRoster("a1", true)
	s.sendRoster("a2", true)
	wantA1 := "medic1,unit9,engine7 (Agency a2),gw1 (Agency a2)"
	wantA2 := "engine7,gw1,medic1 (Agency a1),unit9 (Agency a1)"
	if got := strings.Join(oldRosterNames(t, sink.take(medic)), ","); got != wantA1 {
		t.Fatalf("a1's old roster: %q, want %q", got, wantA1)
	}
	if got := strings.Join(oldRosterNames(t, sink.take(engine)), ","); got != wantA2 {
		t.Fatalf("a2's old roster: %q, want %q", got, wantA2)
	}
	// The gateway itself still gets its agency's roster (without itself).
	if got := oldRosterNames(t, sink.take(gw1)); strings.Join(got, ",") != wantA1 {
		t.Fatalf("the gateway's own roster: %q, want %q", got, wantA1)
	}

	// Roster v2: a phone's first FULL, own agency and partner.
	for _, p := range []struct {
		addr       *net.UDPAddr
		user, want string
	}{{unit9, "unit9", wantA1}, {engine, "engine7", wantA2}} {
		ph := &r2Phone{self: p.user}
		s.handleHeartbeat(&HeartbeatPacket{Username: p.user, Flags: HeartbeatFlagRoster2}, p.addr)
		ph.take(t, sink.take(p.addr))
		if ph.fulls == 0 {
			t.Fatalf("%s: no FULL", p.user)
		}
		want := strings.Split(p.want, ",")
		got := ph.list()
		if len(got) != len(want) {
			t.Fatalf("%s's v2 roster: %v, want %v", p.user, got, want)
		}
		for _, n := range want {
			if !ph.names[n] {
				t.Fatalf("%s's v2 roster: %v, want %v", p.user, got, want)
			}
		}
	}

	// Presence by relayed heartbeat: a phone on the radio's channel hears
	// no copy of the gateway's heartbeat; the gateway still hears the
	// phone's.
	sink.take(medic)
	sink.take(gw1)
	s.handleHeartbeat(&HeartbeatPacket{Username: "gw1"}, gw1)
	if heardHeartbeatOf(sink.take(medic), "gw1") {
		t.Fatal("the gateway's heartbeat was relayed to a phone")
	}
	s.handleHeartbeat(&HeartbeatPacket{Username: "medic1"}, medic)
	if !heardHeartbeatOf(sink.take(gw1), "medic1") {
		t.Fatal("the gateway no longer hears the phones' heartbeats")
	}

	// An ad-hoc group naming the gateway does not invite it; the partner's
	// unit of the same callsign and an ordinary unit are invited.
	sink.take(gw1)
	sink.take(engine)
	sink.take(a2gw1)
	s.handleGroupCreateAdhoc(&GroupCreateAdhoc{Creator: "medic1", GroupName: "Team",
		Members: []string{"gw1", "engine7 (Agency a2)", "gw1 (Agency a2)"}}, medic)
	invited := func(a *net.UDPAddr) bool {
		for _, p := range sink.take(a) {
			if len(p) > 0 && p[0] == PacketTypeGroupInvite {
				return true
			}
		}
		return false
	}
	if invited(gw1) {
		t.Fatal("the gateway was invited to an ad-hoc group")
	}
	if !invited(engine) || !invited(a2gw1) {
		t.Fatal("an ordinary unit was not invited")
	}

	// The gateway's name is still reserved, online and not.
	loginWith(t, s, sink, bob, "bob", "a1", "bob-password-123")
	join(s, bob, "gw1", 0)
	if c := s.clients[userKey("a1", "gw1")]; c == nil || !sameUDPAddr(c.Addr, gw1) {
		t.Fatal("another account took the online gateway's callsign")
	}
	s.mu.Lock()
	s.dropClientLocked(userKey("a1", "gw1"))
	s.mu.Unlock()
	join(s, bob, "gw1", 0)
	if s.clients[userKey("a1", "gw1")] != nil {
		t.Fatal("another account took the offline gateway's callsign")
	}
}

// A login that becomes a radio gateway while online drops out of the
// phones' rosters at once (v2: a removal delta, old: a new 0x11), in its
// own agency and in a partner's, and comes back when it stops being one.
func TestRosterGatewayChangeWhileOnline(t *testing.T) {
	const window = 30 * time.Millisecond
	s := linkedServer(t)
	s.r2.deltaEvery = window
	s.lmrBridges = map[string]*LMRBridge{}
	cap := &captureSink{}
	s.testFloorSink = cap.add
	w1, w2, old, radio := r2Addr(1), r2Addr(2), r2Addr(3), r2Addr(4)
	c1 := &Client{Username: "watch1", AgencyID: "a1", Addr: w1, Roster2: true}
	c2 := &Client{Username: "watch2", AgencyID: "a2", Addr: w2, Roster2: true}
	s.clients[userKey("a1", "watch1")] = c1
	s.clients[userKey("a2", "watch2")] = c2
	s.clients[userKey("a1", "oldie")] = &Client{Username: "oldie", AgencyID: "a1", Addr: old}
	s.clients[userKey("a1", "radio1")] = &Client{Username: "radio1", AgencyID: "a1", Addr: radio}
	p1, p2 := &r2Phone{self: "watch1"}, &r2Phone{self: "watch2"}
	s.roster2SendFull(c1)
	s.roster2SendFull(c2)
	p1.take(t, cap.take(w1))
	p2.take(t, cap.take(w2))
	if !p1.names["radio1"] || !p2.names["radio1 (a1)"] {
		t.Fatalf("before: %v / %v", p1.list(), p2.list())
	}

	settle := func() {
		time.Sleep(3 * window)
		p1.take(t, cap.take(w1))
		p2.take(t, cap.take(w2))
	}
	// It becomes the gateway of a new bridge.
	s.mu.Lock()
	s.lmrBridges["b1"] = &LMRBridge{ID: "b1", Username: "radio1", OwnerAgencyID: "a1", Agencies: []string{"a1"}, Channel: 100, Enabled: true}
	s.mu.Unlock()
	cap.take(old)
	s.lmrGatewaysChanged("a1")
	settle()
	if p1.names["radio1"] || p2.names["radio1 (a1)"] {
		t.Fatalf("a new gateway is still listed: %v / %v", p1.list(), p2.list())
	}
	if p1.deltas == 0 || p2.deltas == 0 || p1.requests+p2.requests != 0 || p1.fulls != 1 || p2.fulls != 1 {
		t.Fatalf("not one removal delta each: p1 %+v p2 %+v", *p1, *p2)
	}
	if got := strings.Join(oldRosterNames(t, cap.take(old)), ","); got != "oldie,watch1,watch2 (a2)" {
		t.Fatalf("old phone after the change: %q", got)
	}

	// The bridge goes: it is a unit again.
	d1, d2 := p1.deltas, p2.deltas
	s.mu.Lock()
	delete(s.lmrBridges, "b1")
	s.mu.Unlock()
	s.lmrGatewaysChanged("a1")
	settle()
	if !p1.names["radio1"] || !p2.names["radio1 (a1)"] || p1.deltas == d1 || p2.deltas == d2 || p1.requests+p2.requests != 0 {
		t.Fatalf("not listed again by a delta: %v / %v", p1.list(), p2.list())
	}
	if got := strings.Join(oldRosterNames(t, cap.take(old)), ","); got != "oldie,radio1,watch1,watch2 (a2)" {
		t.Fatalf("old phone after the bridge went: %q", got)
	}
}
