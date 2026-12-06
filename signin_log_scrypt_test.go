// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"strings"
	"testing"
	"time"
)

// C-13: a failed dashboard sign-in does not write the typed name to the log
// when it is no account (it is often a password typed into the name box);
// the name of an existing account is still logged, as the operator needs it.
func TestFailedSignInDoesNotLogUnknownTypedName(t *testing.T) {
	prev := checkDashboardPassword
	checkDashboardPassword = func(pw, hash string) bool { return false }
	t.Cleanup(func() { checkDashboardPassword = prev })
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(2, 50, 15*time.Minute, 15*time.Minute)
	freshGate(t, newLoginGate(4, 64, 2*time.Second))
	h := s.webHandler()

	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	secret := "Tr0ub4dor-and-3-horses"
	for i := 0; i < 3; i++ { // the third is refused by the address lock
		loginFrom(h, "198.51.100.30:1", `{"agency_id":"fire","username":"`+secret+`","password":"x-wrong-pass"}`)
	}
	loginFrom(h, "198.51.100.31:1", `{"agency_id":"fire","username":"chief","password":"x-wrong-pass"}`)
	out := logs.String()
	if strings.Contains(out, secret) || strings.Contains(out, secret[:10]) {
		t.Fatalf("the typed name is in the log:\n%s", out)
	}
	if !strings.Contains(out, "22 characters") {
		t.Fatalf("an unknown name is not described by its length:\n%s", out)
	}
	if !strings.Contains(out, `wrong password for "chief" ["fire"]`) {
		t.Fatalf("an existing account's name is not logged:\n%s", out)
	}
}

// C-13: an import file may not ask for an scrypt cost above what exports use
// (2^20 with p 4 made the server allocate over 2 GB before the passphrase
// was even checked).
func TestImportRefusesCostlyScrypt(t *testing.T) {
	src := migSource(t)
	file := exportFile(t, src.s, "", false)
	var env exportEnvelope
	json.Unmarshal(file, &env)
	for name, f := range map[string]func(e *exportEnvelope){
		"2^20":     func(e *exportEnvelope) { e.KDF.N = 1 << 20 },
		"2^18":     func(e *exportEnvelope) { e.KDF.N = 1 << 18 },
		"p 4":      func(e *exportEnvelope) { e.KDF.P = 4 },
		"r 16":     func(e *exportEnvelope) { e.KDF.R = 16 },
		"not pow2": func(e *exportEnvelope) { e.KDF.N = 3 << 15 },
	} {
		e := env
		f(&e)
		b, _ := json.Marshal(e)
		if _, _, err := openExport(b, migPass); err == nil || err == errExportPassphrase {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
	if _, err := exportAEAD(migPass, make([]byte, 16), 1<<20, 8, 4); err == nil {
		t.Fatal("the key derivation itself accepts cost 2^20")
	}
	if _, _, err := openExport(file, migPass); err != nil {
		t.Fatalf("a normal export: %v", err)
	}
}
