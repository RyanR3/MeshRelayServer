// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func loginFrom(h http.Handler, addr, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/api/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = addr
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// slowPasswordCheck makes every dashboard password check take d and counts
// the checks; the right password for "real" is "right-password".
func slowPasswordCheck(t *testing.T, d time.Duration, calls *int64) {
	t.Helper()
	prev := checkDashboardPassword
	checkDashboardPassword = func(pw, hash string) bool {
		atomic.AddInt64(calls, 1)
		time.Sleep(d)
		return checkPassword(pw, hash)
	}
	t.Cleanup(func() { checkDashboardPassword = prev })
}

func freshGate(t *testing.T, g *loginGate) {
	t.Helper()
	prev := webPasswordGate
	webPasswordGate = g
	t.Cleanup(func() { webPasswordGate = prev })
}

// Sign-ins sent all at once from one address cannot try more passwords than
// the wrong-password limit allows: before, every request in a burst passed
// the lock check while the failure count was still zero.
func TestLoginBurstCannotExceedLockout(t *testing.T) {
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(10, 50, 15*time.Minute, 15*time.Minute)
	freshGate(t, newLoginGate(4, 64, 5*time.Second))
	var calls int64
	slowPasswordCheck(t, 20*time.Millisecond, &calls)
	h := s.webHandler()

	var checked int64 // answered "wrong password": the password was checked
	for round := 0; round < 20; round++ {
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rec := loginFrom(h, "198.51.100.7:4000", `{"username":"nosuch","password":"wrong-password-x"}`)
				if rec.Code == http.StatusUnauthorized {
					atomic.AddInt64(&checked, 1)
				}
			}()
		}
		wg.Wait()
	}
	if n := atomic.LoadInt64(&checked); n > 10 {
		t.Fatalf("%d passwords checked from one address, the limit is 10", n)
	}
	if n := atomic.LoadInt64(&calls); n > 10 {
		t.Fatalf("%d password checks from one address, the limit is 10", n)
	}
	if rec := loginFrom(h, "198.51.100.7:4000", `{"username":"nosuch","password":"x"}`); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("address not locked after the burst: %d", rec.Code)
	}
}

// A burst from one address takes at most one of the password-check slots:
// an admin signing in from elsewhere at the same time is not queued behind it.
func TestLoginBurstDoesNotStarveOtherAddresses(t *testing.T) {
	s := newWebTestServer(t)
	s.loginLimit = newSignInGuard(1000, 5000, 15*time.Minute, 15*time.Minute)
	freshGate(t, newLoginGate(4, 64, 5*time.Second))
	// A cheap bcrypt hash: no upgrade on success, quick under -race.
	cheap, _ := bcrypt.GenerateFromPassword([]byte("right-password"), bcrypt.MinCost)
	s.webAdmins[userKey("fire", "real")] = &WebAdmin{Username: "real", Role: "agency_admin", AgencyID: "fire",
		PasswordHash: string(cheap)}

	release := make(chan struct{})
	prev := checkDashboardPassword
	checkDashboardPassword = func(pw, hash string) bool {
		if pw != "right-password" {
			<-release // the attacker's checks hang until the test ends
		}
		return checkPassword(pw, hash)
	}
	t.Cleanup(func() { checkDashboardPassword = prev })
	h := s.webHandler()

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			loginFrom(h, "198.51.100.9:5000", `{"username":"nosuch","password":"guess"}`)
		}()
	}
	time.Sleep(100 * time.Millisecond) // let the burst arrive

	start := time.Now()
	rec := loginFrom(h, "203.0.113.20:6000", `{"agency_id":"fire","username":"real","password":"right-password"}`)
	took := time.Since(start)
	close(release)
	wg.Wait()
	if rec.Code != http.StatusOK {
		t.Fatalf("legitimate sign-in during a burst: %d %s", rec.Code, rec.Body.String())
	}
	if took > time.Second {
		t.Fatalf("legitimate sign-in waited %v behind another address's burst", took)
	}
}

// The queue for the password-check slots is bounded: past it, a request is
// refused at once rather than waiting.
func TestLoginGateQueueIsBounded(t *testing.T) {
	g := newLoginGate(1, 2, 50*time.Millisecond)
	rel, ok := g.slot()
	if !ok {
		t.Fatal("first slot refused")
	}
	defer rel()
	start := time.Now()
	if _, ok := g.slot(); ok {
		t.Fatal("got a slot that was taken")
	}
	if time.Since(start) > time.Second {
		t.Fatal("waited far past the queue time")
	}
	if _, ok := g.reserve("192.0.2.1"); !ok {
		t.Fatal("first reservation refused")
	}
	if _, ok := g.reserve("192.0.2.1"); ok {
		t.Fatal("second reservation for the same address accepted")
	}
	if _, ok := g.reserve("192.0.2.2"); !ok {
		t.Fatal("another address refused")
	}
}
