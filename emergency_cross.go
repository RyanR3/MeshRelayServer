// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Cross-agency emergencies (docs/EMERGENCY.md).
//
// An emergency belongs to the caller's agency (emergency_channel.go): every
// phone and console of that agency gets the alert and hears the caller on
// its EMERGENCY channel. This file extends it, for the people working with
// the caller from other agencies:
//
//	A phone or console of ANOTHER agency gets the emergency as if it were
//	in the caller's agency while it and the caller both have a cross-agency
//	channel ON:
//	  - a cross-agency channel is a mutual-aid link channel the two agencies
//	    are both on (active link), or an enabled shared ("directory")
//	    channel that reaches both agencies;
//	  - the caller has it on: it is the caller's selected channel or in its
//	    always-listen list;
//	  - the recipient has it on: tuned to it or always-listening to it (a
//	    console: tuned or monitoring it, monitoring only while in all-call;
//	    for a shared channel also keeping it), and it may hear that channel
//	    under the existing rules.
//
// LMR bridges, Zello channels and ad-hoc groups are not cross-agency
// channels for this purpose.
//
// Such a recipient gets the 0x26 alert (set, position re-sends, clear) and
// the caller's emergency audio, whatever channel it has selected, for as
// long as both stay on the common channel and the emergency is active. The
// set is re-evaluated when the emergency is raised or re-sent, and on the
// server's 500 ms tick whenever a JOIN, always-listen list, console channel,
// link, shared channel or client record changed (and every 2 s regardless):
// someone who comes onto the common channel mid-emergency is alerted, and
// someone who leaves it is sent a clear.
//
// Identity: callsigns are unique per agency only, and the apps treat a 0x26
// whose user equals their own callsign as their OWN emergency. A foreign
// caller is therefore always named "callsign [Agency]" (square brackets: the
// published Android app drops audio from a talker named "<own callsign> (",
// its own radio gateway's form, and the server's roster form " (Agency)" is
// parsed back to a local user by stripRosterLabel). When that label is a
// callsign or account name in the recipient's agency it gets the agency id,
// then a number, until it is not. A recipient agency's label is fixed for
// the life of the emergency (crossStableLabelLocked).
//
// Wire: no new packets or fields. The phone gets the same 0x26 an agency
// member gets, with the label as the user and, on a set, the common channel
// as the channel (the published app shows that channel's name in its
// banner). A clear carries channel 99: the published app clears an alert by
// user and, for a user it does not know (dismissed or expired), clears every
// alert on the packet's channel, its own included; nothing is ever raised on
// 99. Audio is the agency member's form (0x14 tagged 99 for an app that
// sent heartbeat flag 0x02, else untagged) with the label as the talker.
//
// Own agency first: a recipient whose own agency's EMERGENCY channel carried
// audio in the last second (a live caller or a queued replay) does not get
// foreign emergency audio in that time; its alert still arrives.
//
// Never: a gateway (LMR bridge) login, a paused gateway, a disabled account
// or an expired guest; another agency's TAK server or LMR bridge (the 911
// alert and the emergency bridge stay with the caller's agency); talk rights
// (nobody talks on an EMERGENCY channel); a clear from another agency.
//
// The server switch cross_agency_emergency (default on) turns it off.

import (
	"encoding/json"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// crossOwnFirstHold: how long a recipient's own agency's EMERGENCY
	// audio keeps foreign emergency audio away from it.
	crossOwnFirstHold = time.Second
	// crossRecheckEvery: the tick re-evaluates recipients at least this often
	// while an emergency is active, changed or not.
	crossRecheckEvery = 2 * time.Second
	// Label parts are cut to these many characters.
	crossLabelUserMax   = 48
	crossLabelAgencyMax = 40
)

// crossRecip is one phone or console of another agency that gets an
// emergency.
type crossRecip struct {
	key     string  // its key in s.clients
	agency  string  // its agency
	client  *Client // the record it was evaluated for
	addr    string  // the address the set went to
	channel int     // the common channel it has on (shown in its alert)
	label   string  // how it names the caller
	console bool
	tuned   bool   // evaluation only: it is tuned to channel, not monitoring
	sid     uint64 // a phone's sign-in (authSession.sid) the set went to
}

