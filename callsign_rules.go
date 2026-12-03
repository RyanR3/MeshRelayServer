// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Rules for callsigns a phone JOINs under, beyond validCallsign.
//
// A callsign is what every phone, console and the dashboard show as the
// talker, and what private messages and calls are addressed to. So a NEW
// callsign may not:
//   - start or end with white space ("unit1 " looks like "unit1");
//   - contain invisible or direction-changing characters (zero-width
//     spaces and joiners, bidi overrides and isolates, other format or
//     private-use characters);
//   - mix Latin with Cyrillic or Greek letters (a Cyrillic "а" in "аlpha");
//   - end in " (...)" or " [...]" naming an agency on this server: the
//     server itself adds " (Agency)" to partner agencies' names in rosters,
//     so "unit1 (Fire Dept)" would pose as that agency's unit1.
//
// A callsign the server already knows (it was JOINed before and is kept in
// the last-channel list, or it is an account's name) keeps working
// whatever it looks like, so no phone is cut off by an update.
//
// One phone (one signed-in address) may hold at most maxCallsignsPerSession
// callsign records: the apps use one, and a callsign changed in the app
// leaves the old record until it times out. A new one past the limit
// replaces the one that has been quiet longest. The server as a whole holds
// at most config max_clients records.

import (
	"strings"
	"unicode"
)

const maxCallsignsPerSession = 3

// newCallsignProblemLocked: why the callsign (not known to the server
// before) may not be used, or "". Caller holds s.mu.
func (s *Server) newCallsignProblemLocked(name string) string {
	if strings.TrimSpace(name) != name {
		return "it starts or ends with a space"
	}
	latin, other := false, false
	for _, r := range name {
		switch {
		case unicode.Is(unicode.Cf, r), unicode.Is(unicode.Co, r), unicode.Is(unicode.Cs, r),
			unicode.Is(unicode.Cc, r), r == 'ᅟ', r == 'ᅠ', r == 'ㅤ', r == 'ﾠ',
			r == '⠀', unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r),
			r >= 0xfe00 && r <= 0xfe0f, r == '�':
			return "it has invisible or direction-changing characters"
		case unicode.IsSpace(r) && r != ' ':
			return "it has an unusual space character"
		case unicode.Is(unicode.Latin, r):
			latin = true
		case unicode.Is(unicode.Cyrillic, r), unicode.Is(unicode.Greek, r):
			other = true
		}
	}
	if latin && other {
		return "it mixes Latin with Cyrillic or Greek letters"
	}
	if label, ok := trailingLabel(name); ok && s.isAgencyLabelLocked(label) {
		return "it ends in an agency's name, which the server adds to other agencies' units"
	}
	return ""
}

// trailingLabel returns X when name ends in " (X)" or " [X]".
func trailingLabel(name string) (string, bool) {
	for _, p := range [][2]string{{" (", ")"}, {" [", "]"}} {
		if !strings.HasSuffix(name, p[1]) {
			continue
		}
		i := strings.LastIndex(name, p[0])
		if i <= 0 {
			continue
		}
		return name[i+len(p[0]) : len(name)-len(p[1])], true
	}
	return "", false
}

// isAgencyLabelLocked: does label name (or id) an agency on this server,
// ignoring case and surrounding space? Caller holds s.mu.
func (s *Server) isAgencyLabelLocked(label string) bool {
	l := strings.TrimSpace(label)
	if l == "" {
		return false
	}
	for id, a := range s.agencies {
		if strings.EqualFold(l, id) || (a != nil && strings.EqualFold(l, strings.TrimSpace(a.Name))) {
			return true
		}
	}
	return false
}

// knownCallsignLocked: has the server seen this callsign in this agency
// before (JOINed and remembered, online now, or an account's name)? Such a
// name keeps working under the rules above. Caller holds s.mu.
func (s *Server) knownCallsignLocked(agencyID, name string) bool {
	k := userKey(agencyID, name)
	if _, ok := s.lastChannel[k]; ok {
		return true
	}
	if _, ok := s.clients[k]; ok {
		return true
	}
	if _, ok := s.users[k]; ok {
		return true
	}
	return false
}

// makeRoomForCallsignLocked is called before a NEW callsign record is made
// for addr. It returns false when the server is full (max_clients). When
// the address already holds maxCallsignsPerSession records, the one quiet
// longest is taken out and returned (finish it with clientRemovedCleanup
// after unlocking). Caller holds s.mu (write).
func (s *Server) makeRoomForCallsignLocked(addr string) (ok bool, evicted *Client) {
	var mine []*Client
	m := matchAddr(addr)
	s.eachClientAtLocked(addr, func(c *Client) {
		if m.is(c.Addr) {
			mine = append(mine, c)
		}
	})
	if len(mine) >= maxCallsignsPerSession {
		old := mine[0]
		for _, c := range mine[1:] {
			if c.LastHeartbeat.Before(old.LastHeartbeat) {
				old = c
			}
		}
		ck := userKey(old.AgencyID, old.Username)
		if ch := s.channels[channelKey(old.AgencyID, old.Channel)]; ch != nil {
			ch.mu.Lock()
			delete(ch.Clients, ck)
			ch.mu.Unlock()
		}
		s.dropClientLocked(ck)
		evicted = old
	}
	if max := s.config.MaxClients; max > 0 && len(s.clients) >= max {
		return false, evicted
	}
	return true, evicted
}
