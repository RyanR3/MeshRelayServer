// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// The EMERGENCY channel.
//
// Every agency has one listen-only channel, EmergencyChannel (99), that every
// phone and console of the agency always hears. Nobody can talk on it — not
// units, not dispatch — except a unit with an active emergency alert: from
// the moment it raises the alert until it is cleared, ALL of that unit's
// audio is routed to the EMERGENCY channel instead of the channel it is on.
// The working channel stays clear for everyone else, and an emergency open
// mic never keys a bridged radio or Zello channel by accident.
//
// Routing happens on the server, so the caller's phone needs no change: an
// older app with its open mic on its working channel is moved over as well.
//
// Two emergencies at once queue: the first caller holds the channel, the
// second is recorded and replayed after the first is cleared (queue-and-
// replay, whatever the agency's floor-control setting).
//
// An agency admin can bridge the channel to one of the agency's LMR bridges
// (dashboard → Emergency Alerts): emergency audio is then also sent out over
// that radio. It is one-way: radio traffic does not come back onto the
// EMERGENCY channel.
//
// Wire:
//
//	EMERGENCY_CHANNEL (0x37, server→client): i32 channel | str name
//	  sent in every JOIN reply and when an admin renames it. Older apps
//	  ignore it.
//	Heartbeat flag 0x02 (client→server): "I know the EMERGENCY channel".
//	  Those clients get its audio channel-tagged (0x14); older clients get it
//	  untagged, so they still hear it (as if on their own channel).

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"
)

const (
	EmergencyChannel                 = 99
	DefaultEmergencyChannelName      = "EMERGENCY"
	PacketTypeEmergencyChannel  byte = 0x37

	// An emergency nobody talks on or re-raises for this long is cleared by
	// the server (a phone that went away for good). Audio keeps it alive.
	emergencyIdleExpire = 30 * time.Minute

	// Queue mode on the EMERGENCY channel records up to 10 minutes per
	// caller (open mics run long), not the 60 s of an ordinary channel.
	emergencyDeferredMaxFrames = 30000
)

// emergencyCall is one unit's active emergency.
type emergencyCall struct {
	User           string
	WorkingChannel int // the channel the unit was on when it raised it
	Since          time.Time
	LastActive     time.Time
	Fix            *emergencyFix // position sent with the alert (nil: none)
	// Account: the login account that raised it (userKey form, "" when
	// none was known). Moving that account to another agency, deleting or
	// disabling it ends the emergency (endOrphanEmergencies); a phone that
	// merely has the same callsign elsewhere is a different emergency.
	Account string
	// Session / SessionID: the address and number of the sign-in that
	// raised it (one emergency per session, emergency_session.go).
	// lastFanOut / fanFix: when
	// a set was last sent to the agency and the position it carried
	// (emergencyRepeatEvery).
	Session   string
	SessionID uint64
	// orphanSince: since when its sign-in has ended and its unit been
	// offline (zero: not an orphan; emergency_orphans.go).
	orphanSince time.Time
	fanOut      tokenBucket
	fanFix      *emergencyFix
}

// A re-send of an active emergency (the apps repeat the set every 2 s, then
// every 5 s, until they see the server's copy; again after a reconnect) is
// sent on to the agency's phones, its consoles, TAK and other agencies
// within a budget per emergency: emergencyRepeatBurst at once, then one
// every emergencyRepeatEvery, which no app's cadence reaches. Past it the
// caller still gets its own copy, the confirmation its app waits for, and
// the position it carried is kept for the next one that goes out. The first
// set, and every clear, always go out at once.
const (
	emergencyRepeatEvery = time.Second
	emergencyRepeatBurst = 3
)

// noteEmergencySession records which sign-in raised user's emergency.
func (s *Server) noteEmergencySession(agencyID, user, addr string, sid uint64) {
	s.emergMu.Lock()
	if e := s.emergCalls[agencyID][user]; e != nil && e.Session == "" {
		e.Session, e.SessionID = addr, sid
	}
	s.emergMu.Unlock()
}

func (a *Agency) emergencyChannelName() string {
	if a != nil && strings.TrimSpace(a.EmergencyChannelName) != "" {
		return a.EmergencyChannelName
	}
	return DefaultEmergencyChannelName
}

