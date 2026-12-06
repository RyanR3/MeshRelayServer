// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// R-D7: recordings, their index and transcripts are created owner-only
// (0600, folders 0700), whatever the umask, as the guide says; a recordings
// folder an older version left group-readable is named at start.
func TestRD7RecordingsAreOwnerOnly(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	dir := filepath.Join(t.TempDir(), "recordings")
	r := &Recorder{dir: dir, active: map[string]*activeRec{}}
	a := r.open("fire", 3, "alice", time.Now())
	if a == nil {
		t.Fatal("recording not opened")
	}
	a.f.Close()
	r.appendIndex(a.info)
	r.appendTranscript(a.info, transcriptLine{ID: a.info.ID, Text: "hello", At: time.Now().UnixMilli()})
	day := filepath.Join(dir, time.Now().Format(recDayFmt))
	for path, want := range map[string]os.FileMode{
		day: 0o700,
		filepath.Dir(filepath.Join(dir, a.info.File)): 0o700,
		filepath.Join(dir, a.info.File):               0o600,
		filepath.Join(day, "index.jsonl"):             0o600,
		filepath.Join(day, "transcripts.jsonl"):       0o600,
	} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s: mode %04o, want %04o", path, fi.Mode().Perm(), want)
		}
	}

	loose := filepath.Join(t.TempDir(), "old-recordings")
	os.Mkdir(loose, 0o750)
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	warnLooseRecordingDir(loose)
	warnLooseRecordingDir(dir)
	log.SetOutput(prev)
	if !strings.Contains(buf.String(), loose) || strings.Count(buf.String(), "Note: the recordings folder") != 1 {
		t.Fatalf("start-up note: %q", buf.String())
	}
}

// R-D7 remainder: a recordings folder whose top was closed but whose files
// from an older version are still group-readable gets the note too, with
// the exact command (absolute path).
func TestRD7LooseRecordingsInsideClosedFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "recordings")
	os.MkdirAll(filepath.Join(dir, "fire", "2026-11-30"), 0o700)
	os.WriteFile(filepath.Join(dir, "fire", "2026-11-30", "index.jsonl"), []byte("{}\n"), 0o640)
	os.Chmod(filepath.Join(dir, "fire", "2026-11-30", "index.jsonl"), 0o640)
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	warnLooseRecordingDir(dir)
	log.SetOutput(prev)
	if !strings.Contains(buf.String(), "chmod -R go-rwx '"+dir+"'") || !strings.Contains(buf.String(), "index.jsonl") {
		t.Fatalf("note: %q", buf.String())
	}
}
