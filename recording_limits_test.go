// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A burst of recording requests from one phone does not start a stream for
// each: one runs at a time and only the newest waiting request follows it.
func TestRecordingRequestFloodIsNotAmplified(t *testing.T) {
	s, _ := newTranscribeTestServer(t, fakeHelper)
	sent, _ := phoneSink(s)
	phone := addPhone(s, "ag", "medic3", 42100)
	info := recordFor(t, s, "ag", "engine41", 600)
	want, _ := os.ReadFile(filepath.Join(s.recorder.dir, info.File))
	chunks := (len(want) + trAudioChunk - 1) / trAudioChunk
	for i := 0; i < 300; i++ {
		s.handleRecordingAudioRequest(&RecordingAudioRequest{ID: info.ID}, phone)
	}
	time.Sleep(500 * time.Millisecond)
	got := len(sent(phone.String()))
	if got > 3*chunks {
		t.Fatalf("300 requests sent %d chunks (a recording is %d)", got, chunks)
	}
	if got < chunks {
		t.Fatalf("the first request was not served (%d of %d chunks)", got, chunks)
	}
}

// The byte budgets: per session, and a higher ceiling per account; past
// them, requests wait for them to refill.
func TestRecordingByteBudgetPerAccount(t *testing.T) {
	var l recFetchLimits
	now := time.Now()
	req := &RecordingAudioRequest{ID: "x"}
	start := func(key string, at time.Time) bool {
		ok, _ := l.start(key, "ag:medic3", 1<<20, req, at)
		if ok {
			l.finish(key)
		}
		return ok
	}
	n := 0
	for i := 0; i < 100; i++ {
		if start("198.51.100.1:1000", now) {
			n++
		}
	}
	if n != recByteBurst>>20 {
		t.Fatalf("one session streamed %d MB at once, budget %d MB", n, recByteBurst>>20)
	}
	n = 0
	for i := 0; i < 200; i++ {
		if start("198.51.100.1:"+itoa(2000+i), now) {
			n++
		}
	}
	if n+recByteBurst>>20 != recAcctByteBurst>>20 {
		t.Fatalf("an account's sessions streamed %d MB at once, ceiling %d MB", n+recByteBurst>>20, recAcctByteBurst>>20)
	}
	if !start("198.51.100.1:1000", now.Add(60*time.Second)) {
		t.Fatal("budget did not refill")
	}
}

// S-B8: one session of a shared login pulling recordings without pause
// does not spend a colleague's budget.
func TestSB8RecordingBudgetPerSession(t *testing.T) {
	var l recFetchLimits
	now := time.Now()
	req := &RecordingAudioRequest{ID: "x"}
	for i := 0; i < 500; i++ {
		if ok, _ := l.start("198.51.100.1:1", "ag:crew", 1<<20, req, now); ok {
			l.finish("198.51.100.1:1")
		}
	}
	for i := 0; i < 6; i++ {
		ok, _ := l.start("198.51.100.1:2", "ag:crew", 200<<10, req, now.Add(time.Duration(i)*11*time.Second))
		if !ok {
			t.Fatalf("a colleague's play %d of 6 was refused", i+1)
		}
		l.finish("198.51.100.1:2")
	}
}

// T-B11: what one login's sessions together can pull is what the README
// states: 64 MiB at once, then 160 KiB a second, counted in recording
// audio (the retest's 79 MB in a minute is this plus packet headers, in
// decimal megabytes). The README states those units and the overhead.
func TestTB11RecordingBudgetAsDocumented(t *testing.T) {
	var l recFetchLimits
	t0 := time.Now()
	req := &RecordingAudioRequest{ID: "r"}
	const chunk = 256 << 10
	total := 0
	for step := 0; step <= 600; step++ { // 60 s in 100 ms steps
		now := t0.Add(time.Duration(step) * 100 * time.Millisecond)
		for i := 0; i < 50; i++ {
			key := "198.51.100.1:" + itoa(30000+i)
			if ok, _ := l.start(key, "a1:crew", chunk, req, now); ok {
				total += chunk
				l.finish(key)
			}
		}
	}
	limit := recAcctByteBurst + recAcctByteRate*60
	if total > limit+chunk {
		t.Fatalf("one login's sessions pulled %d bytes in 60 s, the ceiling is %d", total, limit)
	}
	if total < limit*9/10 {
		t.Fatalf("one login's sessions pulled only %d of %d bytes in 60 s", total, limit)
	}
	b, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"64 MiB (67 MB) at once, then 160 KiB (164 KB) a second", "packet headers"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("README does not state %q", want)
		}
	}
}
