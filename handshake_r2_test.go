// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"math/rand"
	"net"
	"sort"
	"testing"
	"time"
)

// Simulated-clock tests of the key-agreement gate, driven as secure.go
// drives it (allowHello, markHello, allowAuth, and signedIn when a sign-in
// completes). The server-wide rate is pinned to its minimum (what a small
// board gets), the worst case.

type gateSim struct {
	g   handshakeGate
	now time.Time
}

func newGateSim() *gateSim {
	s := &gateSim{now: time.Unix(1_800_000_000, 0)}
	s.g.now = func() time.Time { return s.now }
	s.g.globalRate = hsGlobalMin
	return s
}

func (s *gateSim) slot() int64 { return secSlot(s.now) }

func (s *gateSim) hello(a *net.UDPAddr, proven bool) bool {
	if !s.g.allowHello(a, proven) {
		return false
	}
	return s.g.markHello(a, s.slot(), proven)
}

// simPhone signs in as the Android app does: a hello (the cookie when the
// server asks for it, followed at most 3 times), then the auth, repeated
// every 2 s, 3 times. over300: the server sees more than 300 hellos a
// second, so a hello without a cookie always gets the cookie.
type simPhone struct {
	addr              *net.UDPAddr
	state             int // 0 hello, 1 auth, 2 signed in, 3 failed
	next              time.Time
	cookies, attempts int
	proven            bool
	auths             int
	slot              int64
	started, finished time.Time
}

const simRTT = 30 * time.Millisecond

func (p *simPhone) step(s *gateSim, over300 bool) {
	if p.state >= 2 || s.now.Before(p.next) {
		return
	}
	switch p.state {
	case 0:
		ok := false
		if p.proven {
			ok = s.hello(p.addr, true)
		} else if !over300 {
			ok = s.hello(p.addr, false)
		}
		if ok {
			p.state, p.slot, p.next = 1, s.slot(), s.now.Add(simRTT)
			return
		}
		p.proven = true
		p.cookies++
		if p.cookies <= 3 {
			p.next = s.now.Add(simRTT)
			return
		}
		p.attempts++
		if p.attempts >= 2 {
			p.state, p.finished = 3, s.now
			return
		}
		p.next = s.now.Add(simRTT)
	case 1:
		if s.g.allowAuth(p.addr, p.slot) {
			s.g.signedIn(p.addr)
			p.state, p.finished = 2, s.now.Add(simRTT)
			return
		}
		p.auths++
		if p.auths >= 3 {
			p.state, p.finished = 3, s.now.Add(2*time.Second)
			return
		}
		p.next = s.now.Add(2 * time.Second)
	}
}

func signedInCount(l []*simPhone) int {
	n := 0
	for _, p := range l {
		if p.state == 2 {
			n++
		}
	}
	return n
}

// R-A1 (second form): one device behind a shared address returns valid
// cookies from thousands of source ports (it never completes a sign-in).
// It took the address's whole budget: with 3,000 ports, 9 of 33 sign-ins
// behind the address got through. Now its hellos that are not followed by a
// sign-in are capped per address, whatever number of ports it uses.
func TestRA1OneDeviceWithThousandsOfPorts(t *testing.T) {
	for _, tc := range []struct{ ports, pps int }{{400, 2000}, {3000, 3000}, {10000, 10000}} {
		s := newGateSim()
		rnd := rand.New(rand.NewSource(2))
		nat := net.IPv4(198, 51, 100, 91)
		var same, other []*simPhone
		const step = 100 * time.Microsecond
		total := 60 * time.Second
		acc, i := 0.0, 0
		for el := time.Duration(0); el < total; el += step {
			s.now = s.now.Add(step)
			acc += float64(tc.pps) * step.Seconds()
			for acc >= 1 {
				acc--
				p := &net.UDPAddr{IP: nat, Port: 1024 + i%tc.ports}
				i++
				if s.hello(p, true) {
					for j := 0; j < 4; j++ {
						s.g.allowAuth(p, s.slot())
					}
				}
				if i%10 == 0 {
					s.hello(p, false) // and it keeps the address's open pool empty
				}
			}
			if el >= 10*time.Second && el%(400*time.Millisecond) == 0 && el < total-12*time.Second {
				same = append(same, &simPhone{addr: &net.UDPAddr{IP: nat, Port: 20000 + rnd.Intn(40000)}, started: s.now})
				other = append(other, &simPhone{addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 1024 + rnd.Intn(60000)}, started: s.now})
			}
			for _, p := range same {
				p.step(s, false)
			}
			for _, p := range other {
				p.step(s, false)
			}
		}
		t.Logf("one device, %d ports, %d cookie hellos/s: behind the same address %d of %d sign in, elsewhere %d of %d",
			tc.ports, tc.pps, signedInCount(same), len(same), signedInCount(other), len(other))
		if signedInCount(same) != len(same) || signedInCount(other) != len(other) {
			t.Fatalf("%d ports: sign-ins refused", tc.ports)
		}
	}
}