func isEmergencyKey(key string) bool {
	return channelNumFromKey(key) == EmergencyChannel && strings.Contains(key, ":")
}

// buildEmergencyChannel builds the 0x37 packet. Caller holds s.mu (read).
func buildEmergencyChannel(a *Agency) []byte {
	buf := new(bytes.Buffer)
	buf.WriteByte(PacketTypeEmergencyChannel)
	binary.Write(buf, binary.BigEndian, int32(EmergencyChannel))
	putStr(buf, a.emergencyChannelName())
	return buf.Bytes()
}

// agencyPhoneAddrs: every phone of the agency (not consoles). Caller holds s.mu.
func (s *Server) agencyPhoneAddrs(agencyID string) []*net.UDPAddr {
	var addrs []*net.UDPAddr
	for _, c := range s.clients {
		if c.AgencyID == agencyID && c.Addr != nil && !isConsoleAddr(c.Addr) {
			addrs = append(addrs, c.Addr)
		}
	}
	return addrs
}

func (s *Server) sendToAgencyPhones(agencyID string, pkt []byte) int {
	s.mu.RLock()
	addrs := s.agencyPhoneAddrs(agencyID)
	s.mu.RUnlock()
	for _, addr := range addrs {
		if s.testFloorSink != nil {
			s.testFloorSink(addr, pkt)
			continue
		}
		s.sendPacket(pkt, addr)
	}
	return len(addrs)
}

// broadcastEmergencyChannel tells every phone of the agency the channel's name.
func (s *Server) broadcastEmergencyChannel(agencyID string) {
	s.mu.RLock()
	a := s.agencies[agencyID]
	s.mu.RUnlock()
	if a == nil {
		return
	}
	s.mu.RLock()
	pkt := buildEmergencyChannel(a)
	s.mu.RUnlock()
	n := s.sendToAgencyPhones(agencyID, pkt)
	log.Printf("Emergency channel for agency %s sent to %d client(s)", agencyID, n)
}

// ---- emergency state ----------------------------------------------------------

// emergencyFor returns a copy of a unit's active emergency, or nil.
func (s *Server) emergencyFor(agencyID, user string) *emergencyCall {
	s.emergMu.Lock()
	defer s.emergMu.Unlock()
	if e := s.emergCalls[agencyID][user]; e != nil {
		cp := *e
		return &cp
	}
	return nil
}

func (s *Server) emergencyActiveFor(agencyID, user string) bool {
	return s.emergencyFor(agencyID, user) != nil
}

func (s *Server) touchEmergency(agencyID, user string) {
	s.emergMu.Lock()
	if e := s.emergCalls[agencyID][user]; e != nil {
		e.LastActive = time.Now()
	}
	s.emergMu.Unlock()
}

