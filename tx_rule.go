// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// The transmit rule shared by LMR bridges (lmr_tx_policy.go) and Zello
// channel mappings (zello_tx_policy.go), and the one place that resolves what
// a channel's audio would reach: an LMR radio or a Zello channel.
//
// Both store a policy word, chosen agencies and chosen accounts, but they
// read a MISSING policy differently, on purpose:
//
//   - LMR: "" means everyone the bridge reaches. That is how every bridge
//     worked before the setting existed, and old files must keep working.
//   - Zello: "", or anything unknown, means nobody (listen only); everyone
//     must be written as "everyone". Zello channels can be live channels of
//     another network, and before this setting existed no phone could
//     actually transmit into one (the channel had no record, so its audio
//     went nowhere). Reading "" as listen only keeps every existing and every
//     new mapping from sending anything until an admin chooses otherwise.
//
// Each side turns its stored word into a txRule with a canonical policy, so
// the decision itself is made once, here.

import (
	"log"
	"sort"
	"strings"
	"time"
)

// Canonical policies of a txRule.
const (
	txEveryone = "everyone"
	txOwner    = "owner"
	txSelected = "selected"
	txNone     = "none"
)

// txRule is a resolved transmit rule: a canonical policy, the owning agency
// (for "owner"), and the chosen agencies and accounts (for "selected").
type txRule struct {
	policy   string
	owner    string
	agencies []string
	users    []string
}

// allows: may a user of agencyID, signed in as accountKey (userKey form; ""
// for a console or any sender without one login account), transmit? It does
// not check that the agency is reached; callers do that first.
func (r txRule) allows(agencyID, accountKey string) bool {
	switch r.policy {
	case txEveryone:
		return true
	case txOwner:
		return agencyID != "" && agencyID == r.owner
	case txSelected:
		if agencyID != "" && containsString(r.agencies, agencyID) {
			return true
		}
		// Accounts are keyed by their own agency, so an account key that does
		// not belong to the sender's agency is never a match.
		return accountKey != "" && strings.HasPrefix(accountKey, agencyID+":") &&
			containsString(r.users, accountKey)
	}
	return false // "none", and anything unknown: fail closed
}

// refusalText is what a refused phone or console is shown. radio: an LMR
// bridge ("radio channel"), else a Zello channel.
func (r txRule) refusalText(radio bool) string {
	if r.policy == txNone {
		return "Listen only"
	}
	if radio {
		return "You can't transmit on this radio channel"
	}
	return "You can't transmit on this channel"
}

// summary says, for one agency's dashboard, what that agency may do. what
// names the thing ("bridge", "channel") in the listen-only sentence.
func (r txRule) summary(agencyID, what string) string {
	switch r.policy {
	case txEveryone:
		return "You can transmit"
	case txOwner:
		if agencyID != "" && agencyID == r.owner {
			return "You can transmit (only your agency can)"
		}
		return "Listen only: only the owning agency can transmit"
	case txSelected:
		if containsString(r.agencies, agencyID) {
			return "You can transmit"
		}
		for _, k := range r.users {
			if strings.HasPrefix(k, agencyID+":") {
				return "Only some of your users can transmit"
			}
		}
		return "Listen only"
	}
	return "Listen only: nobody can transmit on this " + what
}

// txPolicyLabel names a canonical policy in logs and the activity log.
func txPolicyLabel(p string) string {
	switch p {
	case txEveryone:
		return "everyone it is shared with"
	case txOwner:
		return "only the owning agency"
	case txSelected:
		return "only chosen agencies and users"
	case txNone:
		return "nobody (listen only)"
	}
	return "unknown"
}

// --- what a channel's audio would reach ----------------------------------------

