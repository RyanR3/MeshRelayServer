// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"testing"
)

// echoes counts the heartbeat echoes among what the phone received at addr.
func echoes(p *secPhone, addr *net.UDPAddr) int {
	inner, _ := p.recv(addr)
	n := 0
	for _, b := range inner {
		if len(b) > 0 && b[0] == PacketTypeHeartbeat {
			n++
		}
	}
	return n
}

func signedInPhone(t *testing.T, s *Server, sink *secSink, addr *net.UDPAddr) *secPhone {
	t.Helper()
	addUser(s, "a1", "unit1", "unit1-password-1")
	p := &secPhone{t: t, s: s, sink: sink, addr: addr}
	if p.signIn("unit1", "a1", "unit1-password-1") != 1 {
		t.Fatal("sign-in failed")
	}
	p.sendInner(joinPacket("unit1", 1))
	sink.takeRaw(addr)
	return p
}

// R-A5 / R-D4 / D-10: someone on the path sends the phone's packets from
// other addresses before the phone's own arrive. Each one moved the session
// and spent a move; after six the phone's own packets were refused and it
// heard nothing for up to 10 s. Now a move back to the sign-in address is
// free, the phone's packets are always handled, and the phone keeps hearing
// everything meanwhile (copies go home).
func TestRA5ReplayedPacketsCannotSpendThePhonesMoves(t *testing.T) {
	s, sink := newSecServer(t)
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 70), Port: 41070}
	p := signedInPhone(t, s, sink, home)
	for i := 0; i < 30; i++ {
		x := &net.UDPAddr{IP: net.IPv4(203, 0, 113, byte(i)), Port: 42000 + i}
		// The attacker's copy of packet n arrives first, from x ...
		p.send++
		s.handlePacket(p.sealAt(p.send, heartbeatPacket("unit1")), x)
		// ... the phone still hears the echo at home.
		if echoes(p, home) == 0 {
			t.Fatalf("round %d: the phone heard nothing while its packet was replayed elsewhere", i)
		}
		sink.takeRaw(x)
		// Then the phone's own next packet: handled, session back home.
		p.sendInner(heartbeatPacket("unit1"))
		if echoes(p, home) == 0 || !s.isAuthenticated(home) {
			t.Fatalf("round %d: the phone's own packet was not answered at home", i)
		}
	}
	// The phone's moves are all still there: it really changes network now.
	lte := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 43000}
	p.sendFrom(lte, heartbeatPacket("unit1"))
	if !s.isAuthenticated(lte) || echoes(p, lte) == 0 {
		t.Fatal("a real move after the replays was refused or not answered at once")
	}
}

// R-D4: a move refused for lack of moves no longer drops the phone's packet:
// it is handled and answered where the session is.
func TestRD4RefusedMoveStillHandlesThePacket(t *testing.T) {
	s, sink := newSecServer(t)
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 71), Port: 41071}
	p := signedInPhone(t, s, sink, home)
	var last *net.UDPAddr
	for i := 0; i < secMoveBurst; i++ {
		last = &net.UDPAddr{IP: net.IPv4(203, 0, 113, byte(100+i)), Port: 42100}
		p.sendFrom(last, heartbeatPacket("unit1"))
	}
	sink.takeRaw(last)
	refusedAt := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 200), Port: 42200}
	p.sendFrom(refusedAt, heartbeatPacket("unit1"))
	if s.isAuthenticated(refusedAt) {
		t.Fatal("the move budget did not hold")
	}
	if echoes(p, last) == 0 {
		t.Fatal("the packet of a refused move was dropped instead of handled")
	}
	// And the way home is always open.
	p.sendInner(heartbeatPacket("unit1"))
	if !s.isAuthenticated(home) || echoes(p, home) == 0 {
		t.Fatal("the session could not come home with its moves used up")
	}
}

