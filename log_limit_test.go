// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"strings"
	"testing"
	"time"
)

// R-B9: a phone flooding packets that used to log one line each writes a
// bounded amount of log.
func TestRB9PerPacketLogLinesAreLimited(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "unit1", "pw-unit1")
	a := udp(7701)
	mustLogin(t, s, sink, a, "unit1", "a1", "pw-unit1")
	s.handleJoin(&JoinPacket{Username: "unit1", Channel: 1}, a)
	buf := captureLog(t)
	for i := 0; i < 1000; i++ {
		s.handleTextPacket(&TextMessagePacket{Sender: "unit1", Recipient: "nobody", Content: "x"}, a)
		s.handleTextPacket(&TextMessagePacket{Sender: "unit1", Content: "x"}, a)
		s.handleDirectAudioPacket(&DirectAudioPacket{Sender: "unit1", Recipient: "nobody", AudioData: []byte{1}}, a)
		s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{2, 3}}, a)
		s.handleJoin(&JoinPacket{Username: "unit1", Channel: 1 + i%2}, a)
	}
	if n := strings.Count(buf.String(), "\n"); n > 60 {
		t.Fatalf("%d log lines for 5000 packets", n)
	}
}

// R-B9: two sessions sending for one callsign in turn move its address on
// every packet; the address-change line is limited per callsign.
func TestRB9AddressChangeLogLimited(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "unit1", "pw-unit1")
	a, b := udp(7711), udp(7712)
	mustLogin(t, s, sink, a, "unit1", "a1", "pw-unit1")
	s.handleJoin(&JoinPacket{Username: "unit1", Channel: 1}, a)
	buf := captureLog(t)
	s.mu.Lock()
	c := s.clients[userKey("a1", "unit1")]
	if c == nil {
		s.mu.Unlock()
		t.Fatal("setup: unit1 not online")
	}
	for i := 0; i < 1000; i++ {
		to := a
		if i%2 == 0 {
			to = b
		}
		s.adoptSenderAddr(c, to, "test")
	}
	s.mu.Unlock()
	if n := strings.Count(buf.String(), "address changed"); n > 2 {
		t.Fatalf("%d address-change lines for 1000 moves", n)
	}
}

// S-B9: the line written after lines were left out names the callsigns of
// the lines left out, so which names a session used stays in the log.
func TestSB9LogSummaryNamesCallsigns(t *testing.T) {
	s, _ := newSecTestServer(t)
	buf := captureLog(t)
	for _, n := range []string{"First", "Alpha", "Bravo", "Alpha", "Charlie"} {
		s.logEveryNamed("join#test", n, "JOIN %q", n)
	}
	// Let the gap pass.
	s.logLimit.mu.Lock()
	s.logLimit.m["join#test"].last = s.logLimit.m["join#test"].last.Add(-2 * logLimitGap)
	s.logLimit.mu.Unlock()
	s.logEveryNamed("join#test", "Delta", "JOIN %q", "Delta")
	out := buf.String()
	if strings.Count(out, "\n") != 2 {
		t.Fatalf("expected 2 lines, got:\n%s", out)
	}
	last := strings.Split(strings.TrimSpace(out), "\n")[1]
	for _, want := range []string{"4 more", `"Alpha"`, `"Bravo"`, `"Charlie"`} {
		if !strings.Contains(last, want) {
			t.Fatalf("summary line %q lacks %s", last, want)
		}
	}
	if strings.Count(last, `"Alpha"`) != 1 {
		t.Fatalf("a name listed twice: %q", last)
	}
}

