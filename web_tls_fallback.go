// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// A dashboard certificate or key that cannot be loaded at start (a renewal
// that left a half-written or mismatched pair, a damaged built-in key
// folder) used to make the whole server exit, phones included, and under
// systemd restart and exit again for ever. Now the phones are served as
// usual and the dashboard serves HTTPS with a temporary self-signed
// certificate made at this start and held in memory only (never plain
// HTTP), with a WARNING and a notice for super admins. The configured files
// are watched as before: once they change on disk and load, the dashboard
// uses them, without a restart.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"fmt"
	"log"
	"math/big"
	"net"
	"strings"
	"sync/atomic"
	"time"
)

// webTLSFallback: why the dashboard serves a temporary certificate ("" when
// it does not), for the notice.
var webTLSFallback atomic.Value

func webTLSFallbackNotices() []securityNotice {
	msg, _ := webTLSFallback.Load().(string)
	if msg == "" {
		return nil
	}
	return []securityNotice{{ID: "web_tls_fallback", Title: "The dashboard's HTTPS certificate could not be loaded", Text: msg}}
}

// temporarySelfSigned makes a self-signed certificate for hosts with a new
// key, in memory only. fp is its SHA-256 fingerprint as browsers show it.
func temporarySelfSigned(hosts []string) (cert tls.Certificate, fp string, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return cert, "", err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "MeshRelay dashboard (temporary)", Organization: []string{"MeshRelay"}},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(30 * 24 * time.Hour),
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
		return cert, "", err
	}
	sum := sha256.Sum256(der)
	hx := strings.ToUpper(hex.EncodeToString(sum[:]))
	var parts []string
	for i := 0; i < len(hx); i += 2 {
		parts = append(parts, hx[i:i+2])
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, strings.Join(parts, ":"), nil
}

// fallbackCertReloader is a certReloader for the configured files, which
// could not be loaded (loadErr): it serves a temporary certificate until
// they change on disk and load.
func fallbackCertReloader(c *Config, loadErr error) (*certReloader, error) {
	cert, fp, err := temporarySelfSigned(selfSignedHosts(c))
	if err != nil {
		return nil, fmt.Errorf("%v; a temporary certificate could not be made either: %w", loadErr, err)
	}
	r := &certReloader{certFile: c.TLSCertFile, keyFile: c.TLSKeyFile, cert: &cert, lastCheck: time.Now(), fallback: true}
	if cm, km, err := r.mtimes(); err == nil {
		r.certMod, r.keyMod = cm, km // switched when they change
	}
	why := fmt.Sprintf("The dashboard's TLS certificate %s and key %s could not be loaded (%v). Phones are served as usual. The dashboard "+
		"serves HTTPS with a temporary self-signed certificate made at this start and held in memory only (fingerprint SHA-256 %s): browsers "+
		"warn about it, and a new one is made at every start until this is repaired. Repair or renew the two files: the dashboard switches to "+
		"them within seconds of them changing on disk, without a restart.", absPath(c.TLSCertFile), absPath(c.TLSKeyFile), loadErr, fp)
	log.Printf("WARNING: TLS: %s", why)
	webTLSFallback.Store(why)
	return r, nil
}

// fallbackEnded: the configured files loaded in place of the temporary
// certificate. Caller holds r.mu.
func (r *certReloader) fallbackEnded() {
	if !r.fallback {
		return
	}
	r.fallback = false
	webTLSFallback.Store("")
	log.Printf("TLS: %s and %s load now; the dashboard no longer uses its temporary certificate", absPath(r.certFile), absPath(r.keyFile))
}
