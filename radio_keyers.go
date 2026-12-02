// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Who can key a radio linked into a shared channel (lmr_shared_link.go), in
// one place: the set, the words for it on the dashboard and in the activity
// log, and the confirmation a change needs when it makes the set wider.
//
// There are two independent ways to give an agency a radio:
//
//	A. the bridge's own channel (100-149, 15000-19999): sharing the bridge
//	   pushes that channel to every device of the agency; the bridge's
//	   sharing list, "Who can transmit" and guest setting govern it;
//	B. a shared channel with the radio linked (people add it if they want):
//	   the shared channel's own settings govern it. With transmit over the
//	   radio on, everyone who may TALK on the shared channel keys the radio.
//
// For B the owner's consent is the link: only the agency that owns BOTH the
// bridge and the shared channel (or the server admin) links them and turns
// transmit on. Because the bridge's policy no longer narrows B, every
// change that lets MORE people key the radio is confirmed out loud:
//
//   - confirm_every_agency: the result is "every agency" (share-all with
//     talk = everyone);
//   - confirm_radio: any other widening (turning transmit on, linking a
//     radio with transmit on, adding an agency, a wider talk policy, more
//     chosen agencies or accounts, letting guests talk).
//
// confirm_every_agency also counts as confirm_radio. A missing confirmation
// is HTTP 409 with {"error": <why>, "confirm": <the field to set>,
// "radio_keyers": <who could then key it>}.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// radioKeyers is who may key a linked radio through its shared channel.
type radioKeyers struct {
	every    bool              // every agency on the server (share-all, talk everyone)
	agencies []string          // agencies all of whose users may (with every: the listed ones)
	users    map[string]string // single accounts (key -> agency) of agencies not in agencies
	guests   bool              // guests among them may too
}

func (k radioKeyers) empty() bool { return !k.every && len(k.agencies) == 0 && len(k.users) == 0 }

func (k radioKeyers) coversAgency(a string) bool {
	return containsString(k.agencies, a) || (k.every && shareAllReaches(a))
}

// widerThan: n lets someone key the radio whom o did not.
func (n radioKeyers) widerThan(o radioKeyers) bool {
	if n.empty() {
		return false
	}
	if n.every && !o.every {
		return true
	}
	for _, a := range n.agencies {
		if !o.coversAgency(a) {
			return true
		}
	}
	for key, a := range n.users {
		if _, ok := o.users[key]; !ok && !o.coversAgency(a) {
			return true
		}
	}
	return n.guests && !o.guests
}

func (n radioKeyers) same(o radioKeyers) bool { return !n.widerThan(o) && !o.widerThan(n) }

// dirTalkersLocked: who may talk on d by its own settings (reach, talk rule,
// guest rule), whether or not a radio is linked. Caller holds s.mu.
func (s *Server) dirTalkersLocked(d *DirChannel) radioKeyers {
	var k radioKeyers
	okAgency := func(a string) bool {
		return s.agencies[a] != nil && d.servesAgency(a) && (d.AllowGuests || !isGuestAccount(nil, a))
	}
	switch dirPolicy(d) {
	case txEveryone:
		k.every = d.ShareAll
		for _, a := range d.Agencies {
			if okAgency(a) && !containsString(k.agencies, a) {
				k.agencies = append(k.agencies, a)
			}
		}
	case txOwner:
		if okAgency(d.OwnerAgencyID) {
			k.agencies = []string{d.OwnerAgencyID}
		}
	case txSelected:
		for _, a := range d.TxAgencies {
			if okAgency(a) && !containsString(k.agencies, a) {
				k.agencies = append(k.agencies, a)
			}
		}
		for _, key := range d.TxUsers {
			u := s.users[key]
			if u == nil || !okAgency(u.AgencyID) || containsString(k.agencies, u.AgencyID) ||
				(!d.AllowGuests && isGuestAccount(u, u.AgencyID)) {
				continue
			}
			if k.users == nil {
				k.users = map[string]string{}
			}
			k.users[key] = u.AgencyID
		}
	}
	sort.Strings(k.agencies)
	k.guests = d.AllowGuests && !k.empty()
	return k
}

// radioKeyersLocked: who may key d's linked radio now (nobody when no radio
// is linked or transmit over it is off). Caller holds s.mu.
func (s *Server) radioKeyersLocked(d *DirChannel) radioKeyers {
	if d == nil || !d.RadioTx || s.radioBridgeOfLocked(d) == nil {
		return radioKeyers{}
	}
	return s.dirTalkersLocked(d)
}

