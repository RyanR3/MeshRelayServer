// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// A radio behind a shared channel: linking an LMR bridge into a shared
// ("directory") channel. docs/SHARED_CHANNELS.md section 13 is the
// description for admins and client implementers; this is the code.
//
// The owner of a shared channel may link ONE of its own LMR bridges to it
// (DirChannel.RadioBridge). A bridge feeds at most one shared channel. Only
// an admin of the agency that owns BOTH may make the link, or the server
// admin, and even then only between a channel and a bridge of the same owner
// agency: a bridge an agency merely has shared with it is never linked.
//
// Receive (radio -> shared channel). What the bridge's gateway sends on its
// own LMR channel (what the radio received) is relayed, as before, on that
// channel, and also on the shared channel, to everyone the shared channel
// reaches, named as the gateway. On the shared channel the radio takes the
// one-talker slot over (a radio cannot be told to wait): a phone talking
// there is held off with the usual "busy" refusal naming the radio. A phone
// or console that would hear the frame on both channels gets it once: on the
// shared channel when it is tuned to it, else on the bridge's channel.
//
// Transmit (shared channel -> radio). Off unless the owner turns it on
// (RadioTx). With it on, the SHARED CHANNEL's own settings decide who keys
// the radio: a frame from a talker on the shared channel also goes to the
// bridge's gateway (keys the radio) only when ALL hold:
//
//   - the talker may talk on the shared channel: it reaches the talker's
//     agency, its talk rule allows the talker (a console: agency level) and
//     its guest rule allows a guest (checked first by the normal path and
//     again here);
//   - both the bridge and the shared channel are enabled, the gateway is
//     online on its own channel, not paused and its login not disabled;
//   - the talker holds the radio's one-talker slot: the interlock spans the
//     bridge's own channel and the linked shared channel, so two people on
//     the two channels are never mixed onto the radio. A talker who would key
//     the radio while it is busy is refused entirely (busy, holder named).
//
// The bridge's own sharing list, transmit policy and guest setting are NOT
// consulted here: they govern the bridge's own channel only. The owner's
// consent is the link itself: only the agency that owns BOTH the bridge and
// the shared channel (or the server admin) links them and turns transmit on,
// and any later change of the shared channel that widens who may key the
// radio needs an explicit confirmation (radio_keyers.go).
//
// The link is the ONLY way a shared channel reaches a
// radio: no gateway login is ever a listener of a shared channel (handleJoin,
// handleMonitorChannelsLocked, gatewayAddrsLocked). Text, presence and emergencies never reach the radio
// through the link (emergency audio is routed to the EMERGENCY channel before
// any of this, and goes to a radio only through the agency's own emergency
// bridge setting).

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gorilla/mux"
)

// --- the link ------------------------------------------------------------------

// radioLinkProblemLocked: why d's stored link cannot hold, or "". taken maps
// a bridge id to the channel that already uses it (first by number wins).
// Caller holds s.mu.
func (s *Server) radioLinkProblemLocked(d *DirChannel, taken map[string]*DirChannel) string {
	b := s.lmrBridges[d.RadioBridge]
	switch {
	case b == nil:
		return "its LMR bridge no longer exists"
	case d.OwnerAgencyID == "":
		return "the channel has no owning agency"
	case b.ownerAgency() != d.OwnerAgencyID:
		return "the bridge and the channel no longer belong to the same agency"
	}
	if other := taken[b.ID]; other != nil && other != d {
		return fmt.Sprintf("the bridge already feeds shared channel %s (%d)", other.Name, other.Number)
	}
	return ""
}

