// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// A byte budget for large replies a phone asks for that are not counted
// elsewhere: the roster v2 FULL sent on request (0x48) and the names on a
// channel (0x4C, channel_members.go). Recording audio has its own budget
// (recording_limits.go).
//
// A FULL on request was limited to one per 5 s per callsign record, but its
// size depends on the agency (and on how many units an account puts
// online), so many sessions of one account asking every 5 s made the server
// send far more than it was sent. Each session has its own budget,
// rosterReplyBurst bytes at once, then rosterReplyRate a second, so one
// phone of a shared login cannot spend what its colleagues need; a login
// account as a whole has a much higher ceiling (rosterAcctBurst, then
// rosterAcctRate a second) that only protects the server. A FULL of a
// 5,000-unit agency is about 100 KB, and an app asks only when its roster
// is out of step, so a real phone never comes near either. Over a budget
// the FULL is not dropped: it is sent when the budget has refilled (the
// phone also keeps getting the periodic digest). The FULL a phone gets at
// sign-in is not counted.

import (
	"sync"
	"time"
)

const (
	rosterReplyBurst = 512 << 10 // bytes, per session
	rosterReplyRate  = 8 << 10   // bytes per second, per session
	rosterAcctBurst  = 8 << 20   // bytes, per login account
	rosterAcctRate   = 128 << 10 // bytes per second, per login account
	largeReplyKeys   = 10000
)

type largeReplyBudget struct {
	mu sync.Mutex
	m  map[string]*largeReplyAcct
}

type largeReplyAcct struct {
	tokens float64
	last   time.Time
}

// wait: how long until the session (key) and its account may be sent
// another reply; 0 = now.
func (b *largeReplyBudget) wait(session, account string, now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	w := time.Duration(0)
	if t := b.refillLocked("s|"+session, now, rosterReplyBurst, rosterReplyRate).tokens; t <= 0 {
		w = time.Duration((1 - t) / rosterReplyRate * float64(time.Second))
	}
	if t := b.refillLocked("a|"+account, now, rosterAcctBurst, rosterAcctRate).tokens; t <= 0 {
		w = max(w, time.Duration((1-t)/rosterAcctRate*float64(time.Second)))
	}
	return w
}

// charge: n bytes were sent to the session and its account (a budget may
// go below zero: the next reply waits until it has refilled).
func (b *largeReplyBudget) charge(session, account string, n int, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refillLocked("s|"+session, now, rosterReplyBurst, rosterReplyRate).tokens -= float64(n)
	b.refillLocked("a|"+account, now, rosterAcctBurst, rosterAcctRate).tokens -= float64(n)
}

func (b *largeReplyBudget) refillLocked(account string, now time.Time, burst, rate float64) *largeReplyAcct {
	if b.m == nil {
		b.m = map[string]*largeReplyAcct{}
	}
	a := b.m[account]
	if a == nil {
		if len(b.m) >= largeReplyKeys {
			for k, v := range b.m {
				if now.Sub(v.last) > time.Hour {
					delete(b.m, k)
				}
			}
		}
		a = &largeReplyAcct{tokens: burst, last: now}
		b.m[account] = a
	}
	if el := now.Sub(a.last).Seconds(); el > 0 {
		a.tokens += el * rate
		if a.tokens > burst {
			a.tokens = burst
		}
	}
	a.last = now
	return a
}
