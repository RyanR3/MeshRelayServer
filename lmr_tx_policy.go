// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Who may key an LMR bridge's radio, sharing a bridge with every agency, and
// one talker per radio across agencies.
//
// Sharing a bridge used to mean "may transmit" as well as "may listen": every
// user of every agency the bridge reached could key a real radio on a licensed
// frequency. The owner can now narrow that per bridge (TxPolicy):
//
//	""         everyone the bridge reaches (the old behaviour, still the default)
//	"owner"    only the owner agency's users
//	"selected" only the agencies in TxAgencies and the accounts in TxUsers
//	           (the owner is not implied: it must be listed to transmit)
//	"none"     listen only: no phone, console or emergency keys the radio
//
// The policy narrows transmit only. Listening is never affected, the guest rule
// and the transmit time limit (bridge_tx.go) still apply on top, and the
// bridge's own gateway is never gated: its audio is what the radio received.
//
// ShareAll lets the server admin hand one bridge to every agency, present and
// future, without listing them. It is refused while TxPolicy is "", so a
// bridge shared with everyone can never also mean "everyone may key it" by
// accident.
//
// Floor control is per agency, so two agencies sharing one bridge could both
// hold "the floor" and key the same radio at once. The interlock at the end of
// this file is a second, bridge-level rule: one talker per radio at a time,
// whatever floor control says.

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
)

// Transmit policies (LMRBridge.TxPolicy).
const (
	LMRTxEveryone = ""
	LMRTxOwner    = "owner"
	LMRTxSelected = "selected"
	LMRTxNone     = "none"
)

// Bounds on what one bridge may list, so a request cannot grow the file
// without limit.
const (
	lmrTxMaxAgencies = 500
	lmrTxMaxUsers    = 2000
)

func validLMRTxPolicy(p string) bool {
	switch p {
	case LMRTxEveryone, LMRTxOwner, LMRTxSelected, LMRTxNone:
		return true
	}
	return false
}

// shareAllReaches: which agencies a share-all bridge reaches without being
// listed. Guest-event agencies are temporary and open to outsiders, so they
// still need an explicit share.
func shareAllReaches(agencyID string) bool {
	return agencyID != "" && !strings.HasPrefix(agencyID, "event-")
}

// txRule resolves the bridge's stored policy (tx_rule.go). "" is everyone
// the bridge reaches: LMR keeps the meaning bridges had before the setting
// existed (Zello mappings read "" the other way, as listen only).
func (b *LMRBridge) txRule() txRule {
	p := b.TxPolicy
	if p == LMRTxEveryone {
		p = txEveryone
	}
	return txRule{policy: p, owner: b.ownerAgency(), agencies: b.TxAgencies, users: b.TxUsers}
}

// mayTransmit: may a user of agencyID, signed in as the login account
// accountKey (userKey form; "" when there is none or the sender is a
// console), key this bridge's radio? It does not check that the bridge
// reaches the agency; callers do that first.
func (b *LMRBridge) mayTransmit(agencyID, accountKey string) bool {
	return b.txRule().allows(agencyID, accountKey)
}

// mayTransmitAgency is the agency-level form, for senders with no single
// login account behind them (a dispatch console, Zello, the SIP gateway).
// Grants to individual users never let an agency's console key the radio.
func (b *LMRBridge) mayTransmitAgency(agencyID string) bool {
	return b.mayTransmit(agencyID, "")
}

// lmrTxRefusalText is what a refused phone or console is shown.
func lmrTxRefusalText(b *LMRBridge) string { return b.txRule().refusalText(true) }

// lmrTxPolicyLabel names a stored LMR policy in logs and the activity log.
func lmrTxPolicyLabel(p string) string {
	if p == LMRTxEveryone {
		return txPolicyLabel(txEveryone)
	}
	return txPolicyLabel(p)
}