// syncRadioLinksLocked drops every link that no longer holds (bridge gone,
// owners differ, channel ownerless, a bridge linked twice), logging each in
// the server log and the activity log, and rebuilds the bridge -> channel
// index the audio path reads. Reports whether anything was dropped. when is
// "" or a note for the log ("on load"). Caller holds s.mu for writing.
func (s *Server) syncRadioLinksLocked(when string) bool {
	list := make([]*DirChannel, 0, len(s.dirChannels))
	for _, d := range s.dirChannels {
		list = append(list, d)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Number < list[j].Number })
	idx := map[string]*DirChannel{}
	changed := false
	for _, d := range list {
		if d.RadioBridge == "" {
			if d.RadioTx || d.RadioKeepMarker {
				d.RadioTx, d.RadioKeepMarker = false, false
				changed = true
			}
			continue
		}
		if why := s.radioLinkProblemLocked(d, idx); why != "" {
			bridge := d.RadioBridge
			if b := s.lmrBridges[bridge]; b != nil {
				bridge = b.displayName() + " (ch " + itoa(b.Channel) + ")"
			}
			detail := fmt.Sprintf("Radio link of shared channel %s (%d) to LMR bridge %s removed: %s", d.Name, d.Number, bridge, why)
			if when != "" {
				detail += " (" + when + ")"
			}
			log.Printf("Shared channels: %s", detail)
			s.addActivity("dir_channel_radio", "server", detail, nonEmpty(d.OwnerAgencyID, d.FormerOwner))
			d.RadioBridge, d.RadioTx, d.RadioKeepMarker = "", false, false
			changed = true
			continue
		}
		idx[d.RadioBridge] = d
	}
	s.dirByBridge = idx
	s.radioLinks.Store(int32(len(idx)))
	return changed
}

// radioBridgeOfLocked: the bridge linked into d, whether or not it is
// enabled, or nil. Caller holds s.mu.
func (s *Server) radioBridgeOfLocked(d *DirChannel) *LMRBridge {
	if d == nil || d.RadioBridge == "" || s.dirByBridge[d.RadioBridge] != d {
		return nil
	}
	return s.lmrBridges[d.RadioBridge]
}

// radioLiveBridgeLocked: the linked bridge while the link carries audio
// (both sides enabled), or nil. Caller holds s.mu.
func (s *Server) radioLiveBridgeLocked(d *DirChannel) *LMRBridge {
	if d == nil || !d.Enabled {
		return nil
	}
	if b := s.radioBridgeOfLocked(d); b != nil && b.Enabled {
		return b
	}
	return nil
}

// linkedDirOfLocked: the shared channel a bridge feeds, or nil. Caller holds
// s.mu.
func (s *Server) linkedDirOfLocked(b *LMRBridge) *DirChannel {
	if b == nil {
		return nil
	}
	return s.dirByBridge[b.ID]
}

// --- receive -------------------------------------------------------------------

// radioRXLinkLocked: when c is a bridge's own gateway sending on its own
// channel and that bridge is linked into an enabled shared channel, the
// bridge and the channel; else nil. Caller holds s.mu (read is enough).
func (s *Server) radioRXLinkLocked(c *Client) (*LMRBridge, *DirChannel) {
	if len(s.dirByBridge) == 0 || c == nil || !isLMRChannel(c.Channel) || isConsoleAddr(c.Addr) {
		return nil, nil
	}
	b := s.ownLMRBridge(c)
	if b == nil || b.Channel != c.Channel || !b.Enabled {
		return nil, nil
	}
	d := s.dirByBridge[b.ID]
	if d == nil || !d.Enabled || d.RadioBridge != b.ID {
		return nil, nil
	}
	return b, d
}

// dirTunedLocked: the phones (by address) and consoles (by connection key)
// TUNED to d, of every agency with a record: they get a radio frame on the
// shared channel; everyone else who hears both gets it on the bridge's
// channel. Caller holds s.mu.
func (s *Server) dirTunedLocked(d *DirChannel) (phones, consoles map[string]bool) {
	phones, consoles = map[string]bool{}, map[string]bool{}
	for a := range d.recAgencies {
		ch := s.channels[channelKey(a, d.Number)]
		if ch == nil || !d.servesAgency(a) {
			continue
		}
		ch.mu.RLock()
		for _, c := range ch.Clients {
			if c.Addr != nil {
				phones[c.Addr.String()] = true
			}
		}
		ch.mu.RUnlock()
	}
	for key := range s.dispatchConns {
		if c := s.clients[key]; c != nil && c.Channel == d.Number && s.consoleListensDirLocked(c, d) {
			consoles[key] = true
		}
	}
	return
}

