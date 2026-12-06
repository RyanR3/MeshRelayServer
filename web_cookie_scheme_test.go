// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// D-08: the session cookie's Secure flag follows the scheme the browser
// really used: HTTPS here, or HTTPS at a trusted proxy (X-Forwarded-Proto
// from that proxy only). Plain HTTP, or the header from anyone else, gives
// a cookie without Secure (a Secure cookie would not come back over HTTP).
func TestD08SessionCookieSecureFollowsScheme(t *testing.T) {
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(100, 100, time.Minute, time.Minute)
	hash, _ := hashPasswordSecure("right-password")
	s.webAdmins[userKey("fire", "chief2")] = &WebAdmin{Username: "chief2", AgencyID: "fire", Role: "agency_admin", PasswordHash: hash}
	h := s.webHandler()
	login := func(remote string, tlsOn bool, xfp string) *http.Cookie {
		t.Helper()
		req := httptest.NewRequest("POST", "/api/login", strings.NewReader(`{"username":"chief2","password":"right-password","agency_id":"fire"}`))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = remote + ":40000"
		if tlsOn {
			req.TLS = &tls.ConnectionState{}
		}
		if xfp != "" {
			req.Header.Set("X-Forwarded-Proto", xfp)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("login = %d %s", rec.Code, rec.Body)
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == "session" {
				return c
			}
		}
		t.Fatal("no session cookie")
		return nil
	}
	if c := login("198.51.100.7", false, ""); c.Secure {
		t.Error("plain HTTP: Secure cookie (the browser would never send it back)")
	}
	if c := login("198.51.100.7", false, "https"); c.Secure {
		t.Error("X-Forwarded-Proto from an untrusted address was believed")
	}
	if c := login("198.51.100.7", true, ""); !c.Secure {
		t.Error("HTTPS: cookie without Secure")
	}
	s.config.TrustProxy = true
	if c := login("127.0.0.1", false, "https"); !c.Secure {
		t.Error("HTTPS at the trusted proxy: cookie without Secure")
	}
	if c := login("127.0.0.1", false, "http"); c.Secure {
		t.Error("plain HTTP at the trusted proxy: Secure cookie")
	}
}