// crossCall is one active emergency's cross-agency state.
type crossCall struct {
	agency, user string
	since        time.Time
	chans        []int // the caller's cross-agency channels (last known)
	recips       map[string]*crossRecip
	resend       bool // a raise or re-send: send the set to every recipient
	hasFix       bool
	lat, lon     float64
	// labels: how each recipient agency names the caller, fixed when that
	// agency first gets this emergency and kept for its life (an agency
	// rename must not clear and re-ring every alert). Relabelled only when
	// the label has become a name in that agency (crossStableLabelLocked).
	labels map[string]string
	// noRepeat: the unit is past its cross-agency change budget; its clear
	// is sent once, without the two repeats.
	noRepeat bool
	// budget: the key of the change budget it was raised under (the
	// raising sign-in's, crossBudgetKey).
	budget string
}

// crossEmergencies is the server's cross-agency emergency state. Lock
// order: s.mu, then mu. The zero value is ready.
type crossEmergencies struct {
	mu        sync.Mutex
	calls     map[string]*crossCall // agency|user
	ownAudio  map[string]time.Time  // agency -> its last EMERGENCY audio frame
	gen       atomic.Uint64         // membership changes (emergencyMembersChanged)
	doneGen   uint64
	lastRun   time.Time
	reconcile sync.Mutex // one evaluation at a time
	// changes: per raising sign-in (crossBudgetKey), the raises and clears
	// sent at once to other agencies (crossChangeBurst, then one every
	// crossChangeEvery), kept across raise/clear cycles. Past it a raise
	// reaches other agencies at the next re-evaluation (within
	// crossRecheckEvery) and a clear is not repeated. It was kept per
	// callsign, so another account cycling a free callsign spent the
	// budget of the real unit that used it next (its raise reached partners
	// late, its clear without repeats); a session's own first raise now
	// always goes out at once with full repeats. Many sessions of one login
	// share the login's repeat budget (emergency_session.go). Under mu.
	changes map[string]*tokenBucket
}

// Per caller: raises and clears sent at once to other agencies.
const (
	crossChangeBurst = 6
	crossChangeEvery = 10 * time.Second
)

// takeChangeLocked spends one of the caller's cross-agency changes. Caller
// holds x.mu.
func (x *crossEmergencies) takeChangeLocked(key string, now time.Time) bool {
	if x.changes == nil {
		x.changes = map[string]*tokenBucket{}
	}
	b := x.changes[key]
	if b == nil {
		if len(x.changes) >= 8192 {
			full := monoNanos(now) - int64(crossChangeBurst)*crossChangeEvery.Nanoseconds()
			for k, v := range x.changes {
				if v.last < full {
					delete(x.changes, k)
				}
			}
		}
		b = &tokenBucket{}
		x.changes[key] = b
	}
	return b.take(monoNanos(now), 1/crossChangeEvery.Seconds(), crossChangeBurst)
}

func crossCallKey(agency, user string) string { return agency + "|" + user }

// crossBudgetKey: whose cross-agency change budget agency's user's
// emergency spends: the sign-in that raised it, else (a console, or a
// raise the server made) the callsign. Caller must not hold emergMu.
func (s *Server) crossBudgetKey(agency, user string) string {
	if e := s.emergencyFor(agency, user); e != nil && e.SessionID != 0 {
		return "sid:" + strconv.FormatUint(e.SessionID, 10)
	}
	return crossCallKey(agency, user)
}

func (s *Server) crossEmergencyEnabled() bool {
	return s.config == nil || s.config.CrossAgencyEmergency == nil || *s.config.CrossAgencyEmergency
}

// emergencyMembersChanged: something that decides who has which channel on
// changed (a JOIN, an always-listen list, a console's channel or monitors, a
// client record, a link or shared channel). Cheap: the tick re-evaluates.
func (s *Server) emergencyMembersChanged() { s.xemerg.gen.Add(1) }

// --- labels ----------------------------------------------------------------------

