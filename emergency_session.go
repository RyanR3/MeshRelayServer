// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Emergencies per phone (sign-in session).
//
// A login may be shared by a crew or by everyone holding a guest-event QR.
// Whatever another holder of the same login does, a phone's own emergency
// must go through, so every rule here is counted per SESSION (one sign-in,
// authSession.sid), never per account:
//
//   - One emergency per session. A callsign the session JOINs after it
//     raised one does not give it a second (the record of the first may
//     have been replaced by the new JOIN). Emergencies of other sessions
//     of the same account, ended sessions, or callsigns another session
//     took over never count against it.
//   - State changes (a new raise, a clear) are limited per session:
//     emergencyChangeBurst at once, then one every emergencyChangeEvery. A
//     real user raises, perhaps clears by accident and raises again, and
//     clears at the end: four. Past the limit a raise is still honoured
//     (an emergency is never refused for it) and a clear is refused: the
//     emergency stays active and the phone is sent the set again with a
//     text saying why, so nothing real is lost and the raise/clear cycle
//     that flooded the agency and its partners stops.
//
// Which phone may change which emergency. On a shared login every session
// may act as the login's callsigns (a phone after a network change sends
// from a new sign-in before its unit has moved). Changes are therefore
// charged to the session that SENDS them, never to the callsign named:
//
//   - a raise naming a callsign another live phone of the login holds (its
//     record is at that phone's address, it is not the same device key and
//     it has not missed a heartbeat) is raised and attributed to the sender
//     (the log and the activity log say so), but past the sender's change
//     limit it is refused, not the holder's own;
//   - the phone that holds the callsign may always clear an emergency
//     another phone raised in its name, and that clear is not charged to it;
//   - a phone that neither raised the emergency nor holds the callsign may
//     not clear it (a supervisor account may, as before; dispatch and the
//     dashboard always may).
//
// Whatever is refused, the phone is told at once (a text from "Server",
// shown by every published app), at most once every emergencyTellGap per
// session for the same reason.

import (
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	emergencyChangeBurst = 6
	emergencyChangeEvery = 20 * time.Second
	emergencyTellGap     = 3 * time.Second
	emergencyChangeKeys  = 8192
)

type emergencyChangeLimits struct {
	mu sync.Mutex
	m  map[string]*tokenBucket
}

// take spends one state change of session key. Entries whose bucket has
// refilled are forgotten when the map grows (a full bucket is a new one).
func (l *emergencyChangeLimits) take(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]*tokenBucket{}
	}
	b := l.m[key]
	if b == nil {
		if len(l.m) >= emergencyChangeKeys {
			full := monoNanos(now) - int64(emergencyChangeBurst)*emergencyChangeEvery.Nanoseconds()
			for k, v := range l.m {
				if v.last < full {
					delete(l.m, k)
				}
			}
		}
		b = &tokenBucket{}
		l.m[key] = b
	}
	return b.take(monoNanos(now), 1/emergencyChangeEvery.Seconds(), emergencyChangeBurst)
}

// emergencySessionKey: the session that sent from addr (its sign-in
// number; the address for a console or a sign-in the server lost).
func (s *Server) emergencySessionKey(addr *net.UDPAddr) (string, uint64) {
	s.mu.RLock()
	sid := s.authSessions[addr.String()].sid
	s.mu.RUnlock()
	if sid == 0 {
		return "addr:" + addr.String(), 0
	}
	return fmt.Sprintf("sid:%d", sid), sid
}

// sessionEmergencyLocked returns the callsign of another emergency that the
// session at addr (sign-in sid) already has, or "": an emergency it raised
// (whatever callsign it is on now), or another callsign whose record is at
// addr in emergency. Emergencies raised by other sessions of the account
// never count. Caller holds s.mu (read).
func (s *Server) sessionEmergencyLocked(agencyID, user string, addr *net.UDPAddr, sid uint64) string {
	at := addr.String()
	for _, e := range s.activeEmergencyCalls(agencyID) {
		if e.User == user {
			continue
		}
		if sid != 0 && e.SessionID == sid {
			return e.User
		}
		if e.SessionID == 0 && e.Session == at {
			return e.User
		}
		if c := s.clients[userKey(agencyID, e.User)]; c != nil && c.Addr != nil && c.Addr.String() == at {
			return e.User
		}
	}
	return ""
}

// tellEmergency sends the phone at addr (callsign user) a text saying why
// something about its emergency was refused.
func (s *Server) tellEmergency(key, user string, addr *net.UDPAddr, why string) {
	if !s.emergTell.noteEvery(key+"#"+why, time.Now(), emergencyTellGap) {
		return
	}
	s.sendPacket(SerializeTextPacket(&TextMessagePacket{Sender: "Server", Recipient: user,
		Content: why, Timestamp: time.Now().UnixMilli()}), addr)
}

