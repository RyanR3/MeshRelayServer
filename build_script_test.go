// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// T-D4: build.sh signed a tree with uncommitted changes, with any key
// (servers then refused the release), and for whichever of several tags on
// one commit git describe chose. Its signing_preflight is run here for real,
// in a scratch repository with a scratch key, without building anything.
func TestTD4BuildScriptSigningPreflight(t *testing.T) {
	for _, tool := range []string{"bash", "git", "openssl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	if out, _ := exec.Command("openssl", "version").Output(); !regexp.MustCompile(`^OpenSSL [3-9]`).Match(out) {
		t.Skipf("needs OpenSSL 3 or later, found %s", out)
	}
	src, err := os.ReadFile("build.sh")
	if err != nil {
		t.Fatal(err)
	}
	fn := regexp.MustCompile(`(?ms)^signing_preflight\(\) \{.*?^\}\n`).Find(src)
	if fn == nil {
		t.Fatal("build.sh has no signing_preflight function")
	}
	dir := t.TempDir()
	fnFile := filepath.Join(t.TempDir(), "preflight.sh")
	os.WriteFile(fnFile, fn, 0o600)
	run := func(env []string, name string, args ...string) (string, error) {
		c := exec.Command(name, args...)
		c.Dir = dir
		c.Env = append(append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"), env...)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	must := func(name string, args ...string) string {
		out, err := run(nil, name, args...)
		if err != nil {
			t.Fatalf("%s %v: %v %s", name, args, err, out)
		}
		return out
	}
	key, other := filepath.Join(t.TempDir(), "k.pem"), filepath.Join(t.TempDir(), "o.pem")
	must("openssl", "genpkey", "-algorithm", "ed25519", "-out", key)
	must("openssl", "genpkey", "-algorithm", "ed25519", "-out", other)
	pubOf := func(k string) string {
		out, err := exec.Command("bash", "-c", `openssl pkey -in "$1" -pubout -outform DER | tail -c 32 | base64 | tr -d '\n'`, "x", k).Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	setKey := func(k string) {
		os.WriteFile(filepath.Join(dir, "updater.go"), []byte("package main\n\nvar releaseSigningPublicKey = \""+k+"\"\n"), 0o644)
	}
	commit := func() {
		must("git", "add", "-A")
		must("git", "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "x")
	}
	must("git", "init", "-q")
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("SHA256SUMS.sig\n"), 0o644)
	setKey(pubOf(key))
	commit()

	preflight := func(tag string, signingKey string) (string, string, error) {
		out, err := run([]string{"MESHRELAY_SIGNING_KEY=" + signingKey, "RELEASE_TAG=" + tag}, "bash", "-c",
			`. "$1"; signing_preflight && echo "TAG=$RELEASE_TAG"`, "x", fnFile)
		m := regexp.MustCompile(`TAG=(\S*)`).FindStringSubmatch(out)
		if m == nil {
			return out, "", err
		}
		return out, m[1], err
	}
	refused := func(what, want, tag, k string) {
		t.Helper()
		out, got, err := preflight(tag, k)
		if err == nil || got != "" || !strings.Contains(out, want) {
			t.Fatalf("%s: not refused (tag %q, err %v): %s", what, got, err, out)
		}
	}

	refused("no tag at the commit", "no tag points at", "", key)
	must("git", "tag", "v4.16.2")
	if out, got, err := preflight("", key); err != nil || got != "v4.16.2" {
		t.Fatalf("one tag, right key: %v %s", err, out)
	}
	// Uncommitted change, untracked file: refused.
	os.WriteFile(filepath.Join(dir, "updater.go"), []byte("package main\n\nvar releaseSigningPublicKey = \""+pubOf(key)+"\" // edited\n"), 0o644)
	refused("uncommitted change", "uncommitted or untracked", "", key)
	must("git", "checkout", "--", "updater.go")
	os.WriteFile(filepath.Join(dir, "extra.go"), []byte("package main\n"), 0o644)
	refused("untracked file", "uncommitted or untracked", "", key)
	os.Remove(filepath.Join(dir, "extra.go"))
	// An ignored build output does not count.
	os.WriteFile(filepath.Join(dir, "SHA256SUMS.sig"), []byte("x"), 0o644)
	if out, _, err := preflight("", key); err != nil {
		t.Fatalf("ignored signature file refused: %s", out)
	}
	// Another key than the one built in: refused.
	refused("wrong key", "is not the release signing key built into updater.go", "", other)
	// Several tags: refused unless one is named, and the named one is used.
	must("git", "tag", "v4.16.20")
	must("git", "tag", "v4.16.3")
	refused("several tags", "several tags point at", "", key)
	if out, got, err := preflight("v4.16.3", key); err != nil || got != "v4.16.3" {
		t.Fatalf("named tag: %q %v %s", got, err, out)
	}
	refused("a tag not at the commit", "does not point at", "v4.16.4", key)
	// Key change period: either of two built-in keys is accepted.
	setKey(pubOf(other) + "," + pubOf(key))
	commit()
	must("git", "tag", "v4.17.0")
	if out, _, err := preflight("", key); err != nil {
		t.Fatalf("second of two built-in keys: %s", out)
	}
	// LibreSSL first in PATH: refused with the reason.
	bin := t.TempDir()
	os.WriteFile(filepath.Join(bin, "openssl"), []byte("#!/bin/sh\necho 'LibreSSL 3.3.6'\n"), 0o755)
	out, err := run([]string{"MESHRELAY_SIGNING_KEY=" + key, "PATH=" + bin + ":" + os.Getenv("PATH")}, "bash", "-c", `. "$1"; signing_preflight`, "x", fnFile)
	if err == nil || !strings.Contains(out, "OpenSSL 3 or later") {
		t.Fatalf("LibreSSL: %v %s", err, out)
	}

	// build.sh calls it before building, takes --tag, and ignores the
	// signature file in git.
	s := string(src)
	if i, j := strings.Index(s, "signing_preflight || exit 1"), strings.Index(s, "go build"); i < 0 || j < 0 || i > j {
		t.Fatal("build.sh does not run signing_preflight before building")
	}
	if !strings.Contains(s, `--tag) RELEASE_TAG="$2"`) {
		t.Fatal("build.sh takes no --tag")
	}
	if gi, _ := os.ReadFile(".gitignore"); !strings.Contains(string(gi), "SHA256SUMS.sig") {
		t.Fatal(".gitignore lacks SHA256SUMS.sig")
	}
}
