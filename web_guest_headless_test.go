// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The guest page in a real headless Chrome against a loopback test server:
// it joins, lists the event's channels by name, talks (its fake microphone,
// encoded in the browser) to a phone, shows the phone talking, and tunes.
// Needs Google Chrome; runs only with MESHRELAY_HEADLESS=1
// (webtest/headless/run-guest.sh).
func TestWebGuestPageHeadless(t *testing.T) {
	if os.Getenv("MESHRELAY_HEADLESS") == "" {
		t.Skip("set MESHRELAY_HEADLESS=1 (needs Google Chrome)")
	}
	chrome := os.Getenv("CHROME")
	if chrome == "" {
		chrome = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
	}
	repo, _ := os.Getwd()
	site := t.TempDir()
	for _, f := range []string{"guest.html", "guest.css", "guest-worklet.js", "logo.png"} {
		data, err := os.ReadFile(filepath.Join(repo, "web", f))
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(site, f), data, 0o600)
	}
	js, err := os.ReadFile(filepath.Join(repo, "web", "guest.js"))
	if err != nil {
		t.Fatal(err)
	}
	run, err := os.ReadFile(filepath.Join(repo, "webtest", "headless", "guest-run.js"))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(site, "guest.js"), append(append(js, '\n'), run...), 0o600)

	e := newGuestEnv(t)
	e.s.config.WebDir = site
	e.s.agencies["fire"].ChannelNames = map[int]string{0: "Main", 1: "Ops"}
	alice := e.phone("fire", "alice", 0)
	_, tok := e.incident(t, "fireadmin", `{"name":"Headless","type":"incident","channels":[0,1]}`)

	results := make(chan string, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/headless-result", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		select {
		case results <- string(b):
		default:
		}
	})
	mux.Handle("/", e.s.webHandler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, chrome, "--headless=new", "--disable-gpu", "--no-first-run",
		"--user-data-dir="+t.TempDir(), "--use-fake-ui-for-media-stream", "--use-fake-device-for-media-stream",
		"--autoplay-policy=no-user-gesture-required", "--window-size=400,800",
		srv.URL+"/guest#"+tok)
	if err := cmd.Start(); err != nil {
		t.Skipf("Chrome not started: %v", err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()

	// The phone answers once the guest's talk has reached it.
	heard := false
	var out string
	deadline := time.After(45 * time.Second)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
wait:
	for {
		select {
		case out = <-results:
			break wait
		case <-deadline:
			t.Fatal("no result from the page within 45 s")
		case <-tick.C:
			if !heard && e.audioFrom(alice, "Headless (Guest)") > 10 {
				heard = true
			}
			if heard {
				e.s.handleAudioPacket(&AudioPacket{Username: "alice", AudioData: []byte{0xF8, 0xFF, 0xFE}, Codec: CodecOpus}, alice)
			}
		}
	}
	t.Logf("page:\n%s", out)
	t.Logf("Opus frames from the page that reached the phone: %d", e.audioFrom(alice, "Headless (Guest)"))
	if !heard {
		t.Error("the page's talk did not reach the phone")
	}
	if !strings.Contains(out, "ALL PASSED") {
		t.Fatal("the page reported failures")
	}
}
