// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// A session away from the address it signed in from.
//
// A secure session follows the newest authentic packet to a new address, so
// that a phone whose NAT mapping changed, or that changed network without
// signing in again, keeps working at once. The server cannot tell whether
// the phone really receives at the new address: no released app answers a
// challenge sent there (docs/SECURE_PROTOCOL.md, "Session moves"). Someone
// who can send the phone's packets from another address (an attacker on its
// path), or an account holder who forges its own session's source address,
// could therefore point the session's downlink somewhere else. Until the
// apps can prove the new address, the server limits what that is worth:
//
//   - Home is the address the session signed in from: the phone proved it
//     receives there (it answered the hello reply). A move back home is free
//     and gives back the move spent on leaving (secure.go secMoveAddr), so
//     replayed packets cannot use up the phone's moves.
//   - For secAwayHomeCopy after leaving home, every packet for the session
//     is also sent home. A phone whose packets were replayed from elsewhere
//     keeps hearing everything until its own next packet moves the session
//     back; a phone that really moved loses nothing either.
//   - Every moved session has an allowance of its own, counted per session
//     and never shared with any other session of its login: for large
//     replies to requests (roster lists, catalog and image pages,
//     recordings, transcript history) a credit of three times the bytes
//     received from the away address, plus secAwayCreditRate a second, up
//     to secAwayCreditMax (above the full roster of a 5,000-unit agency).
//     It starts empty at each new address, so a move gives nothing at once,
//     but a phone that stays reaches full speed within seconds (its roster
//     and recordings arrive as at home). For everything else (audio,
//     heartbeats, texts, small updates) secAwaySessionRate a second, up to
//     twice that saved: two busy channels heard at the same time with room
//     to spare (a 24 kbit/s stream is about 5.5 KB/s with packet overhead).
//     It starts empty at sign-in and fills at its rate, so a session never
//     gets more than secAwaySessionRate a second over its life, and signing
//     sessions out and in again brings no fresh burst.
//     So no holder of a shared login (a crew, a guest event) can reduce
//     what the other holders' moved phones receive, and any number of them
//     behind one NAT hear a busy channel completely.
//     The released apps cannot prove the new address any faster: none
//     answers a challenge, none echoes anything unique to its session, and
//     the one packet some of them treat as "sign in again" (a sign-out) stops
//     the iOS app, the ATAK plugin and the Gateway app for good.
//   - Only small packets beyond a session's own allowance are counted per
//     login account AND destination address (an IPv4 address or an IPv6
//     /64): away_bytes_per_destination a second (default secAwayDestRate,
//     twice that at once), and per login account over all its away
//     destinations, away_bytes_per_account (default secAwayAcctRate). These
//     shared budgets bound only what goes beyond the per-session
//     allowances; large replies never use them.
//
// What an account holder who forges source addresses can aim at one third
// party, by parking N sessions of one login on its address: each session's
// own allowance (secAwaySessionRate for small packets plus at most
// secAwayCreditRate of large replies, plus three times what the forged
// requests themselves carry) plus the shared per-destination budget. With
// the defaults that is N x 32 KB/s + 256 KB/s: at most 50 sessions of an
// ordinary login (max_sessions_per_account), about 1.8 MB/s (15 Mbit/s);
// 500 of a guest event's login (max_sessions_per_guest_event), about
// 16 MB/s (130 Mbit/s). Over all third parties together, one login: N x
// 32 KB/s + 4 MB/s. The bound is the sessions-per-account limit.
//
// A phone that signs in again (any reconnect) proves its new address and is
// home there.

import (
	"log"
	"net"
	"sync"
	"time"
)

const (
	// How long after leaving home copies still go there: longer than the
	// slowest heartbeat (30 s on the low-power and satellite streams), so a
	// phone whose packets were replayed from elsewhere misses nothing until
	// its own next packet brings the session back.
	secAwayHomeCopy = 40 * time.Second

	// Byte budget for large replies to an away address, per session: three
	// times what was received from it (as QUIC allows before it has
	// validated an address), plus secAwayCreditRate a second, at most
	// secAwayCreditMax. The full roster of a 3,000-unit agency is about
	// 47 KB, of a 5,000-unit one about 100 KB.
	secAwayCreditFactor = 3
	secAwayCreditRate   = 16384.0
	secAwayCreditMax    = 163840.0

	// Everything else sent to an away address, per session: its own
	// allowance, spent before the shared budgets below.
	secAwaySessionRate  = 16384.0
	secAwaySessionBurst = 2 * secAwaySessionRate

	// Small packets beyond a session's own allowance: per login account and
	// destination address, and per login account in all (config: 0 =
	// these). Bursts are twice the rate.
	secAwayDestRate  = 262144.0
	secAwayAcctRate  = 4194304.0
	secAwayKept      = 20000  // budgets remembered (idle ones are dropped first)
	secAwaySealExtra = 9 + 16 // what sealing adds to a packet
)

