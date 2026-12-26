// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// TLS settings of the dashboard, its response headers, and the addresses the
// built-in self-signed certificate covers.
//
//   - TLS 1.2 with AEAD suites only (AES-GCM, ChaCha20-Poly1305; no CBC or
//     SHA-1), and TLS 1.3.
//   - Strict-Transport-Security is sent on HTTPS responses when the server's
//     certificate is publicly trusted. Not with the self-signed one: a browser
//     that has seen HSTS for a host no longer lets anyone click past a
//     certificate warning, which would lock admins out of a self-signed
//     dashboard. (A reverse proxy in front adds its own.)
//   - The self-signed certificate (selfsigned.go) covers the configured
//     tls_hosts / MESHRELAY_TLS_HOSTS, this machine's own addresses and its
//     host name. When those change (a new DHCP lease, a new interface) the
//     certificate is re-issued, with the same key, and picked up without a
//     restart: the certificate's fingerprint changes, its public key's does
//     not (both are logged). An operator's own certificate (tls_cert_file)
//     is never replaced; its key file is checked for loose permissions.

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// webCipherSuites: TLS 1.2 suites with forward secrecy and AEAD only. (TLS
// 1.3 suites are not configurable and are all AEAD.)
var webCipherSuites = []uint16{
	tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
	tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
	tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
	tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
}

func webTLSConfig(r *certReloader) *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		CipherSuites:   webCipherSuites,
		GetCertificate: r.get,
	}
}

// publiclyTrusted: the leaf chains to a root the system trusts (with the
// intermediates the server sends). Host names are not checked here.
func publiclyTrusted(cert *tls.Certificate) bool {
	if cert == nil || len(cert.Certificate) == 0 {
		return false
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return false
	}
	inter := x509.NewCertPool()
	for _, der := range cert.Certificate[1:] {
		if c, err := x509.ParseCertificate(der); err == nil {
			inter.AddCert(c)
		}
	}
	_, err = leaf.Verify(x509.VerifyOptions{Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return err == nil
}

// contentSecurityPolicyFor: scripts only from this origin (the QR code and
// chart libraries are served from web/vendor) and blob: (the /command console
// builds its AudioWorklet from a Blob); WebSockets only as wss: on HTTPS.
// 'unsafe-inline' stays in script-src: index.html and the rendered tables
// still use inline on*= handlers (every value placed in one is JSON-encoded
// and attribute-escaped, see jsArg in app.js).
func contentSecurityPolicyFor(https bool) string {
	return contentSecurityPolicyWith(https, nil)
}

// contentSecurityPolicyWith is the policy with extra exact origins the page
// may connect to: the /command console's body cam media servers
// (handset_viewer.go consoleViewerOrigins, validated https origins).
func contentSecurityPolicyWith(https bool, connectOrigins []string) string {
	extra := ""
	for _, o := range connectOrigins {
		extra += " " + o
	}
	connect := "connect-src 'self' ws: wss:" + extra + "; "
	if https {
		connect = "connect-src 'self' wss:" + extra + "; "
	}
	return "default-src 'self'; " +
		"script-src 'self' 'unsafe-inline' blob:; " +
		"style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; " +
		"font-src 'self' data: https://fonts.gstatic.com; " +
		"img-src 'self' data: blob: https:; " +
		"media-src 'self' blob: data:; " +
		connect +
		"worker-src 'self' blob:; " +
		"object-src 'none'; base-uri 'self'; frame-ancestors 'none'; form-action 'self'"
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicyFor(s.requestIsHTTPS(r)))
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		if r.TLS != nil && s.webCerts != nil && s.webCerts.trusted.Load() {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// localAddrs: this machine's own unicast addresses (no loopback, no
// link-local) and host name. A variable so tests can fix it.
var localAddrs = func() []string {
	var out []string
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.IsLoopback() || ipn.IP.IsLinkLocalUnicast() || ipn.IP.IsMulticast() {
				continue
			}
			out = append(out, ipn.IP.String())
		}
	}
	if h, err := os.Hostname(); err == nil && h != "" && !strings.ContainsAny(h, " /") {
		out = append(out, h)
	}
	return out
}

// selfSignedHosts: what the self-signed certificate covers now.
func selfSignedHosts(c *Config) []string {
	return normalizedHosts(append(append([]string(nil), c.TLSHosts...), localAddrs()...))
}

// certFingerprint is the SHA-256 of a PEM certificate file's first
// certificate, as browsers show it (AA:BB:...).
func certFingerprint(path string) string {
	cert, err := tls.LoadX509KeyPair(path, strings.TrimSuffix(path, ".crt")+".key")
	if err != nil || len(cert.Certificate) == 0 {
		return ""
	}
	sum := sha256.Sum256(cert.Certificate[0])
	hx := strings.ToUpper(hex.EncodeToString(sum[:]))
	var parts []string
	for i := 0; i < len(hx); i += 2 {
		parts = append(parts, hx[i:i+2])
	}
	return strings.Join(parts, ":")
}

// pubKeyFingerprint is the SHA-256 of a PEM certificate file's public key
// (SubjectPublicKeyInfo), as Chrome's certificate viewer shows it ("Public
// Key"), AA:BB:...
func pubKeyFingerprint(path string) string {
	cert, err := tls.LoadX509KeyPair(path, strings.TrimSuffix(path, ".crt")+".key")
	if err != nil || len(cert.Certificate) == 0 {
		return ""
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	hx := strings.ToUpper(hex.EncodeToString(sum[:]))
	var parts []string
	for i := 0; i < len(hx); i += 2 {
		parts = append(parts, hx[i:i+2])
	}
	return strings.Join(parts, ":")
}

// warnKeyFileMode: a TLS private key the operator supplied should be
// readable by the server's user only.
func warnKeyFileMode(path string) {
	fi, err := os.Stat(path)
	if err != nil {
		return
	}
	if m := fi.Mode().Perm(); m&0o077 != 0 {
		log.Printf("WARNING: the dashboard's TLS private key %s can be read by other users (mode %04o). Make it readable by the server's user only: chmod 600 %s",
			path, m, path)
	}
}

// watchSelfSignedHosts re-issues the self-signed certificate when this
// machine's addresses change; the reloader picks up the new files.
func (s *Server) watchSelfSignedHosts(every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-s.shutdown:
			return
		case <-t.C:
			if changed, err := refreshSelfSigned(s.config); err != nil {
				log.Printf("TLS: could not re-issue the self-signed certificate: %v", err)
			} else if changed {
				log.Printf("TLS: this machine's addresses changed; new self-signed certificate, fingerprint SHA-256 %s (same key: public key SHA-256 %s)",
					certFingerprint(s.config.TLSCertFile), pubKeyFingerprint(s.config.TLSCertFile))
			}
		}
	}
}
