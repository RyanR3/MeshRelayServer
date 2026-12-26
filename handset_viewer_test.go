// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// A stream password with "@", ":" and a space, and how the handset
// percent-encodes it (space as %20, never "+").
const (
	hvPass    = "pa@ss: w0rd"
	hvPassEnc = "pa%40ss%3A%20w0rd"
	hvURL     = "rtsp://cam:" + hvPassEnc + "@media.example.org:8554/units/alice"
)

func TestHandsetViewerURLValidation(t *testing.T) {
	good := map[string][2]string{
		"https://media.example.org:8889":       {"https://media.example.org:8889", "https://media.example.org:8889"},
		"https://MEDIA.example.org/webrtc/":    {"https://media.example.org/webrtc", "https://media.example.org"},
		"https://192.0.2.10:8889":              {"https://192.0.2.10:8889", "https://192.0.2.10:8889"},
		"https://[2001:db8::10]:8889/a":        {"https://[2001:db8::10]:8889/a", "https://[2001:db8::10]:8889"},
		" https://media.example.org:08889/x ":  {"https://media.example.org:8889/x", "https://media.example.org:8889"},
		"https://media.example.org/a-b_c.d~/e": {"https://media.example.org/a-b_c.d~/e", "https://media.example.org"},
	}
	for in, want := range good {
		u, o, err := parseViewerURL(in)
		if err != nil || u != want[0] || o != want[1] {
			t.Fatalf("%q -> %q %q %v", in, u, o, err)
		}
	}
	for _, bad := range []string{
		"http://media.example.org:8889", "rtsp://media.example.org", "media.example.org:8889", "https://",
		"https://user:pw@media.example.org", "https://media.example.org/?x=1", "https://media.example.org/#a",
		"https://media.example.org:0", "https://media.example.org:70000", "https://media.example.org:",
		"https://media.example.org/a b", "https://media.example.org/%2e%2e/x", "https://media.example.org/a/../b",
		"https://media.example.org/{callsign}", "https://bad_host!.example.org", "https://media.example.org; img-src *",
		"javascript:alert(1)", "https://" + strings.Repeat("a", 200) + ".org",
	} {
		if _, _, err := parseViewerURL(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}

// The three reported formats, logins percent-decoded, masked for display.
func TestHandsetReportURLParse(t *testing.T) {
	cases := []struct {
		raw, scheme, host, path, user, pass, phrase, masked string
		port                                                int
	}{
		{hvURL, "rtsp", "media.example.org", "units/alice", "cam", hvPass, "",
			"rtsp://cam:XX@media.example.org:8554/units/alice", 8554},
		{"rtsps://media.example.org/units/alice?tcp", "rtsps", "media.example.org", "units/alice", "", "", "",
			"rtsps://media.example.org/units/alice?tcp", 0},
		{"rtmp://media.example.org:1935/units/alice?user=cam&pass=" + hvPassEnc, "rtmp", "media.example.org", "units/alice", "cam", hvPass, "",
			"rtmp://media.example.org:1935/units/alice?user=cam&pass=XX", 1935},
		{"srt://192.0.2.10:8890?streamid=publish:units/alice:cam:" + hvPassEnc + "&passphrase=a%26b%3Dc%2Bd%20e", "srt", "192.0.2.10", "units/alice", "cam", hvPass, "a&b=c+d e",
			"srt://192.0.2.10:8890?streamid=publish:units/alice:cam:XX&passphrase=XX", 8890},
		{"srt://media.example.org:8890?streamid=publish:units/alice", "srt", "media.example.org", "units/alice", "", "", "",
			"srt://media.example.org:8890?streamid=publish:units/alice", 8890},
		{"rtsp://cam:a+b@media.example.org/u%2Dnit", "rtsp", "media.example.org", "u-nit", "cam", "a+b", "",
			"rtsp://cam:XX@media.example.org/u-nit", 0},
	}
	for _, c := range cases {
		u, err := parseStreamURL(c.raw)
		if err != nil {
			t.Fatalf("%q: %v", c.raw, err)
		}
		if u.Scheme != c.scheme || u.Host != c.host || u.Port != c.port || u.Path != c.path || u.User != c.user ||
			u.Pass != c.pass || u.Passphrase != c.phrase || u.masked() != c.masked || u.Raw != c.raw {
			t.Fatalf("%q -> %+v masked %q", c.raw, u, u.masked())
		}
		if validReportURL(c.raw) != c.raw {
			t.Fatalf("%q not kept", c.raw)
		}
	}
	for _, bad := range []string{
		"", "http://media.example.org/a", "rtsp://media.example.org", "rtsp://media.example.org/", "rtsp://media.example.org/a b",
		"rtsp://media.example.org/a\x01", "rtsp://media.example.org/../a", "rtsp://media.example.org/a#f", "rtsp://bad_host!/a",
		"rtsp://media.example.org:0/a", "rtsp://media.example.org:99999/a", "rtsp://media.example.org/é",
		"rtmp://u:p@media.example.org/a", "srt://media.example.org:8890?streamid=read:a", "srt://media.example.org:8890?streamid=publish:a:u",
		"srt://media.example.org:8890/x?streamid=publish:a", "rtsp://media.example.org/" + strings.Repeat("a", 400),
		"rtsp://a%3Ab:p@media.example.org/a", "rtsp://media.example.org/a%0A",
	} {
		if validReportURL(bad) != "" {
			t.Fatalf("accepted %q", bad)
		}
	}
	if maskStreamURL("not one") != "(an address)" {
		t.Fatal("mask of a bad address")
	}
}

// An invalid address is dropped from a report and the rest kept.
func TestHandsetReportBadURLDropped(t *testing.T) {
	r := hsReport(0)
	r.Cam = "live"
	r.URL = "rtsp://media.example.org/a b"
	got, err := ParseHandsetReport(SerializeHandsetReport(r)[1:])
	if err != nil {
		t.Fatal(err)
	}
	if got.URL != "" || got.Cam != "live" || got.Batt != 87 || got.Model != "SD7" {
		t.Fatalf("report: %+v", got)
	}
}

// The viewer address: server-side only (not in the 0x4A packet), and a save
// that changes nothing a handset gets keeps the version and sends nothing.
func TestHandsetViewerSettings(t *testing.T) {
	s, sink, addrs := hsServer(t)
	hsSendReport(s, sink, addrs["alice"], hsReport(0))
	sink.reset()
	b := hsFullBody()
	b["viewer"] = map[string]interface{}{"url": "https://Media.example.org:8889/"}
	if code, out := hsSave(t, s, "tok-a1", b); code != 200 {
		t.Fatalf("save: %d %s", code, out)
	}
	pk := hsProfilePackets(t, sink, addrs["alice"])
	if len(pk) != 1 {
		t.Fatalf("%d packets", len(pk))
	}
	_, js, _ := ParseHandsetProfile(pk[0])
	if bytes.Contains(js, []byte("8889")) || bytes.Contains(js, []byte("viewer")) {
		t.Fatalf("viewer in the handset packet: %s", js)
	}
	got := hsProfiles(t, s, "tok-a1", "")[0]
	if got.Viewer == nil || got.Viewer.URL != "https://media.example.org:8889" || got.Version != 1 {
		t.Fatalf("read: %+v %+v", got.Viewer, got)
	}
	// Viewer-only change: version kept, nothing sent.
	b["viewer"] = map[string]interface{}{"url": "https://media2.example.org:8889"}
	if code, out := hsSave(t, s, "tok-a1", b); code != 200 {
		t.Fatalf("save: %d %s", code, out)
	}
	if v := s.agencies["a1"].HandsetProfile.Viewer; v == nil || v.URL != "https://media2.example.org:8889" {
		t.Fatalf("viewer: %+v", v)
	}
	if s.agencies["a1"].HandsetProfileVersion != 1 || len(hsProfilePackets(t, sink, addrs["alice"])) != 0 {
		t.Fatal("a viewer-only change raised the version or was sent")
	}
	// Cleared viewer: gone; a handset change raises the version.
	b["viewer"] = map[string]interface{}{"url": ""}
	b["bodycam"].(map[string]interface{})["quality"] = "high"
	hsSave(t, s, "tok-a1", b)
	if s.agencies["a1"].HandsetProfile.Viewer != nil || s.agencies["a1"].HandsetProfileVersion != 2 || len(hsProfilePackets(t, sink, addrs["alice"])) != 1 {
		t.Fatal("cleared viewer / version 2 push")
	}
	for _, v := range []string{"http://media.example.org", "https://u:p@media.example.org", "https://media.example.org/?a"} {
		b := hsFullBody()
		b["viewer"] = map[string]interface{}{"url": v}
		if code, _ := hsSave(t, s, "tok-a1", b); code != http.StatusBadRequest {
			t.Fatalf("accepted viewer %q", v)
		}
	}
}

// hsBodycamGet: the endpoint's answer; candidates flattened to
// out["candidates"] = "whep1 whep2 ...".
func hsBodycamGet(t *testing.T, s *Server, token, query string) (int, map[string]string, []byte) {
	t.Helper()
	code, b := hsAPI(t, s, token, "GET", "/api/dispatch/bodycam"+query, s.handleDispatchBodycam, nil)
	var raw map[string]interface{}
	json.Unmarshal(b, &raw)
	out := map[string]string{}
	for k, v := range raw {
		if str, ok := v.(string); ok {
			out[k] = str
		}
	}
	if cs, ok := raw["candidates"].([]interface{}); ok {
		var ws []string
		for _, c := range cs {
			m := c.(map[string]interface{})
			ws = append(ws, m["whep_url"].(string))
			if !strings.HasSuffix(m["page_url"].(string), "/") || strings.Contains(m["page_url"].(string), "@") {
				t.Fatalf("page url: %v", m["page_url"])
			}
		}
		out["candidates"] = strings.Join(ws, " ")
	}
	return code, out, b
}

// The stream goes exactly where the position goes: the console's endpoint
// and its unit list flag agree, for every caller and unit, through every
// state change.
func TestDispatchBodycam(t *testing.T) {
	s, sink, addrs := hsServer(t)
	addTestSession(s, "tok-d1", "desk1", "dispatch", "a1")
	addTestSession(s, "tok-d2", "desk2", "dispatch", "a2")
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)

	live := hsReport(0)
	live.Cam = "live"
	live.URL = hvURL
	hsSendReport(s, sink, addrs["alice"], live)

	// RTSP and no viewer address: played through this server; no WebRTC
	// address and no login handed out.
	code, out, raw := hsBodycamGet(t, s, "tok-d1", "?agency=a1&unit=alice")
	if code != 200 || out["mode"] != "relay" || out["whep_url"] != "" || out["candidates"] != "" || out["user"] != "" ||
		out["pass"] != "" || out["stream_url"] != hvURL || out["display_url"] != "rtsp://cam:XX@media.example.org:8554/units/alice" ||
		out["protocol"] != "RTSP" || out["cam"] != "live" || out["callsign"] != "alice" {
		t.Fatalf("relay: %d %s", code, raw)
	}
	// RTMP (the relay cannot read it), no profile: the default WebRTC
	// addresses, 443 then 8889.
	rtmpURL := "rtmp://media.example.org:1935/units/alice?user=cam&pass=" + hvPassEnc
	live.URL = rtmpURL
	hsSendReport(s, sink, addrs["alice"], live)
	code, out, raw = hsBodycamGet(t, s, "tok-d1", "?agency=a1&unit=alice")
	if code != 200 || out["mode"] != "whep" || out["whep_url"] != "https://media.example.org/units/alice/whep" ||
		out["candidates"] != "https://media.example.org/units/alice/whep https://media.example.org:8889/units/alice/whep" ||
		out["page_url"] != "https://media.example.org/units/alice/" || out["user"] != "cam" || out["pass"] != hvPass ||
		out["stream_url"] != rtmpURL || out["protocol"] != "RTMP" {
		t.Fatalf("whep: %d %s", code, raw)
	}
	live.URL = hvURL
	hsSendReport(s, sink, addrs["alice"], live)
	// The Basic header the console builds from it decodes back to the login.
	if dec, _ := base64.StdEncoding.DecodeString(base64.StdEncoding.EncodeToString([]byte(out["user"] + ":" + out["pass"]))); string(dec) != "cam:"+hvPass {
		t.Fatal("basic login")
	}
	// An agency viewer address overrides the base.
	b := hsFullBody()
	b["viewer"] = map[string]interface{}{"url": "https://webrtc.example.org/live"}
	if code, o := hsSave(t, s, "tok-a1", b); code != 200 {
		t.Fatalf("save: %d %s", code, o)
	}
	if _, out, _ := hsBodycamGet(t, s, "tok-d1", "?unit=alice"); out["mode"] != "whep" || out["whep_url"] != "https://webrtc.example.org/live/units/alice/whep" ||
		out["candidates"] != out["whep_url"] || out["pass"] != hvPass {
		t.Fatalf("viewer override: %v", out["whep_url"])
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/dispatch/bodycam?unit=alice", nil)
	req.AddCookie(&http.Cookie{Name: "session", Value: "tok-d1"})
	s.handleDispatchBodycam(rec, req)
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("no-store: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// The device list never holds the address.
	_, list := hsAPI(t, s, "tok-a1", "GET", "/api/my-agency/handsets", s.handleGetHandsets, nil)
	if bytes.Contains(list, []byte("media.example.org")) || bytes.Contains(list, []byte(hvPassEnc)) {
		t.Fatalf("address in the device list: %s", list)
	}

	// Position visibility and the stream cannot drift: for every caller and
	// unit, the endpoint serves exactly the units GetClients lists with the
	// flag.
	agree := func(when string) {
		t.Helper()
		for _, sc := range []struct{ tok, scope string }{{"tok-d1", "a1"}, {"tok-d2", "a2"}, {"tok-root", ""}, {"tok-a2", "a2"}} {
			flagged := map[string]bool{}
			for _, c := range s.GetClients(sc.scope) {
				if c["bodycam"] != nil {
					flagged[c["agency_id"].(string)+"/"+c["username"].(string)] = true
				}
			}
			for _, u := range []string{"a1/alice", "a1/bob", "a2/carol"} {
				ag, name, _ := strings.Cut(u, "/")
				code, _, _ := hsBodycamGet(t, s, sc.tok, "?agency="+ag+"&unit="+name)
				if (code == 200) != flagged[u] {
					t.Fatalf("%s: %s sees %s: endpoint %d, flag %v", when, sc.tok, u, code, flagged[u])
				}
				if code != 200 && code != http.StatusNotFound {
					t.Fatalf("%s: %s %s: %d", when, sc.tok, u, code)
				}
			}
		}
	}
	agree("live")
	if code, _, _ := hsBodycamGet(t, s, "tok-d2", "?agency=a1&unit=alice"); code != http.StatusNotFound {
		t.Fatalf("other agency's console served: %d", code)
	}
	if code, _, _ := hsBodycamGet(t, s, "tok-root", "?agency=a1&unit=alice"); code != 200 {
		t.Fatalf("super admin: %d", code)
	}

	// Out of service: no position, no video; the address is forgotten.
	s.setUnitStatus("a1", "alice", unitStatusOutOfService, "", "")
	agree("out of service")
	if code, _, _ := hsBodycamGet(t, s, "tok-d1", "?unit=alice"); code != http.StatusNotFound {
		t.Fatalf("out of service: %d", code)
	}
	if s.clients[userKey("a1", "alice")].handsetURL != "" {
		t.Fatal("address kept while out of service")
	}
	hsSendReport(s, sink, addrs["alice"], live) // still out of service: not kept
	if s.clients[userKey("a1", "alice")].handsetURL != "" {
		t.Fatal("address taken while out of service")
	}
	s.setUnitStatus("a1", "alice", 1, "", "")
	hsSendReport(s, sink, addrs["alice"], live)
	if code, _, _ := hsBodycamGet(t, s, "tok-d1", "?unit=alice"); code != 200 {
		t.Fatalf("back in service: %d", code)
	}

	// Starting: not yet viewable. Off or failed: forgotten.
	for _, cam := range []string{"starting", "off", "failed"} {
		r := *live
		r.Cam = cam
		hsSendReport(s, sink, addrs["alice"], &r)
		agree(cam)
		if code, _, _ := hsBodycamGet(t, s, "tok-d1", "?unit=alice"); code != http.StatusNotFound {
			t.Fatalf("%s: %d", cam, code)
		}
		if cam != "starting" && s.clients[userKey("a1", "alice")].handsetURL != "" {
			t.Fatalf("%s: address kept", cam)
		}
	}
	// Live with an invalid address: the report counts, nothing to watch.
	bad := *live
	bad.URL = "rtsp://media.example.org/a b"
	hsSendReport(s, sink, addrs["alice"], &bad)
	if code, _, _ := hsBodycamGet(t, s, "tok-d1", "?unit=alice"); code != http.StatusNotFound {
		t.Fatalf("invalid address: %d", code)
	}

	// A new sign-in forgets the camera until the next report.
	hsSendReport(s, sink, addrs["alice"], live)
	mustLogin(t, s, sink, addrs["alice"], "alice", "a1", "alice-password-123")
	join(s, addrs["alice"], "alice", 0)
	if code, _, _ := hsBodycamGet(t, s, "tok-d1", "?unit=alice"); code != http.StatusNotFound {
		t.Fatalf("new sign-in still offered: %d", code)
	}
	agree("new sign-in")

	// A camera change asks the TAK relay for a pass.
	kick := s.takPositions().kick
	for len(kick) > 0 {
		<-kick
	}
	hsSendReport(s, sink, addrs["alice"], live)
	if len(kick) != 1 {
		t.Fatal("no TAK pass asked for on camera start")
	}
	<-kick
	hsSendReport(s, sink, addrs["alice"], live)
	if len(kick) != 0 {
		t.Fatal("TAK pass asked for with nothing changed")
	}

	for _, secret := range []string{hvPass, hvPassEnc, "w0rd"} {
		if strings.Contains(logs.String(), secret) {
			t.Fatalf("the password was logged: %s", logs.String())
		}
	}
}

// The /command page may connect to the viewer origins of the agencies its
// session sees and the derived origins of the units it sees streaming,
// exactly, and nothing more.
func TestConsoleCSPViewerOrigins(t *testing.T) {
	s, sink, addrs := hsServer(t)
	addTestSession(s, "tok-d1", "desk1", "dispatch", "a1")
	addTestSession(s, "tok-d2", "desk2", "dispatch", "a2")
	b := hsFullBody()
	b["agency_id"] = "a2"
	b["viewer"] = map[string]interface{}{"url": "https://other.example.org"}
	if code, out := hsSave(t, s, "tok-root", b); code != 200 {
		t.Fatalf("save a2: %d %s", code, out)
	}
	live := hsReport(0)
	live.Cam = "live"
	live.URL = "srt://192.0.2.10:8890?streamid=publish:units/alice"
	hsSendReport(s, sink, addrs["alice"], live)
	live.URL = "rtsp://cam.example.org/units/carol" // a2 has a viewer address: not derived
	hsSendReport(s, sink, addrs["carol"], live)

	csp := func(token string) string {
		req := httptest.NewRequest("GET", "/command", nil)
		if token != "" {
			req.AddCookie(&http.Cookie{Name: "session", Value: token})
		}
		rec := httptest.NewRecorder()
		s.securityHeaders(s.webRouter()).ServeHTTP(rec, req)
		return rec.Header().Get("Content-Security-Policy")
	}
	connect := func(p string) string {
		for _, d := range strings.Split(p, ";") {
			if d = strings.TrimSpace(d); strings.HasPrefix(d, "connect-src") {
				return d
			}
		}
		return ""
	}
	if c := connect(csp("tok-d1")); c != "connect-src 'self' ws: wss: https://192.0.2.10 https://192.0.2.10:8889" {
		t.Fatalf("a1 console: %q", c)
	}
	if c := connect(csp("tok-d2")); c != "connect-src 'self' ws: wss: https://other.example.org" {
		t.Fatalf("a2 console: %q", c)
	}
	if c := connect(csp("tok-root")); c != "connect-src 'self' ws: wss: https://192.0.2.10 https://192.0.2.10:8889 https://other.example.org" {
		t.Fatalf("super admin console: %q", c)
	}
	if c := connect(csp("")); c != "connect-src 'self' ws: wss:" {
		t.Fatalf("no session: %q", c)
	}
	if strings.Contains(csp("tok-root"), "*") {
		t.Fatal("wildcard in the policy")
	}
	// Camera off: its origin goes at the next load.
	live.Cam = "off"
	hsSendReport(s, sink, addrs["alice"], live)
	if c := connect(csp("tok-d1")); c != "connect-src 'self' ws: wss:" {
		t.Fatalf("camera off: %q", c)
	}
	// A viewer address no longer valid on disk is left out (and the RTSP
	// unit is then relayed by this server: no media server origin needed).
	s.agencies["a2"].HandsetProfile.Viewer.URL = "https://x.example.org; script-src *"
	if c := connect(csp("tok-d2")); c != "connect-src 'self' ws: wss:" {
		t.Fatalf("tampered value used: %q", c)
	}
	if c := connect(contentSecurityPolicyFor(true)); c != "connect-src 'self' wss:" {
		t.Fatalf("plain: %q", c)
	}
}

// The WebRTC addresses tried for a stream: with no viewer address the
// reported host on 443, then on 8889, never the publish port; with one,
// only it.
func TestViewerCandidates(t *testing.T) {
	s, _, _ := hsServer(t)
	bases := func(raw string) string {
		t.Helper()
		u, err := parseStreamURL(raw)
		if err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
		var out []string
		for _, b := range s.viewerBasesLocked("a1", u) {
			if b.origin != b.base && !strings.HasPrefix(b.base, b.origin+"/") {
				t.Fatalf("origin %q of %q", b.origin, b.base)
			}
			out = append(out, b.base)
		}
		return strings.Join(out, " ")
	}
	for raw, want := range map[string]string{
		"rtsp://cam:x@media.example.org:8554/a":                    "https://media.example.org https://media.example.org:8889",
		"rtsps://MEDIA.example.org:8322/a":                         "https://media.example.org https://media.example.org:8889",
		"rtsp://media.example.org/a":                               "https://media.example.org https://media.example.org:8889",
		"rtmp://media.example.org:1935/a?user=u&pass=p":            "https://media.example.org https://media.example.org:8889",
		"srt://192.0.2.10:8890?streamid=publish:a:u:p":             "https://192.0.2.10 https://192.0.2.10:8889",
		"rtsp://[2001:db8::7]:8554/a":                              "https://[2001:db8::7] https://[2001:db8::7]:8889",
		"srt://[2001:db8::7]:8890?streamid=publish:a&passphrase=x": "https://[2001:db8::7] https://[2001:db8::7]:8889",
	} {
		if got := bases(raw); got != want {
			t.Fatalf("%q: %q, want %q", raw, got, want)
		}
	}
	b := hsFullBody()
	b["viewer"] = map[string]interface{}{"url": "https://webrtc.example.org:9443/live"}
	if code, out := hsSave(t, s, "tok-a1", b); code != 200 {
		t.Fatalf("save: %d %s", code, out)
	}
	if got := bases("rtsp://media.example.org:8554/a"); got != "https://webrtc.example.org:9443/live" {
		t.Fatalf("with a viewer address: %q", got)
	}
}

// A body cam coming on or going off reaches the consoles that see the unit
// at once (their send loop is woken), not at the next periodic update; a
// console of another agency is never woken, nor is any for a unit whose
// position is withheld. A cam change inside the report spacing is taken,
// an unchanged report is not.
func TestBodycamFlagPushedToConsoles(t *testing.T) {
	s, sink, addrs := hsServer(t)
	mk := func(key, scope string) *DispatchConn {
		dc := &DispatchConn{scope: scope, refresh: make(chan struct{}, 1)}
		s.mu.Lock()
		s.dispatchConns[key] = dc
		s.mu.Unlock()
		return dc
	}
	own, other, all := mk("a1:desk", "a1"), mk("a2:desk", "a2"), mk(":root", "")
	woken := func(dc *DispatchConn) bool {
		select {
		case <-dc.refresh:
			return true
		default:
			return false
		}
	}
	expect := func(what string, wantOwn, wantAll bool) {
		t.Helper()
		if o, a, x := woken(own), woken(all), woken(other); o != wantOwn || a != wantAll || x {
			t.Fatalf("%s: own agency %v (want %v), every agency %v (want %v), other agency %v", what, o, wantOwn, a, wantAll, x)
		}
	}
	report := func(cam, url string, spaced bool) {
		r := hsReport(0)
		r.Cam, r.URL = cam, url
		if spaced {
			hsSendReport(s, sink, addrs["alice"], r)
		} else {
			deliver(s, sink, addrs["alice"], SerializeHandsetReport(r))
		}
	}
	const addr = "rtsp://media.example.org:8554/alice"
	report("off", "", true)
	expect("camera off from the start", false, false)
	// Within the report spacing (no reset): a change is taken.
	report("starting", addr, false)
	expect("starting (nothing to watch yet)", false, false)
	report("live", addr, false)
	expect("live", true, true)
	if got := s.GetClients("a1"); !hasBodycamFlag(got, "alice", "live") {
		t.Fatal("flag not in the list")
	}
	report("live", addr, false)
	expect("the same again", false, false)
	report("reconnecting", addr, false)
	expect("reconnecting", true, true)
	report("off", "", false)
	expect("off", true, true)
	// A unit of the other agency: only its consoles.
	r := hsReport(0)
	r.Cam, r.URL = "live", "rtsp://media.example.org:8554/carol"
	hsSendReport(s, sink, addrs["carol"], r)
	if o, a, x := woken(own), woken(all), woken(other); o || !a || !x {
		t.Fatalf("carol: own %v, all %v, other %v", o, a, x)
	}
	// The app cannot report the camera off when it is killed or signs out
	// (Log Out closes the link with the camera still on): the session
	// ending clears it at once. Log Out = LEAVE.
	report("live", addr, true)
	expect("live again", true, true)
	deliver(s, sink, addrs["alice"], []byte{PacketTypeLeave})
	expect("signed out", true, true)
	if hasBodycamFlag(s.GetClients("a1"), "alice", "") {
		t.Fatal("flag still listed after the sign-out")
	}
	// Killed: no heartbeat, removed by the sweep.
	mustLogin(t, s, sink, addrs["alice"], "alice", "a1", "alice-password-123")
	join(s, addrs["alice"], "alice", 0)
	report("live", addr, true)
	expect("live after signing in again", true, true)
	s.mu.Lock()
	c := s.clients[userKey("a1", "alice")]
	c.LastHeartbeat = time.Now().Add(-time.Hour)
	s.seen.Delete(c)
	s.mu.Unlock()
	s.checkHeartbeats()
	expect("timed out", true, true)
	// Sign-in ended by the server (session revoked) while the record stays.
	mustLogin(t, s, sink, addrs["alice"], "alice", "a1", "alice-password-123")
	join(s, addrs["alice"], "alice", 0)
	report("live", addr, true)
	expect("live once more", true, true)
	s.mu.Lock()
	s.forgetAddrAuthLocked(addrs["alice"].String())
	s.mu.Unlock()
	expect("sign-in forgotten", true, true)
	if hasBodycamFlag(s.GetClients("a1"), "alice", "") {
		t.Fatal("flag listed after the sign-in ended")
	}
	// Out of service: going out of service clears it at once; a camera
	// started while out of service wakes nobody.
	bob := addrs["bob"]
	r = hsReport(0)
	r.Cam, r.URL = "live", "rtsp://media.example.org:8554/bob"
	hsSendReport(s, sink, bob, r)
	expect("bob live", true, true)
	s.setUnitStatus("a1", "bob", unitStatusOutOfService, "", "")
	expect("bob out of service", true, true)
	r.Cam = "off"
	hsSendReport(s, sink, bob, r)
	r.Cam = "live"
	hsSendReport(s, sink, bob, r)
	expect("live while out of service", false, false)
	if hasBodycamFlag(s.GetClients(""), "bob", "") {
		t.Fatal("flag shown for a withheld unit")
	}
	// The change allowance inside the spacing is bounded.
	s.setUnitStatus("a1", "bob", 0, "", "")
	taken := 0
	for i := 0; i < 20; i++ {
		r.Cam = []string{"reconnecting", "live"}[i%2] // each one a change
		s.mu.RLock()
		before := s.clients[userKey("a1", "bob")].handsetCam
		s.mu.RUnlock()
		deliver(s, sink, bob, SerializeHandsetReport(r))
		s.mu.RLock()
		if after := s.clients[userKey("a1", "bob")].handsetCam; after != before {
			taken++
		}
		s.mu.RUnlock()
	}
	if taken != handsetChangesPer {
		t.Fatalf("%d quick changes taken", taken)
	}
}

func hasBodycamFlag(list []map[string]interface{}, user, cam string) bool {
	for _, c := range list {
		if c["username"] == user {
			v, ok := c["bodycam"]
			return ok && (cam == "" || v == cam)
		}
	}
	return false
}
