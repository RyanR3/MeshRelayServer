// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Paths, ports, binds, TLS files and proxy trust cannot be changed through
// the API (web_dir could make the server serve any file on the machine);
// the editable settings apply at once and are saved to the -config file.
func TestConfigAPIAllowList(t *testing.T) {
	s := newWebTestServer(t)
	s.configFile = filepath.Join(t.TempDir(), "server-config.json")
	s.config.MaxClients = 1000
	h := s.webHandler()
	before := *s.config
	for _, body := range []string{
		`{"web_dir":"/"}`,
		`{"users_file":"/tmp/x.json"}`,
		`{"tls_cert_file":"/etc/ssl/x.pem"}`,
		`{"trust_proxy":true,"trusted_proxies":["0.0.0.0/0"]}`,
		`{"web_bind":"0.0.0.0","ptt_port":5001}`,
		`{"recording_dir":"/"}`,
		`{"sip_gateway":{"enabled":true}}`,
		`{"debug_pprof":true}`,
		`{"max_clients":50,"web_dir":"/"}`, // one refused key: nothing changes
		`{"max_clients":-1}`,
		`{"max_clients":"many"}`,
	} {
		rec := doReq(h, "POST", "/api/config", "super", body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", body, rec.Code)
		}
	}
	if s.config.WebDir != before.WebDir || s.config.UsersFile != before.UsersFile || s.config.TrustProxy ||
		s.config.MaxClients != 1000 || s.config.DebugPprof || s.config.SipGateway != nil {
		t.Fatalf("a refused request changed the config: %+v", s.config)
	}

	// What GET returned can be sent back unchanged.
	got := doReq(h, "GET", "/api/config", "super", "").Body.String()
	if rec := doReq(h, "POST", "/api/config", "super", got); rec.Code != http.StatusOK {
		t.Fatalf("round trip of GET /api/config: %d %s", rec.Code, rec.Body.String())
	}

	if rec := doReq(h, "POST", "/api/config", "super", `{"max_clients":250}`); rec.Code != http.StatusOK {
		t.Fatalf("max_clients: %d %s", rec.Code, rec.Body.String())
	}
	if s.config.MaxClients != 250 {
		t.Fatalf("max_clients = %d, not applied", s.config.MaxClients)
	}
	data, err := os.ReadFile(s.configFile)
	if err != nil {
		t.Fatalf("not saved to the -config file: %v", err)
	}
	var saved Config
	json.Unmarshal(data, &saved)
	if saved.MaxClients != 250 {
		t.Fatalf("saved max_clients = %d", saved.MaxClients)
	}
	if rec := doReq(h, "POST", "/api/config", "super", `{"max_clients":""}`); rec.Code != http.StatusOK || s.config.MaxClients != 0 {
		t.Fatalf("blank max_clients: %d, now %d", rec.Code, s.config.MaxClients)
	}
}

// The server-wide stats carry units online and the limit, for a super
// admin's session only.
func TestStatsCarryCapacityForServerScope(t *testing.T) {
	s := newWebTestServer(t)
	s.config.MaxClients = 40
	if st := s.GetStats(""); st["max_clients"] != 40 || st["units_online"] != 0 {
		t.Fatalf("server stats: %v", st)
	}
	if st := s.GetStats("fire"); st["max_clients"] != nil {
		t.Fatalf("agency stats show the server limit: %v", st)
	}
}

// At the limit a phone is told to contact the administrator; the log gets
// one line when usage crosses 80% and one per 10-minute window of refusals.
func TestMaxClientsRefusalAndLogLines(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	s, sink := newSecTestServer(t)
	s.config.MaxClients = 5
	found := false
	for i := 0; i < 9; i++ {
		name := "unit" + itoa(i)
		addUser(s, "a1", name, "pw-"+name)
		a := &net.UDPAddr{IP: net.IPv4(198, 51, 100, byte(50+i)), Port: 41000}
		mustLogin(t, s, sink, a, name, "a1", "pw-"+name)
		sink.reset()
		s.handleJoin(&JoinPacket{Username: name, Channel: 1}, a)
		if i == 5 {
			for _, p := range sink.take(a) {
				if bytes.Contains(p, []byte("Contact the server administrator")) {
					found = true
				}
			}
		}
	}
	if len(s.clients) != 5 {
		t.Fatalf("%d clients with max_clients 5", len(s.clients))
	}
	if !found {
		t.Error("a refused phone was not told to contact the server administrator")
	}
	out := buf.String()
	if n := strings.Count(out, "Capacity: "); n != 1 {
		t.Errorf("%d 80%% lines, want 1:\n%s", n, out)
	}
	if n := strings.Count(out, "JOIN refused:"); n != 1 {
		t.Errorf("%d refusal lines for 4 refusals in one window, want 1", n)
	}
}
