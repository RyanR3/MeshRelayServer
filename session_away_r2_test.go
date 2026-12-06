// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func awayPhone(t *testing.T, s *Server, sink *secSink, user string, home *net.UDPAddr, flags byte) *secPhone {
	t.Helper()
	if s.users[userKey("a1", user)] == nil {
		addUser(s, "a1", user, user+"-password-1")
	}
	p := &secPhone{t: t, s: s, sink: sink, addr: home}
	if p.signIn(user, "a1", user+"-password-1") != 1 {
		t.Fatalf("sign-in of %s failed", user)
	}
	p.sendInner(joinPacket(user, 1))
	p.sendInner(append(heartbeatPacket(user), flags))
	return p
}

func awayUnits(s *Server, agency string, n int) {
	s.mu.Lock()
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("U%09d", i)
		a := &net.UDPAddr{IP: net.IPv4(10, 9, byte(i>>8), byte(i)), Port: 30000}
		s.putClientLocked(userKey(agency, name), &Client{Username: name, AgencyID: agency, Addr: a, Channel: 2,
			LastHeartbeat: time.Now().Add(time.Hour), ConnectedAt: time.Now(), Account: userKey(agency, name)})
	}
	s.mu.Unlock()
}

func awayOpus(user string, n int) []byte {
	b := []byte{PacketTypeAudioOpus}
	b = secPutStr(b, user)
	b = binary.BigEndian.AppendUint32(b, uint32(n))
	return append(b, make([]byte, n)...)
}

func fullPages(p *secPhone, addr *net.UDPAddr) int {
	in, _ := p.recv(addr)
	n := 0
	for _, b := range in {
		if b[0] == PacketTypeRoster2 && len(b) > 2 && b[2] == roster2KindFull {
			n++
		}
	}
	return n
}

// S-A1: a roster-v2 phone whose NAT mapping changed (no new sign-in) asks
// for the full list. It used to get 2 of 23 pages of a 2,000-unit agency at
// every request, for ever. Now, a few seconds after the move, it gets them
// all, as the app asks again (every 5 s or more) while its list is
// incomplete.
func TestSA1Roster2FullListAfterAMove(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(log.Writer())
	s, sink := newSecServer(t)
	awayUnits(s, "a1", 2000)
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 74), Port: 41074}
	p := awayPhone(t, s, sink, "unit1", home, HeartbeatFlagRoster2)
	time.Sleep(100 * time.Millisecond)
	want := fullPages(p, home) // the list sent at sign-in
	if want < 10 {
		t.Fatalf("setup: the full list is %d pages", want)
	}
	moved := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 74), Port: 52074}
	p.sendFrom(moved, append(heartbeatPacket("unit1"), HeartbeatFlagRoster2))
	time.Sleep(5200 * time.Millisecond) // the app asks at most every 5 s
	p.sendFrom(moved, SerializeRoster2Request(0))
	if got := fullPages(p, moved); got != want {
		t.Fatalf("5 s after a move: %d of %d pages of the full list arrived", got, want)
	}
}

// S-A1: the old 0x11 roster, pushed every 10 s, is one datagram of 24 kB in
// a 2,000-unit agency on Linux: above the old 16 kB ceiling, so after a move
// it never arrived and the phone showed nobody online.
func TestSA1OldRosterAfterAMove(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(log.Writer())
	s, sink := newSecServer(t)
	s.datagramPayload = 65507 // the Linux size, whatever this system sends
	awayUnits(s, "a1", 2000)
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 73), Port: 41073}
	p := awayPhone(t, s, sink, "unit1", home, 0)
	rosters := func(addr *net.UDPAddr) (n, size int) {
		in, _ := p.recv(addr)
		for _, b := range in {
			if b[0] == PacketTypeRoster {
				n++
				size = len(b)
			}
		}
		return
	}
	s.sendRoster("a1", true)
	if n, size := rosters(home); n == 0 || size < 16384 {
		t.Fatalf("setup: %d rosters of %d bytes at home", n, size)
	}
	moved := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 73), Port: 52073}
	p.sendFrom(moved, heartbeatPacket("unit1"))
	got := 0
	for i := 0; i < 2; i++ {
		time.Sleep(2 * time.Second) // the server pushes it every 10 s
		s.sendRoster("a1", true)
		n, _ := rosters(moved)
		got += n
	}
	if got != 2 {
		t.Fatalf("after a move: %d of 2 old rosters arrived", got)
	}
}