// txTarget is the LMR bridge or Zello mapping that audio on one agency's
// channel would reach.
type txTarget struct {
	kind string // "LMR", "Zello" or "Shared"
	slot string // one-talker interlock key: per bridge, or per Zello mapping
	name string // for logs
	rule txRule
	lmr  *LMRBridge
	zb   *ZelloBridge
	zIdx int // index into zb.Mappings
	dir  *DirChannel
	// guestsOK: the bridge or shared channel lets guests (guest-event
	// agencies, invited accounts) transmit (AllowGuests).
	guestsOK bool
}

func (t *txTarget) radio() bool { return t.kind == "LMR" }

// what names the target's kind in logs.
func (t *txTarget) what() string {
	switch t.kind {
	case "LMR":
		return "LMR bridge"
	case "Zello":
		return "Zello channel"
	}
	return "shared channel"
}

// txTargetLocked returns what audio on (agencyID, channel) would reach, or
// nil when the channel is neither an enabled LMR bridge nor an enabled Zello
// mapping that agency is on. A Zello mapping counts only on a number in the
// Zello blocks: an old mapping left on another number (before Zello had its
// own block) is never treated as a way into Zello (forwardMeshAudioToZello
// refuses it too). Caller holds s.mu (read is enough).
func (s *Server) txTargetLocked(agencyID string, channel int) *txTarget {
	if b := s.lmrBridgeForChannel(channel); b != nil {
		if !b.servesAgency(agencyID) {
			return nil
		}
		return &txTarget{kind: "LMR", slot: b.ID, name: b.displayName(), rule: b.txRule(), lmr: b, guestsOK: b.AllowGuests}
	}
	if isDirChannel(channel) {
		d := s.dirChannelForNumberLocked(channel)
		if d == nil || !d.servesAgency(agencyID) {
			return nil
		}
		return &txTarget{kind: "Shared", slot: "dir\x00" + d.ID, name: d.Name, rule: d.txRule(), dir: d, guestsOK: d.AllowGuests}
	}
	if !isZelloChannel(channel) {
		return nil
	}
	for _, b := range s.zelloBridges {
		if !b.Enabled {
			continue
		}
		maps := b.effectiveMappings()
		for i := range maps {
			m := &maps[i]
			if m.MeshChannel == channel && m.servesAgency(agencyID) {
				return &txTarget{kind: "Zello", slot: zelloSlot(b, m), name: m.ZelloChannel,
					rule: zelloRule(b, m), zb: b, zIdx: i, guestsOK: b.AllowGuests}
			}
		}
	}
	return nil
}

// isBridgeChannel: a number an LMR bridge, Zello mapping or shared
// ("directory") channel can sit on: one with a transmit rule.
func isBridgeChannel(ch int) bool { return isLMRChannel(ch) || isZelloChannel(ch) || isDirChannel(ch) }

// dirNotReachedText is what a phone hears for a shared-channel number its
// agency is not given (or that is disabled or gone): nothing else is told.
const dirNotReachedText = "This channel is not available"

// txRefusalLocked: is the client's channel an LMR bridge or Zello mapping it
// reaches but may not transmit on? Returns the target and the text to show,
// or "" when the client may transmit (or the channel is neither, or it is the
// LMR bridge's own gateway). Caller holds s.mu (read is enough).
func (s *Server) txRefusalLocked(c *Client) (*txTarget, string) {
	if !isBridgeChannel(c.Channel) {
		return nil, ""
	}
	t := s.txTargetLocked(c.AgencyID, c.Channel)
	if t == nil && isDirChannel(c.Channel) {
		// A shared-channel number this agency does not reach: nobody talks.
		return &txTarget{kind: "Shared", name: itoa(c.Channel), rule: txRule{policy: txNone}}, dirNotReachedText
	}
	if t == nil || (t.lmr != nil && s.ownLMRBridge(c) == t.lmr) {
		return nil, "" // the bridge's own gateway, on its own channel
	}
	if t.rule.allows(c.AgencyID, s.accountKeyLocked(c)) {
		return t, ""
	}
	return t, t.rule.refusalText(t.radio())
}

