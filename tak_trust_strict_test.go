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
	"testing"
	"time"
)

// mkTakCertNamed is mkTakCert with subject alternative names.
func mkTakCertNamed(t *testing.T, cn string, eku []x509.ExtKeyUsage, parent *tkCert, dns []string, ips []net.IP) *tkCert {
	t.Helper()
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tm := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true,
		ExtKeyUsage: eku, KeyUsage: x509.KeyUsageDigitalSignature, DNSNames: dns, IPAddresses: ips}
	der, err := x509.CreateCertificate(rand.Reader, tm, parent.cert, &k.PublicKey, parent.key)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	kd, _ := x509.MarshalECPrivateKey(k)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pair, _ := tls.X509KeyPair(certPEM, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}))
	return &tkCert{c, k, pair, string(certPEM)}
}

// D-05 remainder: an ATAK user's client certificate is refused as the TAK
// server even at a link's first connection; a CA-signed certificate with no
// key usage, or one naming another host, is accepted with a warning by
// default and only on its pinned key with tak_strict_server_cert; real
// server certificates (with or without names) keep connecting.
func TestRD05TakLinkServerCertificateChecks(t *testing.T) {
	t.Cleanup(func() { takStrictServerCert.Store(false) })
	ca := mkTakCert(t, "TAK-CA", true, nil, nil)
	me := mkTakCert(t, "meshrelay", false, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, ca)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: mustECDER(me.key)}))
	serverAuth := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}

	user := mkTakCert(t, "some-atak-user", false, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, ca)
	plain := mkTakCertNamed(t, "takserver", serverAuth, ca, nil, nil) // the usual TAK server certificate: no names
	named := mkTakCertNamed(t, "takserver", serverAuth, ca, []string{"tak.example.org"}, nil)
	byIP := mkTakCertNamed(t, "takserver", serverAuth, ca, nil, []net.IP{net.ParseIP("192.0.2.10")})
	otherHost := mkTakCertNamed(t, "fed-peer", serverAuth, ca, []string{"other.example.org"}, nil)
	noEKU := mkTakCertNamed(t, "anything", nil, ca, nil, nil)

	link := func(host string, withCA bool, pin string) *TakConfig {
		c := &TakConfig{Host: host, CertPEM: me.pem, KeyPEM: keyPEM, ServerPin: pin}
		if withCA {
			c.CAPEMs = []string{ca.pem}
		}
		return c
	}
	verdict := func(c *TakConfig, srv *tkCert) (takPeer, error) {
		return c.verifyTakServer([][]byte{srv.cert.Raw})
	}

	// (a) a client certificate at the first connection, CA stored or not.
	for _, withCA := range []bool{true, false} {
		var ns *errTakNotServer
		if _, err := verdict(link("tak.example.org", withCA, ""), user); !errors.As(err, &ns) {
			t.Fatalf("client certificate at first connection (CA stored: %v): %v", withCA, err)
		}
	}
	// ... unless that very key was already pinned before this check: kept,
	// with a warning, so an existing link does not break on upgrade.
	if p, err := verdict(link("tak.example.org", true, spkiFingerprint(user.cert)), user); err != nil || p.mode != "pinned" || p.note == "" {
		t.Fatalf("previously pinned client certificate: %v %+v", err, p)
	}

	// Real server certificates: no names, matching names, by address.
	for _, c := range []struct {
		host string
		srv  *tkCert
	}{{"192.0.2.10", plain}, {"tak.example.org", plain}, {"tak.example.org", named}, {"192.0.2.10", named}, {"192.0.2.10", byIP}} {
		if p, err := verdict(link(c.host, true, "someoldpin"), c.srv); err != nil || p.mode != "ca" || p.note != "" {
			t.Fatalf("server certificate %v for %s: %v %+v", c.srv.cert.DNSNames, c.host, err, p)
		}
	}

	// (b) and (c) by default: accepted on the CA, with a warning.
	for _, srv := range []*tkCert{noEKU, otherHost} {
		if p, err := verdict(link("tak.example.org", true, "someoldpin"), srv); err != nil || p.mode != "ca" || p.note == "" {
			t.Fatalf("default mode, %s: %v %+v", srv.cert.Subject.CommonName, err, p)
		}
	}
	// A managed link is not compared by name (it reaches TAK by another address).
	m := link("172.17.0.1", true, "")
	m.Managed = true
	if p, err := verdict(m, named); err != nil || p.mode != "ca" || p.note != "" {
		t.Fatalf("managed link: %v %+v", err, p)
	}

	// Strict: only a server certificate that names the address is accepted
	// on the CA; the rest must be the pinned key.
	takStrictServerCert.Store(true)
	if p, err := verdict(link("tak.example.org", true, "someoldpin"), named); err != nil || p.mode != "ca" {
		t.Fatalf("strict, named server certificate: %v %+v", err, p)
	}
	for _, srv := range []*tkCert{noEKU, otherHost, plain} {
		var pin *errTakPinChanged
		if _, err := verdict(link("tak.example.org", true, spkiFingerprint(named.cert)), srv); !errors.As(err, &pin) {
			t.Fatalf("strict, %s replacing the pinned key: %v", srv.cert.Subject.CommonName, err)
		}
		if p, err := verdict(link("tak.example.org", true, spkiFingerprint(srv.cert)), srv); err != nil || p.mode != "pinned" {
			t.Fatalf("strict, %s as the pinned key: %v %+v", srv.cert.Subject.CommonName, err, p)
		}
	}
	var ns *errTakNotServer
	if _, err := verdict(link("tak.example.org", true, spkiFingerprint(user.cert)), user); !errors.As(err, &ns) {
		t.Fatalf("strict, pinned client certificate: %v", err)
	}
}
