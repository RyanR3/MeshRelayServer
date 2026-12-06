// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// A new install serves the dashboard over HTTPS with the built-in
// self-signed certificate, opens the dashboard port to local networks only,
// prints the certificate fingerprint, and no longer tells operators to
// forward the dashboard.
func TestInstallDefaultsToHTTPSAndNoDashboardForward(t *testing.T) {
	b, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, `"tls_self_signed": true`) {
		t.Error("a new config.json does not enable the self-signed HTTPS")
	}
	if regexp.MustCompile(`(?i)TCP 8080[^\n]*Web dashboard \(required`).MatchString(src) {
		t.Error("install.sh still tells operators to forward the dashboard port")
	}
	if regexp.MustCompile(`ufw allow 8080/tcp`).MatchString(src) {
		t.Error("install.sh opens the dashboard to every address")
	}
	if !strings.Contains(src, "-fingerprint -sha256") {
		t.Error("install.sh does not print the certificate fingerprint")
	}
	if !strings.Contains(src, "Do NOT forward the dashboard") {
		t.Error("install.sh does not warn against forwarding the dashboard")
	}
}

// Release builds: reproducible flags on every target, no cgo for Linux.
func TestBuildScriptReproducible(t *testing.T) {
	b, err := os.ReadFile("build.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	for _, want := range []string{"-trimpath", "-buildvcs=false",
		"CGO_ENABLED=0 GOOS=linux GOARCH=amd64", "CGO_ENABLED=0 GOOS=linux GOARCH=arm64"} {
		if !strings.Contains(src, want) {
			t.Errorf("build.sh lacks %q", want)
		}
	}
	for _, line := range strings.Split(src, "\n") {
		if strings.Contains(line, "go build") && !strings.HasPrefix(strings.TrimSpace(line), "#") &&
			!strings.Contains(line, "BUILD_FLAGS") {
			t.Errorf("a build without the release flags: %s", strings.TrimSpace(line))
		}
	}
}

// Docker IP mode (self-signed HTTPS, nothing in front): proxy headers are
// not believed, whatever MESHRELAY_TRUST_PROXY says.
func TestSelfServedTLSIgnoresProxyHeaders(t *testing.T) {
	c := &Config{TLSSelfSigned: true, TrustProxy: true, TrustedProxies: []string{"gateway"}}
	noProxyWhenSelfServing(c)
	if c.TrustProxy {
		t.Fatal("proxy headers trusted although the server terminates its own TLS")
	}
	c = &Config{TLSSelfSigned: true, TrustProxy: true, TLSCertFile: "/etc/ssl/own.pem"}
	noProxyWhenSelfServing(c)
	if !c.TrustProxy {
		t.Fatal("an operator certificate behind a proxy lost its proxy trust")
	}
	c = &Config{TrustProxy: true} // domain mode, Caddy in front
	noProxyWhenSelfServing(c)
	if !c.TrustProxy {
		t.Fatal("proxy mode was turned off")
	}
}

// The service user install.sh makes is a system account with no login, and
// its only sudo right is restarting its own service (for the updater).
func TestInstallServiceUserHasNoSudo(t *testing.T) {
	b, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, "useradd --system --no-create-home") || !strings.Contains(src, "nologin") {
		t.Error("the service user is not a no-login system account")
	}
	sudo := regexp.MustCompile(`(?m)^\s*echo "\$\{SERVICE_USER\} ALL=\(root\) NOPASSWD: ([^"]*)" > "\$SUDOERS_FILE"$`).FindStringSubmatch(src)
	if sudo == nil || sudo[1] != "/usr/bin/systemctl restart ${SERVICE_NAME}" {
		t.Fatalf("sudo rule for the service user: %v", sudo)
	}
	if strings.Count(src, "NOPASSWD") != 1 || strings.Contains(src, "usermod -aG sudo") {
		t.Error("the service user gets more sudo rights")
	}
	for _, doc := range []string{"README.md", "DEPLOYMENT.md", "QUICKSTART.md"} {
		d, _ := os.ReadFile(doc)
		if !strings.Contains(string(d), "docs/HARDENING.md") {
			t.Errorf("%s does not link the hardening checklist", doc)
		}
	}
	if _, err := os.Stat("ptt-server.service.d/hardening.conf.example"); err != nil {
		t.Error("the sandbox drop-in example is missing")
	}
}
