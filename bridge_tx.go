// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Transmit safety on bridged channels.
//
// Audio a phone sends on an LMR bridge channel keys a real radio on a
// licensed frequency; audio on a Zello channel goes out to another network.
// These rules apply to phones on those channels (never to the gateway itself,
// whose audio is what the radio RECEIVED):
//
//   - On an LMR bridge or a Zello channel, only those its transmit policy
//     allows may transmit at all (tx_rule.go; a Zello channel is listen only
//     until an admin allows it); the rules below apply on top.
//
//   - Guests (accounts invited from the app, guest-event accounts and web
//     guests of incident events) may not
//     transmit there unless the bridge's owner allows guests on that bridge.
//   - One transmission may last bridgeMaxTx. After that the unit's audio is
//     dropped until it has been silent for bridgeTxGap, so a stuck microphone
//     or a hostile client cannot hold the radio keyed. It is measured per
//     login account on each channel and per account on each radio, so
//     alternating between two channels that key one radio (its own channel
//     and a shared channel linked to it) does not reset it. A normal user just
//     releases and presses again. A dispatch console has the same limit
//     whenever its audio keys an LMR radio, on the bridge's channel or through
//     a shared channel's linked radio (consoleRadioTimeOK).
//
// The gateway's own transmit time-out (the Pi bridge's radio_tx_timeout_s,
// default 60 s from its key-up) is set on the gateway and is independent of
// bridgeMaxTx; with both at 60 s a cut here may also count as a trip there
// (docs/SHARED_CHANNELS.md section 13).
//
// Emergency audio forwarded to an agency's emergency LMR bridge is segmented
// instead: bridgeMaxTx on, bridgeTxGap off, repeating, so a long open-mic
// emergency still reaches the radio but the channel is never keyed without a
// break. Whether an agency's emergencies go to the radio at all is only the
// agency admin's setting (Agency.EmergencyLMRBridge).

import (
	"fmt"
	"log"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	bridgeMaxTx = 60 * time.Second
	bridgeTxGap = 2 * time.Second
	// Silence longer than this starts a new transmission.
	bridgeTxNewAfter = 1 * time.Second
)

type bridgeTxState struct {
	start       time.Time // start of the current transmission
	last        time.Time // last frame seen
	lockedUntil time.Time // dropping until then
	told        bool      // unit told once for this lockout
}

type bridgeTxGate struct {
	mu sync.Mutex
	m  map[string]*bridgeTxState
}

// allow reports whether a frame at now may pass. extendWhileKeyed: a frame
// during the lockout pushes the lockout out (the unit must go quiet); false
// gives fixed on/off segments. firstDrop is true on the frame that starts a
// lockout.
func (g *bridgeTxGate) allow(key string, now time.Time, extendWhileKeyed bool) (ok, firstDrop bool) {
	return g.allowFor(key, now, bridgeMaxTx, extendWhileKeyed)
}

// allowFor is allow with maxTx in place of bridgeMaxTx.
func (g *bridgeTxGate) allowFor(key string, now time.Time, maxTx time.Duration, extendWhileKeyed bool) (ok, firstDrop bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.m == nil {
		g.m = map[string]*bridgeTxState{}
	}
	st := g.m[key]
	if st == nil {
		if len(g.m) > 4096 { // bounded: drop idle entries
			for k, v := range g.m {
				if now.Sub(v.last) > time.Minute {
					delete(g.m, k)
				}
			}
		}
		st = &bridgeTxState{start: now}
		g.m[key] = st
	}
	defer func() { st.last = now }()
	if now.Before(st.lockedUntil) {
		if extendWhileKeyed {
			st.lockedUntil = now.Add(bridgeTxGap)
		}
		return false, false
	}
	if !st.lockedUntil.IsZero() || now.Sub(st.last) > bridgeTxNewAfter {
		// Lockout served, or the unit was silent: a new transmission.
		st.start, st.lockedUntil, st.told = now, time.Time{}, false
	}
	if now.Sub(st.start) >= maxTx {
		st.lockedUntil = now.Add(bridgeTxGap)
		first := !st.told
		st.told = true
		return false, first
	}
	return true, false
}

// allowAll is allow (extending while keyed) for each key, all of them
// counting the frame: one transmission measured several ways (per account,
// per address). The frame passes only when every key lets it.
func (g *bridgeTxGate) allowAll(keys []string, now time.Time) (ok, firstDrop bool) {
	ok = true
	for _, k := range keys {
		o, f := g.allow(k, now, true)
		ok = ok && o
		firstDrop = firstDrop || f
	}
	return ok, firstDrop
}