// relayRadioRX relays one frame of a linked bridge's gateway on the bridge's
// channel and on the shared channel it feeds, each listener once.
func (s *Server) relayRadioRX(client *Client, b *LMRBridge, d *DirChannel, packet *AudioPacket, audioData []byte) {
	s.mu.RLock()
	tuned, tunedConsoles := s.dirTunedLocked(d)
	owner, number, dirID, name := d.OwnerAgencyID, d.Number, d.ID, b.displayName()
	needRecord := s.channels[channelKey(owner, number)] == nil
	acct := s.accountKeyLocked(client)
	s.mu.RUnlock()

	rc := &relayCtx{sentTo: map[string]bool{}, consoles: map[string]bool{}}
	for a := range tuned {
		rc.sentTo[a] = true
	}
	for k := range tunedConsoles {
		rc.consoles[k] = true
	}
	s.relayAudioOn(client, packet, audioData, rc)
	// Those held back above get it now, on the shared channel.
	for a := range tuned {
		delete(rc.sentTo, a)
	}
	for k := range tunedConsoles {
		delete(rc.consoles, k)
	}
	if needRecord {
		// The owner's record carries the fan-out to the other agencies
		// (dirPartnersLocked); it is made lazily, so make it now.
		s.mu.Lock()
		s.ensureDirRecordLocked(owner, number)
		s.mu.Unlock()
	}
	// The radio holds the shared channel while it carries traffic: a phone
	// already talking there is held off (busy, the radio named).
	s.lmrTalk.force("dir\x00"+dirID, lmrTalkSlot{id: lmrTalkerID(owner, acct, client.Username) + "\x00radio",
		callsign: name, agency: owner, agencyName: name}, time.Now())
	dc := *client
	dc.Channel = number
	s.relayAudioOn(&dc, packet, audioData, rc)
}

// --- transmit ------------------------------------------------------------------

// radioTalkerLocked: the sender as the transmit rules see it: its agency, its
// login account (never for a console), and whether it is a guest. Caller
// holds s.mu.
func (s *Server) radioTalkerLocked(c *Client) (agency, acct string, console, guest bool) {
	agency = c.AgencyID
	if isConsoleAddr(c.Addr) {
		return agency, "", true, isGuestAccount(nil, agency)
	}
	return agency, s.accountKeyLocked(c), false, isGuestAccount(s.accountFor(c), agency)
}

// radioTxLinkLocked: when a frame from c on its shared channel goes out over
// a linked radio now, the bridge and its gateway's address; else nil. The
// shared channel's talk and guest rules, the transmit switch, both enabled
// switches and the gateway's state are checked here; the one-talker slot is
// the caller's. The bridge's own policy is not (see the file comment).
// Caller holds s.mu (read is enough).
func (s *Server) radioTxLinkLocked(c *Client) (*LMRBridge, *net.UDPAddr) {
	if len(s.dirByBridge) == 0 || c == nil || !isDirChannel(c.Channel) {
		return nil, nil
	}
	d := s.dirChannelForNumberLocked(c.Channel)
	if d == nil || !d.RadioTx {
		return nil, nil
	}
	b := s.radioLiveBridgeLocked(d)
	if b == nil {
		return nil, nil
	}
	agency, acct, _, guest := s.radioTalkerLocked(c)
	if !d.servesAgency(agency) || !d.txRule().allows(agency, acct) || (guest && !d.AllowGuests) {
		return nil, nil
	}
	gk := userKey(b.ownerAgency(), b.Username)
	gw := s.clients[gk]
	if gw == nil || gw.Addr == nil || s.ownLMRBridge(gw) != b || gw.Channel != b.Channel || s.gatewayPaused(gw) ||
		s.userDisabledLocked(s.users[gk]) {
		return nil, nil
	}
	if gw.Username == c.Username && gw.AgencyID == c.AgencyID {
		return nil, nil // the gateway itself: never back into its own radio
	}
	return b, gw.Addr
}

// gatewayAddrsLocked: the address of every LMR bridge's gateway login that
// is online. A shared channel's fan-out skips them all: a frame there keys a
// radio only as that channel's linked radio (radioTargetLocked), under the
// link's transmit switch, the channel's talk rules and the one-talker slot; never
// because a gateway JOINed or always-listens to the channel (handleJoin and
// handleMonitorChannelsLocked do not let it). Caller holds s.mu.
func (s *Server) gatewayAddrsLocked() []string {
	var out []string
	for _, b := range s.lmrBridges {
		gk := userKey(b.ownerAgency(), b.Username)
		// ownLMRBridge's test, without its walk over every bridge.
		if c := s.clients[gk]; c != nil && c.Addr != nil && b.Username != "" && (c.Account == "" || c.Account == gk) {
			out = append(out, c.Addr.String())
		}
	}
	return out
}

