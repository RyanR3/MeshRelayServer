// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func reqWith(h http.Handler, method, path, token, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.AddCookie(&http.Cookie{Name: "session", Value: token})
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// State-changing requests from another site, or with a body type an HTML
// form can send, are refused, the sign-in included; same-origin browser
// requests and non-browser clients are not affected.
func TestCrossSiteRequestsRefused(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	body := `{"username":"csrf1","password":"Csrf-Pass-12345","role":"admin"}`
	json := map[string]string{"Content-Type": "application/json"}
	for name, hdr := range map[string]map[string]string{
		"other origin":          {"Content-Type": "application/json", "Origin": "https://evil.example"},
		"other port, same host": {"Content-Type": "application/json", "Origin": "http://example.com:8081"},
		"null origin":           {"Content-Type": "application/json", "Origin": "null"},
		"Sec-Fetch-Site cross":  {"Content-Type": "application/json", "Sec-Fetch-Site": "cross-site"},
		"Sec-Fetch-Site same":   {"Content-Type": "application/json", "Sec-Fetch-Site": "same-site"},
		"text/plain body":       {"Content-Type": "text/plain;charset=UTF-8"},
		"form body":             {"Content-Type": "application/x-www-form-urlencoded"},
		"multipart, not upload": {"Content-Type": "multipart/form-data; boundary=x"},
	} {
		if rec := reqWith(h, "POST", "/api/users", "fireadmin", body, hdr); rec.Code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, rec.Code)
		}
	}
	if len(s.users) != 0 {
		t.Fatal("a refused request created a user")
	}
	// Login CSRF: signing a victim's browser in to another account.
	for _, hdr := range []map[string]string{
		{"Content-Type": "text/plain", "Origin": "https://evil.example"},
		{"Content-Type": "application/json", "Origin": "https://evil.example"},
		{"Content-Type": "text/plain"},
	} {
		rec := reqWith(h, "POST", "/api/login", "", `{"username":"chief","agency_id":"fire","password":"initial-password-chief"}`, hdr)
		if rec.Code != http.StatusForbidden || rec.Header().Get("Set-Cookie") != "" {
			t.Errorf("login with %v: %d", hdr, rec.Code)
		}
	}

	// The dashboard itself: same origin, JSON.
	same := map[string]string{"Content-Type": "application/json", "Origin": "http://example.com", "Sec-Fetch-Site": "same-origin"}
	if rec := reqWith(h, "POST", "/api/users", "fireadmin", body, same); rec.Code != http.StatusOK {
		t.Fatalf("same-origin request: %d %s", rec.Code, rec.Body.String())
	}
	// A script with no Origin.
	if rec := reqWith(h, "POST", "/api/users", "fireadmin", `{"username":"cli1","password":"Cli-Pass-123456"}`, json); rec.Code != http.StatusOK {
		t.Fatalf("non-browser client: %d %s", rec.Code, rec.Body.String())
	}
	// Upload routes still take multipart; the bearer-token route is exempt
	// from the body check.
	if rec := reqWith(h, "POST", "/api/users/bulk", "fireadmin", "--x--\r\n", map[string]string{"Content-Type": "multipart/form-data; boundary=x"}); rec.Code == http.StatusForbidden {
		t.Fatalf("multipart upload refused: %s", rec.Body.String())
	}
	if rec := reqWith(h, "POST", "/api/managed/tak", "", `{}`, map[string]string{"Content-Type": "text/plain"}); rec.Code == http.StatusForbidden &&
		strings.Contains(rec.Body.String(), "JSON") {
		t.Fatal("bearer-token route refused for its body type")
	}
	// GETs are never affected.
	if rec := reqWith(h, "GET", "/api/users", "fireadmin", "", map[string]string{"Origin": "https://evil.example"}); rec.Code != http.StatusOK {
		t.Fatalf("GET: %d", rec.Code)
	}
}

// Behind a trusted proxy that rewrites Host, the browser's origin is the
// forwarded host.
func TestOriginCheckBehindProxy(t *testing.T) {
	s := newWebTestServer(t)
	s.config.TrustProxy = true
	s.config.TrustedProxies = []string{"192.0.2.1"}
	h := s.webHandler()
	req := httptest.NewRequest("POST", "/api/users", strings.NewReader(`{"username":"px1","password":"Proxy-Pass-1234"}`))
	req.RemoteAddr = "192.0.2.1:5555"
	req.Host = "meshrelay:8080"
	req.Header.Set("X-Forwarded-Host", "dash.example.org")
	req.Header.Set("Origin", "https://dash.example.org")
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: "session", Value: "fireadmin"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("proxied same-origin request: %d %s", rec.Code, rec.Body.String())
	}
}

