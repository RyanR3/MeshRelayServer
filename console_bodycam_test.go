// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

// ecRig: a streaming unit, and ceMap on the list of web apps.
func ecRig(t *testing.T) *brRig {
	t.Helper()
	r := newBrRig(t, true)
	r.s.consoleOrigins = map[string]bool{ceMap: true}
	return r
}

func ecViewer(t *testing.T, r *brRig, address string) {
	t.Helper()
	b := hsFullBody()
	b["viewer"] = map[string]interface{}{"url": address}
	if code, out := hsSave(t, r.s, "tok-a1", b); code != 200 {
		t.Fatalf("save: %d %s", code, out)
	}
}

// ecInfo: /api/dispatch/bodycam over the whole handler, as a browser asks.
func ecInfo(t *testing.T, r *brRig, session, origin, query string) (int, http.Header, map[string]interface{}, string) {
	t.Helper()
	w := ceDo(r.web.Config.Handler, "GET", bcInfoPath+query, session, origin)
	var m map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("%s: not JSON: %q", query, w.Body)
	}
	return w.Code, w.Header(), m, ceCORS(w)
}

const (
	bcInfoPath   = "/api/dispatch/bodycam"
	bcStreamPath = "/api/dispatch/bodycam/stream"
	ecYes        = "Allow-Credentials=true Allow-Origin=" + ceMap
)

func ecSecrets(t *testing.T, what, text string) {
	t.Helper()
	for _, secret := range []string{brPass, url.PathEscape(brPass), "lay: pw"} {
		if strings.Contains(text, secret) {
			t.Fatalf("%s holds the stream login: %s", what, text)
		}
	}
}

// A listed web app is always told to play through this server and never gets
// the stream login, whatever viewer address the agency set. The Command page
// gets what it got before.
func TestEmbeddedBodycamInfo(t *testing.T) {
	r := ecRig(t)
	for _, address := range []string{"", "https://webrtc.example.org"} {
		ecViewer(t, r, address)
		code, h, m, cors := ecInfo(t, r, "tok-d1", ceMap, "?agency=a1&unit=alice")
		if code != 200 || cors != ecYes || h.Get("Vary") != "Origin" || h.Get("Cache-Control") != "no-store" {
			t.Fatalf("viewer %q: %d %v", address, code, h)
		}
		var keys []string
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if want := []string{"agency_id", "callsign", "cam", "display_url", "mode", "protocol", "read_protocol", "read_url"}; !reflect.DeepEqual(keys, want) {
			t.Fatalf("viewer %q: fields %v", address, keys)
		}
		if m["mode"] != "relay" || m["cam"] != "live" || !strings.Contains(m["display_url"].(string), ":XX@") {
			t.Fatalf("viewer %q: %v", address, m)
		}
		body, _ := json.Marshal(m)
		ecSecrets(t, "the answer", string(body))
	}
	// The viewer address is still set: the Command page plays from there.
	if _, _, m, cors := ecInfo(t, r, "tok-d1", "", "?agency=a1&unit=alice"); m["mode"] != "whep" || m["pass"] != brPass || m["stream_url"] == nil || cors != "" {
		t.Fatalf("Command page: %v %s", m, cors)
	}
	// An origin that is not listed can read nothing of it.
	if _, _, _, cors := ecInfo(t, r, "tok-d1", ceOther, "?agency=a1&unit=alice"); cors != "" {
		t.Fatalf("not listed: %s", cors)
	}
	// Refusals: the same rules, and answers the app can read.
	addTestSession(r.s, "tok-guest", "viewer", "agency_user", "a1")
	for _, c := range []struct {
		session, query string
		want           int
	}{
		{"", "?agency=a1&unit=alice", 401},
		{"tok-guest", "?agency=a1&unit=alice", 403},
		{"tok-d2", "?agency=a1&unit=alice", 404}, // another agency's console
		{"tok-d1", "?agency=a1&unit=bob", 404},   // not streaming
		{"tok-d1", "?agency=a1", 400},
		{"tok-a1", "?agency=a1&unit=alice&session_agency=a2", 409},
		{"tok-root", "?agency=a1&unit=alice", 200},
	} {
		if code, _, m, cors := ecInfo(t, r, c.session, ceMap, c.query); code != c.want || cors != ecYes || (code != 200 && m["error"] == nil) {
			t.Errorf("%q %s: %d %v %s, want %d", c.session, c.query, code, m, cors, c.want)
		}
	}
	// Out of service: no position, no video.
	r.s.setUnitStatus("a1", "alice", unitStatusOutOfService, "", "")
	if code, _, _, _ := ecInfo(t, r, "tok-d1", ceMap, "?unit=alice"); code != 404 {
		t.Errorf("out of service: %d", code)
	}
	if logs := r.logText(); !strings.Contains(logs, `opened on the console by "desk1" (in another web app)`) {
		t.Errorf("log: %s", logs)
	}
	ecSecrets(t, "the log", r.logText())
}

