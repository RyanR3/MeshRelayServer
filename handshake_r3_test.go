// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"io"
	"log"
	"math/rand"
	"net"
	"sort"
	"testing"
	"time"
)

// shiftResult: how a shift change behind one address went.
type shiftResult struct {
	n, ok, multi, maxAttempts int
	med, p90, last            time.Duration
	attServed, attSent        int
}

// shiftChange runs the gate on a simulated clock: from the start, one
// device behind the phones' own address sends pps hellos a second, each
// with a valid cookie, cycling through ports source ports (each port once,
// for ports far above pps x the run time); repeats > 1 sends each port's
// hello that many times in a row. It never signs in (it holds no
// credential). At 20 s, phones behind that address start signing in
// within spread, as the Android app does (a new port for every attempt;
// back-off 1, 2, 5, 10, 30 s). The address had a sign-in before. The NAT
// gives the phones ports the device does not hold (above its range); with
// reuse, any port, including ones the device used a moment ago (a NAT
// cannot do that while the device's mapping lives, so this is harsher).
func shiftChange(rate, pps float64, ports, repeats, phones int, spread, total time.Duration, reuse bool) shiftResult {
	backoff := []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second}
	s := newGateSim()
	s.g.globalRate = rate
	rnd := rand.New(rand.NewSource(7))
	nat := net.IPv4(198, 51, 100, 44)
	s.g.signedIn(&net.UDPAddr{IP: nat, Port: 999})
	type ph struct {
		p        *simPhone
		attempt  int
		retryAt  time.Time
		start    time.Time
		done     time.Duration
		finished bool
	}
	var list []*ph
	var res shiftResult
	const step = 200 * time.Microsecond
	stormAt := 20 * time.Second
	idx, acc := 0, 0.0
	attack := func() {
		port := 1024 + (idx/repeats)%ports
		idx++
		a := &net.UDPAddr{IP: nat, Port: port}
		res.attSent++
		if s.hello(a, true) {
			res.attServed++
			s.g.allowAuth(a, s.slot()) // an auth it cannot finish
		}
	}
	stepPhones := func() {
		for _, x := range list {
			if x.finished || s.now.Before(x.retryAt) {
				continue
			}
			if x.p == nil {
				port := 1024 + ports + rnd.Intn(65536-1024-ports)
				if reuse {
					port = 1024 + rnd.Intn(65536-1024)
				}
				x.p = &simPhone{addr: &net.UDPAddr{IP: nat, Port: port}, started: s.now}
			}
			x.p.step(s, true)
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
	for el := time.Duration(0); el < total; el += step {
		s.now = s.now.Add(step)
		if el == stormAt {
			for i := 0; i < phones; i++ {
				st := s.now.Add(time.Duration(rnd.Int63n(int64(spread))))
				list = append(list, &ph{start: st, retryAt: st})
			}
		}
		// The phones' packets fall anywhere among the device's in a step.
		acc += pps * step.Seconds()
		n := int(acc)
		acc -= float64(n)
		cut := rnd.Intn(n + 1)
		for j := 0; j < n; j++ {
			if j == cut {
				stepPhones()
			}
			attack()
		}
		if cut == n {
			stepPhones()
		}
	}
	var ds []time.Duration
	for _, x := range list {
		res.n++
		if x.attempt+1 > res.maxAttempts {
			res.maxAttempts = x.attempt + 1
		}
		if x.finished {
			res.ok++
			ds = append(ds, x.done)
			if x.attempt > 0 {
				res.multi++
			}
		}
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	if len(ds) > 0 {
		res.med, res.p90, res.last = ds[len(ds)/2], ds[len(ds)*9/10], ds[len(ds)-1]
	}
	return res
}

// R-A1, second form, as retested: one device with no account behind a
// shared address returns cookies from 60,000 source ports, each port once,
// at 390 hellos a second and more. It used to win most of the address's
// allowance for first hellos of new ports: of a 200-phone shift change
// behind that address 163 signed in within 3 minutes (median 2 min 19 s)
// at 500 hellos a second, 73 at 5,000. A port's hello that comes again
// right after a refusal (every app does: it follows the cookie up to 3
// times) is now served ahead of first hellos, which a device that uses each
// port once never sends.
func TestRA1OneDeviceUsingEachPortOnceCannotHoldOffAShiftChange(t *testing.T) {
	for _, tc := range []struct {
		rate float64
		pps  float64
	}{{hsGlobalMin, 390}, {hsGlobalMin, 1500}, {8000, 390}, {8000, 5000}} {
		r := shiftChange(tc.rate, tc.pps, 60000, 1, 200, 3*time.Second, 90*time.Second, false)
		t.Logf("rate %.0f, one device at %.0f cookie hellos/s over 60,000 ports: %d of %d phones in, median %v, 90%% %v, last %v; %d needed a second attempt, at most %d attempts; device: %d key agreements for %d hellos",
			tc.rate, tc.pps, r.ok, r.n, r.med.Round(10*time.Millisecond), r.p90.Round(10*time.Millisecond), r.last.Round(10*time.Millisecond), r.multi, r.maxAttempts, r.attServed, r.attSent)
		if r.ok != r.n || r.last > 60*time.Second || r.maxAttempts > 2 {
			t.Fatalf("rate %.0f, %.0f hellos/s: %d of %d in, last after %v, up to %d attempts (want all within 60 s, at most one retry)",
				tc.rate, tc.pps, r.ok, r.n, r.last, r.maxAttempts)
		}
	}
	// For the record (not a bound): 2,000 phones; phones given ports the
	// device used shortly before; and a device that sends every port's
	// hello twice so that the second looks like a retry.
	for _, tc := range []struct {
		pps             float64
		repeats, phones int
		reuse           bool
	}{{1500, 1, 2000, false}, {390, 1, 200, true}, {1500, 1, 200, true}, {780, 2, 200, false}, {3000, 2, 200, false}} {
		r := shiftChange(hsGlobalMin, tc.pps, 60000, tc.repeats, tc.phones, 3*time.Second, 90*time.Second, tc.reuse)
		t.Logf("rate %.0f, one device at %.0f cookie hellos/s, each port %d time(s), phones on reused ports %v: %d of %d phones in, median %v, 90%% %v, last %v; %d needed a second attempt, at most %d attempts",
			hsGlobalMin, tc.pps, tc.repeats, tc.reuse, r.ok, r.n, r.med.Round(10*time.Millisecond), r.p90.Round(10*time.Millisecond), r.last.Round(10*time.Millisecond), r.multi, r.maxAttempts)
	}
}

// T-A4: a client that keeps one source port (a socket it never reopens, or
// a NAT that keeps the outside port) while the server asks for cookies got
// four hellos answered, then one per 30 seconds; and only four complete
// sign-ins, then one per 30 s. Now one a second, and a sign-in from the
// port gives its allowance back.
func TestTA4SamePortRetriesGetASensibleAllowance(t *testing.T) {
	s := newGateSim()
	a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 9), Port: 40001}
	for i := 0; i < 60; i++ {
		if !s.hello(a, true) {
			t.Fatalf("cookie hello %d, 1.5 s after the last, from the same port: refused", i)
		}
		s.now = s.now.Add(1500 * time.Millisecond)
	}
	s = newGateSim()
	for i := 0; i < 40; i++ {
		if !s.hello(a, true) || !s.g.allowAuth(a, s.slot()) {
			t.Fatalf("sign-in %d, 5 s after the last, from the same port: refused", i)
		}
		s.g.signedIn(a)
		s.now = s.now.Add(5 * time.Second)
	}
	// Still bounded: a port sending flat out gets its burst, then one a
	// second.
	s = newGateSim()
	n := 0
	for i := 0; i < 1000; i++ {
		if s.hello(a, true) {
			n++
		}
		s.now = s.now.Add(10 * time.Millisecond)
	}
	if n > hsPortBurst+11 {
		t.Fatalf("one port sending 100 hellos a second for 10 s got %d answered", n)
	}
}