// awayRates: the shared budgets' rates from the settings (0 or less: the
// defaults; below secAwaySessionRate, a busy channel's worth: raised to it,
// and said at start-up by warnAwaySettings).
func awayRates(c *Config) (dest, acct float64) {
	dest, acct = secAwayDestRate, secAwayAcctRate
	if c == nil {
		return
	}
	if c.AwayBytesPerDestination > 0 {
		dest = max(float64(c.AwayBytesPerDestination), secAwaySessionRate)
	}
	if c.AwayBytesPerAccount > 0 {
		acct = max(float64(c.AwayBytesPerAccount), secAwaySessionRate)
	}
	return
}

// warnAwaySettings logs the away settings that are too small to carry a
// busy channel and are raised.
func warnAwaySettings(c *Config) {
	if c == nil {
		return
	}
	for _, x := range []struct {
		name string
		v    int
	}{{"away_bytes_per_destination", c.AwayBytesPerDestination}, {"away_bytes_per_account", c.AwayBytesPerAccount}} {
		if x.v > 0 && float64(x.v) < secAwaySessionRate {
			log.Printf("Settings: %s %d is too small to carry a busy channel; %d is used (0 = the default)", x.name, x.v, int(secAwaySessionRate))
		}
	}
}

// startCreditLocked: the session has just moved to a new away address,
// with a packet of size bytes. Caller holds ss.mu.
func (ss *secSession) startCreditLocked(size int, now time.Time) {
	ss.credit = tokenBucket{tokens: 0, last: monoNanos(now)}
	ss.earnCreditLocked(size, now)
}

// awayAccounts: the budgets for everything sent to away addresses, per
// login account and destination address ("acct|addr") and per login
// account ("acct").
type awayAccounts struct {
	mu sync.Mutex
	m  map[string]*awayAcct
}

type awayAcct struct {
	bucket  tokenBucket
	used    int64 // monoNanos of the last use
	refused int   // packets not sent since the last log line
	noted   time.Time
}

func (a *awayAccounts) getLocked(key string, ns int64) *awayAcct {
	if a.m == nil {
		a.m = map[string]*awayAcct{}
	}
	st := a.m[key]
	if st == nil {
		if len(a.m) >= secAwayKept {
			a.pruneLocked(ns)
		}
		st = &awayAcct{}
		a.m[key] = st
	}
	st.used = ns
	return st
}

// allow spends n bytes to dest from account's budget for dest (destRate a
// second) and its ceiling over all destinations (acctRate a second).
// Refusals are logged at most once a minute per budget.
func (a *awayAccounts) allow(account string, dest net.IP, n int, now time.Time, destRate, acctRate float64) bool {
	ns := monoNanos(now)
	d := guardAddr(dest.String())
	a.mu.Lock()
	defer a.mu.Unlock()
	ds := a.getLocked(account+"|"+d, ns)
	as := a.getLocked(account, ns)
	dl := ds.bucket.level(ns, destRate, 2*destRate)
	al := as.bucket.level(ns, acctRate, 2*acctRate)
	switch {
	case dl < float64(n):
		ds.refused++
		if now.Sub(ds.noted) >= time.Minute {
			log.Printf("Account %q: %d packet(s) not sent to %s, where its sessions moved without a new sign-in: over %d bytes a second there beyond each session's own allowance (possible reflection with forged addresses; a phone that signs in again is not limited; away_bytes_per_destination)",
				account, ds.refused, d, int(destRate))
			ds.noted, ds.refused = now, 0
		}
		return false
	case al < float64(n):
		as.refused++
		if now.Sub(as.noted) >= time.Minute {
			log.Printf("Account %q: %d packet(s) not sent to addresses its sessions moved to without a new sign-in: over %d bytes a second for all of them together beyond each session's own allowance (possible reflection with forged addresses; away_bytes_per_account)",
				account, as.refused, int(acctRate))
			as.noted, as.refused = now, 0
		}
		return false
	}
	ds.bucket.tokens -= float64(n)
	as.bucket.tokens -= float64(n)
	return true
}