// lmrTxSummary says, for one agency's dashboard, what that agency may do on
// the bridge.
func lmrTxSummary(b *LMRBridge, agencyID string) string {
	return b.txRule().summary(agencyID, "bridge")
}

// normalizeLMRTxOnLoad checks the transmit fields of a bridge read from disk.
// An unknown policy is a hand edit or a newer server's value: it becomes
// "none" (fail closed) and is logged. Lists are de-duplicated.
func normalizeLMRTxOnLoad(b *LMRBridge) {
	if !validLMRTxPolicy(b.TxPolicy) {
		log.Printf("LMR: bridge %s has unknown tx_policy %q; treating it as listen only", b.ID, b.TxPolicy)
		b.TxPolicy = LMRTxNone
	}
	if b.ShareAll && b.TxPolicy == LMRTxEveryone {
		// The API never writes this pair: shared with every agency AND every
		// agency may key the radio. Fail closed rather than guess.
		log.Printf("LMR: bridge %s is shared with every agency but has no transmit policy; treating it as listen only", b.ID)
		b.TxPolicy = LMRTxNone
	}
	b.TxAgencies = dedupeNonEmpty(b.TxAgencies)
	b.TxUsers = dedupeNonEmpty(b.TxUsers)
}

func dedupeNonEmpty(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// --- reach -------------------------------------------------------------------

// lmrBridgeAgenciesLocked is every agency the bridge reaches: the explicit
// list first, in its stored order, then (share-all) every other agency on the
// server except guest-event agencies, sorted. Everything that fans out to "the
// agencies of a bridge" uses this, so a share-all bridge behaves exactly like
// one that lists every agency. Caller holds s.mu (read is enough).
func (s *Server) lmrBridgeAgenciesLocked(b *LMRBridge) []string {
	out := make([]string, 0, len(b.Agencies))
	seen := make(map[string]bool, len(b.Agencies))
	for _, a := range b.Agencies {
		if a != "" && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	if b.ShareAll {
		var extra []string
		for id := range s.agencies {
			if !seen[id] && shareAllReaches(id) {
				extra = append(extra, id)
			}
		}
		sort.Strings(extra)
		out = append(out, extra...)
	}
	return out
}

// ensureShareAllLMRChannelsLocked gives an agency the channel record of every
// share-all bridge, so an agency created after the bridge was shared has the
// channel to join. Caller holds s.mu for writing.
func (s *Server) ensureShareAllLMRChannelsLocked(agencyID string) {
	if !shareAllReaches(agencyID) {
		return
	}
	for _, b := range s.lmrBridges {
		if b.ShareAll {
			s.ensureLMRChannel(agencyID, b.Channel, b.displayName())
		}
	}
}

// pruneLMRTxLocked drops chosen agencies and users the bridge no longer
// reaches (an unshare, share-all turned off, an account gone), so a later
// re-share does not silently bring an old transmit grant back. Caller holds
// s.mu for writing. Reports whether anything was removed.
func (s *Server) pruneLMRTxLocked(b *LMRBridge) bool {
	if len(b.TxAgencies) == 0 && len(b.TxUsers) == 0 {
		return false
	}
	reach := map[string]bool{}
	for _, a := range s.lmrBridgeAgenciesLocked(b) {
		reach[a] = true
	}
	changed := false
	var agencies []string
	for _, a := range b.TxAgencies {
		if reach[a] {
			agencies = append(agencies, a)
		} else {
			changed = true
		}
	}
	var users []string
	for _, k := range b.TxUsers {
		if u := s.users[k]; u != nil && reach[u.AgencyID] {
			users = append(users, k)
		} else {
			changed = true
		}
	}
	b.TxAgencies, b.TxUsers = agencies, users
	return changed
}

// dropLMRTxUserLocked forgets an account that was deleted or renamed, so a
// new account later created under the same name does not inherit its right to
// key a radio. Caller holds s.mu for writing.
func (s *Server) dropLMRTxUserLocked(accountKey string) {
	s.renameLMRTxUserLocked(accountKey, "", false)
}

// renameLMRTxUserLocked moves an account's grants to its new key (keep), or
// drops them. Caller holds s.mu for writing.
func (s *Server) renameLMRTxUserLocked(oldKey, newKey string, keep bool) {
	changed := false
	for _, b := range s.lmrBridges {
		if containsString(b.TxUsers, oldKey) {
			kept := make([]string, 0, len(b.TxUsers))
			for _, k := range b.TxUsers {
				if k != oldKey {
					kept = append(kept, k)
				}
			}
			if keep && newKey != "" && !containsString(kept, newKey) {
				kept = append(kept, newKey)
			}
			b.TxUsers = kept
			changed = true
		}
	}
	if changed {
		// Written under the lock, as the users file is by the same callers.
		if err := s.saveLMRBridgesLocked(); err != nil {
			log.Printf("LMR: failed to save bridges after an account change: %v", err)
		}
	}
	// The same for Zello mappings (zello_tx_policy.go).
	zChanged := false
	for _, b := range s.zelloBridges {
		for i := range b.Mappings {
			m := &b.Mappings[i]
			if !containsString(m.TxUsers, oldKey) {
				continue
			}
			m.TxUsers = filterStrings(m.TxUsers, func(k string) bool { return k != oldKey })
			if keep && newKey != "" && !containsString(m.TxUsers, newKey) {
				m.TxUsers = append(m.TxUsers, newKey)
			}
			zChanged = true
		}
	}
	if zChanged {
		if err := s.saveZelloBridgesLocked(); err != nil {
			log.Printf("Zello: failed to save bridges after an account change: %v", err)
		}
	}
	// And shared channels (dir_channels.go).
	dChanged := false
	for _, d := range s.dirChannels {
		if !containsString(d.TxUsers, oldKey) {
			continue
		}
		d.TxUsers = filterStrings(d.TxUsers, func(k string) bool { return k != oldKey })
		if keep && newKey != "" && !containsString(d.TxUsers, newKey) {
			d.TxUsers = append(d.TxUsers, newKey)
		}
		dChanged = true
	}
	if dChanged {
		if err := s.saveDirChannelsLocked(); err != nil {
			log.Printf("Shared channels: failed to save after an account change: %v", err)
		}
	}
}

// --- who is sending ----------------------------------------------------------

// accountKeyLocked is the login account behind a client, in userKey form, by
// the same rule as accountFor: the account that JOINed the callsign, else the
// account named like the callsign in the client's own agency. Never a
// callsign alone, and never an account in another agency. Caller holds s.mu.
func (s *Server) accountKeyLocked(c *Client) string {
	if c == nil {
		return ""
	}
	if c.Account != "" {
		if _, ok := s.users[c.Account]; ok {
			return c.Account
		}
	}
	k := userKey(c.AgencyID, c.Username)
	if _, ok := s.users[k]; ok {
		return k
	}
	return ""
}

// lmrBlockedGatewaysLocked lists the addresses of online bridge gateways this
// sender may not key. relayAudioData and the Zello inbound path treat them as
// already served, so no side path (always-listen, an ad-hoc group, Zello)
// reaches a radio its policy forbids. Bridges with the default policy are
// skipped first, so the usual cost is one pass over a short list. Caller
// holds s.mu (read is enough).
func (s *Server) lmrBlockedGatewaysLocked(agencyID, accountKey string) []string {
	var out []string
	for _, b := range s.lmrBridges {
		if b.TxPolicy == LMRTxEveryone || b.mayTransmit(agencyID, accountKey) {
			continue
		}
		if c := s.clients[userKey(b.ownerAgency(), b.Username)]; c != nil && c.Addr != nil && s.ownLMRBridge(c) != nil {
			out = append(out, c.Addr.String())
		}
	}
	return out
}

// addActivity records an activity entry; test servers may have no log.
func (s *Server) addActivity(eventType, username, details, agencyID string) {
	if s.activityLog != nil {
		s.activityLog.Add(eventType, username, details, agencyID)
	}
}

// --- one talker per radio ----------------------------------------------------

// lmrTalkWindow: a talker who has sent a frame this recently still holds the
// radio. Frames arrive every 20-60 ms, so this is well clear of jitter, and a
// released PTT frees the radio within half a second.
const lmrTalkWindow = 500 * time.Millisecond

type lmrTalkSlot struct {
	id         string // agency + account + callsign: never the callsign alone
	callsign   string
	agency     string
	agencyName string
	last       time.Time
	emergency  bool
}

// lmrTalkInterlock remembers the current talker per bridge. One entry per
// bridge (at most the 50 channels of the LMR block), on its own mutex, so the
// audio path never holds s.mu while it is used.
type lmrTalkInterlock struct {
	mu sync.Mutex
	m  map[string]*lmrTalkSlot
}

// take reports whether a frame from id may go to the bridge now, taking or
// refreshing the slot when it may. A different identity is refused while the
// holder has sent a frame within lmrTalkWindow, unless the newcomer is an
// emergency and the holder is not: an emergency takes the radio over. holder
// is the current holder's name for the refusal, with its agency when that is
// not the refused sender's agency.
func (l *lmrTalkInterlock) take(bridgeID string, slot lmrTalkSlot, now time.Time) (ok bool, holder string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if name, busy := l.busyLocked(bridgeID, slot, now); busy {
		return false, name
	}
	l.setLocked(bridgeID, slot, now)
	return true, ""
}

// busyLocked: is the slot held by someone else, and by whom (take's rule)?
// Caller holds l.mu.
func (l *lmrTalkInterlock) busyLocked(bridgeID string, slot lmrTalkSlot, now time.Time) (string, bool) {
	st := l.m[bridgeID]
	if st != nil && st.id != slot.id && now.Sub(st.last) < lmrTalkWindow && !(slot.emergency && !st.emergency) {
		name := st.callsign
		if st.agency != slot.agency && st.agencyName != "" && st.agencyName != st.callsign {
			name += " (" + st.agencyName + ")"
		}
		return name, true
	}
	return "", false
}

// setLocked gives the slot to slot. Caller holds l.mu.
func (l *lmrTalkInterlock) setLocked(bridgeID string, slot lmrTalkSlot, now time.Time) {
	if l.m == nil {
		l.m = map[string]*lmrTalkSlot{}
	}
	st := l.m[bridgeID]
	if st == nil {
		if len(l.m) > 256 { // bounded: bridges come and go
			for k, v := range l.m {
				if now.Sub(v.last) > time.Minute {
					delete(l.m, k)
				}
			}
		}
		st = &lmrTalkSlot{}
		l.m[bridgeID] = st
	}
	slot.last = now
	*st = slot
}

// releaseEmergency frees every radio an emergency of agency's callsign holds
// (the emergency was cleared).
func (l *lmrTalkInterlock) releaseEmergency(agency, callsign string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, st := range l.m {
		if st.emergency && st.agency == agency && st.callsign == callsign {
			delete(l.m, id)
		}
	}
}

func lmrTalkerID(agencyID, accountKey, callsign string) string {
	return agencyID + "\x00" + accountKey + "\x00" + callsign
}

// --- emergency forwarding -----------------------------------------------------

// noteEmergencyWithheld logs, once per emergency, that a unit's emergency
// audio is not going to its agency's emergency LMR bridge because the
// bridge's transmit policy does not allow that agency or account.
func (s *Server) noteEmergencyWithheld(agencyID, user string, b *LMRBridge) {
	var since time.Time
	if e := s.emergencyFor(agencyID, user); e != nil {
		since = e.Since
	}
	k := agencyID + "\x00" + user
	s.lmrEmergMu.Lock()
	if s.lmrEmergWithheld == nil || len(s.lmrEmergWithheld) > 1024 {
		s.lmrEmergWithheld = map[string]time.Time{}
	}
	prev, seen := s.lmrEmergWithheld[k]
	first := !seen || !prev.Equal(since)
	s.lmrEmergWithheld[k] = since
	s.lmrEmergMu.Unlock()
	if since.IsZero() {
		// No live emergency record (a replay after it was cleared): fall back
		// to once per burst.
		first = s.lmrTxNote.note("emerg#"+k, time.Now())
	}
	if !first {
		return
	}
	log.Printf("Emergency [%s]: %q not sent to LMR bridge %q — its transmit policy (%s) does not allow this unit",
		agencyID, user, b.displayName(), lmrTxPolicyLabel(b.TxPolicy))
	s.addActivity("bridge_tx_refused", user,
		"Emergency audio not sent to LMR bridge "+b.displayName()+": not allowed to transmit there", agencyID)
}

// --- dashboard API ------------------------------------------------------------
//
// PUT /api/my-agency/lmr-bridges/{id}/transmit  (owner agency admin, or server admin)
// PUT /api/lmr-bridges/{id}/transmit            (server admin)
//
//	{"tx_policy": "selected", "tx_agencies": ["fire"], "tx_users": ["fire:bob"], "share_all": false}
//
// Every field is optional; what is left out is kept. Only a server admin may
// turn share_all on; the owner may turn it off.

type lmrTxRequest struct {
	TxPolicy   *string   `json:"tx_policy"`
	TxAgencies *[]string `json:"tx_agencies"`
	TxUsers    *[]string `json:"tx_users"`
	ShareAll   *bool     `json:"share_all"`
	// Shared channels only (radio_keyers.go): a change that lets more
	// people key a linked radio (transmit on) needs ConfirmRadio, or
	// ConfirmEveryAgency when they would be every agency.
	ConfirmRadio       bool `json:"confirm_radio"`
	ConfirmEveryAgency bool `json:"confirm_every_agency"`
}

func (s *Server) handleLMRBridgeTransmit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	id := mux.Vars(r)["id"]
	mine, isSuper := s.callerAgency(r)
	by := "server admin"
	if sess := s.getSession(r); sess != nil && sess.Username != "" {
		by = sess.Username
	}
	var req lmrTxRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}

	var (
		added, removed []string
		channel        int
		name, owner    string
		enabled        bool
		changes        []string
		reachChanged   bool
		resp           map[string]interface{}
	)
	code, msg := func() (int, string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		b := s.lmrBridges[id]
		if b == nil {
			return http.StatusNotFound, "bridge not found"
		}
		if !b.ownedBy(mine) && !isSuper {
			return http.StatusForbidden, "only the owning agency can change who may transmit on this bridge"
		}

		policy := b.TxPolicy
		if req.TxPolicy != nil {
			policy = strings.TrimSpace(*req.TxPolicy)
			if !validLMRTxPolicy(policy) {
				return http.StatusBadRequest, "unknown transmit policy"
			}
		}
		shareAll := b.ShareAll
		if req.ShareAll != nil {
			shareAll = *req.ShareAll
		}
		if shareAll && !b.ShareAll && !isSuper {
			return http.StatusForbidden, "only the server admin can share a bridge with every agency"
		}
		if shareAll && policy == LMRTxEveryone {
			if b.ShareAll {
				return http.StatusBadRequest, "this bridge is shared with every agency: choose who can transmit (it cannot be everyone), or turn off sharing with every agency first"
			}
			return http.StatusBadRequest, "choose who can transmit before sharing with every agency"
		}

		// Reach under the NEW share setting.
		reaches := func(a string) bool {
			if s.agencies[a] == nil {
				return false
			}
			return b.listsAgency(a) || (shareAll && shareAllReaches(a))
		}
		visibleAgency, visibleUser := s.txVisibilityLocked(isSuper, mine, b.listsAgency)

		agencies, users := b.TxAgencies, b.TxUsers
		if policy != LMRTxSelected {
			agencies, users = nil, nil
		} else {
			var msg string
			agencies, users, msg = s.resolveTxChoicesLocked(txChoices{
				reqAgencies: req.TxAgencies, reqUsers: req.TxUsers,
				curAgencies: b.TxAgencies, curUsers: b.TxUsers,
				reaches: reaches, visibleAgency: visibleAgency, visibleUser: visibleUser, what: "bridge",
			})
			if msg != "" {
				return http.StatusBadRequest, msg
			}
		}

		if policy != b.TxPolicy {
			changes = append(changes, "who can transmit: "+lmrTxPolicyLabel(b.TxPolicy)+" -> "+lmrTxPolicyLabel(policy))
		}
		if policy == LMRTxSelected && (!sameStrings(agencies, b.TxAgencies) || !sameStrings(users, b.TxUsers)) {
			changes = append(changes, fmt.Sprintf("chosen: %d agencies, %d users", len(agencies), len(users)))
		}
		if shareAll != b.ShareAll {
			changes = append(changes, map[bool]string{true: "shared with every agency: ON", false: "shared with every agency: off"}[shareAll])
		}

		before := s.lmrBridgeAgenciesLocked(b)
		b.TxPolicy, b.TxAgencies, b.TxUsers, b.ShareAll = policy, agencies, users, shareAll
		// Share-all on: its recordings view starts now; off: the time goes
		// (lmr_history.go).
		syncLMRGrantsLocked(b, nowRFC3339())
		after := s.lmrBridgeAgenciesLocked(b)
		added, removed = diffStrings(after, before), diffStrings(before, after)
		reachChanged = len(added) > 0 || len(removed) > 0
		channel, name, owner, enabled = b.Channel, b.displayName(), b.ownerAgency(), b.Enabled
		for _, a := range added {
			s.ensureLMRChannel(a, channel, name)
		}
		for _, a := range removed {
			delete(s.channels, channelKey(a, channel))
		}
		resp = map[string]interface{}{
			"status": "ok", "tx_policy": b.TxPolicy, "share_all": b.ShareAll,
			"tx_agencies": append([]string{}, b.TxAgencies...), "tx_users": append([]string{}, b.TxUsers...),
		}
		if !isSuper {
			// The owner sees only what it could pick.
			resp["tx_agencies"] = filterStrings(b.TxAgencies, visibleAgency)
			resp["tx_users"] = filterStrings(b.TxUsers, visibleUser)
		}
		return 0, ""
	}()
	if code != 0 {
		writeJSONError(w, code, msg)
		return
	}

	if enabled {
		if len(added) > 0 {
			go s.notifyLMRChannel(added, channel, name, true)
		}
		if len(removed) > 0 {
			go s.notifyLMRChannel(removed, channel, name, false)
		}
	}
	if reachChanged {
		s.lmrMarkersChanged() // ATAK marker follows the bridge (lmr_atak.go)
	}
	if err := s.saveLMRBridges(); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	if len(changes) > 0 {
		who := by
		if isSuper {
			who = by + " (server admin)"
		}
		detail := "LMR bridge " + name + " (ch " + itoa(channel) + "): " + strings.Join(changes, "; ")
		log.Printf("LMR: bridge %q (ch %d): %s by %q", name, channel, strings.Join(changes, "; "), who)
		s.addActivity("lmr_tx_policy", who, detail, owner)
	}
	json.NewEncoder(w).Encode(resp)
}