// accountHolderRun: from the start, each of nAddr addresses sends pps
// hellos a second with a valid cookie (new ports) and completes a sign-in
// of ONE login account after every answered hello. At 20 s, phones behind
// another address, where nobody has signed in (after a restart every
// address is like that), start signing in within 5 s. Returns how many got
// in and when the last did.
func accountHolderRun(rate float64, nAddr int, pps float64, phones int, total time.Duration) (ok int, last time.Duration) {
	backoff := []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second}
	s := newGateSim()
	s.g.globalRate = rate
	rnd := rand.New(rand.NewSource(9))
	type ph struct {
		p        *simPhone
		attempt  int
		retryAt  time.Time
		start    time.Time
		finished bool
	}
	var list []*ph
	const step = 200 * time.Microsecond
	accs := make([]float64, nAddr)
	idx := 0
	for el := time.Duration(0); el < total; el += step {
		s.now = s.now.Add(step)
		if el == 20*time.Second {
			for i := 0; i < phones; i++ {
				st := s.now.Add(time.Duration(rnd.Int63n(int64(5 * time.Second))))
				list = append(list, &ph{start: st, retryAt: st})
			}
		}
		for a := range accs {
			accs[a] += pps * step.Seconds()
			for accs[a] >= 1 {
				accs[a]--
				idx++
				p := &net.UDPAddr{IP: net.IPv4(203, 0, byte(a), 9), Port: 1024 + idx%20000}
				if s.hello(p, true) && s.g.allowAuth(p, s.slot()) {
					s.g.signedInAs(p, "a1:mallory")
				}
			}
		}
		for _, x := range list {
			if x.finished || s.now.Before(x.retryAt) {
				continue
			}
			if x.p == nil {
				x.p = &simPhone{addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 44), Port: 1024 + rnd.Intn(60000)}, started: s.now}
			}
			x.p.step(s, true)
			switch x.p.state {
			case 2:
				x.finished = true
				ok++
				if d := x.p.finished.Sub(x.start); d > last {
					last = d
				}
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
	return ok, last
}