// pruneLocked drops accounts idle for a minute (their budget has refilled).
func (a *awayAccounts) pruneLocked(ns int64) {
	for k, st := range a.m {
		if ns-st.used > int64(time.Minute) {
			delete(a.m, k)
		}
	}
	if len(a.m) >= secAwayKept {
		for k := range a.m { // still full: drop arbitrary ones
			delete(a.m, k)
			if len(a.m) < secAwayKept/2 {
				break
			}
		}
	}
}

func (a *awayAccounts) prune(now time.Time) {
	a.mu.Lock()
	a.pruneLocked(monoNanos(now))
	a.mu.Unlock()
}

// earnCreditLocked: an authentic packet of size bytes came from the away
// address. Caller holds ss.mu.
func (ss *secSession) earnCreditLocked(size int, now time.Time) {
	ss.credit.level(monoNanos(now), secAwayCreditRate, secAwayCreditMax)
	ss.credit.tokens += float64(secAwayCreditFactor * size)
	if ss.credit.tokens > secAwayCreditMax {
		ss.credit.tokens = secAwayCreditMax
	}
}

// awayLimited: packet types that answer a request and can be far larger
// than it. For 0x47 only the full list (the deltas and digests are small).
func awayLimited(inner []byte) bool {
	if len(inner) == 0 {
		return false
	}
	switch inner[0] {
	case PacketTypeRoster, PacketTypeTranscripts, PacketTypeRecordingAudioChunk,
		PacketTypeCatalogResponse, PacketTypeImageTable, PacketTypeImageResponse,
		PacketTypeChannelMembers:
		return true
	case PacketTypeRoster2:
		return len(inner) > 2 && inner[2] == roster2KindFull
	}
	return false
}

// awayNow is the time for the away budgets (tests set awayClock).
func (s *Server) awayNow() time.Time {
	if s.awayClock != nil {
		return s.awayClock()
	}
	return time.Now()
}

// secAwaySend is called by sendPacket for a packet to ss's address while ss
// is away. It reports whether the packet may go there, and sends the copy
// home while that is due.
func (s *Server) secAwaySend(ss *secSession, inner []byte, now time.Time) bool {
	ss.mu.Lock()
	if ss.addr.String() == ss.home.String() {
		ss.mu.Unlock()
		return true // moved back meanwhile
	}
	ok := true
	ns := monoNanos(now)
	if awayLimited(inner) {
		// The session's own credit, nothing shared.
		ok = ss.credit.takeN(ns, secAwayCreditRate, secAwayCreditMax, float64(len(inner)))
		if !ok && now.Sub(ss.limitNote) >= time.Minute {
			ss.limitNote = now
			log.Printf("Secure session %08x at %s: a large reply (type 0x%02x, %d bytes) not sent: the session moved there without a new sign-in, so replies there are limited (a new sign-in lifts it)",
				ss.id, ss.addr, inner[0], len(inner))
		}
	} else if n := float64(len(inner) + secAwaySealExtra); !ss.own.takeN(ns, secAwaySessionRate, secAwaySessionBurst, n) {
		// Beyond the session's own allowance: the shared budgets.
		acct := ss.acct
		if acct == "" {
			acct = "session " + itoa(int(ss.id))
		}
		destRate, acctRate := awayRates(s.config)
		ok = s.awayAccts.allow(acct, ss.addr.IP, int(n), now, destRate, acctRate)
	}
	var home *net.UDPAddr
	if now.Sub(ss.awaySince) < secAwayHomeCopy {
		home = ss.home
	}
	ss.mu.Unlock()
	if home != nil {
		// Only while nobody else is signed in there (a carrier NAT may hand
		// the old address to another device).
		s.sec.mu.RLock()
		other := s.sec.byAddr[home.String()]
		s.sec.mu.RUnlock()
		if other == nil {
			if c := ss.seal(inner); c != nil {
				s.sendRaw(c, home)
			}
		}
	}
	return ok
}