// gatewayOnSharedDay: a gateway login tuned to a shared channel is written
// to the activity log at most once a day.
const gatewayOnSharedDay = 24 * time.Hour

// gatewayOnSharedNoteLocked: the activity entry for gateway login c JOINing
// shared channel ch, or "" when one was written for it in the last day. A
// gateway there hears nothing (gatewayAddrsLocked), so its radio goes
// silent; the dashboard's bridge card says so too (gatewayOnSharedLocked).
// Caller holds s.mu (write).
func (s *Server) gatewayOnSharedNoteLocked(c *Client, ch int) string {
	b := s.ownLMRBridge(c)
	if b == nil {
		return ""
	}
	k := userKey(c.AgencyID, c.Username)
	now := time.Now()
	if last, ok := s.gwOnSharedLogged[k]; ok && now.Sub(last) < gatewayOnSharedDay {
		return ""
	}
	if s.gwOnSharedLogged == nil {
		s.gwOnSharedLogged = map[string]time.Time{}
	}
	s.gwOnSharedLogged[k] = now
	return "Gateway login of LMR bridge " + b.displayName() + " joined shared channel " + itoa(ch) +
		": a gateway does not hear shared channels, so its radio gets nothing there. Set the gateway back to its bridge channel " +
		itoa(b.Channel) + ", and link the bridge to the shared channel instead (Shared Channels, the channel, Radio)."
}

// lmrGwOnSharedView: the gateway login is tuned to a shared channel (shown
// on the bridge's card with how to fix it).
type lmrGwOnSharedView struct {
	Number int    `json:"number"`
	Name   string `json:"name,omitempty"`
	ID     string `json:"id,omitempty"` // set when the bridge's owner owns the channel (its Radio tab can link them)
}

// gatewayOnSharedLocked: the shared channel b's gateway login is tuned to,
// or nil. Caller holds s.mu.
func (s *Server) gatewayOnSharedLocked(b *LMRBridge) *lmrGwOnSharedView {
	gk := userKey(b.ownerAgency(), b.Username)
	c := s.clients[gk]
	if c == nil || !isDirChannel(c.Channel) || (c.Account != "" && c.Account != gk) {
		return nil
	}
	v := &lmrGwOnSharedView{Number: c.Channel}
	if d := s.dirChannelForNumberLocked(c.Channel); d != nil {
		v.Name = d.Name
		if d.OwnerAgencyID == b.ownerAgency() {
			v.ID = d.ID
		}
	}
	return v
}

// radioSlotLocked: the extra one-talker slot (the bridge's) a frame from c
// must also hold, "" when it does not go to a radio. Caller holds s.mu.
func (s *Server) radioSlotLocked(c *Client) string {
	if b, _ := s.radioTxLinkLocked(c); b != nil {
		return b.ID
	}
	return ""
}

// radioTalkSlotLocked: c as a holder of a one-talker slot, with the same id
// the shared channel's own interlock uses for it (phone or console). Caller
// holds s.mu.
func (s *Server) radioTalkSlotLocked(c *Client) lmrTalkSlot {
	agency, acct, console, _ := s.radioTalkerLocked(c)
	id := lmrTalkerID(agency, acct, c.Username)
	if console {
		id = lmrTalkerID(agency, "", c.Username) + "\x00console"
	}
	return lmrTalkSlot{id: id, callsign: c.Username, agency: agency, agencyName: s.agencyNameLocked(agency)}
}

// radioTarget is a linked radio a frame goes out over, copied under s.mu so
// the relay reads no bridge field after the lock is released.
type radioTarget struct {
	id, name, owner string
	channel         int
	addr            *net.UDPAddr
	slot            lmrTalkSlot
}

// radioTargetLocked: the radio a frame from c on its shared channel goes out
// over now (radioTxLinkLocked), as plain values, or nil. Caller holds s.mu.
func (s *Server) radioTargetLocked(c *Client) *radioTarget {
	b, addr := s.radioTxLinkLocked(c)
	if b == nil {
		return nil
	}
	return &radioTarget{id: b.ID, name: b.displayName(), owner: b.ownerAgency(), channel: b.Channel, addr: addr,
		slot: s.radioTalkSlotLocked(c)}
}