// R-B7 / B-01: an account holder forges its session's source address to
// aim large replies at a third party. Large replies to an address the
// session moved to without a new sign-in are limited to three times what
// came from there plus a small allowance; small packets still flow, so a
// phone whose NAT mapping changed keeps working at once.
func TestRB7LargeRepliesToAnUnprovenAddressAreLimited(t *testing.T) {
	s, sink := newSecServer(t)
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 72), Port: 41072}
	p := signedInPhone(t, s, sink, home)
	victim := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 99), Port: 9999}
	hb := p.sealAt(p.send+1, heartbeatPacket("unit1"))
	p.sendFrom(victim, heartbeatPacket("unit1")) // forged source: the victim
	if !s.isAuthenticated(victim) {
		t.Fatal("setup: the session did not move")
	}
	if echoes(p, victim) == 0 {
		t.Fatal("the heartbeat echo did not follow the move at once")
	}
	page := roster2Header(roster2KindFull, 1, 1100)
	page = append(page, make([]byte, 1100-len(page))...)
	for i := 0; i < 100; i++ {
		s.sendPacket(page, victim)
	}
	got := 0
	for _, pk := range sink.takeRaw(victim) {
		got += len(pk)
	}
	allowed := secAwayCreditFactor*len(hb) + 2*1100 // one page of steady allowance, rounding
	if got > allowed {
		t.Fatalf("the third party got %d bytes of roster pages for a %d-byte packet (allowed %d)", got, len(hb), allowed)
	}
	// Small packets are not limited.
	for i := 0; i < 50; i++ {
		s.sendPacket(heartbeatPacket("unit1"), victim)
	}
	if n := len(sink.takeRaw(victim)); n != 50 {
		t.Fatalf("%d of 50 small packets reached the away address", n)
	}
	// The phone at home got copies of everything, the large ones too.
	inner, _ := p.recv(home)
	if len(inner) < 150 {
		t.Fatalf("home got %d copies, want every packet", len(inner))
	}
	// Signed in again from there: the address is proven, nothing is limited.
	addr2 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 73), Port: 41073}
	p2 := &secPhone{t: t, s: s, sink: sink, addr: addr2}
	if p2.signIn("unit1", "a1", "unit1-password-1") != 1 {
		t.Fatal("second sign-in failed")
	}
	for i := 0; i < 20; i++ {
		s.sendPacket(page, addr2)
	}
	if n := len(sink.takeRaw(addr2)); n != 20 {
		t.Fatalf("%d of 20 pages to a signed-in address", n)
	}
}

// The credit earned at one away address does not carry to the next.
func TestAwayCreditDoesNotFollowTheSession(t *testing.T) {
	s, sink := newSecServer(t)
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 74), Port: 41074}
	p := signedInPhone(t, s, sink, home)
	own := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 74), Port: 42074}
	p.sendFrom(own, heartbeatPacket("unit1"))
	big := make([]byte, 1000)
	for i := 0; i < 40; i++ {
		p.sendFrom(own, append([]byte{PacketTypeText}, big...)) // earns credit at its own address
	}
	victim := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 74), Port: 9999}
	p.sendFrom(victim, heartbeatPacket("unit1"))
	sink.takeRaw(victim)
	page := roster2Header(roster2KindFull, 1, 1100)
	page = append(page, make([]byte, 1100-len(page))...)
	for i := 0; i < 20; i++ {
		s.sendPacket(page, victim)
	}
	if n := len(sink.takeRaw(victim)); n > 1 {
		t.Fatalf("%d pages reached the new away address on credit earned elsewhere", n)
	}
}

// The same for a phone that really moved (its NAT mapping changed): replays
// from elsewhere between its own packets do not use up its moves either.
func TestRA5ReplaysAfterARealMoveDoNotSpendMoves(t *testing.T) {
	s, sink := newSecServer(t)
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 75), Port: 41075}
	p := signedInPhone(t, s, sink, home)
	b := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 75), Port: 52075} // new NAT port
	p.sendFrom(b, heartbeatPacket("unit1"))
	for i := 0; i < 30; i++ {
		x := &net.UDPAddr{IP: net.IPv4(203, 0, 113, byte(i)), Port: 42000 + i}
		p.send++
		s.handlePacket(p.sealAt(p.send, heartbeatPacket("unit1")), x)
		p.sendFrom(b, heartbeatPacket("unit1"))
		if !s.isAuthenticated(b) {
			t.Fatalf("round %d: the phone's own packet did not bring the session back", i)
		}
	}
	c := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 11), Port: 43001}
	p.sendFrom(c, heartbeatPacket("unit1"))
	if !s.isAuthenticated(c) {
		t.Fatal("a real move after the replays was refused")
	}
}
