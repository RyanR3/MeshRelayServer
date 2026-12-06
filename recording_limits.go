// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Limits on what a phone can pull from the server's recordings (0x33 list
// requests, 0x35 recording audio). A 61-byte request used to start a stream
// of a whole recording, any number at once, with no limit: about 500 bytes
// out for each byte in. Now:
//   - Requests: 20 at once, then one per 2 seconds, per session (address).
//     An app asks once to play a recording and a few more times for chunks
//     it missed.
//   - One audio stream per session at a time. A request that arrives while
//     one runs waits for it to end (only the newest such request waits;
//     older ones are dropped).
//   - Bytes (of recording audio; packet headers and encryption add a few
//     percent on the wire): 8 MiB at once, then 20 KiB a second (72 MiB an hour) per
//     session, so one phone of a shared login pulling recordings without
//     pause never spends what its colleagues play. A 10-minute Opus
//     recording is about 2 MB, so a phone opening History plays some 40
//     minutes of audio at once and then several times faster than it can
//     be listened to. Per login account, a much higher ceiling only
//     protects the server (what all its sessions together can make it
//     send, to themselves or, with a forged source address, to someone
//     else): 64 MiB at once, then 160 KiB a second. A request over a budget
//     is not served and the phone is told, at most once a minute, when it
//     can play again.

import (
	"sync"
	"time"
)

const (
	recReqBurst   = 20
	recReqRate    = 0.5 // per second
	recByteBurst  = 8 << 20
	recByteRate   = 20 << 10 // per second
	recStateIdle  = 10 * time.Minute
	recStatesKept = 4096
)

// Per login account: the server's ceiling over all its sessions.
const (
	recAcctByteBurst = 64 << 20
	recAcctByteRate  = 160 << 10 // per second
)

type recFetchSession struct {
	reqs      tokenBucket
	bytes     tokenBucket
	streaming bool
	pending   *RecordingAudioRequest
	last      time.Time
}

type recFetchLimits struct {
	mu       sync.Mutex
	sessions map[string]*recFetchSession // address -> its requests and stream
	accounts map[string]*tokenBucket     // login account -> byte budget
	acctSeen map[string]time.Time
}

func (l *recFetchLimits) sessionLocked(key string, now time.Time) *recFetchSession {
	if l.sessions == nil {
		l.sessions = map[string]*recFetchSession{}
		l.accounts = map[string]*tokenBucket{}
		l.acctSeen = map[string]time.Time{}
	}
	st := l.sessions[key]
	if st == nil {
		if len(l.sessions) >= recStatesKept {
			for k, v := range l.sessions {
				if !v.streaming && now.Sub(v.last) > recStateIdle {
					delete(l.sessions, k)
				}
			}
			for k, t := range l.acctSeen {
				if now.Sub(t) > recStateIdle {
					delete(l.accounts, k)
					delete(l.acctSeen, k)
				}
			}
		}
		st = &recFetchSession{}
		l.sessions[key] = st
	}
	st.last = now
	return st
}

// request: one request from a session. False when it is over the request
// rate, or (for audio, req != nil) when a stream is running: then it waits
// as the session's pending request.
func (l *recFetchLimits) request(key string, req *RecordingAudioRequest, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.sessionLocked(key, now)
	if !st.reqs.take(monoNanos(now), recReqRate, recReqBurst) {
		return false
	}
	if req != nil && st.streaming {
		cp := *req
		st.pending = &cp
		return false
	}
	return true
}

// start: may a stream of n bytes for account begin now? Marks the session
// streaming when it may. overBudget: refused for the session's or the
// account's byte budget (the phone is told), not because a stream runs.
func (l *recFetchLimits) start(key, account string, n int, req *RecordingAudioRequest, now time.Time) (ok, overBudget bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.sessionLocked(key, now)
	if st.streaming {
		cp := *req
		st.pending = &cp
		return false, false
	}
	b := l.accounts[account]
	if b == nil {
		b = &tokenBucket{}
		l.accounts[account] = b
	}
	l.acctSeen[account] = now
	mono := monoNanos(now)
	// The session's own budget first, then the account's ceiling; a
	// refusal by the second gives the session its bytes back.
	if !st.bytes.takeN(mono, recByteRate, recByteBurst, float64(n)) {
		return false, true
	}
	if !b.takeN(mono, recAcctByteRate, recAcctByteBurst, float64(n)) {
		st.bytes.tokens += float64(n)
		return false, true
	}
	st.streaming = true
	return true, false
}

// finish: the session's stream ended. Returns the request that waited for
// it, if any.
func (l *recFetchLimits) finish(key string) *RecordingAudioRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.sessions[key]
	if st == nil {
		return nil
	}
	st.streaming = false
	next := st.pending
	st.pending = nil
	return next
}
