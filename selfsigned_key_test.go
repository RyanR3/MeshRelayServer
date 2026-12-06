// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// R-D6: when the self-signed certificate is re-issued (new addresses, new
// tls_hosts) it keeps its key, so the public key's fingerprint, which the
// log prints, stays the same.
func TestRD6SelfSignedKeepsKeyOnReissue(t *testing.T) {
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
	keyBefore, _ := os.ReadFile(c.TLSKeyFile)
	certBefore, pubBefore := certFingerprint(c.TLSCertFile), pubKeyFingerprint(c.TLSCertFile)
	if pubBefore == "" {
		t.Fatal("no public key fingerprint")
	}
	addrs = []string{"198.51.100.5"}
	if changed, err := refreshSelfSigned(c); err != nil || !changed {
		t.Fatalf("address change not picked up: %v %v", changed, err)
	}
	c2 := &Config{TLSSelfSigned: true, TLSHosts: []string{"meshrelay.example.org", "radio.example.org"}}
	if err := ensureSelfSignedTLS(c2); err != nil {
		t.Fatal(err)
	}
	keyAfter, _ := os.ReadFile(c2.TLSKeyFile)
	if sha256.Sum256(keyBefore) != sha256.Sum256(keyAfter) {
		t.Fatal("the key file changed when the certificate was re-issued")
	}
	if certFingerprint(c2.TLSCertFile) == certBefore {
		t.Fatal("certificate not re-issued")
	}
	if pubKeyFingerprint(c2.TLSCertFile) != pubBefore {
		t.Fatal("the public key fingerprint changed")
	}
	// A damaged key file is replaced (the certificate must stay usable).
	os.WriteFile(filepath.Join(selfSignedDir, "selfsigned.key"), []byte("junk"), 0o600)
	os.Remove(filepath.Join(selfSignedDir, "selfsigned.crt"))
	if err := ensureSelfSignedTLS(&Config{TLSSelfSigned: true}); err != nil || pubKeyFingerprint(c2.TLSCertFile) == "" {
		t.Fatalf("damaged key not replaced: %v", err)
	}
}

// R-D8: a supplied TLS key readable by group or others is named at start.
func TestRD8LooseTLSKeyWarned(t *testing.T) {
	dir := t.TempDir()
	loose, tight := filepath.Join(dir, "loose.key"), filepath.Join(dir, "tight.key")
	os.WriteFile(loose, []byte("k"), 0o600)
	os.Chmod(loose, 0o644)
	os.WriteFile(tight, []byte("k"), 0o600)
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	warnKeyFileMode(loose)
	warnKeyFileMode(tight)
	log.SetOutput(prev)
	if !strings.Contains(buf.String(), loose) || strings.Contains(buf.String(), tight) {
		t.Fatalf("warnings: %q", buf.String())
	}
}

// S-D8 item 6 / damaged self-signed key: a damaged key, or a key that is
// not the certificate's, no longer stops the server: the pair is re-issued
// (a damaged key is kept aside and a notice says so).
func TestSelfSignedDamagedKeyReissued(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(old)
	t.Cleanup(func() { selfSignedKeyReplaced.Store("") })
	prev := localAddrs
	defer func() { localAddrs = prev }()
	localAddrs = func() []string { return []string{"192.0.2.77"} }

	c := &Config{TLSSelfSigned: true}
	if err := ensureSelfSignedTLS(c); err != nil {
		t.Fatal(err)
	}
	// Damaged key.
	os.WriteFile(c.TLSKeyFile, []byte("not a key"), 0o600)
	c2 := &Config{TLSSelfSigned: true}
	if err := ensureSelfSignedTLS(c2); err != nil {
		t.Fatalf("damaged key: %v", err)
	}
	if _, err := tls.LoadX509KeyPair(c2.TLSCertFile, c2.TLSKeyFile); err != nil {
		t.Fatalf("pair after re-issue: %v", err)
	}
	if m, _ := filepath.Glob(c2.TLSKeyFile + ".damaged-*"); len(m) != 1 {
		t.Fatal("damaged key not kept aside")
	}
	if n := selfSignedNotices(); len(n) != 1 {
		t.Fatal("no notice")
	}
	// A valid key that is not the certificate's: re-issued with that key.
	k2, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalECPrivateKey(k2)
	os.WriteFile(c2.TLSKeyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600)
	c3 := &Config{TLSSelfSigned: true}
	if err := ensureSelfSignedTLS(c3); err != nil {
		t.Fatalf("mismatched key: %v", err)
	}
	if _, err := tls.LoadX509KeyPair(c3.TLSCertFile, c3.TLSKeyFile); err != nil {
		t.Fatalf("pair after mismatch: %v", err)
	}
}
