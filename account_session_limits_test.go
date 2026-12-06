// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"testing"
	"time"
)

func accountUnits(s *Server, account string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, c := range s.clients {
		if c.Account == account {
			n++
		}
	}
	return n
}

func accountSessions(s *Server, account string) int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for a, acct := range s.authAccounts {
		if acct == account && s.authSessions[a].joined {
			n++
		}
	}
	return n
}

// R-B1 / B-05: one account opening many sessions, each with three
// callsigns, cannot take every unit slot of the server; another agency's
// unit still comes online.
func TestRB1OneAccountCannotFillTheServer(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxClients = 200
	s.config.MaxSessionsPerAccount = 10
	s.config.MaxUnitsPerAccount = 15
	addUser(s, "a1", "evil", "pw-evil")
	addUser(s, "a2", "good", "pw-good")
	for i := 0; i < 40; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 30000 + i}
		mustLogin(t, s, sink, a, "evil", "a1", "pw-evil")
		s.newCallsignRate = nil // this test is about the ceilings, not the rate
		for j := 0; j < 3; j++ {
			s.handleJoin(&JoinPacket{Username: "ghost" + itoa(i*3+j), Channel: 1}, a)
		}
	}
	acct := userKey("a1", "evil")
	if n := accountUnits(s, acct); n > 15 {
		t.Fatalf("one account holds %d units, ceiling 15", n)
	}
	if n := accountSessions(s, acct); n > 10 {
		t.Fatalf("one account holds %d joined sessions, ceiling 10", n)
	}
	g := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 8), Port: 40000}
	mustLogin(t, s, sink, g, "good", "a2", "pw-good")
	s.handleJoin(&JoinPacket{Username: "good", Channel: 1}, g)
	if s.clients[userKey("a2", "good")] == nil {
		t.Fatal("another agency's unit could not come online")
	}
	// Nobody live is signed out for a newcomer (S-B3): the account's first
	// callsigns are still online.
	if s.clients[userKey("a1", "ghost0")] == nil {
		t.Fatal("a live callsign of the account was replaced by a newcomer")
	}
}

// A phone that reconnects from a new address while its stale session is
// still counted is never locked out by it.
func TestRB1ReconnectAtCeilingIsNotLockedOut(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxSessionsPerAccount = 2
	addUser(s, "a1", "crew", "pw-crew")
	p1 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 9), Port: 1001}
	p2 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 10), Port: 1002}
	mustLogin(t, s, sink, p1, "crew", "a1", "pw-crew")
	s.handleJoin(&JoinPacket{Username: "Engine1", Channel: 1}, p1)
	mustLogin(t, s, sink, p2, "crew", "a1", "pw-crew")
	s.handleJoin(&JoinPacket{Username: "Engine2", Channel: 1}, p2)
	// Engine1's phone moves network: new address, old session still there
	// and silent since (it missed a heartbeat).
	s.clients[userKey("a1", "Engine1")].LastHeartbeat = time.Now().Add(-sessionSilentAfter - time.Second)
	s.authSessions[p1.String()] = authSession{at: time.Now().Add(-time.Minute), cred: credPassword, sid: s.authSessions[p1.String()].sid, joined: true}
	p1b := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 1003}
	mustLogin(t, s, sink, p1b, "crew", "a1", "pw-crew")
	s.handleJoin(&JoinPacket{Username: "Engine1", Channel: 1}, p1b)
	// Without a device key the JOIN itself waits for three missed
	// heartbeats (T-B4); the phone's next heartbeat moves its unit.
	s.handleHeartbeat(&HeartbeatPacket{Username: "Engine1"}, p1b)
	c := s.clients[userKey("a1", "Engine1")]
	if c == nil || c.Addr.String() != p1b.String() {
		t.Fatal("the reconnecting phone was locked out")
	}
	if s.clients[userKey("a1", "Engine2")] == nil {
		t.Fatal("the other live phone was signed out")
	}
}

// A guest event's QR is shared by every guest: its account gets its own,
// larger ceiling.
func TestRB1GuestEventHasItsOwnCeiling(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxSessionsPerAccount = 2
	s.config.MaxUnitsPerAccount = 2
	s.config.MaxSessionsPerGuestEvent = 30
	s.agencies["event-x"] = &Agency{ID: "event-x", Name: "Event", MaxUsers: 1000}
	s.ensureAgencyChannels("event-x")
	addUser(s, "event-x", "guest-x", "pw-guest")
	s.guestEvents["x"] = &GuestEvent{ID: "x", AgencyID: "event-x", Username: "guest-x"}
	for i := 0; i < 20; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, byte(20+i)), Port: 2000 + i}
		mustLogin(t, s, sink, a, "guest-x", "event-x", "pw-guest")
		s.handleJoin(&JoinPacket{Username: "Visitor" + itoa(i), Channel: 1}, a)
	}
	if n := accountUnits(s, userKey("event-x", "guest-x")); n != 20 {
		t.Fatalf("%d of 20 guests online", n)
	}
}