// describeKeyersLocked says who k is, in words. viewer: the agency reading
// it ("" for the activity log): its own agency is "your agency". Caller holds
// s.mu.
func (s *Server) describeKeyersLocked(k radioKeyers, owner, viewer string) string {
	if k.empty() {
		return "nobody"
	}
	name := func(a string) string {
		if a != "" && a == viewer {
			return "your agency"
		}
		return s.agencyNameLocked(a)
	}
	var out string
	switch {
	case k.every:
		out = "every agency on this server"
		var extra []string // listed agencies share-all does not reach (guest events)
		for _, a := range k.agencies {
			if !shareAllReaches(a) {
				extra = append(extra, name(a))
			}
		}
		if len(extra) > 0 {
			out += " and " + strings.Join(extra, ", ")
		}
	case len(k.agencies) == 1 && k.agencies[0] == owner && len(k.users) == 0:
		out = "only " + name(owner)
	default:
		ordered := append([]string(nil), k.agencies...)
		sort.SliceStable(ordered, func(i, j int) bool { return ordered[i] == owner && ordered[j] != owner })
		var parts []string
		const show = 6
		for i, a := range ordered {
			if i == show {
				parts = append(parts, fmt.Sprintf("%d more agencies", len(ordered)-show))
				break
			}
			parts = append(parts, name(a))
		}
		if n := len(k.users); n > 0 {
			parts = append(parts, fmt.Sprintf("%d named user%s", n, map[bool]string{true: "", false: "s"}[n == 1]))
		}
		out = joinAnd(parts)
	}
	if k.guests {
		out += ", guests included"
	}
	return out
}

// joinAnd: "a", "a and b", "a, b and c".
func joinAnd(parts []string) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

// radioConfirm is the answer to a change that would widen who can key a
// linked radio: "" when it may go ahead, else the field the request must set
// and the refusal text.
type radioConfirm struct {
	field, msg, keyers string
}

// radioWidenCheckLocked: does a change of d from old (who could key its radio
// before) to nd (d as it would be after) need a confirmation the request
// does not carry? nil when it may go ahead. Caller holds s.mu.
func (s *Server) radioWidenCheckLocked(old radioKeyers, nd *DirChannel, confirmRadio, confirmEvery bool) *radioConfirm {
	b := s.radioBridgeOfLockedFor(nd)
	if b == nil || !nd.RadioTx {
		return nil
	}
	n := s.dirTalkersLocked(nd)
	if !n.widerThan(old) {
		return nil
	}
	who := s.describeKeyersLocked(n, nd.OwnerAgencyID, "")
	radio := b.displayName() + " (channel " + itoa(b.Channel) + ")"
	if n.every && !old.every {
		if confirmEvery {
			return nil
		}
		return &radioConfirm{field: "confirm_every_agency", keyers: who,
			msg: "This lets people of every agency on this server key the radio " + radio +
				": everyone who can talk on this channel can key it."}
	}
	if confirmRadio || confirmEvery {
		return nil
	}
	return &radioConfirm{field: "confirm_radio", keyers: who,
		msg: "This also lets them key the radio " + radio + ": everyone who can talk on this channel can key it, which would then be " +
			who + "."}
}

// radioBridgeOfLockedFor: the bridge nd names, when it is the one linked
// into the channel with nd's id or a bridge of nd's owner that is free (a
// link being made). Caller holds s.mu.
func (s *Server) radioBridgeOfLockedFor(nd *DirChannel) *LMRBridge {
	if nd == nil || nd.RadioBridge == "" {
		return nil
	}
	b := s.lmrBridges[nd.RadioBridge]
	if b == nil || b.ownerAgency() != nd.OwnerAgencyID {
		return nil
	}
	if o := s.dirByBridge[b.ID]; o != nil && o.ID != nd.ID {
		return nil
	}
	return b
}

// writeRadioConfirm writes the 409 for a missing confirmation.
func writeRadioConfirm(w http.ResponseWriter, c *radioConfirm) {
	w.WriteHeader(http.StatusConflict)
	b, _ := json.Marshal(map[string]string{"error": c.msg, "confirm": c.field, "radio_keyers": c.keyers})
	w.Write(b)
}

// noteRadioKeyersLocked writes an activity entry when who can key d's
// linked radio changed from old: wider, narrower, or both. by is who made
// the change. Caller holds s.mu (write).
func (s *Server) noteRadioKeyersLocked(d *DirChannel, old radioKeyers, by string) {
	n := s.radioKeyersLocked(d)
	if n.same(old) {
		return
	}
	b := s.radioBridgeOfLocked(d)
	if b == nil {
		b = s.lmrBridges[d.RadioBridge]
	}
	radio := "its radio"
	if b != nil {
		radio = "LMR bridge " + b.displayName() + " (ch " + itoa(b.Channel) + ")"
	}
	how := "changed"
	switch w, nw := n.widerThan(old), old.widerThan(n); {
	case w && !nw:
		how = "widened"
	case nw && !w:
		how = "narrowed"
	}
	s.addActivity("dir_channel_radio", by, fmt.Sprintf("Shared channel %s (%d): who can key %s %s: %s -> %s",
		d.Name, d.Number, radio, how, s.describeKeyersLocked(old, d.OwnerAgencyID, ""), s.describeKeyersLocked(n, d.OwnerAgencyID, "")),
		nonEmpty(d.OwnerAgencyID, d.FormerOwner))
}
