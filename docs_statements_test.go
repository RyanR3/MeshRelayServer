// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"os"
	"strings"
	"testing"
)

// T-D9: statements in the operator documents that did not match what the
// server does. Each log phrase the alert table names must be one the code
// writes; the upgrade from a server that never had an identity key is
// described; build.sh names the dashboard's real address.
func TestTD9DocumentStatementsMatchTheCode(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	deploy, upgrading, build := read("DEPLOYMENT.md"), read("docs/UPGRADING-old-sign-in-removal.md"), read("build.sh")
	code := read("identity_guard.go") + read("store_guard.go") + read("web_tls_fallback.go")
	for _, phrase := range []string{
		"was present: this server now uses identity key", // the override file
		"there was no server identity key, no record of one",
		"held in memory only",
		"WARNING: TLS: %s",
	} {
		if !strings.Contains(code, phrase) {
			t.Errorf("the code no longer logs %q", phrase)
		}
	}
	for _, phrase := range []string{
		"`was present: this server now uses identity key`",
		"`there was no server identity key, no record of one`",
		"`WARNING: TLS: The dashboard's TLS certificate`",
	} {
		if !strings.Contains(deploy, phrase) {
			t.Errorf("DEPLOYMENT.md does not name %s", phrase)
		}
	}
	if strings.Contains(deploy, "still stops the dashboard from starting") {
		t.Error("DEPLOYMENT.md still says a damaged supplied certificate stops the dashboard")
	}
	if strings.Contains(deploy, "does not belong to `tls/selfsigned.crt`, the server makes a new pair at start") {
		t.Error("DEPLOYMENT.md still promises a notice for a built-in key that does not fit its certificate")
	}
	if !strings.Contains(upgrading, "## Upgrading from a server older than v4.7.0") {
		t.Error("the upgrade notes do not cover a server that never had an identity key")
	}
	if strings.Contains(build, "8443") {
		t.Error("build.sh names a dashboard address the server does not use")
	}
}

// U-D4, U-D5, U-D6: the update.sh paragraph says what the script does not
// do (a SIGKILL, a backup swapped after the check), how to give the program
// back to the service account for the Update button, and the upgrade note
// names the versions a key is created for.
func TestUD6UpdateAndUpgradeStatements(t *testing.T) {
	read := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	deploy, upgrading := read("DEPLOYMENT.md"), read("docs/UPGRADING-old-sign-in-removal.md")
	for _, phrase := range []string{"sudo chown -h ptt:ptt /path/to/install/ptt-server", "SIGKILL", "sudo systemctl start ptt-server",
		"between that check and the copy"} {
		if !strings.Contains(deploy, phrase) {
			t.Errorf("DEPLOYMENT.md does not say %q", phrase)
		}
	}
	if strings.Contains(deploy, "starts the service again if anything fails") {
		t.Error("DEPLOYMENT.md still says update.sh starts the service again if anything fails")
	}
	if !strings.Contains(upgrading, "v4.7.0 to v4.14.0") || strings.Contains(upgrading, "from v4.7.0 or later that lost its key") {
		t.Error("the upgrade note does not name v4.7.0 to v4.14.0")
	}
}
