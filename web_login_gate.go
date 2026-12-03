// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Dashboard password checks: one at a time per address, a few at a time in
// all, and a short, bounded queue.
//
// The wrong-password limit (ratelimit.go) is checked before the password and
// counted after it. When many sign-ins from one address arrived together,
// every one of them passed the check while the count was still zero, so an
// address could try far more passwords than the limit allows. All of them
// then queued for the few bcrypt slots, and a real admin signing in from
// somewhere else waited behind the whole burst.
//
// Now an address holds at most one password check at a time: a second
// sign-in from it while the first is still being checked is refused at once
// (HTTP 429), and the first one's failure is counted before the address can
// try again, so the limit is exact. The bcrypt slots are shared fairly: one
// address can hold only one of them, the queue for them is short, and a
// request that cannot get a slot in time is refused (HTTP 503) instead of
// waiting without end.

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

type loginGate struct {
	mu       sync.Mutex
	inflight map[string]struct{} // guardAddr -> a password check is in progress
	slots    chan struct{}
	waiting  int
	maxWait  int
	wait     time.Duration
}

func newLoginGate(slots, maxWait int, wait time.Duration) *loginGate {
	return &loginGate{inflight: map[string]struct{}{}, slots: make(chan struct{}, slots), maxWait: maxWait, wait: wait}
}

// webPasswordGate guards every dashboard password check (sign-in and the
// change-password page).
var webPasswordGate = newLoginGate(4, 64, 5*time.Second)

// checkDashboardPassword is the password comparison the gate protects; a
// variable so tests can make it slow on purpose.
var checkDashboardPassword = checkPassword

// reserve claims the address's single password check. ok is false when one
// from the same address is still in progress.
func (g *loginGate) reserve(ip string) (release func(), ok bool) {
	addr := guardAddr(ip)
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, busy := g.inflight[addr]; busy {
		return nil, false
	}
	g.inflight[addr] = struct{}{}
	return func() {
		g.mu.Lock()
		delete(g.inflight, addr)
		g.mu.Unlock()
	}, true
}

// slot waits (briefly) for one of the bcrypt slots. ok is false when the
// queue is full or no slot came free in time.
func (g *loginGate) slot() (release func(), ok bool) {
	select {
	case g.slots <- struct{}{}:
		return func() { <-g.slots }, true
	default:
	}
	g.mu.Lock()
	if g.waiting >= g.maxWait {
		g.mu.Unlock()
		return nil, false
	}
	g.waiting++
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.waiting--
		g.mu.Unlock()
	}()
	t := time.NewTimer(g.wait)
	defer t.Stop()
	select {
	case g.slots <- struct{}{}:
		return func() { <-g.slots }, true
	case <-t.C:
		return nil, false
	}
}

// refuseAddrBusy answers a second sign-in from an address whose first is
// still being checked.
func refuseAddrBusy(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "1")
	writeJSONError(w, http.StatusTooManyRequests, "a sign-in from this address is already being checked, try again in a moment")
}

// refuseGateBusy answers when every password-check slot stayed taken.
func refuseGateBusy(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
	writeJSONError(w, http.StatusServiceUnavailable, "the server is busy checking other sign-ins, try again in a few seconds")
}

// foldKey is the account-guard key for typed text: every rune replaced by the
// smallest rune of its case-folding orbit, so two strings that EqualFold
// gives the same key ("ſ" and "s", "K" and the Kelvin sign).
func foldKey(v string) string {
	return strings.Map(func(r rune) rune {
		m := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < m {
				m = f
			}
		}
		return m
	}, v)
}

func isBcryptHash(h string) bool {
	return strings.HasPrefix(h, "$2a$") || strings.HasPrefix(h, "$2b$")
}
