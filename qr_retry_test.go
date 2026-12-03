// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"testing"
)

// Within the QR retry window, the encrypted sign-in gives the same device
// key again only to the same address AND port (the phone starting its
// handshake again), never to another device behind the same public address.
func TestQRRetryBoundToTheSameSocket(t *testing.T) {
	s, sink := newSecServer(t)
	s.config.UsersFile = t.TempDir() + "/users.json"
	addUser(s, "a1", "unit1", "pw-unit1")
	token := s.GenerateEnrollmentToken("unit1", "a1")
	phone := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 70), Port: 41000}
	p := &secPhone{t: t, s: s, sink: sink, addr: phone}
	if p.signIn("unit1", "a1", token) != 1 {
		t.Fatalf("QR sign-in failed: %q", p.msg)
	}
	key := devkeySuffixFromMessage(p.msg)
	// Someone else behind the same NAT, holding the same QR.
	other := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: phone.IP, Port: 41001}}
	if other.signIn("unit1", "a1", token) == 1 {
		t.Fatalf("another port behind the same address got the phone's key: %q", other.msg)
	}
	// The phone itself, starting again from its socket, gets the same key.
	again := &secPhone{t: t, s: s, sink: sink, addr: phone}
	if again.signIn("unit1", "a1", token) != 1 || devkeySuffixFromMessage(again.msg) != key {
		t.Fatalf("the phone's own retry failed: %q", again.msg)
	}
}
