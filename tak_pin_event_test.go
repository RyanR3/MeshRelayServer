// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
)

// D-05 remainder: every acceptance that creates or moves a link's pinned
// key (here a CA-issued certificate allowing client and server use, with no
// names) and a client-certificate pin kept from before the checks are shown
// to super admins with subject and fingerprint; "this was not me" clears
// the pin and turns the link off. In strict mode a first connection needs
// the full check (or an admin's trust), not trust on first use.
func TestD05PinChangesVisibleAndStrictFirstConnection(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	os.Chdir(dir) // tak_connections.json is written to the working directory
	t.Cleanup(func() { os.Chdir(old); takStrictServerCert.Store(false) })

	ca := mkTakCert(t, "TAK-CA", true, nil, nil)
	me := mkTakCert(t, "meshrelay", false, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, ca)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: mustECDER(me.key)}))
	both := mkTakCertNamed(t, "dual-use", []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}, ca, nil, nil)
	plain := mkTakCertNamed(t, "takserver", []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, ca, nil, nil)
	named := mkTakCertNamed(t, "takserver", []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, ca, []string{"tak.example.org"}, nil)
	user := mkTakCert(t, "some-atak-user", false, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, ca)

	s := newWebTestServer(t)
	cfg := TakConfig{AgencyID: "fire", Host: "tak.example.org", CertPEM: me.pem, KeyPEM: keyPEM, CAPEMs: []string{ca.pem},
		ServerPin: spkiFingerprint(plain.cert), Enabled: true}
	tc := &takConn{s: s, cfg: cfg, stop: make(chan struct{})}
	m := s.tak()
	m.mu.Lock()
	m.conns["fire"], m.cfgs["fire"] = tc, cfg
	m.mu.Unlock()
	cfgNow := func() TakConfig {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.cfgs["fire"]
	}

	// The dual-use certificate with no names is accepted on the CA (as
	// before) and the pin moves, now with a notice.
	p, err := cfg.verifyTakServer([][]byte{both.cert.Raw})
	if err != nil || p.mode != "ca" {
		t.Fatalf("dual-use certificate: %v %+v", err, p)
	}
	s.takPeerSeen(tc, p)
	c := cfgNow()
	if c.ServerPin != spkiFingerprint(both.cert) || c.PinEvent == nil || c.PinEvent.Kind != "moved" || c.PinEvent.Previous != spkiFingerprint(plain.cert) {
		t.Fatalf("pin event: %+v", c.PinEvent)
	}
	h := s.webHandler()
	body := doReq(h, "GET", "/api/security-notices", "super", "").Body.String()
	if !strings.Contains(body, "tak_pin_review") || !strings.Contains(body, "dual-use") || !strings.Contains(body, spkiFingerprint(both.cert)) {
		t.Fatalf("notice: %s", body)
	}
	if rec := doReq(h, "POST", "/api/security-notices/tak-pin", "fireadmin", `{"link":"fire","key":"`+c.PinEvent.SPKI+`","action":"not_me"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("agency admin review: %d", rec.Code)
	}
	if rec := doReq(h, "POST", "/api/security-notices/tak-pin", "super", `{"link":"fire","key":"00","action":"not_me"}`); rec.Code != http.StatusConflict {
		t.Fatalf("review of another key: %d", rec.Code)
	}
	if rec := doReq(h, "POST", "/api/security-notices/tak-pin", "super", `{"link":"fire","key":"`+c.PinEvent.SPKI+`","action":"not_me"}`); rec.Code != http.StatusOK {
		t.Fatalf("not me: %d %s", rec.Code, rec.Body)
	}
	if c := cfgNow(); c.ServerPin != "" || c.Enabled || c.PinEvent != nil {
		t.Fatalf("after not me: %+v", c)
	}
	if b, _ := os.ReadFile(takConnectionsFile); strings.Contains(string(b), spkiFingerprint(both.cert)) {
		t.Fatal("cleared pin still saved")
	}

	// A first connection: a notice too; "expected" dismisses it for good.
	cfg = cfgNow()
	cfg.Enabled = true
	tc = &takConn{s: s, cfg: cfg, stop: make(chan struct{})}
	m.mu.Lock()
	m.conns["fire"], m.cfgs["fire"] = tc, cfg
	m.mu.Unlock()
	p, _ = cfg.verifyTakServer([][]byte{named.cert.Raw})
	s.takPeerSeen(tc, p)
	if c := cfgNow(); c.PinEvent == nil || c.PinEvent.Kind != "first" {
		t.Fatalf("first pin: %+v", c.PinEvent)
	}
	if rec := doReq(h, "POST", "/api/security-notices/tak-pin", "super", `{"link":"fire","key":"`+spkiFingerprint(named.cert)+`","action":"ok"}`); rec.Code != http.StatusOK {
		t.Fatalf("ok: %d", rec.Code)
	}
	if strings.Contains(doReq(h, "GET", "/api/security-notices", "super", "").Body.String(), "tak_pin_review") {
		t.Fatal("notice still shown after review")
	}

	// A client-certificate pin from before the checks: kept, and shown.
	cfg = cfgNow()
	cfg.ServerPin = spkiFingerprint(user.cert)
	tc = &takConn{s: s, cfg: cfg, stop: make(chan struct{})}
	m.mu.Lock()
	m.conns["fire"], m.cfgs["fire"] = tc, cfg
	m.mu.Unlock()
	p, err = cfg.verifyTakServer([][]byte{user.cert.Raw})
	if err != nil || !p.legacy {
		t.Fatalf("legacy client pin: %v %+v", err, p)
	}
	s.takPeerSeen(tc, p)
	if c := cfgNow(); c.PinEvent == nil || c.PinEvent.Kind != "legacy_client" || c.ServerPin != spkiFingerprint(user.cert) {
		t.Fatalf("legacy pin event: %+v", c.PinEvent)
	}

	// Strict: no trust on first use without the full check.
	takStrictServerCert.Store(true)
	first := &TakConfig{Host: "tak.example.org", CertPEM: me.pem, KeyPEM: keyPEM, CAPEMs: []string{ca.pem}}
	var pin *errTakPinChanged
	for _, srv := range []*tkCert{plain, both} {
		if _, err := first.verifyTakServer([][]byte{srv.cert.Raw}); !errors.As(err, &pin) || !pin.first {
			t.Fatalf("strict first connection, %s: %v", srv.cert.Subject.CommonName, err)
		}
	}
	noCA := &TakConfig{Host: "tak.example.org", CertPEM: me.pem, KeyPEM: keyPEM}
	if _, err := noCA.verifyTakServer([][]byte{plain.cert.Raw}); !errors.As(err, &pin) {
		t.Fatalf("strict first connection without a CA: %v", err)
	}
	if p, err := first.verifyTakServer([][]byte{named.cert.Raw}); err != nil || p.mode != "ca" {
		t.Fatalf("strict first connection, full check: %v %+v", err, p)
	}
	// A pin that exists keeps working in strict mode (links from before).
	pinned := &TakConfig{Host: "tak.example.org", CAPEMs: []string{ca.pem}, ServerPin: spkiFingerprint(plain.cert)}
	if p, err := pinned.verifyTakServer([][]byte{plain.cert.Raw}); err != nil || p.mode != "pinned" {
		t.Fatalf("strict, existing pin: %v %+v", err, p)
	}
}