// T-A2: one valid login (or a guest QR) signing in again and again from a
// few addresses made those addresses "known" (they come first and are not
// held to a fair share) and every sign-in gave its budget back. At the
// lowest server-wide rate, five such addresses kept every phone at an
// address that had not signed in within 10 minutes out for 3 minutes.
// Past an allowance per account (1,000 at once, 10 a second), sign-ins
// still complete but give nothing back and their addresses lose priority.
func TestTA2OneAccountFromFiveAddressesCannotKeepOthersOut(t *testing.T) {
	quietLogT(t)
	for _, tc := range []struct {
		rate   float64
		nAddr  int
		phones int
	}{{hsGlobalMin, 5, 200}, {hsGlobalMin, 8, 200}, {hsGlobalMin, 5, 2000}} {
		ok, last := accountHolderRun(tc.rate, tc.nAddr, 125, tc.phones, 110*time.Second)
		t.Logf("rate %.0f, one account signing in 125 times a second from each of %d addresses: %d of %d phones at a new address in, the last after %v",
			tc.rate, tc.nAddr, ok, tc.phones, last.Round(10*time.Millisecond))
		if ok != tc.phones || last > 60*time.Second {
			t.Fatalf("%d addresses: %d of %d phones in, last after %v", tc.nAddr, ok, tc.phones, last)
		}
	}
}

// T-A2: what the allowance must not touch: a guest event's whole login
// (500 phones) coming back at once behind one venue address after a
// restart gets every sign-in refunded and the address keeps priority.
func TestTA2GuestEventComingBackKeepsItsPriority(t *testing.T) {
	quietLogT(t)
	s := newGateSim()
	venue := net.IPv4(198, 51, 100, 45)
	for i := 0; i < defaultMaxSessionsPerGuestEvent; i++ {
		s.g.signedInAs(&net.UDPAddr{IP: venue, Port: 20000 + i}, "a1:guests")
		s.now = s.now.Add(10 * time.Millisecond)
	}
	h := s.g.srcHash(venue)
	if len(s.g.over) != 0 || s.g.known[h] == 0 {
		t.Fatalf("a guest event's 500 sign-ins lost the venue address its priority")
	}
}

// T-A2: the start-up measurement of the sign-in rate took the best of
// three runs right after another; on a loaded machine 2 of 8 start-ups
// measured 1.8 and 3.1 times the real cost. It now takes the best of
// twelve spread over some 100 ms (and measures again a minute later).
func TestTA2RateMeasurementIgnoresSlowRuns(t *testing.T) {
	real := 4 * time.Millisecond // 16 key agreements at 0.25 ms
	want := hsRateFrom(func() time.Duration { return real }, 1, 0)
	n := 0
	got := hsRateFrom(func() time.Duration {
		n++
		if n <= hsMeasureRounds/2 {
			return 3 * real // other work competes for the CPU at first
		}
		return real
	}, hsMeasureRounds, 0)
	if got != want {
		t.Fatalf("rate %v with slow first runs, %v without", got, want)
	}
	if hsMeasureRounds*hsMeasureGap < 80*time.Millisecond {
		t.Fatal("the runs are not spread out")
	}
}

// quietLogT discards the log for the rest of the test and restores it after.
func quietLogT(t *testing.T) {
	prev := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(prev) })
}
