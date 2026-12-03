// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Log lines about senders that have not signed in.
//
// Anyone can send the UDP port anything, from forged addresses, at any rate.
// One log line per such packet let a stranger fill the journal (and push the
// real sign-in failures out of it, past journald's rate limit). So:
//
//   - Packets that cannot be parsed, a JOIN before sign-in, and sign-ins
//     refused while an address is locked are only counted.
//   - Real sign-in failures ("Auth failed: ...", the lines fail2ban reads)
//     are still written, within a budget: per source address (10 at once,
//     then 10 per 5 minutes, which is more than the lockout lets one address
//     make) and for the whole server (120 at once, then 2 a second). Past
//     the budget they are counted.
//   - Once a minute, when anything was counted, one summary line.

import (
	"fmt"
	"hash/maphash"
	"log"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	preauthParse = iota
	preauthJoin
	preauthLocked
	preauthAuthFail
	preauthOther
	preauthBusy
	preauthPlain
	preauthCats
)

var preauthNames = [preauthCats]string{
	preauthParse:    "unparseable packet(s)",
	preauthJoin:     "packet(s) from addresses that are not signed in",
	preauthLocked:   "sign-in(s) refused while locked out",
	preauthAuthFail: "sign-in failure line(s) not written",
	preauthOther:    "other line(s) not written",
	preauthBusy:     "packet(s) dropped with the queue for them full",
	preauthPlain:    "plaintext packet(s) dropped (outside a secure session)",
}

const (
	preauthLogBuckets   = 4096
	preauthLogSrcBurst  = 10
	preauthLogSrcRate   = 10.0 / 300 // per second
	preauthLogAllBurst  = 120
	preauthLogAllRate   = 2.0
	preauthReportPeriod = time.Minute
)

type preauthLogger struct {
	once   sync.Once
	seed   maphash.Seed
	mu     sync.Mutex
	src    [preauthLogBuckets]tokenBucket
	global tokenBucket
	counts [preauthCats]int64
	last   time.Time        // last summary (or the first event)
	now    func() time.Time // tests
	out    func(string)     // tests; nil = log.Print
}

func (l *preauthLogger) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

func (l *preauthLogger) write(line string) {
	if l.out != nil {
		l.out(line)
		return
	}
	log.Print(line)
}

// count records an event that gets no line of its own.
func (l *preauthLogger) count(cat int) {
	now := l.clock()
	l.mu.Lock()
	l.counts[cat]++
	summary := l.summaryLocked(now)
	l.mu.Unlock()
	if summary != "" {
		l.write(summary)
	}
}

// printf writes a line about ip within the budget, else counts it as cat.
func (l *preauthLogger) printf(cat int, ip net.IP, format string, args ...interface{}) {
	l.once.Do(func() { l.seed = maphash.MakeSeed() })
	now := l.clock()
	ns := monoNanos(now)
	idx := l.bucket(ip)
	l.mu.Lock()
	ok := l.src[idx].take(ns, preauthLogSrcRate, preauthLogSrcBurst)
	if ok {
		ok = l.global.take(ns, preauthLogAllRate, preauthLogAllBurst)
		if !ok {
			l.src[idx].tokens++ // not this source's fault
		}
	}
	if !ok {
		l.counts[cat]++
	}
	summary := l.summaryLocked(now)
	l.mu.Unlock()
	if ok {
		l.write(fmt.Sprintf(format, args...))
	}
	if summary != "" {
		l.write(summary)
	}
}

// flush writes the summary when one is due, without waiting for the next
// event (called from the server's tick).
func (l *preauthLogger) flush() {
	now := l.clock()
	l.mu.Lock()
	summary := ""
	if !l.last.IsZero() {
		summary = l.summaryLocked(now)
	}
	l.mu.Unlock()
	if summary != "" {
		l.write(summary)
	}
}

// lockedRefusal: a sign-in from a locked address or to a guarded account.
// The lock itself was logged when it happened; each refused packet is only
// counted.
func (l *preauthLogger) lockedRefusal() { l.count(preauthLocked) }

func (l *preauthLogger) bucket(ip net.IP) int {
	var h maphash.Hash
	h.SetSeed(l.seed)
	if v4 := ip.To4(); v4 != nil {
		h.Write(v4)
	} else if len(ip) == net.IPv6len {
		h.Write(ip[:8])
	} else {
		h.Write(ip)
	}
	return int(h.Sum64() % preauthLogBuckets)
}

// summaryLocked returns the once-a-minute summary when one is due (and
// resets the counts), else "". Caller holds l.mu.
func (l *preauthLogger) summaryLocked(now time.Time) string {
	if l.last.IsZero() {
		l.last = now
		return ""
	}
	if now.Sub(l.last) < preauthReportPeriod {
		return ""
	}
	l.last = now
	var parts []string
	for i, n := range l.counts {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, preauthNames[i]))
			l.counts[i] = 0
		}
	}
	if len(parts) == 0 {
		return ""
	}
	out := "Unauthenticated UDP traffic in the last minute (not logged one by one):"
	for i, p := range parts {
		if i > 0 {
			out += ","
		}
		out += " " + p
	}
	return out
}

// httpErrorLog takes the web server's own error lines (a TLS handshake that
// failed, a malformed request) into the same budget: anyone on the internet
// can cause them.
type httpErrorLog struct{ s *Server }

func (w httpErrorLog) Write(p []byte) (int, error) {
	w.s.preauthLog.printf(preauthOther, nil, "%s", strings.TrimRight(string(p), "\n"))
	return len(p), nil
}