// S-B9: a JOIN flood that rotates callsigns: the summary line names them.
func TestSB9JoinFloodLogNamesCallsigns(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "unit1", "pw-unit1")
	a := udp(7721)
	mustLogin(t, s, sink, a, "unit1", "a1", "pw-unit1")
	buf := captureLog(t)
	for _, n := range []string{"unit1", "Rot1", "Rot2"} {
		s.handleJoin(&JoinPacket{Username: n, Channel: 1}, a)
	}
	key := "join#" + a.String()
	s.logLimit.mu.Lock()
	s.logLimit.m[key].last = s.logLimit.m[key].last.Add(-2 * logLimitGap)
	s.logLimit.mu.Unlock()
	s.handleJoin(&JoinPacket{Username: "unit1", Channel: 2}, a)
	out := buf.String()
	if !strings.Contains(out, `among them "Rot1", "Rot2"`) {
		t.Fatalf("the JOIN summary does not name the callsigns left out:\n%s", out)
	}
	if strings.Contains(out, `among them "Sent`) {
		t.Fatalf("a whole log line was listed as a name:\n%s", out)
	}
}

// T-B10: JOINs whose callsign holds a control character or is too long,
// heartbeats naming another account's callsign and a unit status
// switching between two codes write a bounded amount of log.
func TestTB10JoinAndOtherFloodLogLimited(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "unit1", "pw-unit1")
	addUser(s, "a1", "other", "pw-other")
	a, o := udp(30202), udp(30203)
	mustLogin(t, s, sink, a, "unit1", "a1", "pw-unit1")
	s.handleJoin(&JoinPacket{Username: "unit1", Channel: 1}, a)
	mustLogin(t, s, sink, o, "other", "a1", "pw-other")
	s.handleJoin(&JoinPacket{Username: "other", Channel: 1}, o)
	buf := captureLog(t)
	for i := 0; i < 1000; i++ {
		s.handleJoin(&JoinPacket{Username: "bad\x01" + itoa(i), Channel: 1}, a)
		s.handleJoin(&JoinPacket{Username: strings.Repeat("x", 70) + itoa(i), Channel: 1}, a)
		s.handleHeartbeat(&HeartbeatPacket{Username: "other"}, a)
		s.handleUnitStatus(&UnitStatusPacket{Code: uint8(1 + i%2)}, a)
	}
	if n := strings.Count(buf.String(), "\n"); n > 20 {
		t.Fatalf("%d log lines for 4000 packets", n)
	}
}

// LogLimit: the summary of left-out lines says how long ago the previous
// line was written (the lines left out are from that span), not the gap:
// a line 43 s after the last one does not say "in the last 10s".
func TestLogLimitSummarySaysTheRealSpan(t *testing.T) {
	var l logLimiter
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	if ok, _, _, _ := l.allowNamedSince("k", "", t0); !ok {
		t.Fatal("first line refused")
	}
	for i := 1; i <= 3; i++ {
		if ok, _, _, _ := l.allowNamedSince("k", "", t0.Add(time.Duration(i)*time.Second)); ok {
			t.Fatal("a line within the gap was allowed")
		}
	}
	ok, n, _, since := l.allowNamedSince("k", "", t0.Add(43*time.Second))
	if !ok || n != 3 || since != 43*time.Second {
		t.Fatalf("after 43 s: ok %v, %d left out, since %v", ok, n, since)
	}
	// Nothing left out: no span.
	if ok, n, _, since := l.allowNamedSince("k", "", t0.Add(60*time.Second)); !ok || n != 0 || since != 0 {
		t.Fatalf("nothing left out: %v %d %v", ok, n, since)
	}

	s, _ := newSecTestServer(t)
	buf := captureLog(t)
	s.logEvery("span#test", "line %d", 1)
	s.logEvery("span#test", "line %d", 2)
	s.logLimit.mu.Lock()
	s.logLimit.m["span#test"].last = s.logLimit.m["span#test"].last.Add(-43 * time.Second)
	s.logLimit.mu.Unlock()
	s.logEvery("span#test", "line %d", 3)
	out := buf.String()
	if !strings.Contains(out, "line 3 (and 1 more like it since the previous one 43s ago, not logged)") || strings.Contains(out, "in the last") {
		t.Fatalf("summary:\n%s", out)
	}
}