// radioKeyed refreshes the talker's hold on the radio for one frame and logs
// the transmission once per burst (server log) and once per talker every
// ten minutes (activity log), naming the talker and its agency, as the
// bridge's own channel logs its talkers. False when the radio is held by
// someone else (only in a race with the check before the relay).
func (s *Server) radioKeyed(r *radioTarget, dirNumber int) bool {
	now := time.Now()
	if ok, _ := s.lmrTalk.take(r.id, r.slot, now); !ok {
		return false
	}
	k := "radiokey#" + r.id + "#" + r.slot.id
	if s.lmrTxNote.note(k, now) {
		log.Printf("LMR bridge %q (ch %d) keyed from shared channel %d by %q [%s]", r.name, r.channel, dirNumber, r.slot.callsign, r.slot.agency)
	}
	if s.lmrTxNote.noteEvery("radioact#"+r.id+"#"+r.slot.id, now, 10*time.Minute) {
		s.addActivity("lmr_shared_tx", r.slot.callsign, fmt.Sprintf("Keyed LMR bridge %s (ch %d) from shared channel %d (agency %s)",
			r.name, r.channel, dirNumber, nonEmpty(r.slot.agencyName, r.slot.agency)), r.owner)
	}
	return true
}

// takeAll is take for several slots at once: all or none. Used when a frame
// on a shared channel also keys a linked radio (both slots).
func (l *lmrTalkInterlock) takeAll(ids []string, slot lmrTalkSlot, now time.Time) (ok bool, holder string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, id := range ids {
		if id == "" {
			continue
		}
		if name, busy := l.busyLocked(id, slot, now); busy {
			return false, name
		}
	}
	for _, id := range ids {
		if id != "" {
			l.setLocked(id, slot, now)
		}
	}
	return true, ""
}

// force takes a slot whoever holds it (the radio's traffic on its shared
// channel: nothing can make a radio wait).
func (l *lmrTalkInterlock) force(id string, slot lmrTalkSlot, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.setLocked(id, slot, now)
}

// --- catalog -------------------------------------------------------------------

// catalogRadio is what a shared channel's catalog entry needs to say whether
// one requester's talk reaches the linked radio (catalogFlagRadioTalk): only
// the transmit switch. Who may talk is the entry's own rule, so the flag is
// "may talk here" and "transmit on"; the bridge's policy is not part of it.
type catalogRadio struct {
	tx bool
}

// catalogRadioLocked: d's linked radio for the catalog while the link
// carries audio (both sides enabled), or nil. Caller holds s.mu.
func (s *Server) catalogRadioLocked(d *DirChannel) *catalogRadio {
	if s.radioLiveBridgeLocked(d) == nil {
		return nil
	}
	return &catalogRadio{tx: d.RadioTx}
}

// --- map markers ---------------------------------------------------------------

// radioMarkerSameSpot: within this distance a shared channel's marker and
// its linked bridge's marker are "the same radio at the same place".
const radioMarkerSameSpot = 100.0 // metres

func metresBetween(lat1, lon1, lat2, lon2 float64) float64 {
	const r = 6371000.0
	p1, p2 := lat1*math.Pi/180, lat2*math.Pi/180
	dp, dl := p2-p1, (lon2-lon1)*math.Pi/180
	a := math.Sin(dp/2)*math.Sin(dp/2) + math.Cos(p1)*math.Cos(p2)*math.Sin(dl/2)*math.Sin(dl/2)
	return 2 * r * math.Asin(math.Min(1, math.Sqrt(a)))
}

// radioMarkerCoveredLocked: the agencies (and whether the master TAK target)
// for which bridge b's own ATAK marker is left out because its linked shared
// channel's marker stands for the same radio at the same place: the channel's
// marker is published (marker mode, cap), within radioMarkerSameSpot of the
// bridge's, and the owner did not ask to keep both. nil when nothing is left
// out. Caller holds s.mu.
func (s *Server) radioMarkerCoveredLocked(b *LMRBridge, pl dirMapPlan, viaMaster map[string]bool) (map[string]bool, bool) {
	d := s.linkedDirOfLocked(b)
	if d == nil || d.RadioKeepMarker || !b.atakMarkerOn() || dirMapState(d, pl) != "on" {
		return nil, false
	}
	if metresBetween(*b.Lat, *b.Lon, *d.Lat, *d.Lon) > radioMarkerSameSpot {
		return nil, false
	}
	out := map[string]bool{}
	master := false
	for _, a := range s.dirAgenciesLocked(d) {
		if s.agencies[a] != nil {
			out[a] = true
			if viaMaster[a] {
				master = true
			}
		}
	}
	return out, master
}