// S-A1: recording audio after a move. The apps ask for all chunks, then
// for the first missing run every 1.5 s, four times. A 10-second recording
// (33 chunks of 1,036 bytes) used to deliver 9 chunks in 60 s.
func TestSA1RecordingAfterAMove(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(log.Writer())
	s, sink := newSecServer(t)
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 75), Port: 41075}
	p := awayPhone(t, s, sink, "unit1", home, 0)
	moved := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 75), Port: 52075}
	p.sendFrom(moved, heartbeatPacket("unit1"))
	sink.takeRaw(moved)
	chunk := func(i int) []byte {
		b := []byte{PacketTypeRecordingAudioChunk, byte(i)}
		return append(b, make([]byte, 1034)...)
	}
	have := map[int]bool{}
	recv := func() {
		in, _ := p.recv(moved)
		for _, b := range in {
			if b[0] == PacketTypeRecordingAudioChunk {
				have[int(b[1])] = true
			}
		}
	}
	time.Sleep(200 * time.Millisecond) // the phone opens History shortly after the move
	for i := 0; i < 33; i++ {
		s.sendPacket(chunk(i), moved)
	}
	recv()
	if len(have) == 0 {
		t.Fatal("no chunk at all: the app gives up at once")
	}
	for try := 0; try < 4 && len(have) < 33; try++ {
		time.Sleep(1500 * time.Millisecond)
		for i := 0; i < 33; i++ {
			if !have[i] {
				s.sendPacket(chunk(i), moved)
			}
		}
		recv()
	}
	if len(have) != 33 {
		t.Fatalf("after a move: %d of 33 chunks within the app's retries", len(have))
	}
}

// R-B7 remainder: one account parks many sessions on a third party's ports
// (one forged packet each) and talks from another: every parked session got
// a copy of its audio (x49). Now each parked session has only its own
// allowance, and what goes beyond it from one account to one destination
// address shares one budget, at all its destinations together a higher
// ceiling.
func TestRB7AudioToParkedSessionsIsBoundedPerAccount(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(log.Writer())
	s, sink := newSecServer(t)
	t0 := time.Now()
	s.awayClock = func() time.Time { return t0 } // no refill: the burst is all
	addUser(s, "a1", "mallory", "mallory-password-1")
	const K = 20
	park := func(victim func(i int) *net.UDPAddr, first int) {
		for i := 0; i < K; i++ {
			ph := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 60), Port: 20000 + first + i}}
			if ph.signIn("mallory", "a1", "mallory-password-1") != 1 {
				t.Fatalf("session %d", i)
			}
			cs := fmt.Sprintf("mal%02d", first+i)
			ph.sendInner(joinPacket(cs, 1))
			v := victim(i)
			ph.sendFrom(v, heartbeatPacket(cs))
			if !s.isAuthenticated(v) {
				t.Fatalf("setup: session %d not parked", i)
			}
			sink.takeRaw(v)
		}
	}
	talker := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 60), Port: 29999}}
	if talker.signIn("mallory", "a1", "mallory-password-1") != 1 {
		t.Fatal("talker")
	}
	talker.sendInner(joinPacket("mallory", 1))
	talk := func(addrs func(i int) *net.UDPAddr) int {
		for i := 0; i < 500; i++ {
			talker.sendInner(awayOpus("mallory", 1000))
		}
		got := 0
		for i := 0; i < K; i++ {
			for _, pk := range sink.takeRaw(addrs(i)) {
				got += len(pk)
			}
		}
		return got
	}
	// K sessions on ports of ONE third-party address.
	one := func(i int) *net.UDPAddr { return &net.UDPAddr{IP: net.IPv4(192, 0, 2, 99), Port: 6000 + i} }
	park(one, 0)
	if got, max := talk(one), K*secAwaySessionBurst+2*secAwayDestRate+2048; float64(got) > max {
		t.Fatalf("one third party received %d bytes from %d parked sessions of one account (bound %.0f)", got, K, max)
	}
	// Spread over many third parties: the per-account ceiling.
	s.config.AwayBytesPerAccount = 100000
	s.awayAccts = awayAccounts{}
	many := func(i int) *net.UDPAddr { return &net.UDPAddr{IP: net.IPv4(192, 0, 2, byte(10+i)), Port: 7000} }
	park(many, K)
	if got, max := talk(many), K*secAwaySessionBurst+2*100000.0+2048; float64(got) > max {
		t.Fatalf("%d third parties received %d bytes in all from one account (ceiling %.0f)", K, got, max)
	}
}

