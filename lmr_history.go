// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Recordings and transcripts of an LMR bridge's channel, for every agency the
// bridge serves.
//
// A recording is stored under the agency of whoever was heard: what the radio
// received under the bridge's owner (the gateway logs in there), a phone of a
// sharing agency under that agency. Every agency on the bridge heard all of
// it live, so each of them also sees all of it in History: the phones' channel
// history (transcripts_phone.go), their live transcript updates and audio
// downloads, and the dispatch console's recordings list, playback and live
// events (dispatch_shared.go, recorder.go, transcriber.go). One rule decides
// it everywhere (lmrHistory.allows). A viewer of agency V sees a recording R
// of another agency when:
//
//   - the enabled bridge now on R's channel serves V and R's agency, now: a
//     removal from the bridge hides its traffic at once, from History, from
//     a live subscription already open, and from a download by id;
//   - R was not made on a shared channel or in an ad-hoc group (those keep
//     their own rules: the channel id, members only);
//   - R started no earlier than the bridge was created (a number reused by a
//     later bridge never shows the earlier bridge's traffic), than V's agency
//     and R's agency were created, and than the bridge began to reach V and
//     R's agency (LMRBridge.Grants and ShareAllSince; the owner has no such
//     limit). So an agency added today sees nothing from before today, and
//     an agency taken off and added again starts again.
//
// Recordings of the viewer's own agency keep exactly the rule they had.

import (
	"encoding/json"
	"time"
)

// syncLMRGrantsLocked keeps a bridge's grant times in step with its lists,
// as syncDirGrantsLocked does for shared channels: an agency newly on the
// list gets now, one that left loses its time (a re-add starts again),
// share-all gets now when turned on and loses it when turned off. Reports
// whether anything changed. Caller holds s.mu for writing (or owns b alone).
func syncLMRGrantsLocked(b *LMRBridge, now string) bool {
	owner := b.ownerAgency()
	changed := false
	for _, a := range b.Agencies {
		if a == "" || a == owner {
			continue // the owner sees everything on its own bridge
		}
		if _, ok := b.Grants[a]; !ok {
			if b.Grants == nil {
				b.Grants = map[string]string{}
			}
			b.Grants[a] = now
			changed = true
		}
	}
	for a := range b.Grants {
		if !b.listsAgency(a) || a == owner {
			delete(b.Grants, a)
			changed = true
		}
	}
	if len(b.Grants) == 0 && b.Grants != nil {
		b.Grants = nil
	}
	if b.ShareAll && b.ShareAllSince == "" {
		b.ShareAllSince, changed = now, true
	} else if !b.ShareAll && b.ShareAllSince != "" {
		b.ShareAllSince, changed = "", true
	}
	return changed
}

// lmrReachSinceLocked: since when (unix ms) the bridge has reached agency,
// for recordings there. 0 for the owner (everything). An unknown or
// unparsable time is "now": nothing older is shown. ok false when the bridge
// does not serve the agency. Caller holds s.mu.
func (s *Server) lmrReachSinceLocked(b *LMRBridge, agency string) (int64, bool) {
	if agency == "" || !b.servesAgency(agency) {
		return 0, false
	}
	if agency == b.ownerAgency() {
		return 0, true
	}
	nowMs := time.Now().UnixMilli()
	best := int64(-1)
	consider := func(ms int64) {
		if best < 0 || ms < best {
			best = ms
		}
	}
	if b.listsAgency(agency) {
		if ms, ok := parseStampMs(b.Grants[agency]); ok {
			consider(ms)
		} else {
			consider(nowMs)
		}
	}
	if b.ShareAll && shareAllReaches(agency) {
		ms, ok := parseStampMs(b.ShareAllSince)
		if !ok {
			ms = nowMs
		}
		if c := s.agencyCreatedMsLocked(agency); c > ms {
			ms = c // an agency created after share-all was turned on
		}
		consider(ms)
	}
	if best < 0 {
		best = nowMs
	}
	return best, true
}

// lmrHistView is one bridge channel as one viewer agency may see it.
type lmrHistView struct {
	channel int
	name    string // the channel's name, for the console's list
	from    int64  // unix ms: nothing older (bridge, viewer agency, viewer's reach)
	// since: agency the bridge serves -> its recordings are shown from then
	// (its creation, the bridge's reach); names: its display name.
	since map[string]int64
	names map[string]string
	// The owner records / transcribes this channel's radio traffic.
	ownerRecords, ownerTranscribes bool
}

// lmrHistory: a viewer agency's bridge channels by number. A snapshot taken
// under s.mu once, so a file scan can use it without the lock.
type lmrHistory map[int]*lmrHistView

