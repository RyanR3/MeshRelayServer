// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"strings"
	"testing"
	"time"
)

// A-1 (remainder): ten wrong passwords from one device locked every phone
// behind its shared address out of sign-in for five minutes. Phones that
// sign in with a device key (or a QR) are now still let in from a locked
// address; passwords stay refused there, the right one included (so the
// lock still stops guessing), and nothing more is counted.
func TestA1LockedSharedAddressStillAdmitsDeviceKeys(t *testing.T) {
	s, sink := newSecServer(t)
	s.config.UsersFile = t.TempDir() + "/users.json"
	s.pttAuthLimit = newSignInGuard(10, 50, 5*time.Minute, 5*time.Minute) // as in production
	addUser(s, "a1", "medic", "medic-password-1")
	addUser(s, "a1", "typo", "typo-password-1")
	nat := net.IPv4(198, 51, 100, 95)

	// A phone behind the NAT enrolled by QR: it holds a device key.
	enrol := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: nat, Port: 40000}}
	if enrol.signIn("medic", "a1", s.GenerateEnrollmentToken("medic", "a1")) != 1 {
		t.Fatalf("QR sign-in failed: %q", enrol.msg)
	}
	key := ""
	for _, part := range strings.Split(enrol.msg, "|") {
		if strings.HasPrefix(part, "devkey=") {
			key = strings.TrimPrefix(part, "devkey=")
		}
	}

	// Another device behind the NAT types a wrong password ten times.
	for i := 0; i < 10; i++ {
		p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: nat, Port: 41000 + i}}
		if p.signIn("typo", "a1", "wrong-password") == 1 {
			t.Fatal("a wrong password signed in")
		}
	}
	if locked, _, why := s.pttAuthLimit.blocked(nat.String()); !locked || why != "address" {
		t.Fatal("setup: the address was not locked")
	}

	// The device-key phone behind the NAT still signs in.
	dk := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: nat, Port: 42000}, pinned: enrol.pinned}
	if dk.signIn("medic", "a1", key) != 1 {
		t.Fatalf("a device key from the locked address was refused: %q", dk.msg)
	}
	// A password from there is not checked: the right one is refused like
	// a wrong one, so the lock still stops guessing.
	for _, pw := range []string{"typo-password-1", "wrong-again"} {
		p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: nat, Port: 43000}}
		if p.signIn("typo", "a1", pw) == 1 || !strings.Contains(p.msg, "Too many attempts") {
			t.Fatalf("password %q from the locked address: signed in or got %q", pw, p.msg)
		}
	}
	// A wrong device key is refused the same way.
	bad := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: nat, Port: 44000}}
	if bad.signIn("medic", "a1", strings.Repeat("ab", 32)) == 1 || !strings.Contains(bad.msg, "Too many attempts") {
		t.Fatalf("a wrong device key from the locked address got %q", bad.msg)
	}
	// Elsewhere the password still works.
	other := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 95), Port: 41000}}
	if other.signIn("typo", "a1", "typo-password-1") != 1 {
		t.Fatal("the password from another address was refused")
	}
}

// taEnrol makes user's phone at home by QR and returns its device key.
func taEnrol(t *testing.T, s *Server, sink *secSink, user string, home *net.UDPAddr) (key string, pinned []byte) {
	t.Helper()
	enrol := &secPhone{t: t, s: s, sink: sink, addr: home}
	if enrol.signIn(user, "a1", s.GenerateEnrollmentToken(user, "a1")) != 1 {
		t.Fatalf("QR sign-in failed: %q", enrol.msg)
	}
	for _, part := range strings.Split(enrol.msg, "|") {
		if strings.HasPrefix(part, "devkey=") {
			key = strings.TrimPrefix(part, "devkey=")
		}
	}
	if key == "" {
		t.Fatal("setup: no device key")
	}
	return key, enrol.pinned
}