// S-A2: one address with thousands of ports kept the slots of a table
// shared by hash, and phones at OTHER addresses whose hello needed no
// cookie lost their auth (8 % to 34 % of sign-ins). Marks and port
// allowances are now kept by exact address:port.
func TestSA2SharedSlotsCannotRefuseOtherAddresses(t *testing.T) {
	for _, tc := range []struct {
		nAddr, ports int
		pps          float64
	}{{1, 560, 250}, {1, 3700, 250}, {1, 5000, 290}, {2, 2500, 145}} {
		s := newGateSim()
		rnd := rand.New(rand.NewSource(3))
		var ps []*net.UDPAddr
		for a := 0; a < tc.nAddr; a++ {
			for p := 0; p < tc.ports; p++ {
				ps = append(ps, &net.UDPAddr{IP: net.IPv4(203, 0, 113, byte(9+a)), Port: 20000 + p})
			}
		}
		junk := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 9}
		var phones []*simPhone
		const step = 100 * time.Microsecond
		total := 60 * time.Second
		acc, jacc, i := 0.0, 0.0, 0
		for el := time.Duration(0); el < total; el += step {
			s.now = s.now.Add(step)
			acc += tc.pps * float64(tc.nAddr) * step.Seconds()
			for acc >= 1 {
				acc--
				s.hello(ps[i%len(ps)], true)
				i++
			}
			jacc += 150 * step.Seconds()
			for jacc >= 1 {
				jacc--
				junk.Port = 1024 + rnd.Intn(60000)
				s.g.allowAuth(junk, s.slot())
			}
			if el >= 20*time.Second && el%(100*time.Millisecond) == 0 && el < total-12*time.Second {
				phones = append(phones, &simPhone{addr: &net.UDPAddr{IP: net.IPv4(198, 51, byte(rnd.Intn(250)), byte(1+rnd.Intn(250))), Port: 1024 + rnd.Intn(60000)}, started: s.now})
			}
			for _, p := range phones {
				p.step(s, false)
			}
		}
		t.Logf("%d address(es) x %d ports at %.0f cookie hellos/s each, 150 junk auths/s: phones elsewhere %d of %d", tc.nAddr, tc.ports, tc.pps, signedInCount(phones), len(phones))
		if signedInCount(phones) != len(phones) {
			t.Fatalf("%d x %d ports: %d of %d sign-ins elsewhere failed", tc.nAddr, tc.ports, len(phones)-signedInCount(phones), len(phones))
		}
	}
}

// R-A2: many real addresses each returning valid cookies from many ports
// (with junk auths): 30 of them stopped every sign-in elsewhere. A phone at
// another address signs in every 400 ms (each time from a new port).
func TestRA2ManyAddressesCannotStopSignIns(t *testing.T) {
	for _, tc := range []struct{ nAddr, pps int }{{4, 600}, {30, 500}, {30, 2000}, {60, 1000}, {250, 200}} {
		s := newGateSim()
		rnd := rand.New(rand.NewSource(1))
		var phones []*simPhone
		const step = 100 * time.Microsecond
		total := 60 * time.Second
		perStep := float64(tc.pps) * step.Seconds()
		acc := 0.0
		idx := 0
		var first *simPhone
		for el := time.Duration(0); el < total; el += step {
			s.now = s.now.Add(step)
			acc += perStep
			for acc >= 1 {
				acc--
				for a := 0; a < tc.nAddr; a++ {
					p := &net.UDPAddr{IP: net.IPv4(203, byte(a>>8), byte(a), 9), Port: 20000 + idx%100}
					if s.hello(p, true) {
						for j := 0; j < 4; j++ {
							s.g.allowAuth(p, s.slot())
						}
					}
				}
				idx++
			}
			if el >= 15*time.Second && el%(400*time.Millisecond) == 0 && el < total-12*time.Second {
				p := &simPhone{addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 1024 + rnd.Intn(60000)}, started: s.now}
				if first == nil {
					first = p
				}
				phones = append(phones, p)
			}
			for _, p := range phones {
				p.step(s, true)
			}
		}
		t.Logf("%3d addresses at %4d cookie hellos/s each (+4 junk auths per answer): a phone elsewhere %d of %d (its first sign-in there: %v)",
			tc.nAddr, tc.pps, signedInCount(phones), len(phones), first.state == 2)
		if signedInCount(phones) < len(phones)*9/10 || first.state != 2 {
			t.Fatalf("%d addresses: %d of %d sign-ins elsewhere", tc.nAddr, signedInCount(phones), len(phones))
		}
	}
}

