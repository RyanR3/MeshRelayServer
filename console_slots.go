// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Two console slots per account: one for the server's own Command page and
// one for a console inside another web app (a listed origin,
// console_embed.go). In each slot the newest wins; the two don't close each
// other. Both are the same operator:
//
//   - each has its own connection key, client record, channel, monitored
//     channels and direct-talk target;
//   - on the air there is one of them at a time, the newest press: floor
//     control, the radio limits and the phones know a console by its
//     operator's name, and phones mix up two voices under one name;
//   - neither hears the other (fan-out leaves out the talker's name);
//   - a unit's direct reply goes to the one that talked to that unit last;
//   - the pace of commands is the account's, shared.

import (
	"strings"
	"sync"
	"time"
)

// embeddedKeySuffix marks the embedded slot's connection and client key. A
// NUL can't be in a user name.
const embeddedKeySuffix = "\x00embedded"

// otherConsoleText: who cut a console off when the same account's other one
// keyed ("Interrupted by ...").
const otherConsoleText = "your other console"

// consoleConnKey is the key of an account's console in dispatchConns and
// clients.
func consoleConnKey(agencyID, username string, embedded bool) string {
	if embedded {
		return userKey(agencyID, username) + embeddedKeySuffix
	}
	return userKey(agencyID, username)
}

// consoleAccountKey: the account a console key belongs to, whichever slot.
func consoleAccountKey(key string) string { return strings.TrimSuffix(key, embeddedKeySuffix) }

// otherConsoleKey: the key of the same account's other slot.
func otherConsoleKey(key string) string {
	if a := consoleAccountKey(key); a != key {
		return a
	}
	return key + embeddedKeySuffix
}

// clientRecordKey: the key of a client record in s.clients.
func clientRecordKey(c *Client) string { return consoleConnKey(c.AgencyID, c.Username, c.embedded) }

// clientNamedLocked: the record with this callsign, the embedded console of
// that name when there is no other. Caller holds s.mu.
func (s *Server) clientNamedLocked(agencyID, name string) *Client {
	if c := s.clients[userKey(agencyID, name)]; c != nil {
		return c
	}
	return s.clients[consoleConnKey(agencyID, name, true)]
}

// consoleListedTwiceLocked: c is an embedded console whose account has its
// Command page open too: lists of who is connected name the operator once.
// Caller holds s.mu.
func (s *Server) consoleListedTwiceLocked(c *Client) bool {
	return c.embedded && s.dispatchConns[userKey(c.AgencyID, c.Username)] != nil
}

func (tx *dispatchTX) isKeyed() bool {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	return tx.keyed
}

// consoleKeyLocks: account key -> *sync.Mutex, held over a press or release
// so that the two consoles of an account take turns. Taken before s.mu.
var consoleKeyLocks sync.Map

func lockConsoleAccount(key string) (unlock func()) {
	v, _ := consoleKeyLocks.LoadOrStore(consoleAccountKey(key), &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// otherConsoleKeyed: the account's other console, its key and address, when
// it holds PTT; else nil.
func (s *Server) otherConsoleKeyed(key string) (string, *DispatchConn, *Client) {
	k := otherConsoleKey(key)
	s.mu.RLock()
	defer s.mu.RUnlock()
	dc, c := s.dispatchConns[k], s.clients[k]
	if dc == nil || c == nil || !dc.tx.isKeyed() {
		return "", nil, nil
	}
	cp := *c
	return k, dc, &cp
}

// keyedConsoleLocked: the console of this name that holds PTT on channel in
// agencyID: the one a floor answer for that name is for. nil: none. Caller
// holds s.mu.
func (s *Server) keyedConsoleLocked(agencyID, name string, channel int) *Client {
	for _, a := range []string{agencyID, ""} { // "": a super admin's
		for _, embedded := range []bool{false, true} {
			k := consoleConnKey(a, name, embedded)
			dc, c := s.dispatchConns[k], s.clients[k]
			if dc == nil || c == nil || c.Channel != channel || (a != agencyID && c.DispatchTxAgency != agencyID) {
				continue
			}
			if dc.tx.isKeyed() {
				return c
			}
		}
	}
	return nil
}

// noteDirect remembers the unit this console last picked or talked to.
func (tx *dispatchTX) noteDirect(t directTarget) {
	tx.mu.Lock()
	tx.lastDirect, tx.lastDirectAt = t, time.Now()
	tx.mu.Unlock()
}

// directAt: when this console last picked or talked to the unit, zero if
// another unit came after it, or never.
func (tx *dispatchTX) directAt(t directTarget) time.Time {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.lastDirect != t {
		return time.Time{}
	}
	return tx.lastDirectAt
}