// awayListeners signs in n sessions of one login, each joins channel 1
// under its own callsign and moves (no new sign-in) to at(i). A talker of
// another login then sends 30 s of audio (50 frames a second, on the away
// budgets' clock); it reports how many frames each listener got.
func awayListeners(t *testing.T, s *Server, sink *secSink, n int, at func(i int) *net.UDPAddr) []int {
	t.Helper()
	t0 := time.Now()
	var el atomic.Int64 // the clock is read by the server's own goroutines too
	s.awayClock = func() time.Time { return t0.Add(time.Duration(el.Load())) }
	addUser(s, "a1", "crew", "crew-password-1")
	var ps []*secPhone
	for i := 0; i < n; i++ {
		ph := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 18, byte(i>>8), byte(i)), Port: 40000}}
		if ph.signIn("crew", "a1", "crew-password-1") != 1 {
			t.Fatalf("session %d: %q", i, ph.msg)
		}
		cs := fmt.Sprintf("crew%03d", i)
		ph.sendInner(joinPacket(cs, 1))
		ph.sendFrom(at(i), heartbeatPacket(cs)) // the NAT rebound: no new sign-in
		if !s.isAuthenticated(at(i)) {
			t.Fatalf("setup: session %d did not move", i)
		}
		sink.takeRaw(at(i))
		ps = append(ps, ph)
	}
	talker := awayPhone(t, s, sink, "talker", &net.UDPAddr{IP: net.IPv4(198, 51, 100, 99), Port: 41099}, 0)
	got := make([]int, n)
	for f := 0; f < 1500; f++ {
		el.Add(int64(20 * time.Millisecond))
		talker.sendInner(awayOpus("talker", 60))
		if f%50 == 49 {
			for i, ph := range ps {
				in, _ := ph.recv(at(i))
				for _, b := range in {
					if b[0] == PacketTypeAudioOpus {
						got[i]++
					}
				}
			}
		}
	}
	return got
}

// A crew login: 40 of its phones behind ONE carrier NAT, each rebound to a
// new port (the apps cannot see that, so they do not sign in again), all
// listening to one busy channel for 30 s. With one budget for the whole
// login (64 KB/s) they lost audio; per destination address they lose none.
func TestRB7SharedLoginBehindOneNATKeepsAllAudio(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(log.Writer())
	s, sink := newSecServer(t)
	nat := net.IPv4(198, 51, 100, 120)
	got := awayListeners(t, s, sink, 40, func(i int) *net.UDPAddr { return &net.UDPAddr{IP: nat, Port: 50000 + i} })
	for i, n := range got {
		if n != 1500 {
			t.Fatalf("phone %d behind the shared NAT got %d of 1500 frames", i, n)
		}
	}
}

// A guest event's shared login: 300 phones, each moved without a new
// sign-in to its own address, one busy channel for 30 s: no frame withheld.
func TestRB7GuestLoginSpreadOverManyAddressesKeepsAllAudio(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(log.Writer())
	s, sink := newSecServer(t)
	// As a guest event's login allows (max_sessions_per_guest_event).
	s.config.MaxSessionsPerAccount = 500
	s.config.MaxUnitsPerAccount = 500
	got := awayListeners(t, s, sink, 300, func(i int) *net.UDPAddr {
		return &net.UDPAddr{IP: net.IPv4(203, 0, byte(113+i/250), byte(1+i%250)), Port: 50000}
	})
	for i, n := range got {
		if n != 1500 {
			t.Fatalf("guest phone %d got %d of 1500 frames", i, n)
		}
	}
}

// A single phone that moved without a new sign-in keeps getting all its
// audio (the per-account budget is far above one phone's traffic).
func TestRB7OneMovedPhoneKeepsAllItsAudio(t *testing.T) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(log.Writer())
	s, sink := newSecServer(t)
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 76), Port: 41076}
	p := awayPhone(t, s, sink, "unit1", home, 0)
	moved := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 76), Port: 52076}
	p.sendFrom(moved, heartbeatPacket("unit1"))
	talker := awayPhone(t, s, sink, "unit2", &net.UDPAddr{IP: net.IPv4(198, 51, 100, 77), Port: 41077}, 0)
	sink.takeRaw(moved)
	const frames = 1500 // 30 s of 20 ms frames, sent at once
	for i := 0; i < frames; i++ {
		talker.sendInner(awayOpus("unit2", 120))
	}
	in, _ := p.recv(moved)
	n := 0
	for _, b := range in {
		if b[0] == PacketTypeAudioOpus {
			n++
		}
	}
	if n != frames {
		t.Fatalf("the moved phone got %d of %d audio frames", n, frames)
	}
}
