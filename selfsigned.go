// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Self-signed HTTPS for the dashboard when nothing fronts it: an infra-TAK
// box in IP mode (no domain, so no Caddy and no Let's Encrypt). With
// MESHRELAY_TLS_SELF_SIGNED=1 and no tls_cert_file configured, the server
// keeps a certificate in tls/ under its data directory, for the names and
// addresses in MESHRELAY_TLS_HOSTS, and serves the dashboard over HTTPS.
// Browsers warn once; passwords still never cross the network in clear text.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"log"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

const selfSignedDir = "tls"

// ensureSelfSignedTLS points the config at the self-signed certificate,
// creating it (or re-creating it when the host list changed or it is close to
// expiry). An operator's own tls_cert_file is never touched. (A config saved
// by an older version may name the self-signed pair itself as tls_cert_file:
// that is still treated as the built-in one.)
func ensureSelfSignedTLS(c *Config) error {
	if c == nil || !c.TLSSelfSigned {
		return nil
	}
	certPath := filepath.Join(selfSignedDir, "selfsigned.crt")
	keyPath := filepath.Join(selfSignedDir, "selfsigned.key")
	if c.TLSCertFile != "" && filepath.Clean(c.TLSCertFile) != certPath {
		return nil
	}
	c.TLSCertFile, c.TLSKeyFile = certPath, keyPath
	c.selfSignedCert = true
	changed, err := refreshSelfSigned(c)
	if err != nil {
		return err
	}
	fp := certFingerprint(certPath)
	if changed {
		log.Printf("TLS: new self-signed dashboard certificate for %s", strings.Join(selfSignedHosts(c), ", "))
	}
	log.Printf("TLS: self-signed dashboard certificate, fingerprint SHA-256 %s (compare it with what your browser shows); "+
		"public key SHA-256 %s (stays the same when the certificate is re-issued for new addresses)", fp, pubKeyFingerprint(certPath))
	return nil
}

// refreshSelfSigned re-issues the built-in certificate when the hosts it
// should cover changed or it is near expiry; true when it did.
func refreshSelfSigned(c *Config) (bool, error) {
	if c == nil || !c.selfSignedCert {
		return false, nil
	}
	hosts := selfSignedHosts(c)
	if selfSignedCurrent(c.TLSCertFile, c.TLSKeyFile, hosts) {
		return false, nil
	}
	if err := writeSelfSigned(c.TLSCertFile, c.TLSKeyFile, hosts); err != nil {
		return false, err
	}
	return true, nil
}

func normalizedHosts(in []string) []string {
	set := map[string]bool{"localhost": true, "127.0.0.1": true}
	for _, h := range in {
		if h = strings.TrimSpace(h); h != "" {
			set[strings.ToLower(h)] = true
		}
	}
	out := make([]string, 0, len(set))
	for h := range set {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

func certHosts(c *x509.Certificate) []string {
	var hs []string
	hs = append(hs, c.DNSNames...)
	for _, ip := range c.IPAddresses {
		hs = append(hs, ip.String())
	}
	return normalizedHosts(hs)
}

func selfSignedCurrent(certPath, keyPath string, hosts []string) bool {
	raw, err := os.ReadFile(certPath)
	if err != nil {
		return false
	}
	if _, err := os.Stat(keyPath); err != nil {
		return false
	}
	b, _ := pem.Decode(raw)
	if b == nil {
		return false
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil || time.Until(c.NotAfter) < 30*24*time.Hour {
		return false
	}
	if strings.Join(certHosts(c), ",") != strings.Join(hosts, ",") {
		return false
	}
	// A damaged key, or one that is not the certificate's, used to stop the
	// server when the dashboard started: re-issue instead.
	if _, err := tls.LoadX509KeyPair(certPath, keyPath); err != nil {
		log.Printf("WARNING: TLS: the self-signed dashboard certificate %s and its key %s do not load together (%v); they are re-issued", absPath(certPath), absPath(keyPath), err)
		return false
	}
	return true
}

// selfSignedKeyReplaced: why the built-in certificate's key was replaced at
// this start ("" when it was not), for the dashboard notice.
var selfSignedKeyReplaced atomic.Value

func selfSignedNotices() []securityNotice {
	out := webTLSFallbackNotices() // web_tls_fallback.go
	msg, _ := selfSignedKeyReplaced.Load().(string)
	if msg == "" {
		return out
	}
	return append(out, securityNotice{ID: "self_signed_key_replaced", Title: "The dashboard's HTTPS key was replaced", Text: msg})
}

// selfSignedKey is the key of the built-in certificate: the one already on
// disk when it is usable, so that re-issuing the certificate (new
// addresses, near expiry) keeps the public key and its fingerprint; a new
// one otherwise. fresh: it must be written.
func selfSignedKey(keyPath string) (key *ecdsa.PrivateKey, fresh bool, err error) {
	if raw, err := os.ReadFile(keyPath); err == nil {
		if b, _ := pem.Decode(raw); b != nil && b.Type == "EC PRIVATE KEY" {
			if k, err := x509.ParseECPrivateKey(b.Bytes); err == nil && k.Curve == elliptic.P256() {
				return k, false, nil
			}
		}
		// Damaged: kept aside, a new key is made, and the operator is told
		// (browsers that accepted the old certificate warn again).
		aside := fmt.Sprintf("%s.damaged-%s", keyPath, time.Now().Format("20060102-150405"))
		if os.Rename(keyPath, aside) == nil {
			os.Chmod(aside, 0o600)
		}
		what := fmt.Sprintf("The key of the self-signed dashboard certificate (%s) was damaged, so a new key and certificate were made at this start "+
			"(the damaged file is kept as %s). Browsers that accepted the old certificate will warn again: compare the new fingerprint in the "+
			"server log before accepting it. If you did not expect this, check who can write to %s.", absPath(keyPath), absPath(aside), absPath(filepath.Dir(keyPath)))
		log.Printf("WARNING: TLS: %s", what)
		selfSignedKeyReplaced.Store(what)
	}
	key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	return key, true, err
}

func writeSelfSigned(certPath, keyPath string, hosts []string) error {
	key, fresh, err := selfSignedKey(keyPath)
	if err != nil {
		return err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "MeshRelay dashboard", Organization: []string{"MeshRelay"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(5 * 365 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(selfSignedDir, 0o700); err != nil {
		return err
	}
	if fresh {
		keyDER, err := x509.MarshalECPrivateKey(key)
		if err != nil {
			return err
		}
		if err := writeFileAtomic(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})); err != nil { // 0600
			return fmt.Errorf("writing TLS key: %w", err)
		}
	}
	return os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
}

// noProxyWhenSelfServing: with the built-in self-signed certificate the
// server terminates HTTPS itself, so no proxy is in front of it (Docker's IP
// mode publishes the dashboard on every address). Forwarded headers are then
// ignored even when proxy trust is on: Docker's own port forwarding makes
// some clients arrive from the trusted gateway address, and their
// X-Forwarded-For would be believed.
func noProxyWhenSelfServing(c *Config) {
	if c == nil || !c.TLSSelfSigned || !c.TrustProxy {
		return
	}
	if c.TLSCertFile != "" && filepath.Clean(c.TLSCertFile) != filepath.Join(selfSignedDir, "selfsigned.crt") {
		return // the operator's own certificate: proxy trust as configured
	}
	c.TrustProxy = false
	log.Printf("Proxy headers ignored: the dashboard serves its own self-signed HTTPS, so nothing is in front of it")
}
