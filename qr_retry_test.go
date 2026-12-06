// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"os"
	"strings"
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

// T-D7: a QR sign-in whose device key cannot be saved used to tell the phone
// it was signed in (with a key that the next restart refuses, the QR spent).
// Now the phone is told to try again, the key and the QR's use are undone,
// and the same QR works once the file can be saved.
func TestTD7QREnrolmentNotConfirmedWhenNotSaved(t *testing.T) {
	s, sink := newSecServer(t)
	good := t.TempDir() + "/users.json"
	s.config.UsersFile = t.TempDir() + "/no-such-folder/users.json" // every save fails
	addUser(s, "a1", "unit1", "pw-unit1")
	token := s.GenerateEnrollmentToken("unit1", "a1")
	phone := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 71), Port: 41000}
	p := &secPhone{t: t, s: s, sink: sink, addr: phone}
	if p.signIn("unit1", "a1", token) == 1 {
		t.Fatalf("QR sign-in confirmed although the device key was not saved: %q", p.msg)
	}
	s.mu.RLock()
	n := len(s.users[userKey("a1", "unit1")].Devices)
	used := !s.enrollmentTokens[token].UsedAt.IsZero()
	s.mu.RUnlock()
	if n != 0 || used {
		t.Fatalf("after the failed save: %d device key(s) in memory, QR used %v", n, used)
	}
	// The disk is writable again: the same QR signs in and its key is on disk.
	s.config.UsersFile = good
	again := &secPhone{t: t, s: s, sink: sink, addr: phone}
	if again.signIn("unit1", "a1", token) != 1 {
		t.Fatalf("QR sign-in after the disk recovered: %q", again.msg)
	}
	if b, err := os.ReadFile(good); err != nil || !strings.Contains(string(b), `"devices"`) {
		t.Fatalf("device key not on disk: %v", err)
	}
}