// S-B3: at the session ceiling a newcomer never signs out a live phone of
// the login; it is refused and told why. A heartbeat flood by one holder
// changes nothing.
func TestSB3NewcomerRefusedNoLiveSessionSignedOut(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxSessionsPerAccount = 5
	addUser(s, "a1", "crew", "pw-crew")
	var real []*net.UDPAddr
	for i := 0; i < 5; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 40), Port: 3000 + i}
		mustLogin(t, s, sink, a, "crew", "a1", "pw-crew")
		join(s, a, "Unit"+itoa(i), 1)
		real = append(real, a)
	}
	for i := 0; i < 50; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 41), Port: 3100 + i}
		mustLogin(t, s, sink, a, "crew", "a1", "pw-crew")
		sink.reset()
		join(s, a, "Squat"+itoa(i), 1)
		s.handleHeartbeat(&HeartbeatPacket{Username: "Squat" + itoa(i)}, a)
		if i == 0 && !textWith(sink.take(a), "already in use on 5 devices") {
			t.Fatal("the refused newcomer was not told why")
		}
	}
	for i := range real {
		if c := s.clients[userKey("a1", "Unit"+itoa(i))]; c == nil || c.Addr.String() != real[i].String() {
			t.Fatalf("live phone %d was signed out by a newcomer", i)
		}
	}
	if n := accountSessions(s, userKey("a1", "crew")); n != 5 {
		t.Fatalf("%d sessions joined, ceiling 5", n)
	}
}

// S-B3: the same device key coming back takes its old session's place at
// once; a stale session (missed heartbeats) makes room for anyone.
func TestSB3SameDeviceOrStaleSessionMakesRoom(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxSessionsPerAccount = 2
	addUser(s, "a1", "crew", "pw-crew")
	p1 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 50), Port: 1}
	p2 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 51), Port: 2}
	mustLogin(t, s, sink, p1, "crew", "a1", "pw-crew")
	join(s, p1, "Engine1", 1)
	mustLogin(t, s, sink, p2, "crew", "a1", "pw-crew")
	join(s, p2, "Engine2", 1)
	setCred := func(a *net.UDPAddr, cred string) {
		as := s.authSessions[a.String()]
		as.cred = cred
		s.authSessions[a.String()] = as
	}
	setCred(p1, deviceCred("dev-1"))
	// The same device (key) from a new network, its old session still live.
	p1b := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 50), Port: 3}
	mustLogin(t, s, sink, p1b, "crew", "a1", "pw-crew")
	setCred(p1b, deviceCred("dev-1"))
	join(s, p1b, "Engine1", 1)
	if c := s.clients[userKey("a1", "Engine1")]; c == nil || c.Addr.String() != p1b.String() {
		t.Fatal("the same device coming back was refused")
	}
	// A third device: refused while both are live.
	p3 := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 51), Port: 4}
	mustLogin(t, s, sink, p3, "crew", "a1", "pw-crew")
	join(s, p3, "Engine3", 1)
	if s.clients[userKey("a1", "Engine3")] != nil {
		t.Fatal("a newcomer took a live session's place")
	}
	// Engine2's phone went away (three heartbeats missed): room.
	s.clients[userKey("a1", "Engine2")].LastHeartbeat = time.Now().Add(-sessionReplaceAfter - time.Second)
	as := s.authSessions[p2.String()]
	as.at = time.Now().Add(-time.Minute)
	s.authSessions[p2.String()] = as
	join(s, p3, "Engine3", 1)
	if s.clients[userKey("a1", "Engine3")] == nil || s.clients[userKey("a1", "Engine2")] != nil {
		t.Fatal("a stale session did not make room")
	}
}

