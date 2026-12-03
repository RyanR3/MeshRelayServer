// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"net"
	"testing"
	"time"
)

// What every client sends today and will send, classified by kind.
func TestClientNameKinds(t *testing.T) {
	cases := []struct {
		name, kind, version, behaviour string
	}{
		{"atak-plugin", "atak-plugin", "[]", clientATAKPlugin},
		{"atak-plugin 1.5", "atak-plugin", "[1 5]", clientATAKPlugin},
		{"ios", "ios", "[]", clientText},
		{"ios 1.0.1", "ios", "[1 0 1]", clientText},
		{"android 4.4.0", "android", "[4 4 0]", clientText},
		{"android 4.3.0", "android", "[4 3 0]", clientText},
		{"android/4.4.0", "android", "[4 4 0]", clientText},
		{"Android 4.4.0-rc1", "android", "[4 4 0]", clientText},
		{"gateway-app 1.7", "gateway-app", "[1 7]", clientUnknown},
		{"gateway-app", "gateway-app", "[]", clientUnknown},
		{"pi-bridge", "pi-bridge", "[]", clientUnknown},
		{"meshpttd 1.5.0", "meshpttd", "[1 5 0]", clientUnknown},
		{"", "", "[]", clientUnknown},
		{"android junk", "android", "[]", clientText},
	}
	s := &Server{clients: map[string]*Client{}, authSessions: map[string]authSession{}}
	for i, c := range cases {
		kind, ver := parseClientName(c.name)
		if kind != c.kind || fmt.Sprint(ver) != c.version {
			t.Errorf("%q: kind %q version %v", c.name, kind, ver)
		}
		addr := &net.UDPAddr{IP: net.IPv4(10, 1, 0, 1), Port: 9000 + i}
		s.authSessions[addr.String()] = authSession{client: c.name}
		if got := s.clientKindLocked(&Client{Username: "u", Addr: addr}); got != c.behaviour {
			t.Errorf("%q: behaves as %q, want %q", c.name, got, c.behaviour)
		}
	}
}

// An app below the operator's minimum is told to update, after proving its
// password; it is not a failed sign-in.
func TestMinimumClientVersion(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "bob", "bob-password-123")
	s.config.MinClientVersions = map[string]string{"android": "4.4.0", "ios": "1.2"}
	s.pttAuthLimit = newSignInGuard(5, 50, 5*time.Minute, 5*time.Minute)
	try := func(client string, port int) (byte, string) {
		p := &secPhone{t: t, s: s, sink: sink, addr: udp(port), client: client}
		st := p.signIn("bob", "a1", "bob-password-123")
		return st, p.msg
	}
	const want = "This server needs MeshRelay 4.4.0 or later. Update MeshRelay."
	for i := 0; i < 8; i++ { // more than the lockout allows, were they failures
		if st, msg := try("android 4.3.0", 7600+i); st == 1 || msg != want {
			t.Fatalf("old Android: status %d %q", st, msg)
		}
	}
	for _, ok := range []string{"android 4.4.0", "android 4.10.1", "ios", "ios 1.2.0", "atak-plugin", "pi-bridge", "meshpttd 1.0.0", ""} {
		if st, msg := try(ok, 7700+len(ok)); st != 1 {
			t.Fatalf("%q refused: %q", ok, msg)
		}
	}
	if st, msg := try("ios 1.1.9", 7801); st == 1 || msg != "This server needs MeshRelay 1.2 or later. Update MeshRelay." {
		t.Fatalf("old iOS: %d %q", st, msg)
	}
	// A wrong password is still a wrong password.
	p := &secPhone{t: t, s: s, sink: sink, addr: udp(7802), client: "android 4.3.0"}
	if p.signIn("bob", "a1", "wrong") == 1 || p.msg != "Invalid username or password" {
		t.Fatalf("wrong password from an old app: %q", p.msg)
	}
	// Apps that send no version: refused only when the operator says so.
	s.config.RefuseUnversionedClients = true
	if st, _ := try("ios", 7803); st == 1 {
		t.Fatal("an unversioned iOS app was let in with refuse_unversioned_clients")
	}
	if st, _ := try("atak-plugin", 7804); st != 1 {
		t.Fatal("the ATAK plugin is never version-checked")
	}
	if st, _ := try("", 7805); st != 1 {
		t.Fatal("an empty client name is not an Android or iOS app")
	}
	// Off: everyone in.
	s.config.MinClientVersions = nil
	if st, _ := try("android 1.0.0", 7806); st != 1 {
		t.Fatal("refused with no minimum set")
	}
}

func TestMinClientVersionsSetting(t *testing.T) {
	var c Config
	for _, bad := range []string{`{"atak-plugin": "1.0"}`, `{"android": "latest"}`, `{"android": "4.4.0-beta"}`, `"4.4.0"`} {
		if setMinClientVersions(&c, []byte(bad)) == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	if err := setMinClientVersions(&c, []byte(`{"Android": " 4.4.0 ", "ios": ""}`)); err != nil || len(c.MinClientVersions) != 1 || c.MinClientVersions["android"] != "4.4.0" {
		t.Fatalf("%v %v", err, c.MinClientVersions)
	}
	if setMinClientVersions(&c, []byte(`null`)); c.MinClientVersions != nil {
		t.Fatal("null does not clear")
	}
}
