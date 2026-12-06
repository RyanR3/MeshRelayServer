// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"testing"
	"time"
)

// R-B7 / B-03: requested roster FULLs of one account, across all its
// sessions, stay within the account's large-reply ceiling.
func TestRB7RosterRequestsShareAnAccountBudget(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxClients = 1000
	addUser(s, "a1", "evil", "pw-evil")
	var addrs []*net.UDPAddr
	for i := 0; i < 50; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 60), Port: 9000 + i}
		mustLogin(t, s, sink, a, "evil", "a1", "pw-evil")
		s.newCallsignRate = nil
		name := "Unit-with-a-long-callsign-number-" + itoa(i)
		join(s, a, name, 1)
		s.handleHeartbeat(&HeartbeatPacket{Username: name, Flags: HeartbeatFlagRoster2}, a)
		addrs = append(addrs, a)
	}
	sink.reset()
	total := 0
	for round := 0; round < 200; round++ {
		s.mu.Lock()
		for _, c := range s.clients {
			c.r2.lastFull = time.Time{} // past the per-record 5 s window
		}
		s.mu.Unlock()
		for _, a := range addrs {
			s.handleRoster2Request(&Roster2Request{Version: roster2Version}, a)
		}
		for _, a := range addrs {
			for _, p := range sink.take(a) {
				total += len(p)
			}
		}
	}
	t.Logf("requested rosters: %d bytes", total)
	if total < rosterAcctBurst/2 {
		t.Fatalf("fixture: only %d bytes of rosters sent", total)
	}
	if total > rosterAcctBurst+256<<10 { // plus what refills while the test runs
		t.Fatalf("one account was sent %d bytes of requested rosters (ceiling %d)", total, rosterAcctBurst)
	}
}

// S-B8: one session of a shared login asking for rosters without pause
// does not hold a colleague's roster back.
func TestSB8RosterBudgetPerSession(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "crew", "pw-crew")
	a, b := udp(9301), udp(9302)
	for i, p := range []*net.UDPAddr{a, b} {
		mustLogin(t, s, sink, p, "crew", "a1", "pw-crew")
		name := "Crew-member-with-a-long-callsign-" + itoa(i)
		join(s, p, name, 1)
		s.handleHeartbeat(&HeartbeatPacket{Username: name, Flags: HeartbeatFlagRoster2}, p)
	}
	// Session a has pulled a megabyte of rosters.
	s.largeReplies.charge(a.String(), userKey("a1", "crew"), 1<<20, time.Now())
	if s.largeReplies.wait(a.String(), userKey("a1", "crew"), time.Now()) == 0 {
		t.Fatal("fixture: the session's budget was not spent")
	}
	sink.reset()
	s.mu.Lock()
	for _, c := range s.clients {
		c.r2.lastFull = time.Time{}
	}
	s.mu.Unlock()
	s.handleRoster2Request(&Roster2Request{Version: roster2Version}, a)
	if len(sink.take(a)) != 0 {
		t.Fatal("the session past its budget was sent a roster at once")
	}
	sink.reset()
	s.handleRoster2Request(&Roster2Request{Version: roster2Version}, b)
	if len(sink.take(b)) == 0 {
		t.Fatal("a colleague's roster request was held back by another session of the login")
	}
}
