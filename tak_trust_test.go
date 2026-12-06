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
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type tkCert struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pair tls.Certificate
	pem  string
}

func mkTakCert(t *testing.T, cn string, isCA bool, eku []x509.ExtKeyUsage, parent *tkCert) *tkCert {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tm := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: isCA, BasicConstraintsValid: true,
		ExtKeyUsage: eku, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign}
	pc, pk := tm, k
	if parent != nil {
		pc, pk = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tm, pc, &k.PublicKey, pk)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	kd, _ := x509.MarshalECPrivateKey(k)
	pair, _ := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}))
	return &tkCert{c, k, pair, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// verdict runs one handshake against a server presenting srv.
func takVerdict(t *testing.T, cfg *TakConfig, srv *tkCert) (takPeer, error) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{srv.pair}})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if c, err := ln.Accept(); err == nil {
			c.(*tls.Conn).Handshake()
			c.Close()
		}
	}()
	var p takPeer
	tc, err := cfg.tlsConfigFor(func(got takPeer, _ error) { p = got })
	if err != nil {
		t.Fatal(err)
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", ln.Addr().String(), tc)
	if err == nil {
		conn.Close()
	}
	return p, err
}

// Another TAK user's client certificate from the same CA is not accepted as
// the TAK server once the real server's key is known; with no CA stored, a
// different certificate than the pinned one is refused; a CA-signed server
// certificate is accepted (renewals keep working).
func TestTakServerIdentity(t *testing.T) {
	ca := mkTakCert(t, "TAK-CA", true, nil, nil)
	me := mkTakCert(t, "meshrelay", false, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, ca)
	server := mkTakCert(t, "takserver", false, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, ca)
	renewed := mkTakCert(t, "takserver", false, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}, ca)
	user := mkTakCert(t, "some-atak-user", false, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, ca)
	other := mkTakCert(t, "OTHER-CA", true, nil, nil)
	foreign := mkTakCert(t, "takserver", false, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, other)
	cfg := &TakConfig{Host: "tak.example.org", CertPEM: me.pem, CAPEMs: []string{ca.pem}}
	cfg.KeyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: mustECDER(me.key)}))

	p, err := takVerdict(t, cfg, server)
	if err != nil || p.mode != "ca" {
		t.Fatalf("CA-signed server certificate: %v %+v", err, p)
	}
	cfg.ServerPin = p.spki // what the connector records
	if _, err := takVerdict(t, cfg, user); err == nil {
		t.Fatal("another TAK user's client certificate was accepted as the TAK server")
	}
	// A client certificate is never the server: not even offered for trust.
	var notServer *errTakNotServer
	if _, err := takVerdict(t, cfg, user); !errors.As(err, &notServer) || notServer.spki != spkiFingerprint(user.cert) {
		t.Fatalf("refusal does not carry the new key: %v", err)
	}
	if p, err := takVerdict(t, cfg, renewed); err != nil || p.mode != "ca" {
		t.Fatalf("renewed server certificate: %v", err)
	}
	if _, err := takVerdict(t, cfg, foreign); err == nil {
		t.Fatal("a certificate from another CA was accepted")
	}

	// No CA stored (enrollment returned none): the first key is pinned, a
	// different one is refused, the pinned one accepted.
	noCA := &TakConfig{Host: "tak.example.org", CertPEM: cfg.CertPEM, KeyPEM: cfg.KeyPEM}
	p, err = takVerdict(t, noCA, server)
	if err != nil || p.mode != "tofu" {
		t.Fatalf("first connect without a CA: %v %+v", err, p)
	}
	noCA.ServerPin = p.spki
	if _, err := takVerdict(t, noCA, foreign); err == nil {
		t.Fatal("with no CA stored, a different certificate was accepted")
	}
	if p, err := takVerdict(t, noCA, server); err != nil || p.mode != "pinned" {
		t.Fatalf("pinned key: %v %+v", err, p)
	}
}

func mustECDER(k *ecdsa.PrivateKey) []byte {
	b, _ := x509.MarshalECPrivateKey(k)
	return b
}