// activeEmergencyCalls lists an agency's active emergencies, oldest first.
func (s *Server) activeEmergencyCalls(agencyID string) []emergencyCall {
	s.emergMu.Lock()
	defer s.emergMu.Unlock()
	var out []emergencyCall
	for _, e := range s.emergCalls[agencyID] {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}

// ensureEmergencyChannel makes sure the agency has its channel-99 record.
func (s *Server) ensureEmergencyChannel(agencyID string) {
	key := channelKey(agencyID, EmergencyChannel)
	s.mu.Lock()
	if _, ok := s.channels[key]; !ok {
		s.channels[key] = &Channel{ID: EmergencyChannel, Name: DefaultEmergencyChannelName, Clients: make(map[string]*Client)}
	}
	s.mu.Unlock()
}

// raiseEmergency handles an alert set (first raise or a re-send).
func (s *Server) raiseEmergency(agencyID, user string, workingChannel int) {
	s.raiseEmergencyAt(agencyID, user, workingChannel, nil)
}

// raiseEmergencyAt is raiseEmergency with the position the alert carried
// (nil: none). A re-send that moves the unit (or gives the first position)
// updates the consoles and the server's TAK alert.
func (s *Server) raiseEmergencyAt(agencyID, user string, workingChannel int, fix *emergencyFix) {
	s.raiseEmergencyFrom(agencyID, user, workingChannel, fix, "", 0)
}

// raiseEmergencyFrom is raiseEmergencyAt from the sign-in at address
// session (number sid; "", 0 when unknown), recorded on a new emergency
// before anything is sent, so its cross-agency budget is that session's.
func (s *Server) raiseEmergencyFrom(agencyID, user string, workingChannel int, fix *emergencyFix, session string, sid uint64) {
	now := time.Now()
	// Marking it active and sending the set happen under xemerg.reconcile,
	// as a repeated clear's last check and send do (emergency_repeat.go):
	// no repeat of an earlier clear can follow this set.
	s.xemerg.reconcile.Lock()
	s.clearRepeats.cancel(agencyID, user, user, "", false)
	s.mu.RLock()
	acct := s.accountKeyLocked(s.clients[userKey(agencyID, user)])
	s.mu.RUnlock()
	s.emergMu.Lock()
	if s.emergCalls == nil {
		s.emergCalls = map[string]map[string]*emergencyCall{}
	}
	if s.emergCalls[agencyID] == nil {
		s.emergCalls[agencyID] = map[string]*emergencyCall{}
	}
	e := s.emergCalls[agencyID][user]
	first := e == nil
	if first {
		e = &emergencyCall{User: user, WorkingChannel: workingChannel, Since: now, Session: session, SessionID: sid}
		s.emergCalls[agencyID][user] = e
	}
	e.LastActive = now
	if e.Account == "" {
		e.Account = acct
	}
	// A re-send goes on to everyone within the budget above, and within
	// its login's repeat budget (emergency_session.go); the first set
	// always goes out.
	fanOut := e.fanOut.take(monoNanos(now), 1/emergencyRepeatEvery.Seconds(), emergencyRepeatBurst)
	fanOut = first || (fanOut && s.emergLoginRepeat.take(e.Account, now))
	moved, movedM := false, 0.0
	if fix != nil {
		cp := *fix
		e.Fix = &cp
	}
	if fanOut {
		if fix != nil {
			moved = !first && fixMoved(e.fanFix, fix)
			movedM = fixDistanceM(e.fanFix, fix)
			cp := *fix
			e.fanFix = &cp
		}
	}
	working := e.WorkingChannel
	s.emergMu.Unlock()

	s.ensureEmergencyChannel(agencyID)
	pkt := s.emergencyAlertPacket(channelKey(agencyID, working), working, user, true)
	if !fanOut {
		// Only the caller's own copy, the confirmation its phone waits for.
		s.mu.RLock()
		var to *net.UDPAddr
		if c := s.clients[userKey(agencyID, user)]; c != nil {
			to = c.Addr
		}
		s.mu.RUnlock()
		if to != nil {
			s.sendPacket(pkt, to)
		}
	} else {
		// The alert (with the caller's last position) goes to the whole
		// agency: everyone hears the EMERGENCY channel, not only the
		// caller's channel. The caller's own copy is the confirmation its
		// phone waits for.
		s.sendToAgencyPhones(agencyID, pkt)
	}
	s.xemerg.reconcile.Unlock()
	if first {
		s.notifyDispatchEmergency(agencyID, working, user, true)
		if s.activityLog != nil {
			s.activityLog.Add("emergency", user, "Emergency raised", agencyID)
		}
		log.Printf("EMERGENCY raised by %q [%s] (was on channel %d) — audio now on the EMERGENCY channel", user, agencyID, working)
	} else if moved {
		s.emergencyPositionChanged(agencyID, working, user, movedM)
	}
	// Other agencies that share a mutual-aid or shared channel with the
	// caller (emergency_cross.go); a re-send within the same budget.
	if fanOut {
		s.crossEmergencyRaised(agencyID, user)
	}
	// Give the caller the EMERGENCY channel (or a place in its queue).
	if s.floor != nil {
		ekey := channelKey(agencyID, EmergencyChannel)
		if !s.floor.HasFloor(ekey, user) && !s.floor.IsRecording(ekey, user) {
			s.floor.Request(ekey, &FloorRequest{Channel: EmergencyChannel, User: user, Priority: PriorityEmergency}, PriorityEmergency)
		}
	}
}

// clearEmergency ends a unit's emergency. Returns false if it had none.
func (s *Server) clearEmergency(agencyID, user, by string) bool {
	// Ending it and sending the agency's clear happen under
	// xemerg.reconcile, as a set sent on sign-in does (emergency_sync.go):
	// that set cannot follow this clear.
	s.xemerg.reconcile.Lock()
	s.emergMu.Lock()
	e := s.emergCalls[agencyID][user]
	if e != nil {
		delete(s.emergCalls[agencyID], user)
	}
	s.emergMu.Unlock()
	if e == nil {
		s.xemerg.reconcile.Unlock()
		return false
	}
	s.sendToAgencyPhones(agencyID, buildEmergencyAlert(e.WorkingChannel, user, false))
	s.xemerg.reconcile.Unlock()
	s.emergencySync.forget(crossCallKey(agencyID, user))
	if s.floor != nil {
		// Frees the channel; a queued caller's recording plays next.
		s.floor.Release(channelKey(agencyID, EmergencyChannel), EmergencyChannel, user)
	}
	// A radio its emergency audio was keying is free at once, not after
	// the one-talker window.
	s.lmrTalk.releaseEmergency(agencyID, user)
	if s.emergLoginRepeat.take(e.Account, time.Now()) {
		s.scheduleOwnClearRepeats(agencyID, user) // twice more, on 99 (emergency_repeat.go)
	}
	s.notifyDispatchEmergency(agencyID, e.WorkingChannel, user, false)
	s.crossEmergencyCleared(agencyID, user) // and other agencies' recipients
	who := "by " + by
	if by == user {
		who = "by the unit"
	}
	if s.activityLog != nil {
		s.activityLog.Add("emergency", user, "Emergency cleared "+who, agencyID)
	}
	log.Printf("Emergency of %q [%s] cleared %q", user, agencyID, who)
	s.endEmergencyOnlyUnit(agencyID, user) // emergency_overflow.go
	// Still Out of service: its position goes again (out_of_service.go).
	s.withholdPositionIfOutOfService(agencyID, user)
	return true
}

// clearEmergenciesOnChannel: a supervisor's cancel from a phone clears the
// emergencies raised on their channel (the old one-emergency-per-channel rule).
func (s *Server) clearEmergenciesOnChannel(agencyID string, channel int, by string) int {
	n := 0
	for _, e := range s.activeEmergencyCalls(agencyID) {
		if e.WorkingChannel == channel && s.clearEmergency(agencyID, e.User, by) {
			n++
		}
	}
	return n
}

// endOrphanEmergencies ends every emergency whose raising account was
// deleted, disabled (also a guest cut off through its inviter) or moved to
// another agency: the phone can no longer be on in the old agency (its
// sessions ended), so the emergency there would otherwise stay up until the
// 30-minute timeout, and its own clear from the new agency never reaches
// it. A normal clear: the agency's phones, its consoles, its TAK 911
// cancel, other agencies' recipients, the floor and the radio. Called by
// the server's tick, and at once after an account is moved, deleted or
// disabled. Caller must not hold s.mu.
func (s *Server) endOrphanEmergencies() {
	type ended struct{ agency, user, acct string }
	var list []ended
	s.emergMu.Lock()
	for agency, m := range s.emergCalls {
		for user, e := range m {
			if e.Account != "" {
				list = append(list, ended{agency, user, e.Account})
			}
		}
	}
	s.emergMu.Unlock()
	if len(list) == 0 {
		return
	}
	why := make([]string, len(list))
	s.mu.RLock()
	for i, e := range list {
		u := s.users[e.acct]
		switch {
		case u == nil:
			why[i] = "its account was deleted"
		case u.AgencyID != e.agency:
			why[i] = "its account was moved to another agency"
		case s.userDisabledLocked(u):
			why[i] = "its account was disabled"
		}
	}
	s.mu.RUnlock()
	for i, e := range list {
		if why[i] == "" {
			continue
		}
		// Only the emergency this account raised (it may have been cleared
		// and raised again by someone else meanwhile).
		if cur := s.emergencyFor(e.agency, e.user); cur == nil || cur.Account != e.acct {
			continue
		}
		s.clearEmergency(e.agency, e.user, "the server ("+why[i]+")")
	}
}

// renameEmergencyAccountLocked: an account was renamed or moved (key from
// old to new); the emergencies it raised follow it. Caller may hold s.mu
// (emergMu is a leaf).
func (s *Server) renameEmergencyAccountLocked(oldKey, newKey string) {
	s.emergMu.Lock()
	for _, m := range s.emergCalls {
		for _, e := range m {
			if e.Account == oldKey {
				e.Account = newKey
			}
		}
	}
	s.emergMu.Unlock()
}

// emergencyTick clears emergencies that have gone quiet for good.
func (s *Server) emergencyTick() {
	now := time.Now()
	type stale struct{ agency, user string }
	var drop []stale
	s.emergMu.Lock()
	for agency, m := range s.emergCalls {
		for user, e := range m {
			if now.Sub(e.LastActive) > emergencyIdleExpire {
				drop = append(drop, stale{agency, user})
			}
		}
	}
	s.emergMu.Unlock()
	for _, d := range drop {
		s.clearEmergency(d.agency, d.user, "the server (no activity for 30 minutes)")
	}
	s.endOrphanEmergencies()
	s.orphanEmergencyTick(now) // emergency_orphans.go
	s.crossEmergencyTick()
	s.flushClearRepeats(now)
}

// ---- audio --------------------------------------------------------------------

// routeEmergencyAudio sends a unit's audio to the EMERGENCY channel while its
// emergency is active. Returns false (audio handled normally) otherwise.
func (s *Server) routeEmergencyAudio(client *Client, packet *AudioPacket, audioData []byte) bool {
	if !s.emergencyActiveFor(client.AgencyID, packet.Username) {
		return false
	}
	s.touchEmergency(client.AgencyID, packet.Username)
	ekey := channelKey(client.AgencyID, EmergencyChannel)
	if s.floor != nil && !s.floor.HasFloor(ekey, packet.Username) {
		if !s.floor.IsRecording(ekey, packet.Username) {
			// No floor request seen yet (e.g. after a server restart): ask now.
			s.floor.Request(ekey, &FloorRequest{Channel: EmergencyChannel, User: packet.Username, Priority: PriorityEmergency}, PriorityEmergency)
		}
		if !s.floor.HasFloor(ekey, packet.Username) {
			s.floor.RecordDeferred(ekey, packet.Username, packet, audioData)
			return true
		}
	}
	if s.floor != nil {
		s.floor.NoteAudio(ekey, packet.Username)
	}
	s.relayEmergencyAudio(client.AgencyID, client.Username, client.Addr, packet, audioData)
	return true
}

// relayEmergencyAudio fans one frame out on the EMERGENCY channel (live or a
// queued replay), to the emergency's recipients in other agencies
// (emergency_cross.go) and to the agency's emergency LMR bridge.
func (s *Server) relayEmergencyAudio(agencyID, user string, addr *net.UDPAddr, packet *AudioPacket, audioData []byte) {
	s.ensureEmergencyChannel(agencyID)
	src := &Client{Username: user, AgencyID: agencyID, Channel: EmergencyChannel, Addr: addr}
	s.relayAudioData(src, packet, audioData)
	s.relayCrossEmergencyAudio(agencyID, user, packet, audioData)
	s.forwardEmergencyToLMR(agencyID, user, audioData)
}

// forwardEmergencyToLMR sends EMERGENCY channel audio out over the LMR bridge
// the agency admin picked (if any): straight to the bridge's gateway, which
// keys its radio. One-way.
//
// The bridge's transmit policy still applies (lmr_tx_policy.go): the unit's
// agency must be allowed to transmit, or its account chosen by name. An
// emergency never gets past "listen only" or a deny; it is logged once per
// emergency instead. Within the policy it takes the radio over from a
// non-emergency talker (the one-talker interlock).
func (s *Server) forwardEmergencyToLMR(agencyID, user string, audioData []byte) {
	s.mu.RLock()
	var addr *net.UDPAddr
	var gw *Client
	var bridge *LMRBridge
	permitted := false
	var acct, agencyName string
	if a := s.agencies[agencyID]; a != nil && a.EmergencyLMRBridge != "" {
		if b := s.lmrBridges[a.EmergencyLMRBridge]; b != nil && b.Enabled && b.servesAgency(agencyID) {
			// Only the bridge's own gateway account, never a client that
			// merely holds its callsign.
			if c := s.clients[userKey(b.ownerAgency(), b.Username)]; c != nil && c.Addr != nil && s.ownLMRBridge(c) != nil {
				gw, addr = c, c.Addr
			}
			bridge = b
			// The unit's login account: its live record, else the account
			// named like it in its own agency (a replay after it left).
			unit := s.clientInAgency(agencyID, user)
			if unit == nil {
				unit = &Client{Username: user, AgencyID: agencyID}
			}
			acct = s.accountKeyLocked(unit)
			permitted = b.mayTransmit(agencyID, acct)
			agencyName = nonEmpty(a.Name, agencyID)
		}
	}
	paused := gw != nil && s.gatewayPaused(gw)
	s.mu.RUnlock()
	if bridge != nil && !permitted {
		s.noteEmergencyWithheld(agencyID, user, bridge)
		return
	}
	if addr == nil || paused {
		return
	}
	// Segmented: the radio is never keyed without a break (bridge_tx.go).
	now := time.Now()
	if !s.emergencyLMRAllowed(agencyID, now) {
		return
	}
	// The emergency holds the radio; a second emergency from someone else
	// waits for it like anyone else.
	if ok, _ := s.lmrTalk.take(bridge.ID, lmrTalkSlot{id: lmrTalkerID(agencyID, acct, user), callsign: user,
		agency: agencyID, agencyName: agencyName, emergency: true}, now); !ok {
		return
	}
	s.sendPacket(audioData, addr)
}

// emergencyListener: should this client hear the EMERGENCY channel? Every
// phone of the agency except radio gateways (only the bridge picked for it
// gets it, via forwardEmergencyToLMR) and consoles (fanOutToDispatch).
// Caller holds s.mu (read).
func (s *Server) emergencyListener(mc *Client) bool {
	if mc.Addr == nil || isConsoleAddr(mc.Addr) || isWebGuestAddr(mc.Addr) {
		return false // a web guest hears its event's channels only (web_guest.go)
	}
	return !s.isGatewayLogin(mc)
}

// ---- dashboard API --------------------------------------------------------------
//
// GET  /api/my-agency/emergency        → [{agency_id, agency_name, channel_name, lmr_bridge, bridges[], active[]}]
// PUT  /api/my-agency/emergency        {agency_id (super admin), channel_name, lmr_bridge}
// POST /api/my-agency/emergency/clear  {agency_id (super admin), user}

type emergencyBridgeJSON struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Channel int    `json:"channel"`
	Enabled bool   `json:"enabled"`
	Shared  bool   `json:"shared"` // owned by another agency, shared with this one
}