// --- dashboard -----------------------------------------------------------------

// dirRadioView is the shared channel card's Radio section (owner and server
// admin). Other agencies see only Radio/RadioTalk on the row.
type dirRadioView struct {
	BridgeID     string `json:"bridge_id"`
	BridgeName   string `json:"bridge_name"`
	Channel      int    `json:"channel"`
	Transmit     bool   `json:"transmit"`
	KeepMarker   bool   `json:"keep_bridge_marker"`
	State        string `json:"state"` // "online", "offline", "paused" (bridge off), "gateway_disabled", "channel_disabled"
	BridgeTx     string `json:"bridge_tx"`
	BridgeShared string `json:"bridge_shared"` // who the bridge's own channel reaches, in words
	// Who can key the radio through this channel now (from this channel's
	// own settings; "nobody" while transmit is off), and who could with
	// transmit on. KeyEveryAgency: that set is every agency (turning
	// transmit on then needs confirm_every_agency).
	CanKey         string `json:"can_key"`
	CanKeyIfOn     string `json:"can_key_if_on"`
	KeyEveryAgency bool   `json:"key_every_agency,omitempty"`
}

// dirRadioChoice is one bridge the owner may link.
type dirRadioChoice struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Channel  int    `json:"channel"`
	LinkedTo string `json:"linked_to,omitempty"` // the shared channel it already feeds (name and number)
}

// radioStateLocked: the link's state for the card. Caller holds s.mu.
func (s *Server) radioStateLocked(d *DirChannel, b *LMRBridge) string {
	gk := userKey(b.ownerAgency(), b.Username)
	switch {
	case !d.Enabled:
		return "channel_disabled"
	case !b.Enabled:
		return "paused"
	case s.userDisabledLocked(s.users[gk]):
		return "gateway_disabled"
	case s.lmrGatewayOnlineLocked(b):
		return "online"
	}
	return "offline"
}

// fillRadioLocked adds the radio fields to a card. owner: the caller manages
// the channel (owner agency admin or server admin); mine: the caller's
// agency. Caller holds s.mu.
func (s *Server) fillRadioLocked(v *dirView, d *DirChannel, owner bool, mine string) {
	if live := s.radioLiveBridgeLocked(d); live != nil {
		v.RadioLinked = true
		v.RadioTx = d.RadioTx
	}
	if !owner {
		return
	}
	v.RadioChoices = []dirRadioChoice{}
	for _, b := range s.lmrBridges {
		if d.OwnerAgencyID == "" || b.ownerAgency() != d.OwnerAgencyID {
			continue
		}
		c := dirRadioChoice{ID: b.ID, Name: b.displayName(), Channel: b.Channel}
		if o := s.dirByBridge[b.ID]; o != nil && o != d {
			c.LinkedTo = fmt.Sprintf("%s (%d)", o.Name, o.Number)
		}
		v.RadioChoices = append(v.RadioChoices, c)
	}
	sort.Slice(v.RadioChoices, func(i, j int) bool { return v.RadioChoices[i].Channel < v.RadioChoices[j].Channel })
	b := s.radioBridgeOfLocked(d)
	if b == nil {
		return
	}
	shared := "only your agency"
	if b.ShareAll {
		shared = "every agency"
	} else if n := len(b.Agencies) - 1; n > 0 {
		shared = fmt.Sprintf("your agency and %d other agenc%s", n, map[bool]string{true: "y", false: "ies"}[n == 1])
	}
	ifOn := s.dirTalkersLocked(d)
	v.Radio = &dirRadioView{BridgeID: b.ID, BridgeName: b.displayName(), Channel: b.Channel, Transmit: d.RadioTx,
		KeepMarker: d.RadioKeepMarker, State: s.radioStateLocked(d, b), BridgeTx: lmrTxPolicyLabel(b.TxPolicy), BridgeShared: shared,
		CanKey: s.describeKeyersLocked(s.radioKeyersLocked(d), d.OwnerAgencyID, mine), CanKeyIfOn: s.describeKeyersLocked(ifOn, d.OwnerAgencyID, mine),
		KeyEveryAgency: ifOn.every}
}