func filterStrings(in []string, keep func(string) bool) []string {
	out := []string{}
	for _, v := range in {
		if keep(v) {
			out = append(out, v)
		}
	}
	return out
}

// diffStrings: the values of a that are not in b.
func diffStrings(a, b []string) []string {
	in := make(map[string]bool, len(b))
	for _, v := range b {
		in[v] = true
	}
	var out []string
	for _, v := range a {
		if !in[v] {
			out = append(out, v)
		}
	}
	return out
}

func sameStrings(a, b []string) bool {
	return len(diffStrings(a, b)) == 0 && len(diffStrings(b, a)) == 0
}

// txVisibilityLocked: what an admin may see and choose in the transmit
// pickers. An agency admin works only with agencies it can already see (on
// the list, or discoverable) and with its own users. Grants the server admin
// made beyond that are kept untouched and not shown, so the owner's page
// never reveals a hidden agency or another agency's accounts. Caller holds
// s.mu.
func (s *Server) txVisibilityLocked(isSuper bool, mine string, listed func(string) bool) (visibleAgency, visibleUser func(string) bool) {
	visibleAgency = func(a string) bool {
		if isSuper || listed(a) {
			return true
		}
		ag := s.agencies[a]
		return ag != nil && ag.Discoverable
	}
	visibleUser = func(k string) bool {
		if isSuper {
			return true
		}
		u := s.users[k]
		return u != nil && u.AgencyID == mine
	}
	return
}