// T-A3 (and S-A4): wrong device keys and QR tokens from a locked address
// were counted against the account, so ONE stranger address could put any
// QR-enrolled account under guard with 60 sign-ins, and the account's own
// phone was then refused on a new network, device key and all. They now
// count against the address only (it stays locked), and a valid device key
// gets in whatever the guard says.
func TestTA3OneLockedAddressCannotGuardAnAccount(t *testing.T) {
	s, sink := newSecServer(t)
	s.config.UsersFile = t.TempDir() + "/users.json"
	s.pttAuthLimit = newSignInGuard(10, 50, 5*time.Minute, 5*time.Minute) // as in production
	addUser(s, "a1", "medic", "medic-password-1")
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 20), Port: 40000}
	key, pinned := taEnrol(t, s, sink, "medic", home)

	evil := net.IPv4(203, 0, 113, 66)
	for i := 0; i < 10; i++ {
		p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: evil, Port: 41000 + i}}
		p.signIn("nobody-at-all", "a1", "wrong")
	}
	if locked, _, why := s.pttAuthLimit.blocked(evil.String()); !locked || why != "address" {
		t.Fatal("setup: the stranger's address was not locked")
	}
	for i := 0; i < 120; i++ {
		p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: evil, Port: 20000 + i}}
		cred := strings.Repeat("ab", 32) // a wrong device key
		if i%2 == 1 {
			cred = "guess-password" // not even checked there
		}
		if p.signIn("medic", "a1", cred) == 1 || !strings.Contains(p.msg, "Too many attempts") {
			t.Fatalf("guess %d from the locked address got %q", i, p.msg)
		}
	}
	if g, _, _ := s.pttAuthLimit.blocked("192.0.2.200", "a1:medic"); g {
		t.Fatal("one locked stranger address put the account under guard")
	}
	if locked, _, _ := s.pttAuthLimit.blocked(evil.String()); !locked {
		t.Fatal("the stranger's address is no longer locked")
	}
	// The victim on a new network: device key and password both work.
	dk := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 77), Port: 45000}, pinned: pinned}
	if dk.signIn("medic", "a1", key) != 1 {
		t.Fatalf("the device key from a new address was refused: %q", dk.msg)
	}
	pw := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 78), Port: 45000}}
	if pw.signIn("medic", "a1", "medic-password-1") != 1 {
		t.Fatalf("the password from a new address was refused: %q", pw.msg)
	}
}

// A-2 (documented known limit) still holds: wrong passwords from five
// different addresses put an account under guard. Then the password is
// taken only from addresses that signed in to it before, and a valid device
// key from anywhere (T-A3: it cannot be guessed, so the guard does not
// need to hold it back; the phone's own key on a new network gets in).
func TestTA3FiveAddressesStillGuardButDeviceKeysGetIn(t *testing.T) {
	s, sink := newSecServer(t)
	s.config.UsersFile = t.TempDir() + "/users.json"
	s.pttAuthLimit = newSignInGuard(10, 50, 5*time.Minute, 5*time.Minute)
	addUser(s, "a1", "medic", "medic-password-1")
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 21), Port: 40000}
	key, pinned := taEnrol(t, s, sink, "medic", home)
	for a := 0; a < 5; a++ {
		for i := 0; i < 10; i++ {
			p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(203, 0, 113, byte(70+a)), Port: 41000 + i}}
			if p.signIn("medic", "a1", "guess-password") == 1 {
				t.Fatal("a wrong password signed in")
			}
		}
	}
	if g, _, why := s.pttAuthLimit.blocked("192.0.2.201", "a1:medic"); !g || why != "account" {
		t.Fatal("five addresses no longer put the account under guard")
	}
	pw := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 79), Port: 45000}}
	if pw.signIn("medic", "a1", "medic-password-1") == 1 || !strings.Contains(pw.msg, "Too many attempts") {
		t.Fatalf("the password from a new address under guard got %q", pw.msg)
	}
	at := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: home.IP, Port: 45001}}
	if at.signIn("medic", "a1", "medic-password-1") != 1 {
		t.Fatalf("the password from a known address under guard was refused: %q", at.msg)
	}
	dk := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 80), Port: 45000}, pinned: pinned}
	if dk.signIn("medic", "a1", key) != 1 {
		t.Fatalf("the device key from a new address under guard was refused: %q", dk.msg)
	}
	bad := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 81), Port: 45000}, pinned: pinned}
	if bad.signIn("medic", "a1", strings.Repeat("cd", 32)) == 1 || !strings.Contains(bad.msg, "Too many attempts") {
		t.Fatalf("a wrong device key under guard got %q", bad.msg)
	}
}
