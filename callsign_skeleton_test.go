// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import "testing"

// R-B8 / B-10: look-alikes the earlier rules missed are refused; names in
// other scripts that look like nothing in use are not.
func TestRB8LookalikeCallsigns(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.mutualAidLinks["l"] = &MutualAidLink{ID: "l", Agencies: []string{"a1", "a2"}, Channel: 50, Active: true}
	addUser(s, "a1", "a1u2", "pw-a1u2")
	addUser(s, "a1", "unit1", "pw-unit1")
	addUser(s, "a1", "other", "pw-other")
	addUser(s, "a2", "peer", "pw-peer")
	a, o := udp(7601), udp(7602)
	mustLogin(t, s, sink, a, "unit1", "a1", "pw-unit1")
	mustLogin(t, s, sink, o, "other", "a1", "pw-other")
	s.handleJoin(&JoinPacket{Username: "Engine 5", Channel: 1}, o)
	s.handleJoin(&JoinPacket{Username: "CAP 1", Channel: 1}, o)
	bad := []string{
		"ａ１ｕ２",            // full-width
		"𝐚𝟏𝐮𝟐",            // mathematical bold
		"ɑ1u2",            // Latin alpha
		"a1u2͏",           // combining grapheme joiner
		"a1u2឵",           // Khmer vowel inherent
		"a1u2̇",           // combining dot
		"a1u2.",           // trailing dot
		"a1u2 (Dispatch)", // the account's name with a label
		"A1U2",            // case
		"ENGINE 5",        // case of a callsign online under another account
		"engine  5",       // spacing
		"САР 1",           // wholly Cyrillic
		"ᏟᎪᏢ 1",           // Cherokee
		"pееr",            // partner's account, Cyrillic e
	}
	for _, name := range bad {
		s.newCallsignRate = nil
		s.handleJoin(&JoinPacket{Username: name, Channel: 1}, a)
		if s.clients[userKey("a1", name)] != nil {
			t.Errorf("look-alike %q accepted", name)
		}
	}
	for _, name := range []string{"Пожарный 1", "Équipe 3", "Medic 7 (ALS)", "Engine 6"} {
		s.handleJoin(&JoinPacket{Username: name, Channel: 1}, a)
		if s.clients[userKey("a1", name)] == nil {
			t.Errorf("ordinary callsign %q refused", name)
		}
	}
	// A look-alike of an account name stored before the upgrade is refused;
	// another stored name keeps working.
	s.lastChannel[userKey("a1", "a1u2​")] = 1
	s.lastChannel[userKey("a1", "old (Agency a2)")] = 1
	s.handleJoin(&JoinPacket{Username: "a1u2​", Channel: 1}, a)
	if s.clients[userKey("a1", "a1u2​")] != nil {
		t.Error("a stored look-alike of an account name was accepted")
	}
	s.handleJoin(&JoinPacket{Username: "old (Agency a2)", Channel: 1}, a)
	if s.clients[userKey("a1", "old (Agency a2)")] == nil {
		t.Error("a stored ordinary name was refused")
	}
	// The account's own name in another form is its own.
	b := udp(7603)
	mustLogin(t, s, sink, b, "a1u2", "a1", "pw-a1u2")
	s.handleJoin(&JoinPacket{Username: "A1U2", Channel: 1}, b)
	if s.clients[userKey("a1", "A1U2")] == nil {
		t.Error("an account was refused a variant of its own name")
	}
}

// lookPair: account "first" is online as a, then account "second" JOINs b.
// Reports whether b was accepted.
func lookPair(t *testing.T, a, b string) bool {
	t.Helper()
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "first", "pw-first-123")
	addUser(s, "a1", "second", "pw-second-12")
	p1, p2 := udp(7701), udp(7702)
	mustLogin(t, s, sink, p1, "first", "a1", "pw-first-123")
	mustLogin(t, s, sink, p2, "second", "a1", "pw-second-12")
	join(s, p1, a, 1)
	if s.clients[userKey("a1", a)] == nil {
		t.Fatalf("fixture: %q refused", a)
	}
	join(s, p2, b, 1)
	return s.clients[userKey("a1", b)] != nil
}

// S-B6: honest names are never refused as look-alikes: plain ASCII letters
// and digits are not confusable with each other, a label or a trailing dot
// makes another unit's name, a word in another script is not a Latin name.
func TestSB6NoFalseLookalikeRefusals(t *testing.T) {
	for _, p := range [][2]string{
		{"L1", "11"}, {"O1", "01"}, {"Tanker 1", "Tanker l"}, {"MEDIC 9", "Medic 9 (Reserve)"},
		{"Chief", "Chief."}, {"Сом", "Com"}, {"Com", "Сом"}, {"Engine 1", "Engine 11"},
		{"Medic 5", "Medic S"}, {"Unit 1", "Unit I"}, {"E-1", "E1"}, {"José", "Jose"},
		{"Zoë", "Zoe"}, {"Müller", "Muller"}, {"Engine 51", "Engine 5I"}, {"Engine 51", "Engine_51"},
	} {
		if !lookPair(t, p[0], p[1]) {
			t.Errorf("%q refused beside %q online under another account", p[1], p[0])
		}
	}
}

