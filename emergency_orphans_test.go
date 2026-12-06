// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"testing"
	"time"
)

// R-B5: "sign in, JOIN a new name, raise, sign out" over and over leaves at
// most the login's orphan cap of emergencies; the newest are kept, every
// raise went through, and a live phone's older emergency is untouched.
func TestRB5OrphanEmergenciesCappedPerLogin(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "crew", "pw-crew-123")
	live := udp(30270)
	mustLogin(t, s, sink, live, "crew", "a1", "pw-crew-123")
	join(s, live, "Engine1", 1)
	xEmergency(s, live, "Engine1", 1, true)
	for i := 0; i < 30; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 30), Port: 30000 + i}
		mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
		join(s, a, "Ghost"+itoa(i), 1)
		xEmergency(s, a, "Ghost"+itoa(i), 1, true)
		if !s.emergencyActiveFor("a1", "Ghost"+itoa(i)) {
			t.Fatalf("raise %d was refused", i)
		}
		s.handleLeave(a)
		s.emergencyTick()
	}
	n := len(s.activeEmergencyCalls("a1"))
	if n != 1+defaultMaxOrphanEmergenciesPerAcct {
		t.Fatalf("%d emergencies active, want the live one and %d orphans", n, defaultMaxOrphanEmergenciesPerAcct)
	}
	if !s.emergencyActiveFor("a1", "Engine1") {
		t.Fatal("a live phone's emergency was cleared")
	}
	if !s.emergencyActiveFor("a1", "Ghost29") || s.emergencyActiveFor("a1", "Ghost0") {
		t.Fatal("not the oldest orphans were cleared")
	}
}

// R-B5 / U-B2: an orphan (a phone that raised and then lost its
// connection) stays 30 minutes without activity, as any emergency: still
// active after 11 minutes, cleared after 31; a live phone's emergency as
// old is not touched.
func TestUB2OrphanEmergencyKept30Minutes(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "crew", "pw-crew-123")
	live, gone := udp(30271), udp(30272)
	mustLogin(t, s, sink, live, "crew", "a1", "pw-crew-123")
	join(s, live, "Engine1", 1)
	xEmergency(s, live, "Engine1", 1, true)
	mustLogin(t, s, sink, gone, "crew", "a1", "pw-crew-123")
	join(s, gone, "Engine2", 1)
	xEmergency(s, gone, "Engine2", 1, true)
	s.handleLeave(gone)
	start := time.Now()
	s.orphanEmergencyTick(start)
	age := func(d time.Duration) {
		s.emergMu.Lock()
		for _, e := range s.emergCalls["a1"] {
			e.LastActive = start.Add(-d)
		}
		s.emergMu.Unlock()
		s.orphanEmergencyTick(start.Add(d))
	}
	age(11 * time.Minute)
	if !s.emergencyActiveFor("a1", "Engine2") {
		t.Fatal("an orphan was cleared after 11 minutes; it must stay 30")
	}
	age(31 * time.Minute)
	if s.emergencyActiveFor("a1", "Engine2") {
		t.Fatal("an orphan was not cleared after 31 minutes")
	}
	if !s.emergencyActiveFor("a1", "Engine1") {
		t.Fatal("a live phone's emergency was cleared")
	}
}
