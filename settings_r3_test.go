// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"strings"
	"testing"
	"time"
)

// T-A5: away_bytes_per_destination and away_bytes_per_account took any
// positive number: 1 gave moved phones none of their audio, 2,000 a fifth.
// Values below a busy channel's worth are raised to it, and the start-up
// log says so.
func TestTA5AwaySettingsTooSmallAreRaised(t *testing.T) {
	lb := captureLog(t)
	for _, tc := range []struct {
		dest, acct         int
		wantDest, wantAcct float64
	}{
		{0, 0, secAwayDestRate, secAwayAcctRate},
		{-5, -1, secAwayDestRate, secAwayAcctRate},
		{1, 2000, secAwaySessionRate, secAwaySessionRate},
		{100000, 9000000, 100000, 9000000},
	} {
		c := &Config{AwayBytesPerDestination: tc.dest, AwayBytesPerAccount: tc.acct}
		if d, a := awayRates(c); d != tc.wantDest || a != tc.wantAcct {
			t.Fatalf("settings %d/%d: rates %.0f/%.0f, want %.0f/%.0f", tc.dest, tc.acct, d, a, tc.wantDest, tc.wantAcct)
		}
	}
	warnAwaySettings(&Config{AwayBytesPerDestination: 1, AwayBytesPerAccount: 2000})
	out := lb.String()
	if !strings.Contains(out, "away_bytes_per_destination 1 is too small") || !strings.Contains(out, "away_bytes_per_account 2000 is too small") {
		t.Fatalf("no start-up warning: %q", out)
	}
	n := strings.Count(out, "too small")
	warnAwaySettings(&Config{AwayBytesPerDestination: 300000})
	if strings.Count(lb.String(), "too small") != n {
		t.Fatal("a sensible value was warned about")
	}
}

// T-A5: every completed sign-in wrote a log line, so one account signing in
// thousands of times a second wrote megabytes of log. Lines for one
// account at one address are now written at most once per logLimitGap;
// the next one says how many were left out.
func TestTA5SignInLinesAreLimited(t *testing.T) {
	lb := captureLog(t)
	s, sink := newSecServer(t)
	addUser(s, "a1", "unit1", "unit1-password-1")
	ip := net.IPv4(198, 51, 100, 30)
	for i := 0; i < 30; i++ {
		p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: ip, Port: 21000 + i}}
		if p.signIn("unit1", "a1", "unit1-password-1") != 1 {
			t.Fatalf("sign-in %d: %q", i, p.msg)
		}
	}
	if n := strings.Count(lb.String(), "Auth (secure) success"); n != 1 {
		t.Fatalf("30 sign-ins of one account from one address wrote %d lines", n)
	}
	// Another address of the same account is logged on its own.
	p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 31), Port: 21000}}
	if p.signIn("unit1", "a1", "unit1-password-1") != 1 {
		t.Fatal("sign-in from another address")
	}
	if n := strings.Count(lb.String(), "Auth (secure) success"); n != 2 {
		t.Fatalf("a sign-in from another address was not logged (%d lines)", n)
	}
	// The next line written for the first address counts the 29 left out.
	key := "signin#pw#" + userKey("a1", "unit1") + "#" + ip.String()
	if ok, dropped := s.logLimit.allow(key, time.Now().Add(logLimitGap+time.Second)); !ok || dropped != 29 {
		t.Fatalf("the next line would say %d left out (written %v), want 29", dropped, ok)
	}
}

// T-A5: with web_bind set, the start-up line read
// "http://localhost127.0.0.1:30180".
func TestTA5WebStartLineAddress(t *testing.T) {
	for _, tc := range []struct {
		bind string
		want string
	}{{"", "localhost:8080"}, {"0.0.0.0", "localhost:8080"}, {"127.0.0.1", "127.0.0.1:8080"}, {"::1", "[::1]:8080"}, {"[::1]", "[::1]:8080"}} {
		if got := webShownAddr(tc.bind, 8080); got != tc.want {
			t.Fatalf("web_bind %q: %q, want %q", tc.bind, got, tc.want)
		}
	}
}