// The scripts come from this server only; WebSockets are wss: only on HTTPS.
func TestContentSecurityPolicy(t *testing.T) {
	for _, https := range []bool{false, true} {
		csp := contentSecurityPolicyFor(https)
		if strings.Contains(csp, "cdnjs") || strings.Contains(csp, "jsdelivr") {
			t.Fatalf("CDN hosts still allowed: %s", csp)
		}
		if https == strings.Contains(csp, " ws:") {
			t.Fatalf("https=%v: %s", https, csp)
		}
	}
	html, _ := os.ReadFile("web/index.html")
	if strings.Contains(string(html), `src="https://`) {
		t.Fatal("index.html still loads a script from another host")
	}
	for _, f := range []string{"web/vendor/qrcodejs/qrcode.min.js", "web/vendor/chartjs/chart.umd.js"} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("vendored library missing: %v", err)
		}
		if !strings.Contains(string(html), strings.TrimPrefix(f, "web/")) {
			t.Fatalf("index.html does not load %s", f)
		}
	}
}

// HSTS only on HTTPS with a publicly trusted certificate: a browser that has
// seen it would no longer let an admin past a self-signed certificate.
func TestHSTSOnlyWithTrustedCertificate(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	get := func(tlsOn bool) string {
		req := httptest.NewRequest("GET", "/health", nil)
		if tlsOn {
			req.TLS = &tls.ConnectionState{}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Header().Get("Strict-Transport-Security")
	}
	s.webCerts = &certReloader{}
	if get(true) != "" {
		t.Fatal("HSTS with a certificate that is not publicly trusted")
	}
	s.webCerts.trusted.Store(true)
	if !strings.Contains(get(true), "max-age=") {
		t.Fatal("no HSTS on HTTPS with a trusted certificate")
	}
	if get(false) != "" {
		t.Fatal("HSTS on plain HTTP")
	}
}

// TLS 1.2 offers AEAD suites only; a client that knows only CBC-SHA1 is
// refused.
func TestWebTLSRefusesCBC(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(old)
	c := &Config{TLSSelfSigned: true}
	if err := ensureSelfSignedTLS(c); err != nil {
		t.Fatal(err)
	}
	r, err := newCertReloader(c.TLSCertFile, c.TLSKeyFile)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.TLS = webTLSConfig(r)
	srv.StartTLS()
	defer srv.Close()
	cl := &tls.Config{InsecureSkipVerify: true, MaxVersion: tls.VersionTLS12,
		CipherSuites: []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA, tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA}}
	if conn, err := tls.Dial("tcp", srv.Listener.Addr().String(), cl); err == nil {
		conn.Close()
		t.Fatal("a CBC-SHA1 suite was accepted")
	}
	cl.CipherSuites = nil
	conn, err := tls.Dial("tcp", srv.Listener.Addr().String(), cl)
	if err != nil {
		t.Fatalf("TLS 1.2 with the defaults: %v", err)
	}
	conn.Close()
}

func certOnDisk(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := pem.Decode(raw)
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The self-signed certificate covers this machine's own addresses and is
// re-issued when they change; an operator's certificate is never replaced,
// and the self-signed paths are not written into config.json.
func TestSelfSignedFollowsLocalAddresses(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(old)
	prev := localAddrs
	defer func() { localAddrs = prev }()
	addrs := []string{"192.0.2.77"}
	localAddrs = func() []string { return addrs }

	c := &Config{TLSSelfSigned: true, TLSHosts: []string{"meshrelay.example.org"}}
	if err := ensureSelfSignedTLS(c); err != nil {
		t.Fatal(err)
	}
	if err := certOnDisk(t, c.TLSCertFile).VerifyHostname("192.0.2.77"); err != nil {
		t.Fatalf("own address not covered: %v", err)
	}
	if changed, _ := refreshSelfSigned(c); changed {
		t.Fatal("re-issued with nothing changed")
	}
	addrs = []string{"198.51.100.5"}
	if changed, err := refreshSelfSigned(c); err != nil || !changed {
		t.Fatalf("address change not picked up: %v %v", changed, err)
	}
	if err := certOnDisk(t, c.TLSCertFile).VerifyHostname("198.51.100.5"); err != nil {
		t.Fatalf("new address not covered: %v", err)
	}

	cfgPath := filepath.Join(dir, "config.json")
	if err := c.Save(cfgPath); err != nil {
		t.Fatal(err)
	}
	var saved map[string]interface{}
	data, _ := os.ReadFile(cfgPath)
	json.Unmarshal(data, &saved)
	if saved["tls_cert_file"] != nil {
		t.Fatal("the self-signed certificate was saved as the operator's own")
	}

	op := &Config{TLSSelfSigned: true, TLSCertFile: "/etc/ssl/own.crt", TLSKeyFile: "/etc/ssl/own.key"}
	ensureSelfSignedTLS(op)
	if changed, _ := refreshSelfSigned(op); changed || op.TLSCertFile != "/etc/ssl/own.crt" {
		t.Fatal("an operator certificate was replaced")
	}
}