// S-B3 / S-B9: with the ceilings at 1, two phones of one login do not sign
// each other out: the second is refused until the first goes away.
func TestSB3CeilingOfOneNoPingPong(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxSessionsPerAccount = 1
	s.config.MaxUnitsPerAccount = 1
	addUser(s, "a1", "solo", "pw-solo")
	p1, p2 := udp(7601), udp(7602)
	mustLogin(t, s, sink, p1, "solo", "a1", "pw-solo")
	join(s, p1, "Car1", 1)
	mustLogin(t, s, sink, p2, "solo", "a1", "pw-solo")
	for i := 0; i < 10; i++ {
		join(s, p2, "Car2", 1)
		s.handleHeartbeat(&HeartbeatPacket{Username: "Car2"}, p2)
		s.handleHeartbeat(&HeartbeatPacket{Username: "Car1"}, p1)
	}
	if c := s.clients[userKey("a1", "Car1")]; c == nil || c.Addr.String() != p1.String() {
		t.Fatal("the first phone was signed out")
	}
	if s.clients[userKey("a1", "Car2")] != nil {
		t.Fatal("the second phone got past a ceiling of 1")
	}
}

// S-B3: one address may hold only its share of a guest event's sessions;
// guests from elsewhere still get in, and nobody live is signed out.
func TestSB3GuestEventSharePerAddress(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxSessionsPerGuestEvent = 10
	s.agencies["event-x"] = &Agency{ID: "event-x", Name: "Event", MaxUsers: 1000}
	s.ensureAgencyChannels("event-x")
	addUser(s, "event-x", "guest-x", "pw-guest")
	s.guestEvents["x"] = &GuestEvent{ID: "x", AgencyID: "event-x", Username: "guest-x"}
	acct := userKey("event-x", "guest-x")
	// Three real guests first.
	for i := 0; i < 3; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, byte(60+i)), Port: 5000}
		mustLogin(t, s, sink, a, "guest-x", "event-x", "pw-guest")
		join(s, a, "Guest"+itoa(i), 1)
	}
	// One holder of the QR opens 30 sessions from one address.
	for i := 0; i < 30; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 99), Port: 6000 + i}
		mustLogin(t, s, sink, a, "guest-x", "event-x", "pw-guest")
		for j := 0; j < 3; j++ {
			join(s, a, "Hog"+itoa(i*3+j), 1)
		}
	}
	hog := 0
	for _, c := range s.clients {
		if c.Account == acct && c.Addr.IP.Equal(net.IPv4(198, 51, 100, 99)) {
			hog++
		}
	}
	if hog > 6 {
		t.Fatalf("one address holds %d of a guest event's 10 units", hog)
	}
	for i := 0; i < 3; i++ {
		if s.clients[userKey("event-x", "Guest"+itoa(i))] == nil {
			t.Fatalf("real guest %d was signed out", i)
		}
	}
	// Another guest still gets in.
	a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 70), Port: 5000}
	mustLogin(t, s, sink, a, "guest-x", "event-x", "pw-guest")
	join(s, a, "Late", 1)
	if s.clients[userKey("event-x", "Late")] == nil {
		t.Fatal("a guest from another address was refused")
	}
}

// S-B3: guests of an event behind one venue Wi-Fi address (one public
// address) all get in, up to the event's ceiling less the tenth kept for
// other networks.
func TestSB3GuestEventVenueBehindOneAddress(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxSessionsPerGuestEvent = 20
	s.agencies["event-v"] = &Agency{ID: "event-v", Name: "Event", MaxUsers: 1000}
	s.ensureAgencyChannels("event-v")
	addUser(s, "event-v", "guest-v", "pw-guest")
	s.guestEvents["v"] = &GuestEvent{ID: "v", AgencyID: "event-v", Username: "guest-v"}
	for i := 0; i < 17; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 40), Port: 5000 + i}
		mustLogin(t, s, sink, a, "guest-v", "event-v", "pw-guest")
		join(s, a, "Venue"+itoa(i), 1)
		if s.clients[userKey("event-v", "Venue"+itoa(i))] == nil {
			t.Fatalf("guest %d behind the venue address was refused", i)
		}
	}
	// The 19th from the venue is held back; a guest on another network is not.
	for i := 17; i < 19; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 40), Port: 5000 + i}
		mustLogin(t, s, sink, a, "guest-v", "event-v", "pw-guest")
		join(s, a, "Venue"+itoa(i), 1)
	}
	if s.clients[userKey("event-v", "Venue18")] != nil {
		t.Fatal("one address took the event's last tenth")
	}
	a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 41), Port: 5000}
	mustLogin(t, s, sink, a, "guest-v", "event-v", "pw-guest")
	join(s, a, "Cell", 1)
	if s.clients[userKey("event-v", "Cell")] == nil {
		t.Fatal("a guest on another network was refused")
	}
}

