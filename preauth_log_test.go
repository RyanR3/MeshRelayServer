// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"log"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Packets of every type, junk or well-formed, from senders that have not
// signed in do not write a log line each: at most a summary a minute (and
// the budgeted Auth failed lines fail2ban reads).
func TestStrangerPacketsAreNotLoggedOneByOne(t *testing.T) {
	s, sink := newSecServer(t)
	s.pttAuthLimit = newSignInGuard(10, 50, 5*time.Minute, 5*time.Minute)
	addUser(s, "a1", "unit1", "unit1-password-1")
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	n := 0
	for typ := 0; typ < 256; typ++ {
		for _, body := range [][]byte{
			{},
			{0x7f, 0xff, 'A', 'A'},
			secPutStr(nil, "unit1"),
			binary.BigEndian.AppendUint32(secPutStr(nil, "unit1"), 1),
			func() []byte { b := make([]byte, 40); rand.Read(b); return b }(),
		} {
			for k := 0; k < 4; k++ {
				ip := net.IPv4(203, 0, byte(n>>8), byte(n))
				n++
				s.handlePacket(append([]byte{byte(typ)}, body...), &net.UDPAddr{IP: ip, Port: 40000})
			}
		}
	}
	sink.reset()
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	other := 0
	for _, l := range lines {
		if l == "" || strings.Contains(l, "Auth failed") || strings.Contains(l, "Auth lockout") {
			continue
		}
		other++
		if other <= 15 {
			t.Logf("line: %s", l)
		}
	}
	if other > 0 {
		t.Fatalf("%d log lines for %d stranger packets", other, n)
	}
	if fails := strings.Count(buf.String(), "Auth failed"); fails > preauthLogAllBurst {
		t.Fatalf("%d Auth failed lines (server-wide budget %d)", fails, preauthLogAllBurst)
	}
}

// What is not logged is counted, and summed up in one line a minute.
func TestPreauthSummaryOncePerMinute(t *testing.T) {
	var l preauthLogger
	now := time.Now()
	l.now = func() time.Time { return now }
	var out []string
	l.out = func(s string) { out = append(out, s) }
	for i := 0; i < 1000; i++ {
		l.count(preauthParse)
		l.printf(preauthAuthFail, net.IPv4(203, 0, 113, 9), "Auth failed: unknown user %q from %s", "x", "203.0.113.9:1")
	}
	if len(out) != preauthLogSrcBurst {
		t.Fatalf("%d lines before the minute is up, want %d", len(out), preauthLogSrcBurst)
	}
	now = now.Add(61 * time.Second)
	l.flush()
	last := out[len(out)-1]
	if !strings.Contains(last, "1000 unparseable") || !strings.Contains(last, "990 sign-in failure line(s) not written") {
		t.Fatalf("summary: %q", last)
	}
	l.flush()
	if out[len(out)-1] != last || len(out) != preauthLogSrcBurst+1 {
		t.Fatal("a second summary with nothing new")
	}
}

// The fail2ban pattern in the README still matches the Auth failed lines
// that are written, for both sign-ins.
func TestFail2banPatternStillMatches(t *testing.T) {
	s, sink := guardedSecServer(t)
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	login(t, s, sink, &net.UDPAddr{IP: net.IPv4(203, 0, 113, 5), Port: 41000}, "Engine \"7\"", "a1", "x")
	login(t, s, sink, &net.UDPAddr{IP: net.IPv4(203, 0, 113, 6), Port: 41000}, "unit1", "a1", "wrong")
	p := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(203, 0, 113, 7), Port: 41000}}
	p.signIn("unit1", "a1", "wrong")
	re := regexp.MustCompile(`Auth failed: (unknown user|wrong password for user) "(?:[^"\\]|\\.)*" from (?P<host>[0-9.]+)`)
	got := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(buf.String(), -1) {
		got[m[2]] = true
	}
	for _, h := range []string{"203.0.113.5", "203.0.113.6", "203.0.113.7"} {
		if !got[h] {
			t.Fatalf("no fail2ban match for %s in:\n%s", h, buf.String())
		}
	}
}