// emergencyClearRefused: a clear past the session's limit. The emergency
// stays active; the phone gets the set again (so it shows it) and why.
func (s *Server) emergencyClearRefused(key string, client *Client, user string, addr *net.UDPAddr) {
	s.sendPacket(s.emergencyAlertPacket(channelKey(client.AgencyID, client.Channel), client.Channel, user, true), addr)
	s.tellEmergency(key, user, addr, fmt.Sprintf("Your emergency is still active: it was raised and cleared too often "+
		"from this phone. You can clear it again in %d seconds, or dispatch can clear it.", int(emergencyChangeEvery.Seconds())))
	if s.lmrTxNote.noteEvery("emergclr#"+key, time.Now(), time.Minute) {
		log.Printf("Emergency clear of %q [%s] from %s refused: raised and cleared more than %d times from one sign-in "+
			"(one more every %v); the emergency stays active", user, client.AgencyID, addr, emergencyChangeBurst, emergencyChangeEvery)
	}
}

// emergencyOnChannel: is an emergency raised on agencyID's channel active?
func (s *Server) emergencyOnChannel(agencyID string, channel int) bool {
	for _, e := range s.activeEmergencyCalls(agencyID) {
		if e.WorkingChannel == channel {
			return true
		}
	}
	return false
}

// sessionHoldsLocked: does the session at addr hold callsign record c (the
// same account, checked by senderClient)? Its record is at addr; or the
// session at the record's address is gone, signed in with the same device
// key, or has missed a heartbeat (the phone moved to addr). Caller holds
// s.mu.
func (s *Server) sessionHoldsLocked(c *Client, addr *net.UDPAddr) bool {
	if c == nil || c.Addr == nil || addr == nil || c.Addr.String() == addr.String() {
		return true
	}
	at := c.Addr.String()
	old, ok := s.authSessions[at]
	if !ok {
		return true
	}
	if cur := s.authSessions[addr.String()]; strings.HasPrefix(cur.cred, "dev:") && cur.cred == old.cred {
		return true
	}
	last, low := s.sessionQuietSinceLocked(at)
	return time.Since(last) > silentFor(low, false)
}

// emergencyRaiseRefused: a raise naming a callsign another phone holds,
// past the sending phone's change limit.
func (s *Server) emergencyRaiseRefused(key string, client *Client, user string, addr *net.UDPAddr) {
	s.tellEmergency(key, user, addr, fmt.Sprintf("Emergency for \"%s\" not raised: that callsign is on another phone "+
		"of this login, and emergencies were raised and cleared too often from this phone. Try again in %d seconds.",
		user, int(emergencyChangeEvery.Seconds())))
	if s.lmrTxNote.noteEvery("emergraise#"+key, time.Now(), time.Minute) {
		log.Printf("Emergency raise of %q [%s] from %s refused: that callsign is held by another phone of the login "+
			"and this sign-in changed emergencies more than %d times (one more every %v)",
			user, client.AgencyID, addr, emergencyChangeBurst, emergencyChangeEvery)
	}
}

// noteRaisedForAnother: an emergency was raised from a phone that does not
// hold the callsign (it may be the unit's phone after a network change, or
// another holder of a shared login): the log and dispatch's activity log
// say so.
func (s *Server) noteRaisedForAnother(client *Client, user string, addr *net.UDPAddr) {
	at := ""
	if client.Addr != nil {
		at = client.Addr.String()
	}
	log.Printf("EMERGENCY for %q [%s] raised from %s, not from the phone holding that callsign (%s)", user, client.AgencyID, addr, at)
	if s.activityLog != nil {
		s.activityLog.Add("emergency", user, "Emergency raised from another phone of the same login, not the one holding this callsign", client.AgencyID)
	}
}

// Repeat traffic of one login. The per-emergency budget bounds the re-sends
// of one emergency, and the per-session change limit its raises and clears;
// a login with many sessions (a crew, a guest event) could still multiply
// both. So the REPEATS of every emergency raised under one login (re-sends
// of an active emergency going on to the agency, its consoles, TAK and
// other agencies, and the two extra copies of a clear) share one budget
// per login: emergencyLoginRepeatBurst at once, then one every
// emergencyLoginRepeatEvery. A first alert of an emergency and a clear
// itself always go out at once; past the budget a re-send still reaches
// its caller (the confirmation its app waits for, the position kept for
// the next one) and a clear goes out once, without its repeats.
const (
	emergencyLoginRepeatBurst = 10
	emergencyLoginRepeatEvery = 500 * time.Millisecond
)

type loginRepeatLimits struct {
	mu sync.Mutex
	m  map[string]*tokenBucket
}

// take spends one repeat of login key ("" = no login: always allowed).
func (l *loginRepeatLimits) take(key string, now time.Time) bool {
	if key == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]*tokenBucket{}
	}
	b := l.m[key]
	if b == nil {
		if len(l.m) >= emergencyChangeKeys {
			full := monoNanos(now) - int64(emergencyLoginRepeatBurst)*emergencyLoginRepeatEvery.Nanoseconds()
			for k, v := range l.m {
				if v.last < full {
					delete(l.m, k)
				}
			}
		}
		b = &tokenBucket{}
		l.m[key] = b
	}
	return b.take(monoNanos(now), 1/emergencyLoginRepeatEvery.Seconds(), emergencyLoginRepeatBurst)
}
