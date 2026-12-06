// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"io"
	"log"
	"net"
	"testing"
	"time"
)

func moveSession(s *Server, home *net.UDPAddr) *secSession {
	s.sec.mu.RLock()
	defer s.sec.mu.RUnlock()
	return s.sec.byAddr[home.String()]
}

// S-A3: returning home (or to the address before) between moves made every
// move free: a session was moved to 300 of 300 fresh addresses in a row,
// and alternating between two ports of one's own moved it 1,900 times a
// second, each move walking every client record under the main lock.
func TestSA3MovesThroughHomeOrAPivotAreBounded(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(log.Writer())
	s, sink := newSecServer(t)
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 70), Port: 41070}
	signedInPhone(t, s, sink, home)
	ss := moveSession(s, home)
	now := time.Now()
	step := func() time.Time { now = now.Add(time.Millisecond); return now }
	// Through home.
	fresh := 0
	for i := 0; i < 300; i++ {
		v := &net.UDPAddr{IP: net.IPv4(203, 0, byte(i>>8), byte(i)), Port: 5000}
		if s.secMoveAddr(ss, home, v, 60, step()) {
			fresh++
			if !s.secMoveAddr(ss, v, home, 60, step()) {
				t.Fatal("the way home was refused")
			}
		}
	}
	if max := secMoveBurst + secMoveRefundBurst + 2; fresh > max {
		t.Fatalf("through home: moved to %d of 300 fresh addresses in 0.6 s (at most %d)", fresh, max)
	}
	// Through a pivot that is not home, and ping-pong between two ports.
	now = now.Add(time.Hour) // everything refilled
	pivot := &net.UDPAddr{IP: net.IPv4(203, 9, 9, 9), Port: 5000}
	if !s.secMoveAddr(ss, home, pivot, 60, step()) {
		t.Fatal("setup: move to the pivot")
	}
	x := &net.UDPAddr{IP: net.IPv4(203, 9, 9, 9), Port: 5001}
	moves := 0
	cur := pivot
	for i := 0; i < 2000; i++ {
		next := x
		if cur == x {
			next = pivot
		}
		if s.secMoveAddr(ss, cur, next, 60, step()) {
			moves++
			cur = next
		}
	}
	// 2 s of trying: the burst of moves and of moves back, and a few more.
	if max := 2*(secMoveBurst+secMoveRefundBurst) + 10; moves > max {
		t.Fatalf("ping-pong through a pivot: %d moves in 2 s (at most %d)", moves, max)
	}
}

// An honest phone that flaps between two networks without signing in
// again, every 3 s for 10 minutes, is never held back: home and back, and
// between two addresses neither of which is home.
func TestSA3FlappingPhoneIsNeverHeldBack(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(log.Writer())
	s, sink := newSecServer(t)
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 71), Port: 41071}
	signedInPhone(t, s, sink, home)
	ss := moveSession(s, home)
	now := time.Now()
	lte := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 71), Port: 43071}
	for i := 0; i < 200; i++ {
		now = now.Add(3 * time.Second)
		if !s.secMoveAddr(ss, home, lte, 60, now) {
			t.Fatalf("flap %d: home -> other refused", i)
		}
		now = now.Add(3 * time.Second)
		if !s.secMoveAddr(ss, lte, home, 60, now) {
			t.Fatalf("flap %d: other -> home refused", i)
		}
	}
	p1 := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 72), Port: 43072}
	p2 := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 73), Port: 43073}
	if !s.secMoveAddr(ss, home, p1, 60, now) {
		t.Fatal("setup")
	}
	for i := 0; i < 200; i++ {
		now = now.Add(3 * time.Second)
		if !s.secMoveAddr(ss, p1, p2, 60, now) {
			t.Fatalf("flap %d: p1 -> p2 refused", i)
		}
		now = now.Add(3 * time.Second)
		if !s.secMoveAddr(ss, p2, p1, 60, now) {
			t.Fatalf("flap %d: p2 -> p1 refused", i)
		}
	}
	if !s.isAuthenticated(p1) {
		t.Fatal("the sign-in did not follow")
	}
}