type emergencyActiveJSON struct {
	User        string `json:"user"`
	Channel     int    `json:"channel"`
	ChannelName string `json:"channel_name"`
	Since       string `json:"since"`
}

type agencyEmergencyJSON struct {
	AgencyID    string                `json:"agency_id"`
	AgencyName  string                `json:"agency_name"`
	Channel     int                   `json:"channel"`
	ChannelName string                `json:"channel_name"`
	LMRBridge   string                `json:"lmr_bridge"`
	Bridges     []emergencyBridgeJSON `json:"bridges"`
	Active      []emergencyActiveJSON `json:"active"`
}

func (s *Server) agencyEmergencyOf(agencyID string) agencyEmergencyJSON {
	s.mu.RLock()
	a := s.agencies[agencyID]
	out := agencyEmergencyJSON{AgencyID: agencyID, Channel: EmergencyChannel, Bridges: []emergencyBridgeJSON{}, Active: []emergencyActiveJSON{}}
	if a != nil {
		out.AgencyName = a.Name
		out.ChannelName = a.emergencyChannelName()
		out.LMRBridge = a.EmergencyLMRBridge
	}
	for _, b := range s.lmrBridges {
		if b.visibleTo(agencyID) {
			out.Bridges = append(out.Bridges, emergencyBridgeJSON{
				ID: b.ID, Name: b.displayName(), Channel: b.Channel, Enabled: b.Enabled, Shared: !b.ownedBy(agencyID),
			})
		}
	}
	s.mu.RUnlock()
	sort.Slice(out.Bridges, func(i, j int) bool { return out.Bridges[i].Channel < out.Bridges[j].Channel })
	for _, e := range s.activeEmergencyCalls(agencyID) {
		s.mu.RLock()
		name := a.talkgroupName(e.WorkingChannel)
		s.mu.RUnlock()
		out.Active = append(out.Active, emergencyActiveJSON{
			User: e.User, Channel: e.WorkingChannel, ChannelName: name, Since: e.Since.Format(time.RFC3339),
		})
	}
	return out
}