// S-B6: what the skeleton missed: an accent written as a combining mark,
// dash variants, ligatures, unassigned and invisible characters, small
// capitals, super-/subscript and circled digits, Armenian and Lisu letters.
func TestSB6LookalikesRefused(t *testing.T) {
	for _, p := range [][2]string{
		{"José", "José"},
		{"Medic-5", "Medic‐5"}, {"Medic-5", "Medic‑5"}, {"Medic-5", "Medic–5"},
		{"Medic-5", "Medic−5"}, {"Medic-5", "Medic﹣5"},
		{"Office 1", "Oﬃce 1"}, {"Office 1", "Oﬁce 1"[:0] + "Ofﬁce 1"},
		{"Hose 10", "Hose 10⁥"}, {"Hose 10", "Hose 10￰"},
		{"Engine 51", "Engɪne 51"}, {"Engine 51", "ᴇngine 51"}, {"Office 1", "Officℯ 1"},
		{"Engine 51", "Engine 5¹"}, {"Engine 51", "Engine 5₁"}, {"Engine 51", "Engine 5①"},
		{"Hose 10", "Hօse 10"}, {"Office 1", "ꓳffice 1"},
		{"ENGINE 5", "Engine 5"}, {"CAP 1", "САР 1"},
	} {
		if lookPair(t, p[0], p[1]) {
			t.Errorf("look-alike %q accepted beside %q online under another account", p[1], p[0])
		}
	}
}

// S-B6: a name used once by an account that has since gone offline does
// not block its variants for anyone else.
func TestSB6OfflineNameDoesNotBlock(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "first", "pw-first-123")
	addUser(s, "a1", "second", "pw-second-12")
	p1, p2 := udp(7711), udp(7712)
	mustLogin(t, s, sink, p1, "first", "a1", "pw-first-123")
	join(s, p1, "ENGINE 77", 1)
	s.handleLeave(p1)
	mustLogin(t, s, sink, p2, "second", "a1", "pw-second-12")
	join(s, p2, "Engine 77", 1)
	if s.clients[userKey("a1", "Engine 77")] == nil {
		t.Fatal("a remembered name of an offline unit blocked its variant")
	}
}

// T-B7: names the server and dispatch use as senders, and their look-alikes,
// are refused as callsigns; an account whose login name it is keeps it;
// ordinary names that merely contain the words are not refused.
func TestTB7ReservedCallsigns(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "crew", "pw-crew-123")
	addUser(s, "a1", "dispatch", "pw-disp-123")
	a, d := udp(30204), udp(30205)
	mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
	for i, n := range []string{"Server", "SERVER", "server", "System", "Dispatch (desk)", "Server:",
		"[Server]", "Server Notice", "Ѕerver", "Server.", "MeshRelay"} {
		a = udp(30206 + i)
		mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
		sink.reset()
		join(s, a, n, 1)
		if s.clients[userKey("a1", n)] != nil {
			t.Fatalf("a phone joined as %q", n)
		}
		if !textWith(sink.take(a), "reserved") {
			t.Fatalf("the refusal of %q was not explained", n)
		}
	}
	for _, n := range []string{"Engine 5", "Command", "Server Room 2", "Sysop"} {
		join(s, a, n, 1)
		if s.clients[userKey("a1", n)] == nil {
			t.Fatalf("an ordinary callsign %q was refused", n)
		}
		s.newCallsignRate = nil
	}
	mustLogin(t, s, sink, d, "dispatch", "a1", "pw-disp-123")
	join(s, d, "dispatch", 1)
	if s.clients[userKey("a1", "dispatch")] == nil {
		t.Fatal("an account named dispatch could not use its own login name")
	}
}

// U-B6: only the names the server itself uses as a sender and their
// look-alikes are reserved, also wrapped in punctuation or followed by a
// notice word; ordinary names that agencies use are not.
func TestUB6ReservedCallsignRule(t *testing.T) {
	for _, n := range []string{"Server", "System", "Dispatch", "Dispatch (Night)", "MeshRelay", "MeshRelay Server",
		"Server:", "[Server]", "(Dispatch)", "Server Notice", "SERVER ALERT", "System Message", "Dispatch Center",
		"Dispatch Centre", "Dispatch: Console", "Server Msg", "MeshRelay-Server", "Dispatch.", "Ѕerver", "\"System\"", "Dispatch(desk)", "Dispatch (o6", "Server[x]"} {
		if !reservedName(n) {
			t.Errorf("%q is not reserved", n)
		}
	}
	for _, n := range []string{"Admin", "Administrator", "Dispatcher", "Dispatcher (trainee)", "Admin (Chief)",
		"Dispatch 1", "Dispatch 2", "Server 12", "System 7", "Admin Chief", "County Dispatch", "Fire Admin",
		"Server Room", "Engine 5", "Command", "Sysop"} {
		if reservedName(n) {
			t.Errorf("%q is reserved", n)
		}
	}
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "crew", "pw-crew-123")
	for i, n := range []string{"Dispatcher", "Admin", "Dispatch 1"} {
		a := udp(30230 + i)
		mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
		join(s, a, n, 1)
		if s.clients[userKey("a1", n)] == nil {
			t.Fatalf("a phone could not join as %q", n)
		}
		s.newCallsignRate = nil
	}
	a := udp(30235)
	mustLogin(t, s, sink, a, "crew", "a1", "pw-crew-123")
	sink.reset()
	join(s, a, "SERVER ALERT", 1)
	if s.clients[userKey("a1", "SERVER ALERT")] != nil || !textWith(sink.take(a), "reserved") {
		t.Fatal("a phone joined as \"SERVER ALERT\" or was not told why not")
	}
}