// dirRadioRequest is PUT .../dir-channels/{id}/radio. Every field is
// optional; what is left out is kept, except that a different bridge_id
// starts with transmit off and the marker choice at its default unless the
// request sets them. bridge_id "" unlinks.
type dirRadioRequest struct {
	BridgeID   *string `json:"bridge_id"`
	Transmit   *bool   `json:"transmit"`
	KeepMarker *bool   `json:"keep_bridge_marker"`
	// ConfirmRadio must be true when the request lets people key the
	// radio who could not before (turning transmit on, or keeping it on
	// while linking another bridge); ConfirmEveryAgency when they would be
	// every agency (it also counts as ConfirmRadio). radio_keyers.go.
	ConfirmRadio       bool `json:"confirm_radio"`
	ConfirmEveryAgency bool `json:"confirm_every_agency"`
}

// handleDirChannelRadio links, unlinks or changes the radio of a shared
// channel. Owner agency admin (its own channel and its own bridge) or the
// server admin; the bridge and the channel must belong to the same agency.
func (s *Server) handleDirChannelRadio(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	id := mux.Vars(r)["id"]
	mine, isSuper, by := dirCaller(r, s)
	var req dirRadioRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	var (
		changes []string
		v       dirView
		owner   string
		ask     *radioConfirm
	)
	code, msg := func() (int, string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		d, code, msg := s.dirForCallerLocked(id, mine, isSuper)
		if d == nil {
			return code, msg
		}
		if d.OwnerAgencyID == "" {
			return http.StatusBadRequest, "give the channel an owning agency first"
		}
		before := s.radioKeyersLocked(d)
		bridgeID, tx, keep := d.RadioBridge, d.RadioTx, d.RadioKeepMarker
		if req.BridgeID != nil {
			bridgeID = strings.TrimSpace(*req.BridgeID)
		}
		if bridgeID != d.RadioBridge {
			// Another radio: nothing carries over. Transmit and the marker
			// choice were the admin's answer for the old radio; the new one
			// starts listen only unless this request says otherwise (and
			// then passes every check below that turning transmit on does).
			tx, keep = false, false
		}
		if req.Transmit != nil {
			tx = *req.Transmit
		}
		if req.KeepMarker != nil {
			keep = *req.KeepMarker
		}
		var b *LMRBridge
		if bridgeID != "" {
			b = s.lmrBridges[bridgeID]
			// Not found, and not this agency's own: one answer, so another
			// agency's bridge ids are not confirmed to exist.
			if b == nil || (!isSuper && !b.ownedBy(mine)) {
				return http.StatusNotFound, "bridge not found"
			}
			if b.ownerAgency() != d.OwnerAgencyID {
				return http.StatusForbidden, "only a bridge owned by the channel's own agency can be linked"
			}
			if o := s.dirByBridge[b.ID]; o != nil && o != d {
				return http.StatusConflict, fmt.Sprintf("that bridge already feeds shared channel %s (%d): unlink it there first", o.Name, o.Number)
			}
		} else {
			tx, keep = false, false
		}
		// Who could key the radio being linked before this request: nobody
		// when it is another radio than the linked one.
		old := before
		if bridgeID != d.RadioBridge {
			old = radioKeyers{}
		}
		nd := *d
		nd.RadioBridge, nd.RadioTx = bridgeID, tx
		if ask = s.radioWidenCheckLocked(old, &nd, req.ConfirmRadio, req.ConfirmEveryAgency); ask != nil {
			return http.StatusConflict, ask.msg
		}
		oldName := ""
		if ob := s.lmrBridges[d.RadioBridge]; ob != nil && d.RadioBridge != "" {
			oldName = ob.displayName() + " (ch " + itoa(ob.Channel) + ")"
		}
		if bridgeID != d.RadioBridge {
			switch {
			case bridgeID == "":
				changes = append(changes, "radio unlinked (was LMR bridge "+oldName+")")
			case d.RadioBridge == "":
				changes = append(changes, "radio linked: LMR bridge "+b.displayName()+" (ch "+itoa(b.Channel)+")")
			default:
				changes = append(changes, "radio changed: LMR bridge "+oldName+" -> "+b.displayName()+" (ch "+itoa(b.Channel)+")")
			}
		}
		if tx != d.RadioTx || (tx && bridgeID != d.RadioBridge) {
			if tx {
				changes = append(changes, "everyone who can talk on this channel may transmit over the radio: ON (can key it: "+
					s.describeKeyersLocked(s.dirTalkersLocked(d), d.OwnerAgencyID, "")+")")
			} else {
				changes = append(changes, "transmit over the radio: off (listen only)")
			}
		}
		if keep != d.RadioKeepMarker {
			changes = append(changes, map[bool]string{true: "keep the bridge's own map marker: on", false: "keep the bridge's own map marker: off"}[keep])
		}
		d.RadioBridge, d.RadioTx, d.RadioKeepMarker = bridgeID, tx, keep
		if err := s.saveDirChannelsLocked(); err != nil {
			return http.StatusInternalServerError, "failed to save: " + err.Error()
		}
		v, owner = s.dirViewLocked(d, mine, isSuper, s.dirDupCountsLocked()), d.OwnerAgencyID
		return 0, ""
	}()
	if ask != nil {
		writeRadioConfirm(w, ask)
		return
	}
	if code != 0 {
		writeJSONError(w, code, msg)
		return
	}
	s.catalogTouch()
	s.lmrMarkersChanged()
	if len(changes) > 0 {
		detail := fmt.Sprintf("Shared channel %s (%d): %s", v.Name, v.Number, strings.Join(changes, "; "))
		log.Printf("Shared channels: %s (by %q)", detail, by)
		s.addActivity("dir_channel_radio", by, detail, owner)
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "channel": v})
}

