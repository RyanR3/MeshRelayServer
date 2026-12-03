// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"strings"
	"testing"
	"time"
)

// An old-protocol auth request (0x08) with a junk proof and no challenge
// before it: anyone can send it with any source address.
func forgedOldAuth(user string) []byte {
	b := []byte{PacketTypeAuthRequest}
	b = binary.BigEndian.AppendUint16(b, uint16(len(user)))
	b = append(b, user...)
	h := strings.Repeat("0", 64)
	b = binary.BigEndian.AppendUint16(b, uint16(len(h)))
	return append(b, h...)
}

func guardedSecServer(t *testing.T) (*Server, *secSink) {
	s, sink := newSecServer(t)
	s.pttAuthLimit = newSignInGuard(10, 50, 5*time.Minute, 5*time.Minute)
	addUser(s, "a1", "unit1", "unit1-password-1")
	return s, sink
}

// Old-protocol sign-in packets (no round trip; anyone can forge them for
// any source address) count for nothing: the address they claim can still
// sign in, and the server keeps no state for them (A-1).
func TestForgedOldFailuresLockNobody(t *testing.T) {
	s, sink := guardedSecServer(t)
	victimIP := net.IPv4(198, 51, 100, 7)
	for i := 0; i < 50; i++ {
		s.handlePacket(forgedOldAuth(fmt.Sprintf("nobody%d", i)), &net.UDPAddr{IP: victimIP, Port: 31337})
		s.handlePacket(forgedOldAuth("unit1"), &net.UDPAddr{IP: victimIP, Port: 31338})
	}
	if n := s.pttAuthLimit.ips.size() + s.pttAuthLimit.acct.size(); n != 0 {
		t.Fatalf("old-protocol packets left %d failure counters", n)
	}
	if locked, _, _ := s.pttAuthLimit.blocked(victimIP.String(), "a1:unit1"); locked {
		t.Fatal("forged old-protocol packets locked the address")
	}
	phone := &net.UDPAddr{IP: victimIP, Port: 5002}
	p := &secPhone{t: t, s: s, sink: sink, addr: phone}
	if p.signIn("unit1", "a1", "unit1-password-1") != 1 {
		t.Fatalf("sign-in refused after forged old-protocol packets: %q", p.msg)
	}
}

// Forged old-protocol packets against one account from many addresses do
// not put it under guard: a sign-in from a new address with the right
// password works (A-2).
func TestForgedOldFailuresDoNotGuardAccount(t *testing.T) {
	s, sink := guardedSecServer(t)
	for i := 0; i < 200; i++ {
		b := make([]byte, 2)
		rand.Read(b)
		s.handlePacket(forgedOldAuth("unit1"), &net.UDPAddr{IP: net.IPv4(203, 0, b[0], b[1]), Port: 40000})
	}
	if n := s.pttAuthLimit.acct.size(); n != 0 {
		t.Fatalf("old-protocol packets counted against %d account(s)", n)
	}
	p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 9), Port: 6000}}
	if p.signIn("unit1", "a1", "unit1-password-1") != 1 {
		t.Fatalf("sign-in refused after forged old-protocol packets: %q", p.msg)
	}
}

// Real encrypted failures (a guesser that receives the hello reply) still
// lock the address.
func TestEncryptedFailuresStillLock(t *testing.T) {
	s, sink := guardedSecServer(t)
	ip := net.IPv4(198, 51, 100, 11)
	for i := 0; i < 10; i++ {
		p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: ip, Port: 7000 + i}}
		if p.signIn("unit1", "a1", "wrong-password") == 1 {
			t.Fatal("wrong password accepted")
		}
	}
	if locked, _, _ := s.pttAuthLimit.blocked(ip.String()); !locked {
		t.Fatal("encrypted guesses no longer lock the address")
	}
}

// Old-protocol packets do not write a log line each (they are counted and
// summed up once a minute).
func TestOldSignInPacketsAreNotLoggedPerPacket(t *testing.T) {
	s, sink := guardedSecServer(t)
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	ip := net.IPv4(198, 51, 100, 12)
	for i := 0; i < 500; i++ {
		s.handlePacket(forgedOldAuth("nobody"), &net.UDPAddr{IP: ip, Port: 40000 + i})
		s.handlePacket([]byte{PacketTypeAuthChallengeReq, 0, 1, 'x'}, &net.UDPAddr{IP: ip, Port: 40000 + i})
	}
	sink.reset()
	if n := strings.Count(buf.String(), "Auth"); n != 0 {
		t.Fatalf("%d sign-in log lines for old-protocol packets:\n%s", n, buf.String())
	}
}
