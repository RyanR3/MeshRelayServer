// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"testing"
	"time"
)

// A sign-in with a name that is no account costs what one with a real
// account does: the verifiers are stored (credentials.go), so neither
// derives one, and the reply time does not tell which usernames exist.
// Measured over several tries, first one after a start included.
func TestUnknownUsernameCostsLikeAKnownOne(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "unit1", "pw-unit1")
	timeIt := func(name string, port int) time.Duration {
		p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 90), Port: port}}
		p.signIn(name, "a1", "wrong-password")
		return p.authTook
	}
	var known, unknown time.Duration
	for i := 0; i < 5; i++ {
		known += timeIt("unit1", 7001+2*i)
		unknown += timeIt("nobody-here", 7002+2*i)
	}
	// No slow derivation on either path: both far below one PBKDF2.
	derive := time.Now()
	scramDerive(hashPassword("x"), s.identityPublic(), "timing")
	one := time.Since(derive)
	if known > 5*one || unknown > 5*one {
		t.Fatalf("5 sign-ins took %v (known) and %v (unknown); one derivation takes %v", known, unknown, one)
	}
}