// radioFeedsLocked: for a bridge's card, the shared channel it feeds, or nil.
// viewer: the agency reading the card ("" for the server admin). Caller
// holds s.mu.
func (s *Server) radioFeedsLocked(b *LMRBridge, viewer string) *lmrFeedsView {
	d := s.linkedDirOfLocked(b)
	if d == nil {
		return nil
	}
	v := &lmrFeedsView{ID: d.ID, Name: d.Name, Number: d.Number, Transmit: d.RadioTx, Enabled: d.Enabled, EveryAgency: d.ShareAll}
	if d.RadioTx {
		v.KeyedBy = s.describeKeyersLocked(s.radioKeyersLocked(d), d.OwnerAgencyID, viewer)
	}
	return v
}

// lmrFeedsView is the "feeds shared channel" line on a bridge's card.
// KeyedBy (transmit on): who can key this radio from that channel, by the
// channel's own settings, in words.
type lmrFeedsView struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Number      int    `json:"number"`
	Transmit    bool   `json:"transmit"`
	Enabled     bool   `json:"enabled"`
	EveryAgency bool   `json:"every_agency"`
	KeyedBy     string `json:"keyed_by,omitempty"`
}

// consoleRadioLocked: for a console's shared-channel row, whether a radio is
// linked into d and whether the console's talk there would key it: it may
// talk there (talkAs, from dirTalkAgenciesLocked, non-empty) and transmit
// over the radio is on. Caller holds s.mu.
func (s *Server) consoleRadioLocked(d *DirChannel, talkAs []string) (radio, radioTx bool) {
	if s.radioLiveBridgeLocked(d) == nil {
		return false, false
	}
	return true, d.RadioTx && len(talkAs) > 0
}

// noteRadioLinkPauseLocked writes an activity entry when a bridge that feeds
// a shared channel is paused or resumed: the channel stops (or starts again)
// carrying the radio. Caller holds s.mu.
func (s *Server) noteRadioLinkPauseLocked(b *LMRBridge, enabled bool, by string) {
	d := s.linkedDirOfLocked(b)
	if d == nil {
		return
	}
	what := "paused: shared channel %s (%d) no longer carries the radio until it is resumed"
	if enabled {
		what = "resumed: shared channel %s (%d) carries the radio again"
	}
	s.addActivity("dir_channel_radio", by, fmt.Sprintf("LMR bridge %s (ch %d) "+what, b.displayName(), b.Channel, d.Name, d.Number), b.ownerAgency())
}
