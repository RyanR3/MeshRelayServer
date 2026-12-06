// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// awayClockT is a clock for the away budgets that tests move by hand (the
// server's own goroutines read it too).
type awayClockT struct {
	t0 time.Time
	el atomic.Int64
}

func (c *awayClockT) now() time.Time      { return c.t0.Add(time.Duration(c.el.Load())) }
func (c *awayClockT) add(d time.Duration) { c.el.Add(int64(d)) }

// awayPark signs in k sessions of login user at ports of home, joins each to
// channel ch under its own callsign and moves it (one packet from at(i)).
func awayPark(t *testing.T, s *Server, sink *secSink, user string, home net.IP, k, ch int, at func(i int) *net.UDPAddr) {
	t.Helper()
	if s.users[userKey("a1", user)] == nil {
		addUser(s, "a1", user, user+"-password-1")
	}
	for i := 0; i < k; i++ {
		ph := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: home, Port: 20000 + i}}
		if ph.signIn(user, "a1", user+"-password-1") != 1 {
			t.Fatalf("%s session %d: %q", user, i, ph.msg)
		}
		cs := fmt.Sprintf("%s%02d", user, i)
		ph.sendInner(joinPacket(cs, ch))
		ph.sendFrom(at(i), heartbeatPacket(cs))
		if !s.isAuthenticated(at(i)) {
			t.Fatalf("%s session %d not moved", user, i)
		}
		sink.takeRaw(at(i))
	}
}

// awayListen: n phones of login "crew", each moved without a new sign-in
// to at(i), listen on channel 1 to a talker of another login for secs
// seconds (one frame every 20 ms on ck). attack runs before every frame.
// It returns the frames each phone heard.
func awayListen(t *testing.T, s *Server, sink *secSink, ck *awayClockT, n, secs int, at func(i int) *net.UDPAddr, attack func(), frame func(seq int) []byte) []int {
	t.Helper()
	if s.users[userKey("a1", "crew")] == nil {
		addUser(s, "a1", "crew", "crew-password-1")
	}
	var ps []*secPhone
	for i := 0; i < n; i++ {
		ph := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 18, byte(i>>8), byte(i)), Port: 40000}}
		if ph.signIn("crew", "a1", "crew-password-1") != 1 {
			t.Fatalf("crew %d: %q", i, ph.msg)
		}
		cs := fmt.Sprintf("crew%03d", i)
		ph.sendInner(joinPacket(cs, 1))
		ph.sendFrom(at(i), heartbeatPacket(cs))
		if !s.isAuthenticated(at(i)) {
			t.Fatalf("crew %d did not move", i)
		}
		sink.takeRaw(at(i))
		ps = append(ps, ph)
	}
	talker := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 99), Port: 41099}}
	addUser(s, "a1", "talker", "talker-password-1")
	if talker.signIn("talker", "a1", "talker-password-1") != 1 {
		t.Fatalf("talker: %q", talker.msg)
	}
	talker.sendInner(joinPacket("talker", 1))
	got := make([]int, n)
	for f := 0; f < secs*50; f++ {
		ck.add(20 * time.Millisecond)
		if attack != nil {
			attack()
		}
		talker.sendInner(frame(f))
		if f%50 == 49 {
			for i, ph := range ps {
				in, _ := ph.recv(at(i))
				for _, b := range in {
					if b[0] == PacketTypeAudioOpus || b[0] == PacketTypeAudioRtp {
						got[i]++
					}
				}
			}
		}
	}
	return got
}

func awayRtpFrame(user string, seq int) []byte {
	return append([]byte{PacketTypeAudioRtp}, SerializeAudioRtpPacket(&AudioPacket{Username: user, AudioData: make([]byte, 60),
		RTP: &RTPHeader{PayloadType: 111, SequenceNumber: uint16(seq), Timestamp: uint32(seq * 320), SSRC: 0x1234}})...)
}

func awayAllHeard(t *testing.T, what string, got []int, want int) {
	t.Helper()
	for i, n := range got {
		if n != want {
			t.Fatalf("%s: phone %d heard %d of %d frames", what, i, n, want)
		}
	}
}

