// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"sync"
	"testing"
	"time"
)

// authReplies returns the step-4 replies the server sent to addr.
func authReplies(sink *secSink, addr *net.UDPAddr) (n int) {
	for _, pk := range sink.takeRaw(addr) {
		if pk[0] == PacketTypeSecAuthReply {
			n++
		}
	}
	return n
}

// sessionCount counts the sessions in the table.
func sessionCount(s *Server) int {
	s.sec.mu.RLock()
	defer s.sec.mu.RUnlock()
	return len(s.sec.byID)
}

// R-D1: a recorded step 3, replayed after the session it made was replaced
// by another sign-in at that address, made a new session with the same
// keys and the send counter back at 1 (a reused AES-GCM nonce).
func TestRD1AuthReplayAfterReplacementMakesNoSession(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	addUser(s, "a1", "bob", "bob-password-1")
	addr := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 60), Port: 41060}

	victim := &secPhone{t: t, s: s, sink: sink, addr: addr}
	auth, finish := victim.prepareAuth("alice", "a1", hashPassword("alice-password-1"))
	s.handlePacket(auth, addr)
	var ar []byte
	for _, pk := range sink.takeRaw(addr) {
		if pk[0] == PacketTypeSecAuthReply {
			ar = pk
		}
	}
	if ar == nil || finish(ar) != 1 {
		t.Fatal("sign-in failed")
	}
	first := victim.sid

	// While the session lives, a repeat gets the same reply and nothing new.
	s.handlePacket(auth, addr)
	if authReplies(sink, addr) != 1 || sessionCount(s) != 1 {
		t.Fatal("a repeated step 3 was not answered from the cache")
	}

	// Another sign-in from the same address replaces the session.
	other := &secPhone{t: t, s: s, sink: sink, addr: addr}
	if other.signIn("bob", "a1", "bob-password-1") != 1 {
		t.Fatal("second sign-in failed")
	}
	if s.secSessionForAddr(addr.String()).id == first {
		t.Fatal("the session was not replaced")
	}

	// The replay: no answer, no session, the live one untouched.
	before := sessionCount(s)
	s.handlePacket(auth, addr)
	if n := authReplies(sink, addr); n != 0 {
		t.Fatalf("the replayed step 3 was answered (%d replies)", n)
	}
	if sessionCount(s) != before || s.secSessionForAddr(addr.String()).id != other.sid {
		t.Fatal("the replayed step 3 made a session")
	}
}

// R-D1, the other way a session goes: it ends (signed out, reaped), and its
// step 3 is replayed while it could still verify.
func TestRD1AuthReplayAfterSessionEndedMakesNoSession(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	addr := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 61), Port: 41061}
	p := &secPhone{t: t, s: s, sink: sink, addr: addr}
	auth, finish := p.prepareAuth("alice", "a1", hashPassword("alice-password-1"))
	s.handlePacket(auth, addr)
	var ar []byte
	for _, pk := range sink.takeRaw(addr) {
		if pk[0] == PacketTypeSecAuthReply {
			ar = pk
		}
	}
	if ar == nil || finish(ar) != 1 {
		t.Fatal("sign-in failed")
	}
	s.mu.Lock()
	s.forgetAddrAuthLocked(addr.String())
	s.mu.Unlock()
	s.secCloseAddr(addr.String())
	s.secReap(time.Now().Add(secClosingLife + time.Second))
	if sessionCount(s) != 0 {
		t.Fatal("the ended session was not reaped")
	}
	s.handlePacket(auth, addr)
	if n := authReplies(sink, addr); n != 0 || sessionCount(s) != 0 {
		t.Fatalf("the replayed step 3 of an ended session was answered (%d) or made a session", n)
	}
	// The record of spent handshakes is let go once they cannot verify.
	s.secReap(time.Now().Add(secHsLife + time.Second))
	s.sec.mu.RLock()
	left := len(s.sec.spent)
	s.sec.mu.RUnlock()
	if left != 0 {
		t.Fatalf("%d spent handshakes kept past their life", left)
	}
}

// R-D1: the same step 3 handled by two workers at once makes one session.
func TestRD1DuplicateAuthAtOnceMakesOneSession(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "alice", "alice-password-1")
	addr := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 62), Port: 41062}
	for round := 0; round < 20; round++ {
		p := &secPhone{t: t, s: s, sink: sink, addr: addr}
		auth, _ := p.prepareAuth("alice", "a1", hashPassword("alice-password-1"))
		var made sync.Map
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.handleHandshakeAt(auth, addr, s.rxSeq.Add(1))
				if ss := s.secSessionForAddr(addr.String()); ss != nil {
					made.Store(ss.id, true)
				}
			}()
		}
		wg.Wait()
		n := 0
		made.Range(func(_, _ any) bool { n++; return true })
		if n != 1 {
			t.Fatalf("round %d: one step 3 made %d sessions", round, n)
		}
		sink.takeRaw(addr)
	}
}
