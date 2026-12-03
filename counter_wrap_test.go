// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/binary"
	"testing"
	"time"
)

// The server never seals a packet with a wrapped counter: at the limit the
// session ends and the phone signs in again.
func TestSessionEndsBeforeSendCounterWraps(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "unit1", "pw-unit1")
	p := &secPhone{t: t, s: s, sink: sink, addr: udp(9301)}
	if p.signIn("unit1", "a1", "pw-unit1") != 1 {
		t.Fatal("sign-in failed")
	}
	p.sendInner(joinPacket("unit1", 1))
	sink.take(p.addr)
	ss := s.secSessionForAddr(p.addr.String())
	ss.send = secCounterLimit - 3
	for i := 0; i < 10; i++ {
		s.sendPacket(heartbeatPacket("unit1"), p.addr)
	}
	for _, pk := range sink.takeRaw(p.addr) {
		if pk[0] != PacketTypeSecData {
			t.Fatalf("a plaintext packet went out (type %#x)", pk[0])
		}
		if ctr := binary.BigEndian.Uint32(pk[5:9]); ctr >= secCounterLimit || ctr < secCounterLimit-3 {
			t.Fatalf("packet sealed with counter %d", ctr)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for s.isAuthenticated(p.addr) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if s.isAuthenticated(p.addr) {
		t.Fatal("the session was not ended at the counter limit")
	}
}

// A phone's counter at the limit ends the session too.
func TestSessionEndsAtReceiveCounterLimit(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "unit1", "pw-unit1")
	p := &secPhone{t: t, s: s, sink: sink, addr: udp(9302)}
	if p.signIn("unit1", "a1", "pw-unit1") != 1 {
		t.Fatal("sign-in failed")
	}
	p.send = secCounterLimit - 1
	p.sendInner(heartbeatPacket("unit1"))
	if s.isAuthenticated(p.addr) {
		t.Fatal("the session went on past the counter limit")
	}
}