// cleanLabelPart drops control and format characters and cuts to max
// characters.
func cleanLabelPart(v string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range v {
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			continue
		}
		if n >= max {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

// crossAgencyLabelLocked: the agency part of a foreign caller's label: its
// name, or its id when another agency has the same name. Caller holds s.mu.
func (s *Server) crossAgencyLabelLocked(agency string) string {
	name := agency
	if a := s.agencies[agency]; a != nil && strings.TrimSpace(a.Name) != "" {
		name = strings.TrimSpace(a.Name)
		for id, o := range s.agencies {
			if id != agency && strings.EqualFold(strings.TrimSpace(o.Name), name) {
				name = agency
				break
			}
		}
	}
	name = strings.NewReplacer("[", "(", "]", ")").Replace(cleanLabelPart(name, crossLabelAgencyMax))
	if name == "" {
		name = "?"
	}
	return name
}

// nameTakenLocked: is name a callsign online or an account name in agency?
// Caller holds s.mu.
func (s *Server) nameTakenLocked(agency, name string) bool {
	if s.clientNamedLocked(agency, name) != nil || s.users[userKey(agency, name)] != nil {
		return true
	}
	return s.callsignOwnerLocked(agency, name) != ""
}

// crossLabelForLocked: how phones and consoles of recipient agency name
// caller user of agency: "callsign [Agency]", never a name of the
// recipient's own agency. Caller holds s.mu.
func (s *Server) crossLabelForLocked(agency, user, recipient string) string {
	u := cleanLabelPart(user, crossLabelUserMax)
	if u == "" {
		u = "?"
	}
	label := u + " [" + s.crossAgencyLabelLocked(agency) + "]"
	if !s.nameTakenLocked(recipient, label) {
		return label
	}
	base := u + " [" + cleanLabelPart(agency, crossLabelAgencyMax) + "]"
	label = base
	for i := 2; s.nameTakenLocked(recipient, label) && i < 100; i++ {
		label = base + " " + strconv.Itoa(i)
	}
	return label
}

// crossStableLabelLocked: the label recipient agency uses for cc, kept for
// the life of the emergency. The first evaluation for that agency fixes it;
// later ones keep it, whatever happened to the agency names since (a
// rename, or another agency taking the same name), unless it has become a
// callsign or account name in the recipient's agency: then it would read as
// a local unit, so it is worked out again as at the start. Caller holds
// s.mu and x.mu.
func (s *Server) crossStableLabelLocked(cc *crossCall, recipient string) string {
	if l, ok := cc.labels[recipient]; ok && !s.nameTakenLocked(recipient, l) {
		return l
	}
	l := s.crossLabelForLocked(cc.agency, cc.user, recipient)
	if cc.labels == nil {
		cc.labels = map[string]string{}
	}
	cc.labels[recipient] = l
	return l
}

// --- who has what on -------------------------------------------------------------

// crossPartnersLocked: the other agencies agency shares cross-agency channel
// ch with (nil when ch is not one for it): the other agencies of an active
// mutual-aid link on ch, or the other agencies with a record for an enabled
// shared channel that reaches both (dirChannelForNumberLocked never returns a
// disabled one). Caller holds s.mu.
func (s *Server) crossPartnersLocked(agency string, ch int) []string {
	if isDirChannel(ch) {
		d := s.dirChannelForNumberLocked(ch)
		if d == nil || !d.servesAgency(agency) {
			return nil
		}
		var out []string
		for a := range d.recAgencies {
			if a != agency && d.servesAgency(a) && s.agencies[a] != nil {
				out = append(out, a)
			}
		}
		return out
	}
	if !isSharedChannel(ch) {
		return nil
	}
	var out []string
	for _, link := range s.mutualAidLinks {
		if !link.Active || link.Channel != ch || !containsString(link.Agencies, agency) {
			continue
		}
		for _, a := range link.Agencies {
			if a != agency && a != "" && s.agencies[a] != nil && !containsString(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// crossChannelOK: is ch a cross-agency channel for agency now (an active link
// or an enabled shared channel that reaches it), whoever else is on it?
// Caller holds s.mu.
func (s *Server) crossChannelOK(agency string, ch int) bool {
	if isDirChannel(ch) {
		d := s.dirChannelForNumberLocked(ch)
		return d != nil && d.servesAgency(agency)
	}
	if !isSharedChannel(ch) {
		return false
	}
	for _, link := range s.mutualAidLinks {
		if link.Active && link.Channel == ch && containsString(link.Agencies, agency) {
			return true
		}
	}
	return false
}

// crossChannelsOfLocked: the cross-agency channels phone c has on, its
// selected channel first. Caller holds s.mu.
func (s *Server) crossChannelsOfLocked(c *Client) []int {
	var out []int
	for _, ch := range append([]int{c.Channel}, c.MonitoredChannels...) {
		if !containsInt(out, ch) && s.crossChannelOK(c.AgencyID, ch) {
			out = append(out, ch)
		}
	}
	return out
}

// crossPhoneMayHearLocked: may phone c get another agency's emergency at
// all? Caller holds s.mu.
func (s *Server) crossPhoneMayHearLocked(c *Client, now time.Time) bool {
	if c == nil || c.Addr == nil || isConsoleAddr(c.Addr) || isWebGuestAddr(c.Addr) {
		return false // a web guest hears its event's channels only (web_guest.go)
	}
	if s.isGatewayLogin(c) || s.gatewayPaused(c) {
		return false
	}
	u := s.accountFor(c)
	if s.userDisabledLocked(u) {
		return false
	}
	if u != nil && u.GuestExpiresAt != nil && !now.Before(*u.GuestExpiresAt) {
		return false
	}
	return true
}

// crossConsoleHasOnLocked: does console c (of another agency than the
// caller's) have cross-agency channel ch on, as the caller's partner?
// Caller holds s.mu.
func (s *Server) crossConsoleHasOnLocked(c *Client, callerAgency string, ch int, partners map[string]bool) bool {
	if !partners[c.AgencyID] && !isDirChannel(ch) {
		return false
	}
	if isDirChannel(ch) {
		d := s.dirChannelForNumberLocked(ch)
		return d != nil && d.servesAgency(callerAgency) && s.consoleListensDirLocked(c, d)
	}
	if c.DispatchAllCall {
		// All-call: being tuned to the channel does not count (the console
		// talks to every talkgroup), monitoring it does, as on a shared
		// channel (consoleListensDirLocked).
		return c.DispatchMonitor[channelKey(c.AgencyID, ch)]
	}
	return consoleHears(c, c.AgencyID, ch)
}

// crossRecipientsLocked evaluates who of other agencies gets cc now. Caller
// holds s.mu (read is enough) and x.mu.
func (s *Server) crossRecipientsLocked(cc *crossCall, now time.Time) map[string]*crossRecip {
	out := map[string]*crossRecip{}
	labels := map[string]string{} // this evaluation's, one check per agency
	labelFor := func(agency string) string {
		l, ok := labels[agency]
		if !ok {
			l = s.crossStableLabelLocked(cc, agency)
			labels[agency] = l
		}
		return l
	}
	add := func(key string, c *Client, ch int, tuned, console bool) {
		if r := out[key]; r != nil {
			// Its selected channel wins over one it only listens to; else
			// the first of the caller's (the caller's selected one first).
			if tuned && !r.tuned {
				r.channel, r.tuned = ch, true
			}
			return
		}
		out[key] = &crossRecip{key: key, agency: c.AgencyID, client: c, addr: c.Addr.String(),
			channel: ch, label: labelFor(c.AgencyID), console: console, tuned: tuned}
		if !console {
			out[key].sid = s.authSessions[c.Addr.String()].sid
		}
	}
	for _, ch := range cc.chans {
		partners := s.crossPartnersLocked(cc.agency, ch)
		pset := make(map[string]bool, len(partners))
		for _, p := range partners {
			pset[p] = true
			rec := s.channels[channelKey(p, ch)]
			if rec == nil {
				continue
			}
			rec.mu.RLock()
			for key, c := range rec.Clients {
				if c.AgencyID == p && s.crossPhoneMayHearLocked(c, now) {
					add(key, c, ch, true, false)
				}
			}
			rec.mu.RUnlock()
		}
		if len(pset) > 0 {
			s.monitorsOfLocked(ch, func(c *Client) {
				if pset[c.AgencyID] && c.Channel != ch && s.crossPhoneMayHearLocked(c, now) {
					add(userKey(c.AgencyID, c.Username), c, ch, false, false)
				}
			})
		}
		// Consoles: their own agency's (a super admin console already hears
		// every agency's EMERGENCY channel and gets every alert).
		if !s.crossChannelOK(cc.agency, ch) {
			continue
		}
		for key := range s.dispatchConns {
			c := s.clients[key]
			if c == nil || c.AgencyID == "" || c.AgencyID == cc.agency || c.Addr == nil {
				continue
			}
			if s.crossConsoleHasOnLocked(c, cc.agency, ch, pset) {
				add(key, c, ch, c.Channel == ch, true)
			}
		}
	}
	return out
}

// --- sending -----------------------------------------------------------------------

// crossSend is one alert to deliver after the locks are released.
type crossSend struct {
	addr *net.UDPAddr
	pkt  []byte
	dc   *DispatchConn
	text []byte
}

func crossAlertPacket(r *crossRecip, cc *crossCall, active bool) []byte {
	if !active {
		// Channel 99: see the top of the file.
		return buildEmergencyAlert(EmergencyChannel, r.label, false)
	}
	pkt := buildEmergencyAlert(r.channel, r.label, true)
	if cc.hasFix {
		pkt = appendFix(pkt, cc.lat, cc.lon)
	}
	return pkt
}

// crossConsoleMessage is the console's "emergency" message for a foreign
// caller: on the console's own agency (the row the common channel sits on
// there), the caller named by its label, plus where it is from.
func (s *Server) crossConsoleMessageLocked(r *crossRecip, cc *crossCall, active bool) []byte {
	msg := map[string]interface{}{
		"type": "emergency", "agency": r.agency, "channel": r.channel, "user": r.label, "active": active,
		"at": cc.since.UnixMilli(), "foreign": true, "from_agency": cc.agency,
		"from_agency_name": s.crossAgencyLabelLocked(cc.agency),
	}
	if active && cc.hasFix {
		msg["lat"], msg["lon"] = cc.lat, cc.lon
	}
	data, _ := json.Marshal(msg)
	return data
}

// crossAlertLocked queues the set or clear for r at its current address or
// console. Caller holds s.mu.
func (s *Server) crossAlertLocked(out []crossSend, r *crossRecip, cc *crossCall, active bool) []crossSend {
	c := s.clients[r.key]
	if c == nil || c.Addr == nil {
		return out
	}
	if r.console {
		if dc := s.dispatchConns[r.key]; dc != nil {
			out = append(out, crossSend{dc: dc, text: s.crossConsoleMessageLocked(r, cc, active)})
		}
		return out
	}
	pkt := crossAlertPacket(r, cc, active)
	if active {
		// A set: earlier clears of this label must not follow it.
		s.clearRepeats.cancel(cc.agency, cc.user, r.label, r.key, true)
	} else if !cc.noRepeat {
		// A clear goes twice more (emergency_repeat.go).
		s.clearRepeats.add(&clearRepeat{first: time.Now(), agency: cc.agency, unit: cc.user, user: r.label,
			foreign: true, keys: []string{r.key}, pkt: pkt})
	}
	return append(out, crossSend{addr: c.Addr, pkt: pkt})
}

func (s *Server) deliverCross(sends []crossSend) {
	for _, x := range sends {
		if x.dc != nil {
			select {
			case x.dc.Text <- x.text:
			default:
			}
			continue
		}
		s.sendPacket(x.pkt, x.addr)
	}
}

// --- lifecycle -------------------------------------------------------------------

// crossEmergencyRaised: an emergency was raised or re-sent (the caller's
// phone re-sends until confirmed, and with a new position). Every recipient
// gets the set again; new ones are found. Caller must not hold s.mu.
func (s *Server) crossEmergencyRaised(agency, user string) {
	lat, lon, ok := s.unitPosition(agency, user)
	budget := s.crossBudgetKey(agency, user)
	x := &s.xemerg
	x.mu.Lock()
	if x.calls == nil {
		x.calls = map[string]*crossCall{}
	}
	cc := x.calls[crossCallKey(agency, user)]
	now := time.Now()
	later := false
	if cc == nil {
		cc = &crossCall{agency: agency, user: user, since: now, recips: map[string]*crossRecip{}, budget: budget}
		x.calls[crossCallKey(agency, user)] = cc
		// A new raise past the raising session's change budget: other
		// agencies get it at the tick's next re-evaluation, not at once.
		later = !x.takeChangeLocked(budget, now)
	}
	cc.resend = true
	cc.hasFix, cc.lat, cc.lon = ok, lat, lon
	x.mu.Unlock()
	if !later {
		s.reconcileCrossEmergencies()
	}
}

// crossEmergencyCleared: the emergency ended (the caller, a supervisor of its
// agency, the dashboard or the timeout): every recipient gets the clear.
// Caller must not hold s.mu.
func (s *Server) crossEmergencyCleared(agency, user string) {
	x := &s.xemerg
	x.reconcile.Lock()
	defer x.reconcile.Unlock()
	x.mu.Lock()
	cc := x.calls[crossCallKey(agency, user)]
	delete(x.calls, crossCallKey(agency, user))
	if cc != nil && len(cc.recips) > 0 && !x.takeChangeLocked(nonEmpty(cc.budget, crossCallKey(agency, user)), time.Now()) {
		cc.noRepeat = true
	}
	x.mu.Unlock()
	if cc == nil {
		return
	}
	var sends []crossSend
	s.mu.RLock()
	for _, r := range sortedRecips(cc.recips) {
		sends = s.crossAlertLocked(sends, r, cc, false)
	}
	s.mu.RUnlock()
	s.deliverCross(sends)
}

func sortedRecips(m map[string]*crossRecip) []*crossRecip {
	out := make([]*crossRecip, 0, len(m))
	for _, r := range m {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out
}

// crossEmergencyTick re-evaluates recipients when something changed, and
// every crossRecheckEvery regardless, while an emergency is active.
func (s *Server) crossEmergencyTick() {
	x := &s.xemerg
	x.mu.Lock()
	n := len(x.calls)
	due := n > 0 && (x.gen.Load() != x.doneGen || time.Since(x.lastRun) >= crossRecheckEvery)
	x.mu.Unlock()
	if due {
		s.reconcileCrossEmergencies()
	}
}

// reconcileCrossEmergencies brings every active emergency's recipients up to
// date: a set to each new one (and to all after a raise), a clear to each one
// that no longer qualifies. Caller must not hold s.mu.
func (s *Server) reconcileCrossEmergencies() {
	x := &s.xemerg
	x.reconcile.Lock()
	defer x.reconcile.Unlock()
	gen := x.gen.Load()
	now := time.Now()
	enabled := s.crossEmergencyEnabled()
	var sends []crossSend

	s.mu.RLock()
	x.mu.Lock()
	keys := make([]string, 0, len(x.calls))
	for k := range x.calls {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		cc := x.calls[k]
		if !s.emergencyActiveFor(cc.agency, cc.user) {
			// Cleared while a re-send was on its way here (emergMu is a
			// leaf lock: nothing holding it takes s.mu or x.mu).
			for _, r := range sortedRecips(cc.recips) {
				sends = s.crossAlertLocked(sends, r, cc, false)
			}
			delete(x.calls, k)
			continue
		}
		// The caller's channels: from its live record; kept as they were
		// while it is away (a phone that died mid-emergency).
		if c := s.clients[userKey(cc.agency, cc.user)]; c != nil && !isConsoleAddr(c.Addr) {
			cc.chans = s.crossChannelsOfLocked(c)
		}
		next := map[string]*crossRecip{}
		if enabled && len(cc.chans) > 0 {
			next = s.crossRecipientsLocked(cc, now)
		}
		for _, r := range sortedRecips(cc.recips) {
			n := next[r.key]
			if n == nil {
				sends = s.crossAlertLocked(sends, r, cc, false)
				continue
			}
			if n.label != r.label {
				sends = s.crossAlertLocked(sends, r, cc, false)
			}
		}
		for _, n := range sortedRecips(next) {
			r := cc.recips[n.key]
			switch {
			case r == nil || cc.resend || n.label != r.label || n.channel != r.channel:
				sends = s.crossAlertLocked(sends, n, cc, true)
			case n.console && (n.addr != r.addr || n.client != r.client):
				sends = s.crossAlertLocked(sends, n, cc, true)
			case n.addr != r.addr || n.client != r.client || n.sid != r.sid:
				// The same phone signed in again or moved address: sent
				// again at most once per emergencySyncQuiet (a reconnect
				// loop must not ring a hidden alert over and over,
				// emergency_sync.go).
				if s.emergencySync.allow(k, n.key, now) {
					sends = s.crossAlertLocked(sends, n, cc, true)
				}
			}
		}
		cc.recips = next
		cc.resend = false
	}
	x.doneGen, x.lastRun = gen, now
	x.mu.Unlock()
	s.mu.RUnlock()
	s.deliverCross(sends)
}

// crossEmergencyFor: the recipients of an active emergency (tests, the
// dashboard). Copies.
func (s *Server) crossEmergencyFor(agency, user string) []crossRecip {
	x := &s.xemerg
	x.mu.Lock()
	defer x.mu.Unlock()
	cc := x.calls[crossCallKey(agency, user)]
	if cc == nil {
		return nil
	}
	var out []crossRecip
	for _, r := range sortedRecips(cc.recips) {
		out = append(out, *r)
	}
	return out
}

// --- audio -------------------------------------------------------------------------

// relayCrossEmergencyAudio delivers one EMERGENCY channel frame of agency's
// user (live or a queued replay) to that emergency's recipients in other
// agencies, as their own agency's EMERGENCY channel audio, named by the
// label. Each frame checks the recipient is still the record it was
// evaluated for and still has the common channel on; everything else (a
// link, a share, an account) is re-evaluated by the tick.
func (s *Server) relayCrossEmergencyAudio(agency, user string, packet *AudioPacket, audioData []byte) {
	now := time.Now()
	x := &s.xemerg
	x.mu.Lock()
	if x.ownAudio == nil {
		x.ownAudio = map[string]time.Time{}
	}
	x.ownAudio[agency] = now
	cc := x.calls[crossCallKey(agency, user)]
	var recips []crossRecip
	if cc != nil {
		for _, r := range cc.recips {
			if now.Sub(x.ownAudio[r.agency]) < crossOwnFirstHold {
				continue // its own agency's emergency first
			}
			recips = append(recips, *r)
		}
	}
	x.mu.Unlock()
	if len(recips) == 0 || len(audioData) == 0 {
		return
	}
	sort.Slice(recips, func(i, j int) bool { return recips[i].key < recips[j].key })

	type frames struct{ plain, tagged []byte }
	byLabel := map[string]*frames{}
	consoleFrames := map[string][]byte{} // agency + "\x00" + label
	frameFor := func(label string) *frames {
		f := byLabel[label]
		if f == nil {
			p := *packet
			p.Username = label
			f = &frames{}
			switch {
			case packet.RTP != nil:
				f.plain = append([]byte{PacketTypeAudioRtp}, SerializeAudioRtpPacket(&p)...)
				f.tagged = tagRTPAudio(EmergencyChannel, f.plain)
			case packet.Codec == CodecOpus:
				f.plain = append([]byte{PacketTypeAudioOpus}, SerializeAudioPacket(&p)...)
				f.tagged = f.plain // as for the agency's own: only RTP is tagged
			default:
				f.plain = append([]byte{PacketTypeAudio}, SerializeAudioPacket(&p)...)
				f.tagged = f.plain
			}
			byLabel[label] = f
		}
		return f
	}

	sentTo := map[string]bool{}
	s.mu.RLock()
	for i := range recips {
		r := &recips[i]
		c := s.clients[r.key]
		if c == nil || c != r.client || c.Addr == nil {
			continue
		}
		if r.console {
			dc := s.dispatchConns[r.key]
			if dc == nil || packet.Codec != CodecOpus {
				continue
			}
			// On the console's own EMERGENCY row (the frame names its agency).
			fk := r.agency + "\x00" + r.label
			frame := consoleFrames[fk]
			if frame == nil {
				frame = dispatchAudioFrame(EmergencyChannel, r.label, r.agency, packet.AudioData)
				consoleFrames[fk] = frame
			}
			select {
			case dc.Send <- frame:
			default:
			}
			continue
		}
		if c.Channel != r.channel && !containsInt(c.MonitoredChannels, r.channel) {
			continue // left the common channel; the tick sends the clear
		}
		if s.gatewayPaused(c) {
			continue
		}
		a := c.Addr.String()
		if sentTo[a] {
			continue
		}
		sentTo[a] = true
		f := frameFor(r.label)
		if c.EmergencyAware {
			s.sendPacket(f.tagged, c.Addr)
		} else {
			s.sendPacket(f.plain, c.Addr)
		}
	}
	s.mu.RUnlock()
}
