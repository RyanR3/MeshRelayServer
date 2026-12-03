// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"os"
	"path/filepath"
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

// The byte budget per account: past it, requests wait for it to refill.
func TestRecordingByteBudgetPerAccount(t *testing.T) {
	var l recFetchLimits
	now := time.Now()
	req := &RecordingAudioRequest{ID: "x"}
	n := 0
	for i := 0; i < 100; i++ {
		key := "198.51.100.1:" + itoa(1000+i) // even across sessions
		if l.start(key, "ag:medic3", 1<<20, req, now) {
			n++
			l.finish(key)
		}
	}
	if n != recByteBurst>>20 {
		t.Fatalf("%d MB streamed at once, budget %d MB", n, recByteBurst>>20)
	}
	if !l.start("198.51.100.1:1", "ag:medic3", 1<<20, req, now.Add(30*time.Second)) {
		t.Fatal("budget did not refill")
	}
}
