// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// What a visitor must never be shown about a provider that cannot be used.
func assertNoInternals(t *testing.T, where, text, addr string) {
	t.Helper()
	host := ""
	if u, err := url.Parse(addr); err == nil {
		host = u.Hostname()
	}
	for _, bad := range []string{"x509", "certificate", "authority", "tls", host, "127.0.0.1", "goroutine"} {
		if bad != "" && strings.Contains(strings.ToLower(text), strings.ToLower(bad)) {
			t.Errorf("%s shows %q: %s", where, bad, text)
		}
	}
}

// A provider whose certificate this server does not trust (a loopback TLS
// server with its own self-signed certificate, and the system roots): the
// visitor sees a plain sentence, the log and the super admin the cause,
// the address and the fix. Nothing skips the check.
func TestOIDCUntrustedCertificate(t *testing.T) {
	logs := captureLog(t)
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	p := f.provider()
	p.client = &http.Client{Timeout: 5 * time.Second} // system roots only
	s.oidc = p
	s.config.SelfEnroll = true
	s.config.PTTPort = 5000
	h := s.webHandler()

	// /enroll: 503, the plain sentence only.
	rec := startPost(h, nil)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), oidcUnavailableText) {
		t.Fatalf("/enroll/start = %d %s", rec.Code, rec.Body)
	}
	assertNoInternals(t, "/enroll", rec.Body.String(), f.issuer)

	// Dashboard login page: the same, plus the password way in.
	rec = doReq(h, "GET", "/api/oidc/login", "", "")
	msg := ssoErrorOf(rec)
	if rec.Code != http.StatusFound || msg != oidcUnavailableDashboardText {
		t.Fatalf("/api/oidc/login = %d %q", rec.Code, msg)
	}
	assertNoInternals(t, "login page", msg, f.issuer)

	// The log names the cause, the address and the fix.
	l := logs.String()
	for _, want := range []string{"SSO:", "not trusted by this server", f.issuer, "system trust store"} {
		if !strings.Contains(l, want) {
			t.Errorf("log lacks %q:\n%s", want, l)
		}
	}

	// Super admin: banner and self-service settings say the same.
	rec = doReq(h, "GET", "/api/security-notices", "super", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"sso_unavailable"`) ||
		!strings.Contains(rec.Body.String(), "not trusted by this server") || !strings.Contains(rec.Body.String(), f.issuer) {
		t.Fatalf("notices %d %s", rec.Code, rec.Body)
	}
	mustCode(t, doReq(h, "GET", "/api/security-notices", "fireadmin", ""), http.StatusForbidden, "agency admin notices")
	var set map[string]interface{}
	json.Unmarshal(doReq(h, "GET", "/api/my-agency/self-enroll?agency=fire", "super", "").Body.Bytes(), &set)
	if pr, _ := set["sso_problem"].(string); !strings.Contains(pr, "not trusted") || !strings.Contains(pr, f.issuer) {
		t.Fatalf("super admin's settings %v", set)
	}
	set = nil
	json.Unmarshal(doReq(h, "GET", "/api/my-agency/self-enroll", "fireadmin", "").Body.Bytes(), &set)
	pr, _ := set["sso_problem"].(string)
	if pr == "" {
		t.Fatalf("agency admin's settings %v", set)
	}
	assertNoInternals(t, "agency admin's settings", pr, f.issuer)

	// Trusted again (as after adding the CA and a restart): all clear.
	p.client = f.srv.Client()
	s.oidcProbe()
	if p.lastProblem() != nil || strings.Contains(doReq(h, "GET", "/api/security-notices", "super", "").Body.String(), "sso_unavailable") {
		t.Fatal("problem kept after the provider answered")
	}
	if rec := startPost(h, nil); rec.Code != http.StatusFound {
		t.Fatalf("/enroll/start after the fix = %d", rec.Code)
	}
}

// tlsServerWith starts a loopback TLS server with cert.
func tlsServerWith(t *testing.T, cert tls.Certificate) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// selfSignedFor makes a certificate for 127.0.0.1 valid from notBefore to
// notAfter, and a pool that trusts it.
func selfSignedFor(t *testing.T, notBefore, notAfter time.Time) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "idp test"},
		NotBefore: notBefore, NotAfter: notAfter, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(c)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}, pool
}

func clientTrusting(pool *x509.CertPool, serverName string) *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: serverName}}}
}

// Each cause is told apart, with its own fix, for the administrator.
func TestOIDCProblemKinds(t *testing.T) {
	get := func(c *http.Client, u string) error {
		resp, err := c.Get(u)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	now := time.Now()
	type kindCase struct {
		err        error
		kind, want string
	}
	cases := map[string]kindCase{}

	// Not trusted: a self-signed certificate, system roots.
	good, pool := selfSignedFor(t, now.Add(-time.Hour), now.Add(time.Hour))
	srv := tlsServerWith(t, good)
	cases["untrusted"] = kindCase{get(&http.Client{Timeout: 5 * time.Second}, srv.URL), oidcProblemUntrusted, "system trust store"}
	// Trusted, but asked for under another name.
	cases["name"] = kindCase{get(clientTrusting(pool, "idp.example.org"), srv.URL), oidcProblemName, "issued for that host name"}
	// Trusted, but expired.
	old, oldPool := selfSignedFor(t, now.Add(-48*time.Hour), now.Add(-24*time.Hour))
	cases["expired"] = kindCase{get(clientTrusting(oldPool, ""), tlsServerWith(t, old).URL), oidcProblemExpired, "renew"}
	// Nothing listening.
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	cases["refused"] = kindCase{get(&http.Client{Timeout: 5 * time.Second}, "https://"+addr+"/"), oidcProblemUnreachable, "connection refused"}
	// A name that does not resolve (made up: no lookup leaves the machine).
	cases["dns"] = kindCase{&url.Error{Op: "Get", URL: "https://idp.example.org/", Err: &net.OpError{Op: "dial", Net: "tcp",
		Err: &net.DNSError{Err: "no such host", Name: "idp.example.org", IsNotFound: true}}}, oidcProblemUnreachable, "does not resolve"}
	// Anything else keeps its text, for the administrator.
	cases["other"] = kindCase{errors.New("https://idp.example.org/.well-known/openid-configuration: HTTP 500"), oidcProblemOther, "HTTP 500"}

	for name, c := range cases {
		if c.err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		kind, detail := classifyOIDCError(c.err)
		pr := &oidcProblem{Kind: kind, Address: "https://idp.example.org/application/o/meshrelay/", Detail: detail}
		if kind != c.kind || !strings.Contains(pr.AdminText(), c.want) || !strings.Contains(pr.AdminText(), pr.Address) {
			t.Errorf("%s: %s %q -> %s", name, kind, detail, pr.AdminText())
		}
	}
}

// The provider is checked at start-up, and the address in the record has no
// query string.
func TestOIDCProbeRecordsProblem(t *testing.T) {
	f := newFakeIdP(t)
	s := newWebTestServer(t)
	p := f.provider()
	p.client = &http.Client{Timeout: 5 * time.Second}
	s.oidc = p
	s.oidcProbe()
	pr := p.lastProblem()
	if pr == nil || pr.Kind != oidcProblemUntrusted || pr.Address != f.issuer {
		t.Fatalf("problem %+v", pr)
	}
	if oidcAddress("https://idp.example.org/token?code=secret#x") != "https://idp.example.org/token" {
		t.Fatal("query kept in the address")
	}
	var nilP *oidcProvider
	if nilP.lastProblem() != nil || ssoProblemFor(nil, true) != "" {
		t.Fatal("no provider, yet a problem")
	}
}
