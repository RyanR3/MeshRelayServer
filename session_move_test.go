// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"testing"
	"time"
)

// A session move takes only what belongs to the session's own account, never
// another phone's records that share the old address, and never lands on an
// address where someone else is signed in. A packet from another agency's
// session sent with a forged source address used to carry the victim's
// address, and then (when the session moved back) the victim's client record
// with all of its channel audio, private texts and roster.
func TestSessionMoveTakesOnlyItsOwnRecords(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "unit1", "unit1-password-1")
	addUser(s, "a2", "other1", "other1-password-1")
	victimAddr := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 20), Port: 41000}
	victim := &secPhone{t: t, s: s, sink: sink, addr: victimAddr}
	if victim.signIn("unit1", "a1", "unit1-password-1") != 1 {
		t.Fatal("victim sign-in failed")
	}
	victim.sendInner(joinPacket("unit1", 1))
	attAddr := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 30), Port: 42000}
	att := &secPhone{t: t, s: s, sink: sink, addr: attAddr}
	if att.signIn("other1", "a2", "other1-password-1") != 1 {
		t.Fatal("attacker sign-in failed")
	}
	att.sendInner(joinPacket("other1", 1))

	// 1. The attacker's sealed packet arrives with the victim's address.
	att.sendFrom(victimAddr, heartbeatPacket("other1"))
	if got := s.getAuthenticatedAgency(victimAddr); got != "a1" {
		t.Fatalf("the victim's address now signs in as agency %q", got)
	}
	// 2. Then from its own address again.
	att.sendFrom(attAddr, heartbeatPacket("other1"))
	s.mu.RLock()
	c := s.clients[userKey("a1", "unit1")]
	s.mu.RUnlock()
	if c == nil || c.Addr.String() != victimAddr.String() {
		t.Fatalf("the victim's record moved: %v", c)
	}
	if s.getAuthenticatedAgency(attAddr) != "a2" || s.getAuthenticatedAgency(victimAddr) != "a1" {
		t.Fatal("sign-ins were mixed up")
	}
}

// Even when the old address is NOT signed in by anyone else (so the move is
// allowed), only the session's own account's records go with it.
func TestSessionMoveLeavesOtherAccountsRecords(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "unit1", "unit1-password-1")
	addUser(s, "a1", "unit2", "unit2-password-1")
	a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 21), Port: 41001}
	p := &secPhone{t: t, s: s, sink: sink, addr: a}
	if p.signIn("unit1", "a1", "unit1-password-1") != 1 {
		t.Fatal("sign-in failed")
	}
	p.sendInner(joinPacket("unit1", 1))
	// A stale record of another account left at the same address.
	s.mu.Lock()
	s.clients[userKey("a1", "unit2")] = &Client{Username: "unit2", AgencyID: "a1", Account: userKey("a1", "unit2"), Addr: a, Channel: 1, LastHeartbeat: time.Now()}
	s.mu.Unlock()
	lte := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 31), Port: 42001}
	p.sendFrom(lte, heartbeatPacket("unit1"))
	s.mu.RLock()
	defer s.mu.RUnlock()
	if c := s.clients[userKey("a1", "unit1")]; c == nil || c.Addr.String() != lte.String() {
		t.Fatal("the session's own record did not follow it")
	}
	if c := s.clients[userKey("a1", "unit2")]; c.Addr.String() != a.String() {
		t.Fatal("another account's record moved with the session")
	}
}

// A packet that was held back and is sent later (its counter is below the
// newest one already received) never moves the session, and a session that
// keeps being moved runs out of moves.
func TestSessionMoveNeedsNewestPacketAndIsRateLimited(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "unit1", "unit1-password-1")
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 22), Port: 41002}
	p := &secPhone{t: t, s: s, sink: sink, addr: home}
	if p.signIn("unit1", "a1", "unit1-password-1") != 1 {
		t.Fatal("sign-in failed")
	}
	p.sendInner(joinPacket("unit1", 1))
	held := p.sealAt(50, heartbeatPacket("unit1"))
	p.send = 50
	p.sendInner(heartbeatPacket("unit1")) // counter 51 arrives first
	elsewhere := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 32), Port: 42002}
	s.handlePacket(held, elsewhere)
	if s.isAuthenticated(elsewhere) || !s.isAuthenticated(home) {
		t.Fatal("a held-back packet moved the session")
	}

	moves := 0
	for i := 0; i < 20; i++ {
		to := &net.UDPAddr{IP: net.IPv4(203, 0, 113, byte(40+i)), Port: 43000}
		p.sendFrom(to, heartbeatPacket("unit1"))
		if s.isAuthenticated(to) {
			moves++
		}
	}
	if moves != secMoveBurst {
		t.Fatalf("%d moves in a row allowed, want %d", moves, secMoveBurst)
	}
}

func heartbeatPacket(callsign string) []byte {
	return secPutStr([]byte{PacketTypeHeartbeat}, callsign)
}
