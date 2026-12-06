// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// paddedHello is a 115-byte hello with a fresh key, carrying cookie when it
// is not nil: what a forger (who never reads a reply) or a phone sends.
func paddedHello(cookie []byte) []byte {
	eph, _ := ecdh.X25519().GenerateKey(rand.Reader)
	h := append([]byte{PacketTypeSecHello, secVersion}, eph.PublicKey().Bytes()...)
	n := make([]byte, 16)
	rand.Read(n)
	h = append(h, n...)
	c := make([]byte, 16)
	copy(c, cookie)
	h = append(h, c...)
	return append(h, make([]byte, 115-len(h))...)
}

// R-A1: forged hellos claiming a shared address (no cookie, replies never
// read) used to spend that address's key-agreement budget, so that phones
// behind it could not sign in even after returning the cookie.
func TestRA1ForgedHellosDoNotStarveCookiePhonesBehindTheAddress(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "unit1", "unit1-password-1")
	now := time.Now()
	s.hsGate.now = func() time.Time { return now } // no refill during the test
	nat := net.IPv4(198, 51, 100, 90)

	// Not under attack: a hello is answered at once, no cookie needed (an
	// app that ignored the cookie would sign in).
	p0 := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: nat, Port: 40999}}
	s.handlePacket(paddedHello(nil), p0.addr)
	if got := sink.takeRaw(p0.addr); len(got) != 1 || got[0][0] != PacketTypeSecHelloReply {
		t.Fatal("a hello with no cookie was not answered on an idle server")
	}

	// The forger: 3,000 padded hellos from 64 ports of the shared address,
	// staying under the 300-a-second rule.
	for i := 0; i < 3000; i++ {
		if i%250 == 0 {
			atomic.StoreInt64(&s.sec.helloSec, 0)
		}
		s.handleSecHello(paddedHello(nil), &net.UDPAddr{IP: nat, Port: 30000 + i%64})
	}
	atomic.StoreInt64(&s.sec.helloSec, 0)
	// A phone behind the same address, following the cookie as every app does.
	for k := 0; k < 5; k++ {
		p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: nat, Port: 41000 + k}}
		if st := p.signIn("unit1", "a1", "unit1-password-1"); st != 1 {
			t.Fatalf("sign-in %d behind the flooded address: status %d", k, st)
		}
	}
	if s.hsGate.cookies[hsCookieBudget].Load() == 0 {
		t.Fatal("cookies sent for the open budget were not counted")
	}
}

// R-A1, second form: one device behind the shared address returns valid
// cookies from several ports as fast as it can. The other phones behind
// that address still sign in.
func TestRA1OneDeviceBehindTheAddressCannotTakeItsBudget(t *testing.T) {
	var g handshakeGate
	start := time.Now()
	var now time.Time
	g.now = func() time.Time { return now }
	nat := net.IPv4(198, 51, 100, 91)
	ok, tries := 0, 0
	// 20 s: the device sends 2,000 cookie hellos a second from 8 ports;
	// a phone signs in every 400 ms from its own port.
	for ms := 0; ms < 20000; ms++ {
		now = start.Add(time.Duration(ms) * time.Millisecond)
		slot := now.UnixNano() / int64(secHelloSlot)
		for k := 0; k < 2; k++ {
			a := &net.UDPAddr{IP: nat, Port: 30000 + (ms*2+k)%8}
			if g.allowHello(a, true) {
				g.markHello(a, slot, true)
				for j := 0; j < hsPerMark; j++ {
					g.allowAuth(a, slot)
				}
			}
		}
		if ms%400 == 0 {
			tries++
			v := &net.UDPAddr{IP: nat, Port: 50000 + ms/400}
			// A phone with no cookie yet: the open pool, else the cookie.
			proven := !g.allowHello(v, false)
			if proven && !g.allowHello(v, true) {
				continue
			}
			g.markHello(v, slot, proven)
			if g.allowAuth(v, slot) {
				ok++
			}
		}
	}
	if ok != tries {
		t.Fatalf("%d of %d sign-ins behind the address got through", ok, tries)
	}
}