func (s *Server) handleGetAgencyEmergency(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	agencyID, isSuper := s.callerAgency(r)
	var ids []string
	s.mu.RLock()
	if isSuper {
		for id := range s.agencies {
			if !strings.HasPrefix(id, "event-") {
				ids = append(ids, id)
			}
		}
	} else if s.agencies[agencyID] != nil {
		ids = []string{agencyID}
	}
	sort.Slice(ids, func(i, j int) bool {
		return strings.ToLower(s.agencies[ids[i]].Name) < strings.ToLower(s.agencies[ids[j]].Name)
	})
	s.mu.RUnlock()
	out := make([]agencyEmergencyJSON, 0, len(ids))
	for _, id := range ids {
		out = append(out, s.agencyEmergencyOf(id))
	}
	json.NewEncoder(w).Encode(out)
}

func (s *Server) handleUpdateAgencyEmergency(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	agencyID, isSuper := s.callerAgency(r)
	var req struct {
		AgencyID    string `json:"agency_id"`
		ChannelName string `json:"channel_name"`
		LMRBridge   string `json:"lmr_bridge"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if isSuper && req.AgencyID != "" {
		agencyID = req.AgencyID
	}
	name := strings.TrimSpace(req.ChannelName)
	if err := validateChannelName(EmergencyChannel, name); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.EqualFold(name, DefaultEmergencyChannelName) {
		name = "" // stored as "not renamed"
	}

	s.mu.Lock()
	a := s.agencies[agencyID]
	if a == nil {
		s.mu.Unlock()
		writeJSONError(w, http.StatusNotFound, "agency not found")
		return
	}
	if req.LMRBridge != "" {
		b := s.lmrBridges[req.LMRBridge]
		if b == nil || !b.visibleTo(agencyID) {
			s.mu.Unlock()
			writeJSONError(w, http.StatusBadRequest, "that LMR bridge is not available to this agency")
			return
		}
	}
	renamed := a.EmergencyChannelName != name
	a.EmergencyChannelName = name
	a.EmergencyLMRBridge = req.LMRBridge
	s.mu.Unlock()

	s.mu.RLock()
	err := s.saveAgencies()
	s.mu.RUnlock()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "failed to save: "+err.Error())
		return
	}
	log.Printf("Emergency channel for agency %s: name %q, LMR bridge %q", agencyID, name, req.LMRBridge)
	if renamed {
		s.broadcastEmergencyChannel(agencyID)
	}
	json.NewEncoder(w).Encode(s.agencyEmergencyOf(agencyID))
}

func (s *Server) handleClearAgencyEmergency(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	agencyID, isSuper := s.callerAgency(r)
	var req struct {
		AgencyID string `json:"agency_id"`
		User     string `json:"user"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || req.User == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if isSuper && req.AgencyID != "" {
		agencyID = req.AgencyID
	}
	by := "an admin"
	if sess := s.getSession(r); sess != nil && sess.Username != "" {
		by = sess.Username + " (dashboard)"
	}
	if !s.clearEmergency(agencyID, req.User, by) {
		writeJSONError(w, http.StatusNotFound, "no active emergency for that unit")
		return
	}
	json.NewEncoder(w).Encode(s.agencyEmergencyOf(agencyID))
}
