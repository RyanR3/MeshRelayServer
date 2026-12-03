// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"testing"
)

// The reconnect-storm outage: a phone gives up on a sign-in that waits in
// the handshake queue and signs in again. Its first auth, finished AFTER the
// second, used to replace the session the phone was using; the phone then
// heard nothing until its watchdog fired (~35 s). A session is now replaced
// only by an auth that arrived later.
func TestOlderQueuedAuthDoesNotReplaceNewerSession(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "bob", "bob-password-123")
	addr := udp(7500)
	P := hashPassword("bob-password-123")

	first := &secPhone{t: t, s: s, sink: sink, addr: addr}
	authA, finishA := first.prepareAuth("bob", "a1", P) // sent first, stuck in the queue
	second := &secPhone{t: t, s: s, sink: sink, addr: addr}
	authB, finishB := second.prepareAuth("bob", "a1", P) // the retry
	seqA, seqB := s.rxSeq.Add(1), s.rxSeq.Add(1)         // arrival order: A, then B

	// The workers finish B first: the phone gets its session and uses it.
	sink.take(addr)
	s.handleHandshakeAt(authB, addr, seqB)
	var arB []byte
	for _, pk := range sink.takeRaw(addr) {
		if pk[0] == PacketTypeSecAuthReply {
			arB = pk
		}
	}
	if arB == nil || finishB(arB) != 1 {
		t.Fatal("the retry did not sign in")
	}
	join(s, addr, "bob", 0)
	sink.take(addr)

	// Then the old auth comes out of the queue.
	s.handleHandshakeAt(authA, addr, seqA)
	for _, pk := range sink.takeRaw(addr) {
		if pk[0] == PacketTypeSecAuthReply {
			t.Fatal("the stale auth was answered")
		}
	}
	_ = finishA
	if got := s.secSessionForAddr(addr.String()); got == nil || got.id != second.sid {
		t.Fatal("an older sign-in replaced the phone's newer session")
	}
	// The phone's packets on its session still work: its heartbeat is answered.
	second.sendInner(CreateHeartbeatPacketFlags("bob", 0))
	inner, _ := second.recv(addr)
	echo := false
	for _, b := range inner {
		if len(b) > 0 && b[0] == PacketTypeHeartbeat {
			echo = true
		}
	}
	if !echo {
		t.Fatal("the phone's session no longer works")
	}
	if s.hsGate.dropped[hsDropStale].Load() != 1 {
		t.Fatal("the stale auth was not counted")
	}

	// A LATER auth still replaces the session (a real new sign-in).
	third := &secPhone{t: t, s: s, sink: sink, addr: addr}
	if third.signIn("bob", "a1", "bob-password-123") != 1 {
		t.Fatal("a newer sign-in was refused")
	}
	if got := s.secSessionForAddr(addr.String()); got == nil || got.id != third.sid {
		t.Fatal("a newer sign-in did not replace the session")
	}
}