// allows: may the viewer the snapshot was taken for see this recording of
// another agency through a bridge? Nil-safe.
func (h lmrHistory) allows(info *RecordingInfo) bool {
	if info == nil || info.Dir != "" || info.Group != "" {
		return false
	}
	v := h[info.Channel]
	if v == nil || info.Start < v.from {
		return false
	}
	since, ok := v.since[info.Agency]
	return ok && info.Start >= since
}

// lmrHistoryLocked snapshots the bridge channels viewer may see others'
// recordings on: channel < 0 = every bridge, else that number only. Empty
// for no agency (a super admin sees everything by its own rule). Caller
// holds s.mu (read is enough).
func (s *Server) lmrHistoryLocked(viewer string, channel int) lmrHistory {
	if viewer == "" || s.agencies[viewer] == nil {
		return nil
	}
	var out lmrHistory
	add := func(b *LMRBridge) {
		reach, ok := s.lmrReachSinceLocked(b, viewer)
		if !ok {
			return
		}
		from := reach
		// A bridge without a readable creation time is limited by the grant
		// times alone (every agency but the owner has one).
		if ms, ok := parseStampMs(b.CreatedAt); ok && ms > from {
			from = ms
		}
		if c := s.agencyCreatedMsLocked(viewer); c > from {
			from = c
		}
		v := &lmrHistView{channel: b.Channel, name: b.displayName(), from: from,
			since: map[string]int64{}, names: map[string]string{}}
		served := func(a string) {
			if _, done := v.since[a]; done || s.agencies[a] == nil {
				return
			}
			since, ok := s.lmrReachSinceLocked(b, a)
			if !ok {
				return
			}
			if c := s.agencyCreatedMsLocked(a); c > since {
				since = c
			}
			v.since[a], v.names[a] = since, s.agencyNameLocked(a)
		}
		for _, a := range b.Agencies {
			served(a)
		}
		if b.ShareAll {
			for a := range s.agencies {
				served(a)
			}
		}
		if o := s.agencies[b.ownerAgency()]; o != nil && !o.NoRecording {
			v.ownerRecords, v.ownerTranscribes = true, o.Transcribe
		}
		if out == nil {
			out = lmrHistory{}
		}
		out[b.Channel] = v
	}
	if channel >= 0 {
		if b := s.lmrBridgeForChannel(channel); b != nil {
			add(b)
		}
		return out
	}
	for _, b := range s.lmrBridges {
		if b.Enabled && isLMRChannel(b.Channel) && s.lmrBridgeForChannel(b.Channel) == b {
			add(b)
		}
	}
	return out
}

// lmrSharedRecording: is this a recording the bridge rule could show to an
// agency other than its own (on a bridge number, not on a shared channel,
// not in an ad-hoc group)? A cheap test before taking a snapshot.
func lmrSharedRecording(info *RecordingInfo) bool {
	return info != nil && isLMRChannel(info.Channel) && info.Dir == "" && info.Group == ""
}

// decorateLMRRecording marks, for the console of scope, a recording of
// another agency it sees through a bridge: the channel's name (the row it is
// listed on is the console's own agency's) and the talker's agency name, as
// for shared channels.
func decorateLMRRecording(info *RecordingInfo, scope string, h lmrHistory) {
	if scope == "" || info.Agency == scope || !h.allows(info) {
		return
	}
	v := h[info.Channel]
	info.ChannelName = v.name
	info.AgencyName = v.names[info.Agency]
}

// sendLMRRecordingToConsoles sends a recording (or its transcript) made on a
// bridge channel to the consoles of every OTHER agency that may list it
// (lmrHistory), on their own row, the talker named "callsign (Agency)". The
// recording's own agency's consoles, and super admin consoles, get it from
// sendToConsoles as before.
func (s *Server) sendLMRRecordingToConsoles(info RecordingInfo, build func(row, label string) map[string]interface{}) {
	if !lmrSharedRecording(&info) {
		return
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.lmrBridgeForChannel(info.Channel) == nil {
		return
	}
	views := map[string]lmrHistory{}
	for key, dc := range s.dispatchConns {
		c := s.clients[key]
		if c == nil || c.AgencyID == "" || c.AgencyID == info.Agency {
			continue
		}
		h, ok := views[c.AgencyID]
		if !ok {
			h = s.lmrHistoryLocked(c.AgencyID, info.Channel)
			views[c.AgencyID] = h
		}
		if !h.allows(&info) {
			continue
		}
		data, err := json.Marshal(build(c.AgencyID, s.dirTalkerLabelLocked(c, info.Agency, info.User)))
		if err != nil {
			continue
		}
		select {
		case dc.Text <- data:
		default:
		}
	}
}