// R-A2, second effect, and the storms that must keep working: many phones
// behind ONE address sign in within 5 s (Android back-off 1, 2, 5, 10, 30 s,
// a new port each attempt), while attacking addresses take what the gate
// gives them. With 4 attackers the median used to be 30 s.
func TestRA2StormBehindOneAddressUnderAttack(t *testing.T) {
	backoff := []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second}
	for _, tc := range []struct {
		phones, nAtt int
		median       time.Duration
		sameAddr     bool // the attacker is one device behind the phones' own address, 3,000 ports
	}{{2000, 0, 3 * time.Second, false}, {200, 4, 3 * time.Second, false}, {2000, 4, 5 * time.Second, false},
		{2000, 12, 10 * time.Second, false}, {2000, 30, 20 * time.Second, false}, {200, 1, 3 * time.Second, true}} {
		s := newGateSim()
		rnd := rand.New(rand.NewSource(5))
		nat := net.IPv4(198, 51, 100, 44)
		type ph struct {
			p        *simPhone
			attempt  int
			retryAt  time.Time
			start    time.Time
			done     time.Duration
			finished bool
		}
		var phones []*ph
		const step = 200 * time.Microsecond
		total := 200 * time.Second
		stormAt := 20 * time.Second
		idx, acc := 0, 0.0
		for el := time.Duration(0); el < total; el += step {
			s.now = s.now.Add(step)
			acc += 800 * step.Seconds()
			for acc >= 1 {
				acc--
				for a := 0; a < tc.nAtt; a++ {
					p := &net.UDPAddr{IP: net.IPv4(203, 0, byte(a), 9), Port: 20000 + idx%600}
					if tc.sameAddr {
						p = &net.UDPAddr{IP: nat, Port: 1024 + idx%3000}
					}
					if s.hello(p, true) {
						s.g.allowAuth(p, s.slot())
					}
				}
				idx++
			}
			if el == stormAt {
				for i := 0; i < tc.phones; i++ {
					st := s.now.Add(time.Duration(rnd.Int63n(int64(5 * time.Second))))
					phones = append(phones, &ph{start: st, retryAt: st})
				}
			}
			if el%time.Millisecond != 0 {
				continue
			}
			over300 := tc.nAtt > 0 || tc.phones > 300
			for _, x := range phones {
				if x.finished || s.now.Before(x.retryAt) {
					continue
				}
				if x.p == nil {
					x.p = &simPhone{addr: &net.UDPAddr{IP: nat, Port: 1024 + rnd.Intn(60000)}, started: s.now}
				}
				x.p.step(s, over300)
				switch x.p.state {
				case 2:
					x.finished = true
					x.done = x.p.finished.Sub(x.start)
				case 3:
					d := backoff[len(backoff)-1]
					if x.attempt < len(backoff) {
						d = backoff[x.attempt]
					}
					x.attempt++
					x.retryAt = x.p.finished.Add(d)
					x.p = nil
				}
			}
		}
		var ds []time.Duration
		for _, x := range phones {
			if x.finished {
				ds = append(ds, x.done)
			}
		}
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		q := func(f float64) time.Duration {
			if len(ds) == 0 {
				return 0
			}
			return ds[int(float64(len(ds)-1)*f)].Round(100 * time.Millisecond)
		}
		t.Logf("%4d phones behind one address, %2d attacking addresses (behind the same address: %v): %4d signed in; median %v, 90%% %v, last %v",
			tc.phones, tc.nAtt, tc.sameAddr, len(ds), q(0.5), q(0.9), q(1))
		if len(ds) != tc.phones || q(0.5) > tc.median {
			t.Fatalf("%d phones, %d attackers: %d signed in, median %v (want all, median at most %v)", tc.phones, tc.nAtt, len(ds), q(0.5), tc.median)
		}
	}
}