// S-B3 / S-B9: sign-ins that never JOIN are ended when their account has
// more sessions than its ceiling.
func TestSB3UnjoinedSessionsEnded(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxSessionsPerAccount = 3
	addUser(s, "a1", "crew", "pw-crew")
	for i := 0; i < 20; i++ {
		mustLogin(t, s, sink, udp(7700+i), "crew", "a1", "pw-crew")
	}
	s.mu.Lock()
	for a, as := range s.authSessions {
		as.at = time.Now().Add(-unjoinedOverCeilingLife - time.Second)
		s.authSessions[a] = as
	}
	s.endUnjoinedOverCeilingLocked(time.Now())
	s.mu.Unlock()
	n := 0
	for _, acct := range s.authAccounts {
		if acct == userKey("a1", "crew") {
			n++
		}
	}
	if n > 3 {
		t.Fatalf("%d sign-ins that never joined are kept, ceiling 3", n)
	}
}

// S-B3: at the unit ceiling a new callsign does not replace a live unit; a
// stale one makes room.
func TestSB3UnitCeilingNoLiveUnitReplaced(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxUnitsPerAccount = 2
	addUser(s, "a1", "crew", "pw-crew")
	p1, p2, p3 := udp(7801), udp(7802), udp(7803)
	for i, p := range []*net.UDPAddr{p1, p2} {
		mustLogin(t, s, sink, p, "crew", "a1", "pw-crew")
		join(s, p, "U"+itoa(i), 1)
	}
	mustLogin(t, s, sink, p3, "crew", "a1", "pw-crew")
	sink.reset()
	join(s, p3, "U2", 1)
	if s.clients[userKey("a1", "U2")] != nil || s.clients[userKey("a1", "U0")] == nil || s.clients[userKey("a1", "U1")] == nil {
		t.Fatal("a live unit was replaced at the unit ceiling")
	}
	if !textWith(sink.take(p3), "most units online") {
		t.Fatal("the refused callsign was not explained")
	}
	s.clients[userKey("a1", "U0")].LastHeartbeat = time.Now().Add(-sessionStaleAfter - time.Second)
	join(s, p3, "U2", 1)
	if s.clients[userKey("a1", "U2")] == nil {
		t.Fatal("a stale unit did not make room")
	}
}

// S-B3: the new-callsign rate is counted per session: one holder of a
// shared login spending it does not hold a colleague's new callsign back.
func TestSB3NewCallsignRatePerSession(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "crew", "pw-crew")
	a, b := udp(7901), udp(7902)
	mustLogin(t, s, sink, a, "crew", "a1", "pw-crew")
	mustLogin(t, s, sink, b, "crew", "a1", "pw-crew")
	for i := 0; i < 200; i++ {
		join(s, a, "Spam"+itoa(i), 1)
	}
	join(s, b, "Rescue9", 1)
	if s.clients[userKey("a1", "Rescue9")] == nil {
		t.Fatal("another session of the login spent the colleague's new-callsign rate")
	}
}

// R-B1 / T-B2: guests invited from the app have a small ceiling each (they
// no longer count against their inviter, T-B2), so an inviter and its
// guests still cannot fill the server.
func TestRB1GuestsCountAgainstInviter(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxUnitsPerAccount = 6
	addUser(s, "a1", "inviter", "pw-inviter")
	exp := time.Now().Add(time.Hour)
	for i := 0; i < 10; i++ {
		name := "guest" + itoa(i)
		addUser(s, "a1", name, "pw-"+name)
		u := s.users[userKey("a1", name)]
		u.GuestExpiresAt, u.InvitedBy = &exp, "inviter"
	}
	p := udp(8001)
	mustLogin(t, s, sink, p, "inviter", "a1", "pw-inviter")
	join(s, p, "inviter", 1)
	for i := 0; i < 10; i++ {
		a := udp(8010 + i)
		mustLogin(t, s, sink, a, "guest"+itoa(i), "a1", "pw-guest"+itoa(i))
		for j := 0; j < 3; j++ {
			join(s, a, "G"+itoa(i)+"-"+itoa(j), 1)
		}
	}
	n := 0
	for _, c := range s.clients {
		if c.AgencyID == "a1" {
			n++
		}
	}
	if n > 1+10*defaultMaxSessionsPerGuest {
		t.Fatalf("an inviter and its 10 guests hold %d units, at most 1 + 10 x %d", n, defaultMaxSessionsPerGuest)
	}
	if s.clients[userKey("a1", "inviter")] == nil {
		t.Fatal("the inviter was signed out by its guests")
	}
}

