// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Repeated emergency clears (docs/EMERGENCY.md section 6).
//
// A clear is one UDP packet. A phone that loses it keeps the banner, the
// alarm state and the Busy / Out of service pass-through until its own
// expiry (10 minutes after the last set it got, in the published apps). So
// every clear a phone gets is sent again twice, 1 s and 3 s after the first:
// three copies over 3 seconds, spaced so that one burst of loss (a cell
// handover, a Wi-Fi roam) does not take all three.
//
// The repeats are harmless on every published client because they name
// channel 99, the EMERGENCY channel, where nothing is ever raised:
//
//   - V4.1.0 / V4.2.0 (EmergencyManager.onServerAlert), app 4.3
//     (ServerAlerts.clear) and plugin 1.3 (EmergencyState.onServerAlert)
//     remove the alert by user. A user they do not know (the first copy
//     arrived) makes them clear every alert on the packet's channel, and end
//     their own emergency when it is on that channel. On 99 there is no
//     alert, and a phone's own emergency is never on 99 (99 cannot be
//     selected).
//   - A clear never rings.
//
// The first copy is unchanged: a foreign clear already names 99; the own
// agency's first clear still names the working channel, as it always did.
//
// What is repeated:
//
//   - the clear an agency's phones get when its unit's emergency ends (not
//     to the unit's own callsign: its phone may already be raising again,
//     and a clear naming its own callsign ends its own emergency);
//   - the clear another agency's phone gets when the emergency ends, when it
//     leaves the common channel, or when its label has to change.
//
// Never repeated: sets (a published app treats Hide as remove, so a
// repeated set would ring a hidden alert again), console messages (they go
// over a WebSocket), and the confirmation a unit gets for a clear the
// server had no emergency for.
//
// A late repeat must not clear a NEW emergency of the same unit (the apps
// match a clear by user string only). So a repeat is dropped, at the moment
// it is due, when that unit's emergency is active again (own agency), or
// when that phone has been sent a set under that label since (another
// agency). The check and the send happen under xemerg.reconcile, which a
// raise also holds while it marks the emergency active and sends its sets,
// and every cross-agency set is sent under: a repeat is either on the wire
// before the new set, or not sent.

import (
	"net"
	"sync"
	"time"
)

// clearRepeatAfter: when the copies after the first are sent.
var clearRepeatAfter = []time.Duration{time.Second, 3 * time.Second}

// clearRepeatMax bounds the queue (entries, not phones): a server clearing
// emergencies faster than this in 3 seconds drops the oldest repeats.
const clearRepeatMax = 4096

type clearRepeat struct {
	first   time.Time // when the first copy went
	sent    int       // repeats sent so far
	agency  string    // the emergency's agency and unit
	unit    string
	user    string   // the user the packet names: the callsign, or a label
	foreign bool     // another agency's phone (a label), not the unit's agency
	keys    []string // the phones, by s.clients key (sent to their address then)
	pkt     []byte
}

type clearRepeater struct {
	mu sync.Mutex
	q  []*clearRepeat
}

func (r *clearRepeat) due() time.Time { return r.first.Add(clearRepeatAfter[r.sent]) }

func (q *clearRepeater) add(e *clearRepeat) {
	if len(e.keys) == 0 {
		return
	}
	q.mu.Lock()
	if len(q.q) >= clearRepeatMax {
		q.q = append(q.q[:0], q.q[len(q.q)-clearRepeatMax+1:]...)
	}
	q.q = append(q.q, e)
	q.mu.Unlock()
}

// cancel drops pending repeats of agency's unit that name user to phone key
// (key "" = every phone; foreign selects the kind).
func (q *clearRepeater) cancel(agency, unit, user, key string, foreign bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := q.q[:0]
	for _, e := range q.q {
		if e.agency == agency && e.unit == unit && e.user == user && e.foreign == foreign {
			if key == "" {
				continue
			}
			keep := e.keys[:0]
			for _, k := range e.keys {
				if k != key {
					keep = append(keep, k)
				}
			}
			e.keys = keep
			if len(e.keys) == 0 {
				continue
			}
		}
		out = append(out, e)
	}
	for i := len(out); i < len(q.q); i++ {
		q.q[i] = nil
	}
	q.q = out
}

// takeDue removes and returns the entries due at now.
func (q *clearRepeater) takeDue(now time.Time) []*clearRepeat {
	q.mu.Lock()
	defer q.mu.Unlock()
	var due []*clearRepeat
	out := q.q[:0]
	for _, e := range q.q {
		if !now.Before(e.due()) {
			due = append(due, e)
		} else {
			out = append(out, e)
		}
	}
	for i := len(out); i < len(q.q); i++ {
		q.q[i] = nil
	}
	q.q = out
	return due
}

func (q *clearRepeater) pending() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.q)
}

// scheduleOwnClearRepeats: the agency's phones (but the unit's own callsign
// and radio gateways) get the clear of unit's emergency again, on channel
// 99. Caller must not hold s.mu.
func (s *Server) scheduleOwnClearRepeats(agency, unit string) {
	var keys []string
	s.mu.RLock()
	for k, c := range s.clients {
		if c.AgencyID == agency && c.Addr != nil && !isConsoleAddr(c.Addr) && c.Username != unit && !s.isGatewayLogin(c) {
			keys = append(keys, k)
		}
	}
	s.mu.RUnlock()
	s.clearRepeats.add(&clearRepeat{first: time.Now(), agency: agency, unit: unit, user: unit, keys: keys,
		pkt: buildEmergencyAlert(EmergencyChannel, unit, false)})
}

// flushClearRepeats sends the repeats due at now (the server's 500 ms
// tick). See the top of the file for when one is dropped instead.
func (s *Server) flushClearRepeats(now time.Time) {
	due := s.clearRepeats.takeDue(now)
	if len(due) == 0 {
		return
	}
	x := &s.xemerg
	x.reconcile.Lock()
	defer x.reconcile.Unlock()
	type send struct {
		pkt  []byte
		addr *net.UDPAddr
	}
	var sends []send
	s.mu.RLock()
	x.mu.Lock()
	var keep []*clearRepeat
	for _, e := range due {
		active := s.emergencyActiveFor(e.agency, e.unit)
		if active && !e.foreign {
			continue // raised again: the agency has been sent the new set
		}
		keep = append(keep, e)
		var cc *crossCall
		if active {
			cc = x.calls[crossCallKey(e.agency, e.unit)]
		}
		for _, k := range e.keys {
			if cc != nil {
				if r := cc.recips[k]; r != nil && r.label == e.user {
					continue // a recipient again, sent the set since
				}
			}
			c := s.clients[k]
			if c == nil || c.Addr == nil {
				continue // gone: nobody to tell
			}
			if !e.foreign && (c.AgencyID != e.agency || c.Username == e.unit) {
				continue
			}
			sends = append(sends, send{e.pkt, c.Addr})
		}
	}
	x.mu.Unlock()
	s.mu.RUnlock()
	for _, x := range sends {
		s.sendPacket(x.pkt, x.addr)
	}
	for _, e := range keep {
		e.sent++
		if e.sent < len(clearRepeatAfter) {
			s.clearRepeats.add(e)
		}
	}
}
