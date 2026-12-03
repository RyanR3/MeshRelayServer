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
//   - Bytes: 30 MB at once, then 50 KB a second (180 MB an hour) per login
//     account. A 10-minute Opus recording is about 2 MB. A request over the
//     budget is dropped; the app asks again later.

import (
	"sync"
	"time"
)

const (
	recReqBurst   = 20
	recReqRate    = 0.5 // per second
	recByteBurst  = 30 << 20
	recByteRate   = 50 << 10 // per second
	recStateIdle  = 10 * time.Minute
	recStatesKept = 4096
)

type recFetchSession struct {
	reqs      tokenBucket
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
// streaming when it may.
func (l *recFetchLimits) start(key, account string, n int, req *RecordingAudioRequest, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.sessionLocked(key, now)
	if st.streaming {
		cp := *req
		st.pending = &cp
		return false
	}
	b := l.accounts[account]
	if b == nil {
		b = &tokenBucket{}
		l.accounts[account] = b
	}
	l.acctSeen[account] = now
	if !b.takeN(monoNanos(now), recByteRate, recByteBurst, float64(n)) {
		return false
	}
	st.streaming = true
	return true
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