// bridgeOnChannel: is (agency, channel) served by an enabled LMR or Zello
// bridge, and does that bridge allow guests to transmit? Caller holds s.mu
// (read is enough).
func (s *Server) bridgeOnChannelLocked(agencyID string, channel int) (bridged, guestsOK bool, kind string) {
	if b := s.lmrBridgeForChannel(channel); b != nil && b.servesAgency(agencyID) {
		return true, b.AllowGuests, "LMR"
	}
	if isDirChannel(channel) {
		// A shared channel: the same guest rule and time limit. A number
		// the agency does not reach counts as bridged so bridgeTxAllowed
		// refuses it (txRefusalLocked).
		if d := s.dirChannelForNumberLocked(channel); d != nil && d.servesAgency(agencyID) {
			return true, d.AllowGuests, "Shared"
		}
		return true, false, "Shared"
	}
	for _, b := range s.zelloBridges {
		if !b.Enabled {
			continue
		}
		for _, m := range b.effectiveMappings() {
			if m.servesAgency(agencyID) && m.MeshChannel == channel {
				return true, b.AllowGuests, "Zello"
			}
		}
	}
	return false, false, ""
}

// isGuestClient: a guest sender: a web guest of an incident event
// (web_guest.go), which has no account, or a guest account. Caller holds
// s.mu (read is enough).
func (s *Server) isGuestClient(c *Client) bool {
	return c != nil && (isWebGuestAddr(c.Addr) || isGuestAccount(s.accountFor(c), c.AgencyID))
}

// isGuestAccount: invited from the app, or a guest-event account.
func isGuestAccount(u *UserAccount, agencyID string) bool {
	if strings.HasPrefix(agencyID, "event-") {
		return true
	}
	return u != nil && u.GuestExpiresAt != nil
}

// bridgeTxAllowed gates a phone's audio frame on a bridged channel. It
// returns true for every other channel and for the bridge's own gateway.
func (s *Server) bridgeTxAllowed(client *Client, now time.Time) bool {
	s.mu.RLock()
	bridged, guestsOK, kind := s.bridgeOnChannelLocked(client.AgencyID, client.Channel)
	// Only on its OWN bridge's channel is a gateway login exempt (its audio
	// there is what the radio received). Anywhere else it is a sender like
	// any other: before, it skipped the policy and guest rule on any bridged
	// channel it tuned to, another bridge's included.
	if !bridged || s.isOwnBridgeChannelLocked(client) {
		s.mu.RUnlock()
		return true
	}
	guest := s.isGuestClient(client)
	// The LMR bridge's or Zello mapping's transmit policy: who may transmit
	// at all (tx_rule.go). The guest rule and the time limit below still
	// apply to those who may.
	target, refused := s.txRefusalLocked(client)
	// The transmit time is counted per login account and per address, not
	// per callsign: a login that JOINs a fresh callsign does not get a fresh
	// 60 seconds.
	acct := s.accountKeyLocked(client)
	// The radio this frame keys, whichever channel reaches it: the bridge's
	// own channel, or a shared channel linked to it (lmr_shared_link.go).
	radio := ""
	if b := s.lmrBridgeForChannel(client.Channel); b != nil && b.servesAgency(client.AgencyID) {
		radio = b.ID
	} else if isDirChannel(client.Channel) {
		radio = s.radioSlotLocked(client)
	}
	s.mu.RUnlock()

	key := userKey(client.AgencyID, client.Username) + "#" + itoa(client.Channel)
	var timeKeys []string
	if client.Addr != nil {
		timeKeys = append(timeKeys, "addr#"+client.Addr.String()+"#"+itoa(client.Channel))
	}
	if acct != "" {
		timeKeys = append(timeKeys, "acct#"+acct+"#"+itoa(client.Channel))
	} else {
		timeKeys = append(timeKeys, key)
	}
	if radio != "" {
		// Counted per radio too: switching between two channels that key the
		// same radio does not give a fresh transmission.
		who := acct
		if who == "" {
			who = userKey(client.AgencyID, client.Username)
		}
		timeKeys = append(timeKeys, "radio#"+radio+"#"+who)
	}
	if refused != "" {
		// Told once per transmission; one log line and one activity entry per
		// burst, not per frame.
		if s.lmrTxNote.note(key, now) {
			what := target.what()
			log.Printf("%s ch %d [%s]: %q may not transmit here (who can transmit: %s)",
				what, client.Channel, client.AgencyID, client.Username, txPolicyLabel(target.rule.policy))
			s.addActivity("bridge_tx_refused", client.Username,
				"Not allowed to transmit on "+what+" "+target.name+" (channel "+itoa(client.Channel)+")", client.AgencyID)
			s.sendFloorToUserIn(channelKey(client.AgencyID, client.Channel), client.Username,
				buildFloorDenied(client.Channel, FloorDenyNoPermission, 0, refused))
		}
		return false
	}
	if guest && !guestsOK {
		// Told once per transmission, through the same gate bookkeeping.
		if s.bridgeGuestGate.note(key, now) {
			log.Printf("%s bridge ch %d [%s]: guest %q may not transmit here (guests not allowed on this bridge)",
				kind, client.Channel, client.AgencyID, client.Username)
			s.sendFloorToUserIn(channelKey(client.AgencyID, client.Channel), client.Username,
				buildFloorDenied(client.Channel, 1, 0, "Guests can't transmit on this bridge"))
		}
		return false
	}
	ok, first := s.bridgeTx.allowAll(timeKeys, now)
	if first {
		log.Printf("%s bridge ch %d [%s]: %q reached the %s transmit limit — dropped until it unkeys",
			kind, client.Channel, client.AgencyID, client.Username, bridgeMaxTx)
		s.addActivity("bridge_tx_limit", client.Username,
			"Transmit limit reached on "+kind+" bridge channel "+itoa(client.Channel), client.AgencyID)
		fkey := channelKey(client.AgencyID, client.Channel)
		if s.floor != nil {
			s.floor.Release(fkey, client.Channel, client.Username)
		}
		s.sendFloorToUserIn(fkey, client.Username, buildFloorPreempted(client.Channel, "Transmit limit", 0))
		s.tellRadioCut(client, fmt.Sprintf("Your transmission on channel %d was cut: one transmission on a radio bridge "+
			"may last %d seconds. Release and key again to continue.", client.Channel, int(bridgeMaxTx.Seconds())))
	}
	if ok && radio != "" {
		// Airtime per account and continuous keying per radio (radio_duty.go).
		ok = s.radioDutyAllowed(client, acct, radio, kind, now)
	}
	return ok
}

