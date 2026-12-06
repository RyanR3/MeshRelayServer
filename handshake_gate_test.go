// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"crypto/rand"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// junkSecAuth is a 0x42 with the current slot byte and random contents: it
// reaches the key agreement but never decrypts.
func junkSecAuth(slot int64) []byte {
	b := make([]byte, 3+32+16+12+40)
	rand.Read(b)
	b[0], b[1], b[2] = PacketTypeSecAuth, secVersion, byte(slot)
	return b
}

// A flood of junk 0x42 packets (no hello before them) gets at most the small
// budget of key agreements; the rest are dropped after a hash.
func TestJunkSecAuthFloodIsBudgeted(t *testing.T) {
	s, _ := newSecServer(t)
	now := time.Now()
	s.hsGate.now = func() time.Time { return now }
	slot := now.UnixNano() / int64(secHelloSlot)
	src := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 66), Port: 50000}
	for i := 0; i < 5000; i++ {
		src.Port = 50000 + i%1000
		s.handleSecAuth(junkSecAuth(slot), src, s.rxSeq.Add(1))
	}
	if n := s.hsGate.agreements.Load(); n > hsUnmarkedBurst {
		t.Fatalf("%d key agreements for 5000 junk auths (budget %d)", n, hsUnmarkedBurst)
	}
	if d := s.hsGate.dropped[hsDropBudget].Load(); d < 5000-hsUnmarkedBurst {
		t.Fatalf("only %d dropped", d)
	}
	// Forged sources spread over many addresses: the same server-wide cap.
	before := s.hsGate.agreements.Load()
	for i := 0; i < 5000; i++ {
		s.handleSecAuth(junkSecAuth(slot), &net.UDPAddr{IP: net.IPv4(203, 0, byte(i>>8), byte(i)), Port: 40000}, s.rxSeq.Add(1))
	}
	if n := s.hsGate.agreements.Load() - before; n != 0 {
		t.Fatalf("%d more key agreements once the unmarked budget was spent", n)
	}
}

// A 0x42 from an address locked out of the encrypted sign-in costs no key
// agreement at all.
func TestLockedAddressSecAuthCostsNothing(t *testing.T) {
	s, _ := newSecServer(t)
	s.pttAuthLimit = newSignInGuard(10, 50, 5*time.Minute, 5*time.Minute)
	ip := net.IPv4(203, 0, 113, 67)
	for i := 0; i < 10; i++ {
		s.pttAuthLimit.failed(ip.String())
	}
	slot := time.Now().UnixNano() / int64(secHelloSlot)
	for i := 0; i < 100; i++ {
		s.handleSecAuth(junkSecAuth(slot), &net.UDPAddr{IP: ip, Port: 40000 + i}, s.rxSeq.Add(1))
	}
	if n := s.hsGate.agreements.Load(); n != 0 {
		t.Fatalf("%d key agreements for a locked address", n)
	}
}

// Handshake packets run on a fixed pool of workers, never one goroutine
// each: a burst of them cannot start thousands of goroutines.
func TestHandshakePacketsUseABoundedPool(t *testing.T) {
	s, _ := newSecServer(t)
	release := make(chan struct{})
	var handled atomic.Int64
	s.dispatch.handle = func(pkt []byte, addr *net.UDPAddr) {
		<-release
		handled.Add(1)
	}
	base := runtime.NumGoroutine()
	slot := time.Now().UnixNano() / int64(secHelloSlot)
	for i := 0; i < 3000; i++ {
		s.dispatchPacket(junkSecAuth(slot), &net.UDPAddr{IP: net.IPv4(203, 0, 113, 68), Port: 30000 + i})
	}
	grew := runtime.NumGoroutine() - base
	close(release)
	if grew > handshakeWorkers()+8 {
		t.Fatalf("%d goroutines for 3000 handshake packets", grew)
	}
	deadline := time.Now().Add(5 * time.Second)
	for handled.Load() < 3000 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if handled.Load() != 3000 {
		t.Fatalf("handled %d of 3000 queued packets", handled.Load())
	}
}

// The limits admit a county-size reconnect storm: 2,000 phones within 10
// seconds, all behind one NAT address, each sending a hello and an auth
// (and a quarter of them repeating a lost auth) - and the same from 2,000
// different addresses at the same time.
func TestHandshakeGateAdmitsReconnectStorm(t *testing.T) {
	var g handshakeGate
	start := time.Now()
	var now time.Time
	g.now = func() time.Time { return now }
	nat := net.IPv4(198, 51, 100, 80)
	refused := 0
	for i := 0; i < 2000; i++ {
		now = start.Add(time.Duration(i) * 5 * time.Millisecond) // 2,000 in 10 s
		slot := now.UnixNano() / int64(secHelloSlot)
		for _, a := range []*net.UDPAddr{
			{IP: nat, Port: 20000 + i},
			{IP: net.IPv4(203, 0, byte(i>>8), byte(i)), Port: 40000},
		} {
			// A hello refused from the open pool gets the cookie; the
			// phone comes back with it and is served from the proven one.
			proven := false
			if !g.allowHello(a, false) {
				if proven = true; !g.allowHello(a, true) {
					refused++
					continue
				}
			}
			g.markHello(a, slot, proven)
			tries := 1
			if i%4 == 0 {
				tries = 2
			}
			for k := 0; k < tries; k++ {
				if !g.allowAuth(a, slot) {
					refused++
				}
			}
			g.signedIn(a) // the sign-in completes (secure.go handleSecAuth)
		}
	}
	if refused != 0 {
		t.Fatalf("%d handshake steps of the storm refused", refused)
	}
}

// End to end: 300 phones behind one address sign in at once through the
// real dispatcher and worker pool.
func TestReconnectStormBehindOneNATSignsIn(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "unit1", "unit1-password-1")
	var wg sync.WaitGroup
	var ok atomic.Int64
	for i := 0; i < 300; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// secPhone reports a failed step with t.Fatal, which must run on
			// the test's goroutine: a failure here shows as a short count.
			ft := &testing.T{}
			p := &secPhone{t: ft, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 81), Port: 10000 + i}}
			done := make(chan byte, 1)
			go func() {
				defer func() { recover(); close(done) }()
				done <- p.signIn("unit1", "a1", "unit1-password-1")
			}()
			if st, got := <-done; got && st == 1 {
				ok.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if ok.Load() != 300 {
		t.Fatalf("%d of 300 phones signed in", ok.Load())
	}
}