// R-B1: on a nearly full server with several agencies, one agency cannot
// take the last slots past its share; another agency's unit still gets
// in; a single-agency server keeps every slot.
func TestRB1AgencyShareOfMaxClients(t *testing.T) {
	fill := func(s *Server, sink *secSink) int {
		addUser(s, "a1", "big", "pw-big")
		s.config.MaxUnitsPerAccount = 1000
		s.config.MaxSessionsPerAccount = 1000
		for i := 0; i < 12; i++ {
			a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 80), Port: 8100 + i}
			mustLogin(t, s, sink, a, "big", "a1", "pw-big")
			for j := 0; j < 3; j++ {
				join(s, a, "B"+itoa(i)+"-"+itoa(j), 1)
			}
		}
		n := 0
		for _, c := range s.clients {
			if c.AgencyID == "a1" {
				n++
			}
		}
		return n
	}
	s, sink := newSecTestServer(t)
	s.config.MaxClients = 20
	s.config.AgencySharePercent = 50
	addUser(s, "a2", "other", "pw-other") // a2 is a real agency (T-B5)
	if n := fill(s, sink); n > 18 {
		t.Fatalf("one agency took %d of 20 slots past its share on a nearly full server", n)
	}
	o := udp(8200)
	mustLogin(t, s, sink, o, "other", "a2", "pw-other")
	sink.reset()
	join(s, o, "other", 1)
	if s.clients[userKey("a2", "other")] == nil {
		t.Fatal("another agency's unit was refused")
	}
	// The refused one was told.
	a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 81), Port: 8300}
	mustLogin(t, s, sink, a, "big", "a1", "pw-big")
	join(s, a, "Late", 1)
	if !textWith(sink.take(a), "its share") {
		t.Fatal("the refused unit was not told why")
	}

	// A single-agency server keeps every slot.
	s2, sink2 := newSecTestServer(t)
	delete(s2.agencies, "a2")
	s2.config.MaxClients = 20
	if n := fill(s2, sink2); n != 20 {
		t.Fatalf("a single-agency server held %d of 20 units", n)
	}
}

// T-B2: a guest invited from the app has its own small session ceiling;
// its sessions never lock the inviter out of the inviter's own places, and
// a guest session never replaces the inviter's quiet session.
func TestTB2GuestCannotLockOutInviter(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxSessionsPerAccount = 3
	addUser(s, "a1", "inviter", "pw-inviter")
	addUser(s, "a1", "guest1", "pw-guest1")
	exp := time.Now().Add(time.Hour)
	g := s.users[userKey("a1", "guest1")]
	g.GuestExpiresAt, g.InvitedBy = &exp, "inviter"
	p1 := udp(30240)
	mustLogin(t, s, sink, p1, "inviter", "a1", "pw-inviter")
	join(s, p1, "inviter", 1)
	// The guest opens many sessions: it gets its own ceiling, no more.
	var gs []*net.UDPAddr
	for i := 0; i < 20; i++ {
		a := udp(30250 + i)
		mustLogin(t, s, sink, a, "guest1", "a1", "pw-guest1")
		sink.reset()
		join(s, a, "G"+itoa(i), 1)
		gs = append(gs, a)
		if i == defaultMaxSessionsPerGuest && !textWith(sink.take(a), "already in use") {
			t.Fatal("the guest's refused session was not told why")
		}
	}
	if n := accountSessions(s, userKey("a1", "guest1")); n != min(defaultMaxSessionsPerGuest, 3) {
		t.Fatalf("a guest holds %d sessions, its own ceiling is %d", n, defaultMaxSessionsPerGuest)
	}
	// The inviter's own second and third devices still get in.
	for i := 0; i < 2; i++ {
		a := udp(30280 + i)
		mustLogin(t, s, sink, a, "inviter", "a1", "pw-inviter")
		join(s, a, "Inv"+itoa(i), 1)
		if s.clients[userKey("a1", "Inv"+itoa(i))] == nil {
			t.Fatalf("the inviter's own device %d was refused because of its guest", i)
		}
	}
	// The inviter's first device goes quiet; guest newcomers cannot take
	// its place, and it gets back in.
	s.clients[userKey("a1", "inviter")].LastHeartbeat = time.Now().Add(-time.Hour)
	as := s.authSessions[p1.String()]
	as.at = time.Now().Add(-time.Hour)
	s.authSessions[p1.String()] = as
	for i := 0; i < 5; i++ {
		a := udp(30290 + i)
		mustLogin(t, s, sink, a, "guest1", "a1", "pw-guest1")
		join(s, a, "Late"+itoa(i), 1)
	}
	if c := s.clients[userKey("a1", "inviter")]; c == nil || c.Addr.String() != p1.String() {
		t.Fatal("a guest session replaced the inviter's session")
	}
	if _, ok := s.authenticatedAddrs[p1.String()]; !ok {
		t.Fatal("the inviter's sign-in was ended for a guest")
	}
}

