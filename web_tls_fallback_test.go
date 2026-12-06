// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"crypto/tls"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// T-D8: a damaged certificate or key the operator supplied made the whole
// server exit (phones included; under systemd, for ever). Now the dashboard
// starts with a temporary in-memory certificate (HTTPS, never plain HTTP),
// raises a notice, and takes the files as soon as they are repaired.
func TestTD8DamagedOperatorCertDoesNotStopServer(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "own.crt"), filepath.Join(dir, "own.key")
	writeTestCert(t, certFile, keyFile, "operator")
	key, _ := os.ReadFile(keyFile)
	os.WriteFile(keyFile, key[:len(key)/2], 0o600) // a renewal that stopped half-way
	defer webTLSFallback.Store("")

	s := newWebTestServer(t)
	s.config.TLSCertFile, s.config.TLSKeyFile = certFile, keyFile
	if cn := startWebServedCN(t, s); !strings.Contains(cn, "temporary") {
		t.Fatalf("served certificate %q", cn)
	}
	if n := selfSignedNotices(); len(n) == 0 || n[0].ID != "web_tls_fallback" || !strings.Contains(n[0].Text, absPath(keyFile)) {
		t.Fatalf("notice: %+v", n)
	}

	// The operator repairs the files: used without a restart, notice gone.
	r, err := fallbackCertReloader(s.config, os.ErrInvalid)
	if err != nil {
		t.Fatal(err)
	}
	writeTestCert(t, certFile, keyFile, "operator")
	later := time.Now().Add(time.Minute)
	os.Chtimes(certFile, later, later)
	os.Chtimes(keyFile, later, later)
	r.lastCheck = time.Time{}
	if got := leafCN(t, r); got != "operator" {
		t.Fatalf("after repair: %q", got)
	}
	if n := selfSignedNotices(); len(n) != 0 {
		t.Fatalf("notice after repair: %+v", n)
	}
}

// T-D8: the built-in certificate's key path taken by a folder made the
// server exit too.
func TestTD8BuiltInKeyFolderDoesNotStopServer(t *testing.T) {
	dir := t.TempDir()
	old, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(old)
	defer webTLSFallback.Store("")
	os.MkdirAll(filepath.Join(selfSignedDir, "selfsigned.key"), 0o700)
	s := newWebTestServer(t)
	s.config.TLSSelfSigned = true
	if cn := startWebServedCN(t, s); !strings.Contains(cn, "temporary") {
		t.Fatalf("served certificate %q", cn)
	}
	if n := selfSignedNotices(); len(n) == 0 || n[0].ID != "web_tls_fallback" {
		t.Fatalf("notice: %+v", n)
	}
}

// startWebServedCN runs StartWeb on a free loopback port and returns the
// common name of the certificate it serves. The listener lives until the
// test binary ends (StartWeb keeps no handle to stop it).
func startWebServedCN(t *testing.T, s *Server) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	s.config.WebBind, s.config.WebPort = "127.0.0.1", port
	done := make(chan error, 1)
	go func() { done <- s.StartWeb() }()
	addr := "127.0.0.1:" + strconv.Itoa(port)
	for i := 0; i < 200; i++ {
		select {
		case err := <-done:
			t.Fatalf("the dashboard did not start (the server would exit): %v", err)
		default:
		}
		conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true})
		if err == nil {
			cn := conn.ConnectionState().PeerCertificates[0].Subject.CommonName
			conn.Close()
			return cn
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no HTTPS on the dashboard port")
	return ""
}