// bridgeTalkAllowed applies the one-talker interlock to a phone's frame that
// is about to be relayed on its channel (after the permission check and floor
// control): one talker per LMR radio, and one per Zello channel, across
// agencies. True for every other channel and for an LMR bridge's own gateway.
// Inbound Zello audio never comes here, so it never takes the slot.
func (s *Server) bridgeTalkAllowed(client *Client, now time.Time) bool {
	if !isBridgeChannel(client.Channel) {
		return true
	}
	s.mu.RLock()
	t := s.txTargetLocked(client.AgencyID, client.Channel)
	if t == nil || (t.lmr != nil && s.ownLMRBridge(client) == t.lmr) {
		s.mu.RUnlock()
		return true // the bridge's own gateway, on its own channel
	}
	acct := s.accountKeyLocked(client)
	agencyName := client.AgencyID
	if a := s.agencies[client.AgencyID]; a != nil && a.Name != "" {
		agencyName = a.Name
	}
	// A shared channel whose linked radio this talker would key: the
	// radio's slot too, both or neither (lmr_shared_link.go).
	radio := ""
	if t.dir != nil {
		radio = s.radioSlotLocked(client)
	}
	s.mu.RUnlock()

	id := lmrTalkerID(client.AgencyID, acct, client.Username)
	ok, holder := s.lmrTalk.takeAll([]string{t.slot, radio}, lmrTalkSlot{id: id, callsign: client.Username,
		agency: client.AgencyID, agencyName: agencyName}, now)
	if !ok && s.lmrTalkNote.note(id+"#"+t.slot, now) {
		what := "this radio"
		if !t.radio() {
			what = "this " + t.what()
		}
		log.Printf("%s ch %d [%s]: %q held off — %q is transmitting on %s",
			t.kind, client.Channel, client.AgencyID, client.Username, holder, what)
		s.sendFloorToUserIn(channelKey(client.AgencyID, client.Channel), client.Username,
			buildFloorDenied(client.Channel, FloorDenyBusy, 0, holder))
	}
	return ok
}

// consoleTxTargetLocked: when a console is tuned to an LMR bridge or Zello
// mapping channel, the target and which of the console's transmit agencies
// may transmit on it at agency level, owner agency first. Grants to single
// users never count for a console. A nil target means the channel is neither
// for any of those agencies, and the console's normal rules apply. Caller
// holds s.mu (read is enough).
func (s *Server) consoleTxTargetLocked(c *Client) (*txTarget, []string) {
	if !isBridgeChannel(c.Channel) {
		return nil, nil
	}
	var first *txTarget
	var ok []string
	for _, a := range s.consoleTxAgencies(c) {
		t := s.txTargetLocked(a, c.Channel)
		if t == nil {
			continue
		}
		if first == nil {
			first = t
		}
		if consoleMayTalkAs(t, a) {
			ok = append(ok, a)
		}
	}
	if first == nil {
		return nil, nil
	}
	sortTalkAgencies(ok, first.rule.owner)
	return first, ok
}

// consoleMayTalkAs: may a console talk as agency a on target t? The rule at
// agency level (grants to single accounts never count for a console), and a
// guest-event agency only where the bridge or shared channel allows guests,
// as for its phones (bridgeTxAllowed).
func consoleMayTalkAs(t *txTarget, a string) bool {
	return t.rule.allows(a, "") && (t.guestsOK || !isGuestAccount(nil, a))
}

// sortTalkAgencies orders the agencies a console may talk as: the owner
// first, then agencies that are not guest events (a multi-agency console
// never talks as a guest event while another agency may), then by id.
func sortTalkAgencies(ok []string, owner string) {
	sort.Slice(ok, func(i, j int) bool {
		oi, oj := ok[i] == owner, ok[j] == owner
		if oi != oj {
			return oi
		}
		gi, gj := isGuestAccount(nil, ok[i]), isGuestAccount(nil, ok[j])
		if gi != gj {
			return gj
		}
		return ok[i] < ok[j]
	})
}
