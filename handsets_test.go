// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	hsTestPass       = "stream-secret-7Q"
	hsTestPassphrase = "srt-passphrase-0123"
)

// hsReport is a report as a handset sends it.
func hsReport(profile uint32) *HandsetReport {
	return &HandsetReport{V: 1, Make: "Siyata", Model: "SD7", Android: 34, App: "4.4.44", VC: 139,
		Batt: 87, Net: "wifi", Sig: 3, Cam: "off", Profile: profile}
}

// hsAPI calls a handset dashboard handler as the session token.
func hsAPI(t *testing.T, s *Server, token, method, path string, h http.HandlerFunc, body interface{}) (int, []byte) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	req.AddCookie(&http.Cookie{Name: "session", Value: token})
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func hsProfiles(t *testing.T, s *Server, token, query string) []handsetProfileJSON {
	t.Helper()
	code, b := hsAPI(t, s, token, "GET", "/api/my-agency/handset-profile"+query, s.handleGetHandsetProfile, nil)
	if code != 200 {
		t.Fatalf("GET profile = %d %s", code, b)
	}
	var out []handsetProfileJSON
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func hsSave(t *testing.T, s *Server, token string, body map[string]interface{}) (int, []byte) {
	t.Helper()
	return hsAPI(t, s, token, "PUT", "/api/my-agency/handset-profile", s.handleUpdateHandsetProfile, body)
}

func hsFullBody() map[string]interface{} {
	return map[string]interface{}{
		"sd7": map[string]interface{}{
			"values": map[string]interface{}{"top_display": true, "key_button1_press": "body_cam", "sos_key": false},
			"locked": []string{"top_display", "channel_knob"},
		},
		"bodycam": map[string]interface{}{
			"enabled": true, "protocol": "srt", "host": "media.example.org", "path": "units/{callsign}",
			"user": "cam", "pass": hsTestPass, "passphrase": hsTestPassphrase, "quality": "medium",
			"keep_copy": true, "locked": true,
		},
	}
}

// hsServer: two agencies, one agency admin of a1, a super admin, and signed-in
// phones: a1 "alice" and "bob", a2 "carol".
func hsServer(t *testing.T) (*Server, *secSink, map[string]*net.UDPAddr) {
	t.Helper()
	s, sink := newSecTestServer(t)
	s.webSessions = map[string]*WebSession{}
	addTestSession(s, "tok-a1", "boss", "agency_admin", "a1")
	addTestSession(s, "tok-a2", "boss2", "agency_admin", "a2")
	addTestSession(s, "tok-root", "root", "super_admin", "")
	addrs := map[string]*net.UDPAddr{}
	port := 7600
	for _, w := range []struct{ agency, name string }{{"a1", "alice"}, {"a1", "bob"}, {"a2", "carol"}} {
		addUser(s, w.agency, w.name, w.name+"-password-123")
		a := &net.UDPAddr{IP: net.IPv4(10, 0, 6, byte(port-7600)), Port: port}
		port++
		mustLogin(t, s, sink, a, w.name, w.agency, w.name+"-password-123")
		join(s, a, w.name, 0)
		addrs[w.name] = a
	}
	sink.reset()
	return s, sink, addrs
}

// hsProfilePackets returns the 0x4A packets sent to addr (and clears).
func hsProfilePackets(t *testing.T, sink *secSink, addr *net.UDPAddr) [][]byte {
	t.Helper()
	var out [][]byte
	for _, p := range sink.take(addr) {
		if len(p) > 0 && p[0] == PacketTypeHandsetProfile {
			out = append(out, p)
		}
	}
	return out
}

// report sends a report from the phone at addr inside its secure session,
// past the rate limit.
func hsSendReport(s *Server, sink *secSink, addr *net.UDPAddr, r *HandsetReport) {
	s.mu.Lock()
	if c, _ := s.findClientByAddr(addr); c != nil {
		c.handsetAt = time.Time{}
	}
	s.mu.Unlock()
	deliver(s, sink, addr, SerializeHandsetReport(r))
}

// ---------------------------------------------------------------------------

func TestHandsetReportParse(t *testing.T) {
	typ, v, err := ParsePacket(SerializeHandsetReport(hsReport(12)))
	if err != nil || typ != PacketTypeHandsetReport {
		t.Fatalf("parse: %v %x", err, typ)
	}
	r := v.(*HandsetReport)
	if *r != *hsReport(12) {
		t.Fatalf("round trip: %+v", r)
	}
	// Clamping, unknown fields, cut strings.
	long := strings.Repeat("x", 40)
	raw := `{"v":1,"make":"` + long + `","batt":150,"sig":-3,"android":1e9,"profile":-5,"vc":1e12,"extra":{"a":1},"net":"wi\u0007fi"}`
	r, err = ParseHandsetReport([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len([]rune(r.Make)) != handsetStrMax || r.Batt != 100 || r.Sig != 0 || r.Android != 1000 || r.Profile != 0 ||
		r.VC != 2147483647 || strings.ContainsRune(r.Net, 7) {
		t.Fatalf("not clamped: %+v", r)
	}
	// Refused: too large, not JSON, no make, no v.
	big := `{"v":1,"make":"Siyata","pad":"` + strings.Repeat("p", handsetReportMax) + `"}`
	for _, bad := range []string{big, `not json`, `{"v":1}`, `{"make":"Siyata"}`, `[1,2]`, `{"v":1,"make":5}`} {
		if _, _, err := ParsePacket(append([]byte{PacketTypeHandsetReport}, bad...)); err == nil {
			t.Fatalf("accepted %.60q", bad)
		}
	}
	// Exactly the limit is fine.
	pad := handsetReportMax - len(`{"v":1,"make":"S","p":""}`)
	ok := `{"v":1,"make":"S","p":"` + strings.Repeat("p", pad) + `"}`
	if len(ok) != handsetReportMax {
		t.Fatalf("test pad wrong: %d", len(ok))
	}
	if _, err := ParseHandsetReport([]byte(ok)); err != nil {
		t.Fatalf("1024 bytes refused: %v", err)
	}
}

func TestHandsetProfilePacket(t *testing.T) {
	p, err := normalizeHandsetProfile(&HandsetProfile{
		SD7:     &HandsetSD7{Values: map[string]interface{}{"night_mode": true, "key_knob_tap": "flashlight"}, Locked: []string{"night_mode"}},
		Bodycam: &HandsetBodycam{Enabled: true, Protocol: "rtsp", Host: "media.example.org", User: "u", Pass: "p", Passphrase: hsTestPassphrase},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.Bodycam.Port != 8554 || p.Bodycam.Path != "{callsign}" || p.Bodycam.Quality != "low" {
		t.Fatalf("defaults: %+v", p.Bodycam)
	}
	pkt := buildHandsetProfile(7, handsetWireJSON(p))
	v, js, err := ParseHandsetProfile(pkt)
	if err != nil || v != 7 {
		t.Fatalf("parse: %v %d", err, v)
	}
	if len(pkt) != 7+len(js) {
		t.Fatalf("length field: %d vs %d", len(pkt), len(js))
	}
	var wire map[string]interface{}
	if err := json.Unmarshal(js, &wire); err != nil {
		t.Fatal(err)
	}
	if wire["v"].(float64) != 1 {
		t.Fatalf("v: %v", wire["v"])
	}
	sd7 := wire["sd7"].(map[string]interface{})
	if sd7["values"].(map[string]interface{})["key_knob_tap"] != "flashlight" || len(sd7["locked"].([]interface{})) != 1 {
		t.Fatalf("sd7: %v", sd7)
	}
	bc := wire["bodycam"].(map[string]interface{})
	if bc["host"] != "media.example.org" || bc["port"].(float64) != 8554 || bc["pass"] != "p" || bc["passphrase"] != "" {
		t.Fatalf("bodycam (passphrase only for SRT): %v", bc)
	}
	// Body cam not managed: not on the wire at all.
	p.Bodycam = &HandsetBodycam{Enabled: false, Host: "media.example.org", Pass: "p"}
	if strings.Contains(string(handsetWireJSON(p)), "bodycam") {
		t.Fatal("a disabled body cam went on the wire")
	}
	// No profile: version 0, length 0.
	clr := buildHandsetProfile(0, []byte(`{"v":1}`))
	if len(clr) != 7 || clr[0] != PacketTypeHandsetProfile {
		t.Fatalf("clear packet: % x", clr)
	}
	if v, js, err := ParseHandsetProfile(clr); err != nil || v != 0 || len(js) != 0 {
		t.Fatalf("clear parse: %v %d %d", err, v, len(js))
	}
	if _, _, err := ParseHandsetProfile([]byte{PacketTypeHandsetProfile, 0, 0, 0, 1, 0, 9, '{'}); err == nil {
		t.Fatal("a short packet parsed")
	}
}

func TestHandsetProfileValidation(t *testing.T) {
	s, _, _ := hsServer(t)
	bad := []map[string]interface{}{
		{"sd7": map[string]interface{}{"values": map[string]interface{}{"key_front_press": "handset_sos"}}},
		{"sd7": map[string]interface{}{"values": map[string]interface{}{"key_front_press": "launch_rocket"}}},
		{"sd7": map[string]interface{}{"values": map[string]interface{}{"wifi": true}}},
		{"sd7": map[string]interface{}{"values": map[string]interface{}{"top_display": "yes"}}},
		{"sd7": map[string]interface{}{"values": map[string]interface{}{"key_front_hold": true}}},
		{"sd7": map[string]interface{}{"locked": []string{"bogus"}}},
		{"bodycam": map[string]interface{}{"enabled": true, "protocol": "http", "host": "media.example.org"}},
		{"bodycam": map[string]interface{}{"enabled": true, "host": "media.example.org", "port": 70000}},
		{"bodycam": map[string]interface{}{"enabled": true, "host": "media.example.org", "port": -1}},
		{"bodycam": map[string]interface{}{"enabled": true, "host": "rtsp://media.example.org"}},
		{"bodycam": map[string]interface{}{"enabled": true, "host": "media.example.org:8554"}},
		{"bodycam": map[string]interface{}{"enabled": true, "host": "<b>x</b>"}},
		{"bodycam": map[string]interface{}{"enabled": true}}, // no host
		{"bodycam": map[string]interface{}{"enabled": true, "host": "media.example.org", "path": "a/../b"}},
		{"bodycam": map[string]interface{}{"enabled": true, "host": "media.example.org", "path": "a b"}},
		{"bodycam": map[string]interface{}{"enabled": true, "host": "media.example.org", "path": "{user}"}},
		{"bodycam": map[string]interface{}{"enabled": true, "host": "media.example.org", "path": strings.Repeat("p", handsetPathMax+1)}},
		{"bodycam": map[string]interface{}{"enabled": true, "host": "media.example.org", "user": "a@b"}},
		{"bodycam": map[string]interface{}{"enabled": true, "host": "media.example.org", "pass": "has space"}},
		{"bodycam": map[string]interface{}{"enabled": true, "host": "media.example.org", "passphrase": "short"}},
		{"bodycam": map[string]interface{}{"enabled": true, "host": "media.example.org", "quality": "ultra"}},
	}
	for _, b := range bad {
		if code, out := hsSave(t, s, "tok-a1", b); code != http.StatusBadRequest {
			t.Fatalf("accepted %v: %d %s", b, code, out)
		}
	}
	if s.agencies["a1"].HandsetProfile != nil || s.agencies["a1"].HandsetProfileVersion != 0 {
		t.Fatal("a refused save changed the agency")
	}
	// Too large for one datagram: refused, naming what to shorten.
	all := map[string]interface{}{}
	var locked []string
	for id, kind := range handsetSettings {
		if kind == handsetBool {
			all[id] = true
		} else {
			all[id] = "previous_channel"
		}
		locked = append(locked, id)
	}
	big := map[string]interface{}{
		"sd7": map[string]interface{}{"values": all, "locked": locked},
		"bodycam": map[string]interface{}{"enabled": true, "protocol": "srt",
			"host": strings.Repeat("h", 60) + "." + strings.Repeat("e", 60) + ".example.org", "path": strings.Repeat("p", handsetPathMax),
			"user": strings.Repeat("u", handsetUserMax), "pass": strings.Repeat("w", handsetPassMax), "passphrase": strings.Repeat("s", handsetPassphraseMax)},
	}
	code, out := hsSave(t, s, "tok-a1", big)
	if code != http.StatusBadRequest || !strings.Contains(string(out), "at most 1100") || !strings.Contains(string(out), "stream path") {
		t.Fatalf("too large: %d %s", code, out)
	}
	// The full table is fine without the long body cam strings.
	delete(big, "bodycam")
	if code, out := hsSave(t, s, "tok-a1", big); code != 200 {
		t.Fatalf("every setting: %d %s", code, out)
	}
	// An IPv6 address and an IPv4 address are host names too.
	for _, h := range []string{"2001:db8::10", "[2001:db8::10]", "192.0.2.10"} {
		if code, out := hsSave(t, s, "tok-a1", map[string]interface{}{"bodycam": map[string]interface{}{"enabled": true, "host": h}}); code != 200 {
			t.Fatalf("host %s: %d %s", h, code, out)
		}
	}
}

// An agency admin reads and writes only its own agency's profile and device
// list; a super admin any agency's.
func TestHandsetProfileRoles(t *testing.T) {
	s, sink, addrs := hsServer(t)
	hsSendReport(s, sink, addrs["carol"], hsReport(0)) // a2's handset

	got := hsProfiles(t, s, "tok-a1", "?agency=a2")
	if len(got) != 1 || got[0].AgencyID != "a1" {
		t.Fatalf("agency admin read %+v", got)
	}
	body := hsFullBody()
	body["agency_id"] = "a2"
	if code, out := hsSave(t, s, "tok-a1", body); code != 200 {
		t.Fatalf("save: %d %s", code, out)
	}
	if s.agencies["a2"].HandsetProfile != nil || s.agencies["a1"].HandsetProfile == nil {
		t.Fatal("agency admin's agency_id was obeyed")
	}
	code, _ := hsAPI(t, s, "tok-a1", "POST", "/api/my-agency/handset-profile/clear", s.handleClearHandsetProfile, map[string]string{"agency_id": "a2"})
	if code != 200 || s.agencies["a1"].HandsetProfile != nil {
		t.Fatalf("clear of own agency: %d", code)
	}
	code, b := hsAPI(t, s, "tok-a1", "GET", "/api/my-agency/handsets?agency=a2", s.handleGetHandsets, nil)
	if code != 200 || strings.Contains(string(b), "carol") || strings.Contains(string(b), `"a2"`) {
		t.Fatalf("agency admin saw another agency's handsets: %s", b)
	}
	// Super admin: every agency, or one.
	if got := hsProfiles(t, s, "tok-root", ""); len(got) != 2 {
		t.Fatalf("super admin sees %d agencies", len(got))
	}
	if got := hsProfiles(t, s, "tok-root", "?agency=a2"); len(got) != 1 || got[0].AgencyID != "a2" {
		t.Fatalf("super admin ?agency: %+v", got)
	}
	body["agency_id"] = "a2"
	if code, out := hsSave(t, s, "tok-root", body); code != 200 || s.agencies["a2"].HandsetProfile == nil {
		t.Fatalf("super admin save a2: %d %s", code, out)
	}
	body["agency_id"] = "nope"
	if code, _ := hsSave(t, s, "tok-root", body); code != http.StatusNotFound {
		t.Fatalf("unknown agency: %d", code)
	}
	// The route policy: admins only, dispatch refused.
	for _, r := range []string{"GET /api/my-agency/handset-profile", "PUT /api/my-agency/handset-profile",
		"POST /api/my-agency/handset-profile/clear", "GET /api/my-agency/handsets"} {
		if apiRolePolicy[r] != allowAdmins {
			t.Fatalf("%s policy = %d", r, apiRolePolicy[r])
		}
	}
}

// The password and passphrase are write-only: never in a read or a save's
// answer; omitted keeps, "" clears.
func TestHandsetSecretsWriteOnly(t *testing.T) {
	s, _, _ := hsServer(t)
	code, out := hsSave(t, s, "tok-a1", hsFullBody())
	if code != 200 {
		t.Fatalf("save: %d %s", code, out)
	}
	_, read := hsAPI(t, s, "tok-a1", "GET", "/api/my-agency/handset-profile", s.handleGetHandsetProfile, nil)
	for _, b := range [][]byte{out, read} {
		if bytes.Contains(b, []byte(hsTestPass)) || bytes.Contains(b, []byte(hsTestPassphrase)) {
			t.Fatalf("secret returned: %s", b)
		}
	}
	got := hsProfiles(t, s, "tok-a1", "")[0]
	if got.Bodycam == nil || !got.Bodycam.PassSet || !got.Bodycam.PassphraseSet || got.Bodycam.Host != "media.example.org" {
		t.Fatalf("read: %+v", got.Bodycam)
	}
	// Omitted: kept.
	body := hsFullBody()
	bc := body["bodycam"].(map[string]interface{})
	delete(bc, "pass")
	delete(bc, "passphrase")
	bc["host"] = "media2.example.org"
	if code, out := hsSave(t, s, "tok-a1", body); code != 200 {
		t.Fatalf("save: %d %s", code, out)
	}
	if b := s.agencies["a1"].HandsetProfile.Bodycam; b.Pass != hsTestPass || b.Passphrase != hsTestPassphrase || b.Host != "media2.example.org" {
		t.Fatalf("omitted secrets not kept: host %s", b.Host)
	}
	// Empty: cleared.
	bc["pass"] = ""
	if code, out := hsSave(t, s, "tok-a1", body); code != 200 {
		t.Fatalf("save: %d %s", code, out)
	}
	if b := s.agencies["a1"].HandsetProfile.Bodycam; b.Pass != "" || b.Passphrase != hsTestPassphrase {
		t.Fatal("empty password did not clear it (or cleared the passphrase)")
	}
	if got := hsProfiles(t, s, "tok-a1", "")[0]; got.Bodycam.PassSet || !got.Bodycam.PassphraseSet {
		t.Fatalf("read after clear: %+v", got.Bodycam)
	}
}

// The counter rises on every save and clear; a clear is version 0 to phones.
func TestHandsetVersionCounter(t *testing.T) {
	s, _, _ := hsServer(t)
	clear := func() handsetProfileJSON {
		code, b := hsAPI(t, s, "tok-a1", "POST", "/api/my-agency/handset-profile/clear", s.handleClearHandsetProfile, map[string]string{})
		if code != 200 {
			t.Fatalf("clear: %d %s", code, b)
		}
		var out handsetProfileJSON
		json.Unmarshal(b, &out)
		return out
	}
	save := func() handsetProfileJSON {
		code, b := hsSave(t, s, "tok-a1", hsFullBody())
		if code != 200 {
			t.Fatalf("save: %d %s", code, b)
		}
		var out handsetProfileJSON
		json.Unmarshal(b, &out)
		return out
	}
	if v := save(); v.Version != 1 || !v.HasProfile {
		t.Fatalf("first save: %+v", v)
	}
	if v := clear(); v.Version != 0 || v.HasProfile || s.agencies["a1"].HandsetProfileVersion != 2 {
		t.Fatalf("clear: %+v counter %d", v, s.agencies["a1"].HandsetProfileVersion)
	}
	if v := save(); v.Version != 3 {
		t.Fatalf("save after clear: %+v", v)
	}
	if nextHandsetVersion(^uint32(0)) != 1 {
		t.Fatal("counter wrapped to 0")
	}
}

// A report with another version gets the profile; an equal one does not.
// Every packet goes sealed inside the phone's session.
func TestHandsetReportAnsweredWithProfile(t *testing.T) {
	s, sink, addrs := hsServer(t)
	alice := addrs["alice"]
	// No profile, handset has none: nothing to send.
	hsSendReport(s, sink, alice, hsReport(0))
	if n := len(hsProfilePackets(t, sink, alice)); n != 0 {
		t.Fatalf("%d profile packets with nothing to send", n)
	}
	if code, out := hsSave(t, s, "tok-a1", hsFullBody()); code != 200 {
		t.Fatalf("save: %d %s", code, out)
	}
	sink.reset()
	hsSendReport(s, sink, alice, hsReport(0))
	raw := sink.takeRaw(alice)
	if len(raw) != 1 || raw[0][0] != PacketTypeSecData {
		t.Fatalf("profile not sent sealed: %d packets", len(raw))
	}
	if bytes.Contains(raw[0], []byte(hsTestPass)) {
		t.Fatal("password visible on the wire")
	}
	hsSendReport(s, sink, alice, hsReport(5))
	pk := hsProfilePackets(t, sink, alice)
	if len(pk) != 1 {
		t.Fatalf("%d profile packets for a different version", len(pk))
	}
	v, js, _ := ParseHandsetProfile(pk[0])
	if v != 1 || !bytes.Contains(js, []byte(hsTestPass)) || !bytes.Contains(js, []byte(`"units/{callsign}"`)) {
		t.Fatalf("profile v%d %s", v, js)
	}
	hsSendReport(s, sink, alice, hsReport(1))
	if n := len(hsProfilePackets(t, sink, alice)); n != 0 {
		t.Fatalf("%d profile packets for the same version", n)
	}
	// After a clear, a handset still on the old version gets version 0.
	hsAPI(t, s, "tok-a1", "POST", "/api/my-agency/handset-profile/clear", s.handleClearHandsetProfile, map[string]string{})
	sink.reset()
	hsSendReport(s, sink, alice, hsReport(1))
	pk = hsProfilePackets(t, sink, alice)
	if len(pk) != 1 || len(pk[0]) != 7 {
		t.Fatalf("clear answer: %v", pk)
	}
}

// Save and clear go at once to the agency's sessions that have reported,
// and to no other.
func TestHandsetPushOnlyToReporters(t *testing.T) {
	s, sink, addrs := hsServer(t)
	hsSendReport(s, sink, addrs["alice"], hsReport(0))
	hsSendReport(s, sink, addrs["carol"], hsReport(0))
	sink.reset()
	if code, out := hsSave(t, s, "tok-a1", hsFullBody()); code != 200 {
		t.Fatalf("save: %d %s", code, out)
	}
	if n := len(hsProfilePackets(t, sink, addrs["alice"])); n != 1 {
		t.Fatalf("reporter got %d", n)
	}
	if n := len(hsProfilePackets(t, sink, addrs["bob"])); n != 0 {
		t.Fatal("a session that never reported got the profile")
	}
	if n := len(hsProfilePackets(t, sink, addrs["carol"])); n != 0 {
		t.Fatal("another agency's handset got the profile")
	}
	hsAPI(t, s, "tok-a1", "POST", "/api/my-agency/handset-profile/clear", s.handleClearHandsetProfile, map[string]string{})
	pk := hsProfilePackets(t, sink, addrs["alice"])
	if len(pk) != 1 || len(pk[0]) != 7 {
		t.Fatalf("clear push: %v", pk)
	}
	// A new sign-in starts without a report: no push until it reports.
	mustLogin(t, s, sink, addrs["alice"], "alice", "a1", "alice-password-123")
	join(s, addrs["alice"], "alice", 0)
	sink.reset()
	hsSave(t, s, "tok-a1", hsFullBody())
	if n := len(hsProfilePackets(t, sink, addrs["alice"])); n != 0 {
		t.Fatal("a new sign-in got the profile before reporting")
	}
}

// Reports closer together than 10 s from one session are dropped; a report
// outside a secure session is never taken.
func TestHandsetReportRateLimitAndPlaintext(t *testing.T) {
	s, sink, addrs := hsServer(t)
	alice := addrs["alice"]
	hsSave(t, s, "tok-a1", hsFullBody())
	sink.reset()
	deliver(s, sink, alice, SerializeHandsetReport(hsReport(0)))
	r2 := hsReport(0)
	r2.Batt = 10
	deliver(s, sink, alice, SerializeHandsetReport(r2))
	if n := len(hsProfilePackets(t, sink, alice)); n != 1 {
		t.Fatalf("%d answers to two quick reports", n)
	}
	if l := s.handsets.list("a1", time.Now()); len(l) != 1 || l[0].Report.Batt != 87 {
		t.Fatalf("the quick second report was stored: %+v", l)
	}
	// Plaintext from a signed-in address (and from a stranger): dropped.
	s.handlePacket(SerializeHandsetReport(hsReport(0)), addrs["bob"])
	s.handlePacket(SerializeHandsetReport(hsReport(0)), &net.UDPAddr{IP: net.IPv4(10, 9, 9, 9), Port: 9})
	if l := s.handsets.list("a1", time.Now()); len(l) != 1 {
		t.Fatalf("a plaintext report was stored: %d entries", len(l))
	}
	if n := len(hsProfilePackets(t, sink, addrs["bob"])); n != 0 {
		t.Fatal("a plaintext report was answered")
	}
}

// The device list: last report per login, online state, the bounds.
func TestHandsetDeviceList(t *testing.T) {
	s, sink, addrs := hsServer(t)
	hsSendReport(s, sink, addrs["alice"], hsReport(0))
	hsSendReport(s, sink, addrs["bob"], hsReport(0))
	s.removeClientForTest(t, addrs["bob"], "bob")
	code, b := hsAPI(t, s, "tok-a1", "GET", "/api/my-agency/handsets", s.handleGetHandsets, nil)
	if code != 200 {
		t.Fatalf("GET = %d", code)
	}
	var out []agencyHandsetsJSON
	json.Unmarshal(b, &out)
	if len(out) != 1 || len(out[0].Handsets) != 2 {
		t.Fatalf("list: %s", b)
	}
	hs := out[0].Handsets
	if hs[0].Login != "alice" || !hs[0].Online || hs[0].Model != "SD7" || hs[0].Batt != 87 {
		t.Fatalf("alice: %+v", hs[0])
	}
	if hs[1].Login != "bob" || hs[1].Online {
		t.Fatalf("bob: %+v", hs[1])
	}
	// Cap per agency: the oldest goes; past 30 days: gone.
	var h handsetStore
	now := time.Now()
	for i := 0; i < handsetMaxPerAgency+5; i++ {
		h.put("x", &handsetEntry{Login: "u" + string(rune('a'+i%26)) + strings.Repeat("z", i/26), At: now.Add(time.Duration(i) * time.Second)})
	}
	if n := len(h.list("x", now)); n != handsetMaxPerAgency {
		t.Fatalf("%d entries kept", n)
	}
	h.put("y", &handsetEntry{Login: "old", At: now.Add(-handsetMaxAge - time.Hour)})
	if n := len(h.list("y", now)); n != 0 {
		t.Fatal("an entry older than 30 days was kept")
	}
}

// removeClientForTest takes a phone's client record and sign-in away.
func (s *Server) removeClientForTest(t *testing.T, addr *net.UDPAddr, callsign string) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.authenticatedAddrs, addr.String())
	if c := s.clients[userKey("a1", callsign)]; c != nil {
		c.HandsetReported = false
	}
}

// The profile survives a restart and goes with the agency in an export.
func TestHandsetProfileStoredAndExported(t *testing.T) {
	s, _, _ := hsServer(t)
	if code, out := hsSave(t, s, "tok-a1", hsFullBody()); code != 200 {
		t.Fatalf("save: %d %s", code, out)
	}
	// Restart.
	s2, _ := newSecTestServer(t)
	s2.config.AgenciesFile = s.config.AgenciesFile
	s2.agencies = map[string]*Agency{}
	s2.loadAgencies()
	a := s2.agencies["a1"]
	if a == nil || a.HandsetProfile == nil || a.HandsetProfileVersion != 1 || a.HandsetProfile.Bodycam.Pass != hsTestPass {
		t.Fatalf("not restored: %+v", a)
	}
	// Export and import into another server.
	p, err := s.buildExport("a1", false, "root")
	if err != nil {
		t.Fatal(err)
	}
	f, err := sealExport(p, migPass)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(f, []byte(hsTestPass)) {
		t.Fatal("password readable in the export file")
	}
	dst, _ := newSecTestServer(t)
	dst.config.AgenciesFile = filepath.Join(t.TempDir(), "agencies.json")
	delete(dst.agencies, "a1")
	pp, _, err := openExport(f, migPass)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := dst.applyImport(pp, allOn, "", "admin"); err != nil {
		t.Fatal(err)
	}
	b := dst.agencies["a1"]
	if b == nil || b.HandsetProfile == nil || b.HandsetProfileVersion != 1 ||
		b.HandsetProfile.Bodycam.Passphrase != hsTestPassphrase || b.HandsetProfile.SD7.Values["key_button1_press"] != "body_cam" {
		t.Fatalf("not imported: %+v", b)
	}
	// An invalid profile in a file is refused.
	bad := *a
	bad.HandsetProfile = &HandsetProfile{SD7: &HandsetSD7{Values: map[string]interface{}{"key_front_press": "handset_sos"}}}
	if _, err := checkImportAgency(&bad); err == nil {
		t.Fatal("an invalid handset profile was imported")
	}
}

// The profile example in docs/HANDSETS.md is exactly what the server sends
// for that profile, so the document and the code cannot drift apart.
func TestHandsetDocExample(t *testing.T) {
	doc, err := os.ReadFile("docs/HANDSETS.md")
	if err != nil {
		t.Fatal(err)
	}
	s := string(doc)
	i := strings.Index(s, "### HANDSET_PROFILE")
	j := strings.Index(s[i:], "```json\n")
	k := strings.Index(s[i+j+8:], "```")
	if i < 0 || j < 0 || k < 0 {
		t.Fatal("example not found")
	}
	example := []byte(s[i+j+8 : i+j+8+k])
	var p HandsetProfile
	if err := json.Unmarshal(example, &p); err != nil {
		t.Fatal(err)
	}
	np, err := normalizeHandsetProfile(&p)
	if err != nil {
		t.Fatalf("the example is not a valid profile: %v", err)
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, example); err != nil {
		t.Fatal(err)
	}
	if got := string(handsetWireJSON(np)); got != compact.String() {
		t.Fatalf("doc example differs from the wire:\n doc  %s\n wire %s", compact.String(), got)
	}
}

// The body cam watermark, audio and start-on-emergency settings (spec additions):
// absent = the handset decides, true/false = set; part of the handset
// packet, so a change raises the version and is pushed; kept across a
// restart and an export/import.
func TestHandsetWatermark(t *testing.T) {
	testHandsetBodycamFlag(t, "watermark", func(b *HandsetBodycam) *bool { return b.Watermark },
		func(b *HandsetBodycam, v *bool) { b.Watermark = v })
}

func TestHandsetAudio(t *testing.T) {
	testHandsetBodycamFlag(t, "audio", func(b *HandsetBodycam) *bool { return b.Audio },
		func(b *HandsetBodycam, v *bool) { b.Audio = v })
}

func TestHandsetOnEmergency(t *testing.T) {
	testHandsetBodycamFlag(t, "on_emergency", func(b *HandsetBodycam) *bool { return b.OnEmergency },
		func(b *HandsetBodycam, v *bool) { b.OnEmergency = v })
}

func testHandsetBodycamFlag(t *testing.T, name string, get func(*HandsetBodycam) *bool, set func(*HandsetBodycam, *bool)) {
	s, sink, addrs := hsServer(t)
	hsSendReport(s, sink, addrs["alice"], hsReport(0))
	sink.reset()
	wire := func() map[string]interface{} {
		t.Helper()
		pk := hsProfilePackets(t, sink, addrs["alice"])
		if len(pk) != 1 {
			t.Fatalf("%d packets", len(pk))
		}
		_, js, err := ParseHandsetProfile(pk[0])
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			Bodycam map[string]interface{} `json:"bodycam"`
		}
		if err := json.Unmarshal(js, &m); err != nil {
			t.Fatal(err)
		}
		return m.Bodycam
	}
	read := func() interface{} {
		t.Helper()
		_, b := hsAPI(t, s, "tok-a1", "GET", "/api/my-agency/handset-profile", s.handleGetHandsetProfile, nil)
		var out []map[string]map[string]interface{}
		json.Unmarshal(b, &out)
		v, ok := out[0]["bodycam"][name]
		if !ok {
			t.Fatalf(name+" missing from the read: %s", b)
		}
		return v
	}
	// Absent: not in the packet, null in the read.
	if code, out := hsSave(t, s, "tok-a1", hsFullBody()); code != 200 {
		t.Fatalf("save: %d %s", code, out)
	}
	if _, ok := wire()[name]; ok {
		t.Fatal(name + ": absent setting sent")
	}
	if read() != nil {
		t.Fatal(name + ": absent setting read back as set")
	}
	version := s.agencies["a1"].HandsetProfileVersion
	for i, v := range []bool{true, false} {
		b := hsFullBody()
		b["bodycam"].(map[string]interface{})[name] = v
		if code, out := hsSave(t, s, "tok-a1", b); code != 200 {
			t.Fatalf("save %v: %d %s", v, code, out)
		}
		if got, ok := wire()[name]; !ok || got != v {
			t.Fatalf(name+": packet setting %v: %v", v, got)
		}
		if read() != v {
			t.Fatalf(name+": read setting %v", v)
		}
		if s.agencies["a1"].HandsetProfileVersion != version+uint32(i)+1 {
			t.Fatalf("version did not rise for %v", v)
		}
	}
	// The same again: no new version, nothing sent.
	b := hsFullBody()
	b["bodycam"].(map[string]interface{})[name] = false
	hsSave(t, s, "tok-a1", b)
	if s.agencies["a1"].HandsetProfileVersion != version+2 || len(hsProfilePackets(t, sink, addrs["alice"])) != 0 {
		t.Fatal(name + ": an unchanged setting raised the version")
	}
	// Back to "handset decides": a change.
	hsSave(t, s, "tok-a1", hsFullBody())
	if s.agencies["a1"].HandsetProfileVersion != version+3 {
		t.Fatal(name + ": removing the setting setting is a change")
	}
	if _, ok := wire()[name]; ok {
		t.Fatal(name + ": setting still sent")
	}
	// Body cam not managed: no bodycam object, so no watermark.
	off := hsFullBody()
	off["bodycam"].(map[string]interface{})["enabled"] = false
	off["bodycam"].(map[string]interface{})[name] = true
	hsSave(t, s, "tok-a1", off)
	if bc := wire(); bc != nil {
		t.Fatalf("body cam off still sent: %v", bc)
	}
	// Wrong types refused.
	for _, v := range []interface{}{"yes", 1, "true", []bool{true}} {
		b := hsFullBody()
		b["bodycam"].(map[string]interface{})[name] = v
		if code, _ := hsSave(t, s, "tok-a1", b); code != http.StatusBadRequest {
			t.Fatalf(name+": accepted setting %v", v)
		}
	}
	// It counts against the packet limit like every other handset field.
	np, err := normalizeHandsetProfile(s.agencies["a1"].HandsetProfile)
	if err != nil {
		t.Fatal(err)
	}
	no := false
	without, withFlag := *np, *np
	bc0 := *np.Bodycam
	bc0.Enabled = true
	set(&bc0, nil)
	bc := bc0
	set(&bc, &no)
	without.Bodycam, withFlag.Bodycam = &bc0, &bc
	if len(handsetWireJSON(&withFlag)) != len(handsetWireJSON(&without))+len(`"`+name+`":false,`) {
		t.Fatal(name + ": setting not counted in the packet size")
	}
	// Kept across a restart and an export/import.
	b = hsFullBody()
	b["bodycam"].(map[string]interface{})[name] = false
	hsSave(t, s, "tok-a1", b)
	s2, _ := newSecTestServer(t)
	s2.config.AgenciesFile = s.config.AgenciesFile
	s2.agencies = map[string]*Agency{}
	s2.loadAgencies()
	if w := get(s2.agencies["a1"].HandsetProfile.Bodycam); w == nil || *w {
		t.Fatalf("restart: %v", w)
	}
	p, err := s.buildExport("a1", false, "root")
	if err != nil {
		t.Fatal(err)
	}
	f, err := sealExport(p, migPass)
	if err != nil {
		t.Fatal(err)
	}
	dst, _ := newSecTestServer(t)
	dst.config.AgenciesFile = filepath.Join(t.TempDir(), "agencies.json")
	delete(dst.agencies, "a1")
	pp, _, err := openExport(f, migPass)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := dst.applyImport(pp, allOn, "", "admin"); err != nil {
		t.Fatal(err)
	}
	if w := get(dst.agencies["a1"].HandsetProfile.Bodycam); w == nil || *w {
		t.Fatalf("import: %v", w)
	}
}

// The lists of contacts and dual can be opened by the buttons (dual by a press
// only), not by the knob tap that picks in them, and they are sent to the handset like any action.
func TestHandsetListActions(t *testing.T) {
	for _, action := range []string{"contacts", "dual"} {
		t.Run(action, func(t *testing.T) { hsListAction(t, action) })
	}
}

func hsListAction(t *testing.T, action string) {
	s, sink, addrs := hsServer(t)
	save := func(key string) int {
		code, _ := hsSave(t, s, "tok-a1", map[string]interface{}{"sd7": map[string]interface{}{
			"values": map[string]interface{}{key: action}, "locked": []string{}}})
		return code
	}
	for id, kind := range handsetSettings {
		want := 400
		if kind == handsetAction && id != "key_knob_tap" && (action != "dual" || strings.HasSuffix(id, "_press")) {
			want = 200
		}
		if code := save(id); code != want {
			t.Errorf("%s on %s: %d, want %d", action, id, code, want)
		}
	}
	hsProfilePackets(t, sink, addrs["alice"])
	save("key_front_press")
	hsSendReport(s, sink, addrs["alice"], hsReport(0))
	got := hsProfilePackets(t, sink, addrs["alice"])
	if len(got) == 0 || !bytes.Contains(got[len(got)-1], []byte(`"key_front_press":"`+action+`"`)) {
		t.Fatalf("the handset was not sent the action: %q", got)
	}
}

// dual on a hold, stored by an earlier build, is none after a load and an
// import; the rest of the profile and its version stay.
func TestHandsetDualHoldStored(t *testing.T) {
	s, _, _ := hsServer(t)
	s.config.AgenciesFile = filepath.Join(t.TempDir(), "agencies.json")
	s.agencies["a1"].HandsetProfile = &HandsetProfile{SD7: &HandsetSD7{Locked: []string{"key_front_hold"}, Values: map[string]interface{}{
		"key_front_press": "dual", "key_front_hold": "dual", "key_button1_hold": "contacts", "night_mode": true}}}
	s.agencies["a1"].HandsetProfileVersion = 7
	if err := s.saveAgencies(); err != nil {
		t.Fatal(err)
	}
	check := func(what string, a *Agency) {
		t.Helper()
		v := a.HandsetProfile.SD7.Values
		if v["key_front_hold"] != "none" || v["key_front_press"] != "dual" || v["key_button1_hold"] != "contacts" || v["night_mode"] != true ||
			len(a.HandsetProfile.SD7.Locked) != 1 || a.HandsetProfileVersion != 7 {
			t.Errorf("%s: %v, version %d", what, a.HandsetProfile.SD7, a.HandsetProfileVersion)
		}
		if _, err := normalizeHandsetProfile(a.HandsetProfile); err != nil {
			t.Errorf("%s: cannot be saved again: %v", what, err)
		}
	}
	p, err := s.buildExport("a1", false, "root")
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := newSecTestServer(t)
	s2.config.AgenciesFile = s.config.AgenciesFile
	s2.loadAgencies()
	check("load", s2.agencies["a1"])

	f, err := sealExport(p, migPass)
	if err != nil {
		t.Fatal(err)
	}
	dst, _ := newSecTestServer(t)
	dst.config.AgenciesFile = filepath.Join(t.TempDir(), "agencies.json")
	delete(dst.agencies, "a1")
	pp, _, err := openExport(f, migPass)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := dst.applyImport(pp, allOn, "", "admin"); err != nil {
		t.Fatal(err)
	}
	check("import", dst.agencies["a1"])
}