// R-A2: a few addresses sending cookie hellos flat out used to take the
// whole server-wide budget: nobody else could sign in. Each address now
// gets a fair share while the budget runs short.
func TestRA2FewAddressesCannotTakeTheServerBudget(t *testing.T) {
	for _, attackers := range []int{5, 8, 20} {
		var g handshakeGate
		start := time.Now()
		var now time.Time
		g.now = func() time.Time { return now }
		ok, tries := 0, 0
		for ms := 0; ms < 16000; ms++ {
			now = start.Add(time.Duration(ms) * time.Millisecond)
			slot := now.UnixNano() / int64(secHelloSlot)
			for a := 0; a < attackers; a++ {
				// 300 cookie hellos a second per address, from many ports.
				if (ms+a)%10 >= 3 {
					continue
				}
				ad := &net.UDPAddr{IP: net.IPv4(203, 0, 113, byte(a)), Port: 20000 + (ms*7+a)%4000}
				if g.allowHello(ad, true) {
					g.markHello(ad, slot, true)
					g.allowAuth(ad, slot)
				}
			}
			if ms%400 == 0 {
				tries++
				v := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 92), Port: 41000 + ms/400}
				proven := !g.allowHello(v, false)
				if proven && !g.allowHello(v, true) {
					continue
				}
				g.markHello(v, slot, proven)
				if g.allowAuth(v, slot) {
					ok++
				}
			}
		}
		if ok != tries {
			t.Fatalf("%d attacking addresses: %d of %d sign-ins elsewhere got through", attackers, ok, tries)
		}
	}
}

// R-A2 end to end: twenty addresses take everything the proven pool gives
// them (with valid cookies, from many ports); a phone elsewhere still signs
// in, through the real hello path.
func TestRA2CookieFloodFromManyAddressesLeavesRoom(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "unit1", "unit1-password-1")
	now := time.Now()
	s.hsGate.now = func() time.Time { return now }
	slot := time.Now().UnixNano() / int64(secHelloSlot)
	for a := 0; a < 20; a++ {
		refused := 0
		for port := 20000; refused < 20 && port < 30000; port++ {
			ad := &net.UDPAddr{IP: net.IPv4(203, 0, 113, byte(100+a)), Port: port}
			for k := 0; k < hsPortBurst+1; k++ {
				atomic.StoreInt64(&s.sec.helloSec, 0)
				s.handleSecHello(paddedHello(secCookie(ad.String(), slot)), ad)
				got := sink.takeRaw(ad)
				if len(got) == 1 && got[0][0] == PacketTypeSecRetry {
					refused++
				}
			}
		}
	}
	atomic.StoreInt64(&s.sec.helloSec, 0)
	p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 93), Port: 41000}}
	if st := p.signIn("unit1", "a1", "unit1-password-1"); st != 1 {
		t.Fatalf("sign-in elsewhere: status %d", st)
	}
	if s.hsGate.cookies[hsCookieProven].Load() == 0 {
		t.Fatal("refused cookie hellos were not counted")
	}
}

// R-A4: hellos turned away with a cookie appear in the once-a-minute line,
// by reason.
func TestRA4CookiesAreCountedInTheSummary(t *testing.T) {
	var g handshakeGate
	t0 := time.Now()
	g.report(t0)
	for i := 0; i < 7; i++ {
		g.cookie(hsCookieRate)
	}
	g.cookie(hsCookieProven)
	line := g.report(t0.Add(61 * time.Second))
	for _, want := range []string{"retry cookie", "7 over 300 hellos a second", "1 that had returned a valid cookie"} {
		if !strings.Contains(line, want) {
			t.Fatalf("summary %q lacks %q", line, want)
		}
	}
}