// txChoices is one "selected" write: what the request sent (nil = keep),
// what is stored now, and the reach and visibility rules.
type txChoices struct {
	reqAgencies, reqUsers      *[]string
	curAgencies, curUsers      []string
	reaches                    func(agencyID string) bool
	visibleAgency, visibleUser func(string) bool
	what                       string // "bridge" or "channel", for messages
}

// resolveTxChoicesLocked validates the chosen agencies and users of a
// "selected" policy, the same way for an LMR bridge and a Zello mapping:
// every agency must be reached and visible to the caller (or already chosen),
// every account must exist on a reached agency; choices the caller cannot see
// are kept. At least one choice is required. Returns the lists, or a
// message for a 400. Caller holds s.mu.
func (s *Server) resolveTxChoicesLocked(c txChoices) (agencies, users []string, msg string) {
	agencies, users = c.curAgencies, c.curUsers
	if c.reqAgencies != nil {
		if len(*c.reqAgencies) > lmrTxMaxAgencies {
			return nil, nil, "too many agencies"
		}
		var list []string
		for _, a := range dedupeNonEmpty(*c.reqAgencies) {
			if !c.reaches(a) || (!c.visibleAgency(a) && !containsString(c.curAgencies, a)) {
				return nil, nil, fmt.Sprintf("agency %q does not use this %s", a, c.what)
			}
			list = append(list, a)
		}
		for _, a := range c.curAgencies {
			if !c.visibleAgency(a) && c.reaches(a) && !containsString(list, a) {
				list = append(list, a)
			}
		}
		agencies = list
	} else {
		agencies = filterStrings(agencies, c.reaches)
	}
	if c.reqUsers != nil {
		if len(*c.reqUsers) > lmrTxMaxUsers {
			return nil, nil, "too many users"
		}
		var list []string
		for _, k := range dedupeNonEmpty(*c.reqUsers) {
			u := s.users[k]
			if u == nil || !c.reaches(u.AgencyID) || (!c.visibleUser(k) && !containsString(c.curUsers, k)) {
				return nil, nil, "one of the chosen users is not on an agency that uses this " + c.what
			}
			list = append(list, k)
		}
		for _, k := range c.curUsers {
			if u := s.users[k]; u != nil && !c.visibleUser(k) && c.reaches(u.AgencyID) && !containsString(list, k) {
				list = append(list, k)
			}
		}
		users = list
	} else {
		users = filterStrings(users, func(k string) bool {
			u := s.users[k]
			return u != nil && c.reaches(u.AgencyID)
		})
	}
	if len(agencies) == 0 && len(users) == 0 {
		return nil, nil, "choose at least one agency or user who can transmit, or choose Nobody (listen only)"
	}
	return agencies, users, ""
}
