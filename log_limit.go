// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Per-packet log lines, limited.
//
// Several handlers wrote one log line per packet (always-listen lists,
// private texts and direct audio to names not online, channel texts,
// messages to dispatch, JOINs), so one phone sending thousands of packets a
// second wrote megabytes of log a second. Those lines now go through
// logEvery: at most one line per kind and sender every logLimitGap, and the
// next line that is written says how many were left out.

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	logLimitGap  = 10 * time.Second
	logLimitKeys = 8192
)

type logLimiter struct {
	mu sync.Mutex
	m  map[string]*logLimitEntry
}

type logLimitEntry struct {
	last    time.Time
	dropped int
	// names: the first argument (a callsign, usually) of lines left out,
	// up to logLimitNames distinct ones, shown in the next line written.
	names []string
}

// logLimitNames: how many distinct names of left-out lines are listed.
const logLimitNames = 5

// allow: may a line for key be written now, and how many were left out
// since the last one.
func (l *logLimiter) allow(key string, now time.Time) (bool, int) {
	ok, n, _ := l.allowNamed(key, "", now)
	return ok, n
}

// allowNamed is allow that remembers name (when not "") for a line left
// out, and returns the names remembered since the last line written.
func (l *logLimiter) allowNamed(key, name string, now time.Time) (bool, int, []string) {
	ok, n, names, _ := l.allowNamedSince(key, name, now)
	return ok, n, names
}

// allowNamedSince is allowNamed that also returns how long ago the last
// line for key was written (when lines were left out since): the lines left
// out are all from that span, which can be much longer than logLimitGap
// (the next line comes when the next event does).
func (l *logLimiter) allowNamedSince(key, name string, now time.Time) (bool, int, []string, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]*logLimitEntry{}
	}
	e := l.m[key]
	if e == nil {
		if len(l.m) >= logLimitKeys {
			for k, v := range l.m {
				if now.Sub(v.last) > logLimitGap {
					delete(l.m, k)
				}
			}
		}
		e = &logLimitEntry{}
		l.m[key] = e
	}
	if !e.last.IsZero() && now.Sub(e.last) < logLimitGap {
		e.dropped++
		if name != "" && len(e.names) < logLimitNames && !containsString(e.names, name) {
			e.names = append(e.names, name)
		}
		return false, 0, nil, 0
	}
	n, names, since := e.dropped, e.names, time.Duration(0)
	if n > 0 {
		since = now.Sub(e.last)
	}
	e.last, e.dropped, e.names = now, 0, nil
	return true, n, names, since
}

// logSpan: a span for a log line, in whole seconds (at least 1 s).
func logSpan(d time.Duration) string {
	if d < time.Second {
		d = time.Second
	}
	return d.Round(time.Second).String()
}

// logEvery writes the line unless one of the same kind and sender (key)
// was written within logLimitGap.
func (s *Server) logEvery(key, format string, args ...interface{}) {
	s.logEveryNamed(key, "", format, args...)
}

// logEveryNamed is logEvery for a line about callsign name: the names of
// left-out lines are remembered, and the next line written lists up to
// logLimitNames of them, so which callsigns a session used stays in the log.
func (s *Server) logEveryNamed(key, name, format string, args ...interface{}) {
	ok, dropped, names, since := s.logLimit.allowNamedSince(key, name, time.Now())
	if !ok {
		return
	}
	line := fmt.Sprintf(format, args...)
	if dropped > 0 {
		also := ""
		if len(names) > 0 {
			q := make([]string, len(names))
			for i, n := range names {
				q[i] = strconv.Quote(n)
			}
			also = ", among them " + strings.Join(q, ", ")
			if len(names) == logLimitNames {
				also += ", ..."
			}
		}
		// The lines left out came after the previous line written, which
		// may be long ago: say when that was, not logLimitGap.
		line += fmt.Sprintf(" (and %d more like it since the previous one %s ago, not logged%s)", dropped, logSpan(since), also)
	}
	log.Print(line)
}