// A stream that cannot be read back is refused, not handed over with its login.
func TestEmbeddedBodycamNoReadAddress(t *testing.T) {
	r := ecRig(t)
	r.live("alice", "rtmp://192.0.2.10:1935/units/x?user=u&pass="+strings.Repeat("!", 130)) // "!" is written %21 when read back
	r.s.mu.RLock()
	c := r.s.clients[userKey("a1", "alice")]
	u, read := r.s.bodycamStreamLocked(c), r.s.bodycamReadLocked(c)
	r.s.mu.RUnlock()
	if u == nil || read != nil {
		t.Fatalf("the test's address must be valid and too long once rewritten: %v %v", u != nil, read != nil)
	}
	code, _, m, cors := ecInfo(t, r, "tok-d1", ceMap, "?unit=alice")
	if code != 409 || cors != ecYes || len(m) != 1 || m["error"] == nil {
		t.Fatalf("%d %v %s", code, m, cors)
	}
}

// The relay's socket: opened to a listed origin with the Command page's
// checks, also with a viewer address set, and re-checked while it plays.
func TestEmbeddedBodycamStream(t *testing.T) {
	r := ecRig(t)
	dial := func(session, origin, query string) (int, *websocket.Conn) {
		return ceDial(t, r.web, bcStreamPath+query, session, origin)
	}
	for _, c := range []struct {
		session, origin, query string
		want                   int
	}{
		{"tok-d1", ceOther, "?agency=a1&unit=alice", 403},
		{"tok-d1", "null", "?agency=a1&unit=alice", 403},
		{"tok-d1", ceMap + ":8443", "?agency=a1&unit=alice", 403},
		{"", ceMap, "?agency=a1&unit=alice", 401},
		{"tok-d2", ceMap, "?agency=a1&unit=alice", 404},
		{"tok-d1", ceMap, "?agency=a1&unit=bob", 404},
		{"tok-a1", ceMap, "?agency=a1&unit=alice&session_agency=a2", 409},
	} {
		if code, _ := dial(c.session, c.origin, c.query); code != c.want {
			t.Errorf("%q from %q %s: %d, want %d", c.session, c.origin, c.query, code, c.want)
		}
	}

	_, page := dial("tok-d1b", r.web.URL, "?unit=alice")
	brStart(t, page)
	ecViewer(t, r, "https://webrtc.example.org")
	code, app := dial("tok-d1", ceMap, "?agency=a1&unit=alice")
	if code != 101 {
		t.Fatalf("listed: %d", code)
	}
	brStart(t, app)
	// The Command page's own relay ends (it plays by WebRTC from now on); the
	// app's goes on past several re-checks.
	if e := brError(t, page); e != bcErrStopped {
		t.Fatalf("Command page: %q", e)
	}
	if code, _ := dial("tok-d1", r.web.URL, "?unit=alice"); code != 404 {
		t.Fatalf("Command page with a viewer address: %d", code)
	}
	for i := 0; i < 40; i++ {
		if m, frag := brNext(t, app); m != nil || len(frag) < 8 || string(frag[4:8]) != "moof" {
			t.Fatalf("not a fragment: %v", m)
		}
	}
	r.s.setUnitStatus("a1", "alice", unitStatusOutOfService, "", "")
	if e := brError(t, app); e != bcErrStopped {
		t.Fatalf("out of service: %q", e)
	}
	if logs := r.logText(); !strings.Contains(logs, `watched through this server by "desk1" (in another web app)`) {
		t.Errorf("log: %s", logs)
	}
	ecSecrets(t, "the log", r.logText())
}