// T-A1: one holder of a shared crew login, behind the same NAT as the
// others, moved 39 of its own sessions to other ports there (nothing
// forged) and talked to them on a channel of its own at 50 KB/s. The ten
// honest crew phones behind that NAT, moved earlier, heard 5 % of a busy
// channel: they all shared one budget per login and address. Each moved
// session now has an allowance of its own, spent before the shared one.
func TestTA1OneHolderOfASharedLoginCannotSilenceTheOthers(t *testing.T) {
	quietLogT(t)
	nat := net.IPv4(198, 51, 100, 120)
	const secs = 20
	s, sink := newSecServer(t)
	ck := &awayClockT{t0: time.Now()}
	s.awayClock = ck.now
	addUser(s, "a1", "crew", "crew-password-1")
	awayPark(t, s, sink, "crew", nat, 39, 9, func(i int) *net.UDPAddr { return &net.UDPAddr{IP: nat, Port: 60000 + i} })
	tk := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: nat, Port: 29999}}
	if tk.signIn("crew", "a1", "crew-password-1") != 1 {
		t.Fatal("attacker's talker")
	}
	tk.sendInner(joinPacket("crewtalk", 9))
	got := awayListen(t, s, sink, ck, 10, secs, func(i int) *net.UDPAddr { return &net.UDPAddr{IP: nat, Port: 50000 + i} },
		func() { tk.sendInner(awayOpus("crewtalk", 1000)) },
		func(int) []byte { return awayOpus("talker", 60) })
	awayAllHeard(t, "a co-holder flooding its own moved sessions behind the same NAT", got, secs*50)

	// The per-account ceiling: the holder parks 38 sessions on 38 forged
	// third-party addresses and talks 140 KB/s; the honest crew phones are
	// each at an address of their own.
	s, sink = newSecServer(t)
	ck = &awayClockT{t0: time.Now()}
	s.awayClock = ck.now
	addUser(s, "a1", "crew", "crew-password-1")
	home := net.IPv4(198, 51, 100, 60)
	awayPark(t, s, sink, "crew", home, 38, 9, func(i int) *net.UDPAddr { return &net.UDPAddr{IP: net.IPv4(192, 0, 2, byte(10+i)), Port: 6000} })
	tk = &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: home, Port: 29999}}
	if tk.signIn("crew", "a1", "crew-password-1") != 1 {
		t.Fatal("attacker's talker")
	}
	tk.sendInner(joinPacket("crewtalk", 9))
	got = awayListen(t, s, sink, ck, 10, secs, func(i int) *net.UDPAddr { return &net.UDPAddr{IP: net.IPv4(203, 0, 113, byte(1+i)), Port: 50000} },
		func() {
			for j := 0; j < 12; j++ {
				tk.sendInner(awayOpus("crewtalk", 200))
			}
		},
		func(int) []byte { return awayOpus("talker", 60) })
	awayAllHeard(t, "a co-holder exhausting the login's ceiling from forged addresses", got, secs*50)
}

// T-A1: 300 phones of one login behind ONE address all rebound at once (no
// new sign-in) and listen to a busy channel for 60 s, with the frames the
// Android app sends (0x13, 60 bytes of Opus every 20 ms). They heard 16 %
// when they shared one budget for the address; each now hears everything.
func TestTA1ThreeHundredReboundPhonesBehindOneAddressHearEverything(t *testing.T) {
	quietLogT(t)
	s, sink := newSecServer(t)
	s.config.MaxSessionsPerAccount = 500 // as a guest event's login allows
	s.config.MaxUnitsPerAccount = 500
	ck := &awayClockT{t0: time.Now()}
	s.awayClock = ck.now
	nat := net.IPv4(198, 51, 100, 120)
	const secs = 60
	got := awayListen(t, s, sink, ck, 300, secs, func(i int) *net.UDPAddr { return &net.UDPAddr{IP: nat, Port: 30000 + i} }, nil,
		func(seq int) []byte { return awayRtpFrame("talker", seq) })
	awayAllHeard(t, "300 rebound phones behind one address", got, secs*50)
}

// U-A2: sessions of one login parked on one third party's address are
// signed out and replaced by new sign-ins as fast as possible. Each new
// session's own away allowance used to start full (twice its rate at
// once), so the churn brought a fresh burst every time and the third party
// received far more than the stated bound (sessions x rate + the shared
// budget). It now starts empty at sign-in.
func TestUA2SignInChurnStaysWithinTheBound(t *testing.T) {
	quietLogT(t)
	s, sink := newSecServer(t)
	ck := &awayClockT{t0: time.Now()}
	s.awayClock = ck.now
	addUser(s, "a1", "mal", "mal-password-1")
	home := net.IPv4(198, 51, 100, 61)
	victim := func(j int) *net.UDPAddr { return &net.UDPAddr{IP: net.IPv4(192, 0, 2, 77), Port: 6000 + j} }
	type parked struct {
		ph *secPhone
		cs string
		at *net.UDPAddr
	}
	const K, secs, steps = 10, 5, 50 // steps per second
	n := 0
	park := func() parked {
		ph := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: home, Port: 20000 + n}}
		if ph.signIn("mal", "a1", "mal-password-1") != 1 {
			t.Fatalf("session %d: %q", n, ph.msg)
		}
		p := parked{ph, fmt.Sprintf("mal%04d", n), victim(n)}
		n++
		ph.sendInner(joinPacket(p.cs, 1))
		ph.sendFrom(p.at, heartbeatPacket(p.cs))
		if !s.isAuthenticated(p.at) {
			t.Fatalf("setup: session %d not parked", n)
		}
		return p
	}
	var ps []parked
	for i := 0; i < K; i++ {
		ps = append(ps, park())
	}
	talker := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: home, Port: 29999}}
	if talker.signIn("mal", "a1", "mal-password-1") != 1 {
		t.Fatal("talker")
	}
	talker.sendInner(joinPacket("maltalk", 1))
	for j := 0; j < n; j++ {
		sink.takeRaw(victim(j))
	}
	got := 0
	for st := 0; st < secs*steps; st++ {
		ck.add(time.Second / steps)
		// Replace the oldest parked session with a new sign-in.
		old := ps[0]
		old.ph.sendFrom(old.at, secPutStr([]byte{PacketTypeLeave}, old.cs))
		ps = append(ps[1:], park())
		for f := 0; f < 20; f++ {
			talker.sendInner(awayOpus("maltalk", 1000))
		}
		for j := 0; j < n; j++ {
			for _, pk := range sink.takeRaw(victim(j)) {
				got += len(pk)
			}
		}
	}
	bound := float64(K)*secAwaySessionRate*secs + secAwayDestRate*secs + 2*secAwayDestRate + 4096
	t.Logf("third party received %d bytes in %d s (%.0f KB/s); bound %.0f KB/s", got, secs, float64(got)/secs/1024, bound/secs/1024)
	if float64(got) > bound {
		t.Fatalf("sign-in churn: the third party received %d bytes in %d s, above the bound %.0f", got, secs, bound)
	}
}