// T-B5: the agency share ignores agencies with no login account and no
// unit online (an empty default agency): a single real agency gets every
// place. Once another agency has an account, the share applies again.
func TestTB5AgencyShareIgnoresEmptyAgencies(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.agencies["default"] = &Agency{ID: "default", Name: "Default", MaxUsers: 100}
	s.ensureAgencyChannels("default")
	s.config.MaxClients = 20
	s.config.MaxUnitsPerAccount = 1000
	s.config.MaxSessionsPerAccount = 1000
	addUser(s, "a1", "big", "pw-big")
	fill := func(from, to int) int {
		for i := from; i < to; i++ {
			a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 90), Port: 30000 + i}
			mustLogin(t, s, sink, a, "big", "a1", "pw-big")
			join(s, a, "U"+itoa(i), 1)
		}
		return len(s.byAgency["a1"])
	}
	if n := fill(0, 20); n != 20 {
		t.Fatalf("a single real agency (beside two empty ones) got %d of 20 places", n)
	}
	// Another agency gets an account: from now on a1 is held to its share
	// on a nearly full server (it keeps what it has; nobody is signed out).
	s2, sink2 := newSecTestServer(t)
	s2.config.MaxClients = 20
	s2.config.MaxUnitsPerAccount = 1000
	s2.config.MaxSessionsPerAccount = 1000
	addUser(s2, "a1", "big", "pw-big")
	addUser(s2, "a2", "small", "pw-small")
	for i := 0; i < 20; i++ {
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 91), Port: 30000 + i}
		mustLogin(t, s2, sink2, a, "big", "a1", "pw-big")
		join(s2, a, "U"+itoa(i), 1)
	}
	if n := len(s2.byAgency["a1"]); n > 18 {
		t.Fatalf("with a second real agency one agency took %d of 20 places", n)
	}
}

// T-B4: at a full login, a session that missed one heartbeat (or two) is
// not replaced by another device, which could then take its callsign; the
// same device key gets its place and callsign back at once.
func TestTB4OneMissedHeartbeatKeepsPlace(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.config.MaxSessionsPerAccount = 2
	addUser(s, "a1", "crew", "pw-crew")
	v, o := udp(30295), udp(30296)
	mustLogin(t, s, sink, v, "crew", "a1", "pw-crew")
	join(s, v, "Engine1", 1)
	mustLogin(t, s, sink, o, "crew", "a1", "pw-crew")
	join(s, o, "Engine2", 1)
	quiet := func(d time.Duration) {
		s.clients[userKey("a1", "Engine1")].LastHeartbeat = time.Now().Add(-d)
		as := s.authSessions[v.String()]
		as.at = time.Now().Add(-time.Hour)
		s.authSessions[v.String()] = as
	}
	quiet(sessionStaleAfter + time.Second) // two heartbeats missed
	h := udp(30298)
	mustLogin(t, s, sink, h, "crew", "a1", "pw-crew")
	sink.reset()
	join(s, h, "Engine1", 1)
	if c := s.clients[userKey("a1", "Engine1")]; c == nil || c.Addr.String() != v.String() {
		t.Fatal("another device took the place and callsign of a session that missed two heartbeats")
	}
	if _, ok := s.authenticatedAddrs[v.String()]; !ok {
		t.Fatal("the quiet session was signed out")
	}
	// The same device key coming back gets its place at once.
	as := s.authSessions[v.String()]
	as.cred = deviceCred("dev-v")
	s.authSessions[v.String()] = as
	vb := udp(30297)
	mustLogin(t, s, sink, vb, "crew", "a1", "pw-crew")
	as = s.authSessions[vb.String()]
	as.cred = deviceCred("dev-v")
	s.authSessions[vb.String()] = as
	join(s, vb, "Engine1", 1)
	if c := s.clients[userKey("a1", "Engine1")]; c == nil || c.Addr.String() != vb.String() {
		t.Fatal("the same device was not given its place and callsign back at once")
	}
}