// End to end on a running link: the first connect records the key; a
// changed, non-server certificate keeps the link down and is shown on the
// dashboard until an admin trusts it; then the link connects again.
func TestTakPinChangeNeedsAdmin(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	os.Chdir(dir) // tak_connections.json is written to the working directory
	t.Cleanup(func() { os.Chdir(old) })

	ca := mkTakCert(t, "TAK-CA", true, nil, nil)
	me := mkTakCert(t, "meshrelay", false, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, ca)
	// No CA came back at enrollment, so the first server certificate is
	// pinned. (A client certificate is refused outright: TestRD05TakLink.)
	first := mkTakCert(t, "takserver", false, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, ca)
	second := mkTakCert(t, "intruder", false, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, ca)

	var mu sync.Mutex
	current := first
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()
		return &current.pair, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { c.(*tls.Conn).Handshake(); time.Sleep(200 * time.Millisecond); c.Close() }()
		}
	}()

	s := newWebTestServer(t)
	cfg := TakConfig{AgencyID: "fire", Host: "127.0.0.1", AllowLocal: true, StreamPort: ln.Addr().(*net.TCPAddr).Port,
		CertPEM: me.pem, KeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: mustECDER(me.key)})),
		Enabled: true, Callsign: "Dispatch", UID: "u1"}
	s.startTak(cfg)
	defer s.stopTak("fire")
	cfgNow := func() TakConfig {
		m := s.tak()
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.cfgs["fire"]
	}
	waitFor(t, "first key pinned", func() bool { return cfgNow().ServerPin == spkiFingerprint(first.cert) })
	data, _ := os.ReadFile(takConnectionsFile)
	if !strings.Contains(string(data), spkiFingerprint(first.cert)) {
		t.Fatal("the pinned key was not saved")
	}

	mu.Lock()
	current = second
	mu.Unlock()
	waitFor(t, "changed key refused and shown", func() bool { return cfgNow().PinPending == spkiFingerprint(second.cert) })
	st := s.takStatusJSON("fire")
	if st["server_pin_pending"] != spkiFingerprint(second.cert) || st["server_pin"] != spkiFingerprint(first.cert) {
		t.Fatalf("dashboard status: %v", st)
	}

	h := s.webHandler()
	if rec := doReq(h, "PUT", "/api/my-agency/tak", "fireadmin", `{"accept_server_pin":"0000"}`); rec.Code != http.StatusConflict {
		t.Fatalf("trusting a key that is not waiting: %d", rec.Code)
	}
	rec := doReq(h, "PUT", "/api/my-agency/tak", "fireadmin", `{"accept_server_pin":"`+spkiFingerprint(second.cert)+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("trust: %d %s", rec.Code, rec.Body.String())
	}
	if c := cfgNow(); c.ServerPin != spkiFingerprint(second.cert) || c.PinPending != "" {
		t.Fatalf("after trust: %+v", c)
	}
}

// The streaming and API dials refuse this machine for a link an agency admin
// set up; an agency admin's save clears allow_local; a port change needs
// re-enrollment.
func TestTakDialsRefuseLocalAddresses(t *testing.T) {
	cfg := &TakConfig{AgencyID: "fire", Host: "127.0.0.1", APIPort: 1}
	cfg.CertPEM, cfg.KeyPEM = testClientPair(t)
	cl, err := cfg.apiClient()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Get(cfg.apiBase() + "/"); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("API dial to loopback: %v", err)
	}
	if d := takDialer(time.Second, cfg.allowLocalDial(false)); d.Control == nil {
		t.Fatal("stream dialer has no address check")
	}

	dir := t.TempDir()
	old, _ := os.Getwd()
	os.Chdir(dir)
	t.Cleanup(func() { os.Chdir(old) })
	s := newWebTestServer(t)
	m := s.tak()
	m.cfgs["fire"] = TakConfig{AgencyID: "fire", Host: "tak.example.org", StreamPort: 8089, EnrollPort: 8446, APIPort: 8443,
		Username: "dispatch", CertPEM: "x", Enabled: false}
	rec := doReq(s.webHandler(), "PUT", "/api/my-agency/tak", "fireadmin",
		`{"host":"tak.example.org","stream_port":22,"enroll_port":8446,"api_port":8443,"username":"dispatch","enabled":false}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "password") {
		t.Fatalf("stream port change without re-enrolling: %d %s", rec.Code, rec.Body.String())
	}
}

func testClientPair(t *testing.T) (string, string) {
	c := mkTakCert(t, "me", false, nil, nil)
	return c.pem, string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: mustECDER(c.key)}))
}

// Links saved before this version that point at this machine keep working.
func TestTakLocalLinksGrandfathered(t *testing.T) {
	c := &TakConfig{AgencyID: "a", Host: "127.0.0.1"}
	grandfatherLocalTak(c, "a")
	if !c.AllowLocal || !c.LocalChecked {
		t.Fatal("an existing link to this machine would stop connecting")
	}
	c = &TakConfig{AgencyID: "a", Host: "192.0.2.10"}
	grandfatherLocalTak(c, "a")
	if c.AllowLocal {
		t.Fatal("a remote link was allowed local addresses")
	}
}

// Enrollment through the public roots checks the host name.
func TestEnrollTLSConfigChecksNameOnPublicRoots(t *testing.T) {
	cfg := enrollTLSConfig([]string{"-----BEGIN CERTIFICATE-----\nMA==\n-----END CERTIFICATE-----\n"}, "tak.example.org")
	self := mkTakCert(t, "x", false, nil, nil)
	if err := cfg.VerifyPeerCertificate([][]byte{self.cert.Raw}, nil); err == nil {
		t.Fatal("an unrelated certificate passed")
	}
}
