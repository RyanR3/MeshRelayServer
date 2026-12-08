// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Limits on what a dispatch console can make the server keep or do.
//
// A console's JSON commands (status, message, read, monitor, channel, ...)
// are a person clicking: a few a second at most. A console that sends more is
// a script, and each command can grow a table, write a log line or send a
// packet, so they are held to a rate per ACCOUNT (one bucket for every
// session and socket of the account: opening another tab or signing in again
// does not refill it). Audio frames are not counted, push-to-talk (press
// and release) always goes through (a dropped release held the floor, a
// dropped press lost the dispatcher's words), and a refused command is
// reported on the console (consoleRefusedNotice), never dropped silently.
//
// Unit status and waiting messages are kept only for units that exist (an
// account of the agency, or a unit connected now), and waiting messages are
// shared out per agency and per console account, so one agency cannot fill
// the table another agency's messages wait in.

import (
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"
)

const (
	// consoleCmdRate commands a second, after a burst of consoleCmdBurst.
	consoleCmdRate  = 10.0
	consoleCmdBurst = 60.0

	// unitStatusMax: units with a status kept, server-wide. Only units that
	// exist get one, so this is a backstop far above any real fleet.
	unitStatusMax = 50000

	// Waiting messages for offline units (see consoleSendMessage):
	// pendingUnitsPerAgency units of one agency with messages waiting, and
	// pendingPerAccount messages waiting from one console account. The
	// server-wide pendingUnitsMax (dispatch_ops.go) stays as a memory bound.
	pendingUnitsPerAgency = 2000
	pendingPerAccount     = 2000
)

type cmdBucket struct {
	mu      sync.Mutex
	tokens  float64
	last    time.Time
	dropped int
	logged  time.Time
}

// consoleCmdBuckets: account key -> *cmdBucket. One per account that has
// opened a console; never removed, so reconnecting does not refill it.
var consoleCmdBuckets sync.Map

// consoleCommandAllowed takes one command from the account's bucket. A
// refusal is logged at most once every 10 s per account, with how many were
// dropped.
func consoleCommandAllowed(account string, now time.Time) bool {
	v, _ := consoleCmdBuckets.LoadOrStore(account, &cmdBucket{tokens: consoleCmdBurst, last: now})
	b := v.(*cmdBucket)
	b.mu.Lock()
	defer b.mu.Unlock()
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens += el * consoleCmdRate
		if b.tokens > consoleCmdBurst {
			b.tokens = consoleCmdBurst
		}
	}
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	b.dropped++
	if now.Sub(b.logged) >= 10*time.Second {
		log.Printf("Dispatch console %q: more than %d commands a second, %d dropped", clipUTF8(account, 80), int(consoleCmdRate), b.dropped)
		b.logged, b.dropped = now, 0
	}
	return false
}

// consoleRefusedNotice: what the console is told when one of its commands
// was over the rate (consoleCommandAllowed), or nil to say nothing this
// time. A refused text message is always reported (with its start, so the
// dispatcher knows which one to send again); other commands at most once a
// second per connection (last: that connection's time of the last one).
func consoleRefusedNotice(last *time.Time, cmd, text string, now time.Time) []byte {
	if cmd != "message" && now.Sub(*last) < time.Second {
		return nil
	}
	*last = now
	what := map[string]string{
		"message": "message not sent", "status": "status not changed", "channel": "channel not changed",
		"direct": "talk target not changed", "monitor": "monitored channels not changed", "read": "read marks not saved",
		"shared_keep": "kept shared channels not saved",
	}[cmd]
	if what == "" {
		what = "action not done"
	}
	note := map[string]string{
		"type":    "refused",
		"command": clipUTF8(cmd, 32),
		"reason":  fmt.Sprintf("%s: too many actions in a short time (more than %d a second); wait a moment and try again", what, int(consoleCmdRate)),
	}
	if cmd == "message" {
		note["text"] = clipUTF8(text, 80)
	}
	data, err := json.Marshal(note)
	if err != nil {
		return nil
	}
	return data
}

// consoleUnitKnownLocked: is agency/user a unit a console may set a status
// for or leave a message for: an account of that agency, or a unit (not a
// console) connected now. Caller holds s.mu (read).
func (s *Server) consoleUnitKnownLocked(agency, user string) bool {
	if agency == "" || user == "" || len(user) > 256 {
		return false
	}
	k := userKey(agency, user)
	if u := s.users[k]; u != nil {
		return true
	}
	c := s.clients[k]
	// A web guest is a unit on the air only: no status, no messages (web_guest.go).
	return c != nil && !isConsoleAddr(c.Addr) && !isWebGuestAddr(c.Addr)
}