// consoleRadioTimeOK applies bridgeMaxTx to a dispatch console's frame that
// keys an LMR radio, on the bridge's own channel or through a shared
// channel's linked radio (lmr_shared_link.go): the same limit and lockout a
// phone has (bridgeTxAllowed), so a stuck console PTT cannot hold a radio
// keyed either. The console is told once per lockout, as a phone is.
func (s *Server) consoleRadioTimeOK(src *Client, addr *net.UDPAddr, now time.Time) bool {
	return s.consoleKeyTimeOK(src, addr, now, "keying a radio")
}

// consoleTimeOK is the same limit for a console in another web app on a
// channel that keys no radio: a stuck button there is not in sight.
func (s *Server) consoleTimeOK(src *Client, addr *net.UDPAddr, now time.Time) bool {
	return s.consoleKeyTimeOK(src, addr, now, "talking")
}

func (s *Server) consoleKeyTimeOK(src *Client, addr *net.UDPAddr, now time.Time, doing string) bool {
	ok, first := s.bridgeTx.allow("console#"+userKey(src.AgencyID, src.Username)+"#"+itoa(src.Channel), now, true)
	if first {
		log.Printf("Dispatch %q [%q] ch %d: reached the %s transmit limit %s — dropped until it unkeys",
			src.Username, src.AgencyID, src.Channel, bridgeMaxTx, doing)
		s.addActivity("bridge_tx_limit", src.Username,
			"Transmit limit reached "+doing+" from channel "+itoa(src.Channel)+" (dispatch console)", src.AgencyID)
		if s.floor != nil {
			s.floor.Release(channelKey(src.AgencyID, src.Channel), src.Channel, src.Username)
		}
		deliverToDispatch(buildFloorPreempted(src.Channel, "Transmit limit", 0), addr)
	}
	return ok
}

// emergencyLMRAllowed segments emergency audio going to an agency's
// emergency LMR bridge: bridgeMaxTx on, bridgeTxGap off.
func (s *Server) emergencyLMRAllowed(agencyID string, now time.Time) bool {
	ok, first := s.bridgeTx.allow("emerg#"+agencyID, now, false)
	if first {
		log.Printf("Emergency [%s]: %s of continuous audio to the LMR bridge — pausing %s so the radio unkeys",
			agencyID, bridgeMaxTx, bridgeTxGap)
	}
	return ok
}

// noteGate remembers "told once per burst" for refusals that are not timed.
type noteGate struct {
	mu sync.Mutex
	m  map[string]time.Time
}

// note returns true the first time key is seen after a quiet second.
func (g *noteGate) note(key string, now time.Time) bool {
	return g.noteEvery(key, now, bridgeTxNewAfter)
}

// noteEvery returns true the first time key is seen after quiet gap.
func (g *noteGate) noteEvery(key string, now time.Time, gap time.Duration) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.m == nil {
		g.m = map[string]time.Time{}
	}
	last, seen := g.m[key]
	g.m[key] = now
	if len(g.m) > 4096 {
		for k, v := range g.m {
			if now.Sub(v) > time.Minute {
				delete(g.m, k)
			}
		}
	}
	return !seen || now.Sub(last) > gap
}

func itoa(n int) string { return strconv.Itoa(n) }
