// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Shared ("directory") channels on the dispatch console.
//
// A console does not get every shared channel its agency can see (there can
// be thousands). The dispatcher finds them with GET
// /api/dispatch/shared-channels (search + paging, the phone catalog's
// visibility rule) and KEEPS up to consoleKeepMax of them. The kept list is
// stored where the console keeps the rest of its layout, in the browser
// (dispatch.js, "cmd.shared"); on every connect the console sends it over its
// WebSocket and the server keeps only the ids the console may still see:
//
//	browser -> server  {"type":"shared_keep","ids":["<id>",...]}
//	server -> browser  {"type":"shared_kept","ids":[...accepted...],"max":50}
//	server -> browser  {"type":"shared_removed","id","channel","name"}
//	                   a kept channel was disabled, deleted or withdrawn from
//	                   the console's agency (the phones' CHANNEL_SWITCH
//	                   active=0); its audio stopped at the same moment
//
// Kept channels are rows of kind "shared" in the 2 s "update" directory
// (with area, service, owner and can_talk), so a rename shows within 2 s.
//
// Who sees what is decided here, server side, for every use:
//
//   - a console of agency A sees an ENABLED shared channel that reaches A
//     (DirChannel.servesAgency, the phone catalog's rule); a super admin
//     console (no agency) sees every enabled one;
//   - it hears a kept channel only while it still sees it, from talkers of
//     every agency on it (fanOutDirToDispatchLocked), labelled
//     "callsign (Agency)" when the talker is of another agency;
//   - it talks through txRule like a phone of its agency (consoleTxTargetLocked
//     resolves kind "Shared"), once, as one identity, even for a multi-agency
//     console; the one-talker interlock is shared with phones of every agency;
//   - recordings and transcripts of other agencies' talkers on a shared
//     channel are listed and played only while the console sees that channel
//     (consoleRecordingFilter), matched by channel id so a reused number
//     never exposes an older channel's traffic. On an LMR bridge's channel
//     the bridge rule decides (lmr_history.go).

import (
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// consoleKeepMax: shared channels one console keeps, as on the phone.
const consoleKeepMax = 50

// consoleSearchMax: entries per search page.
const consoleSearchMax = 50

// agencySeesDirLocked: may a console of this agency ("" = super admin) see
// the channel? Caller holds s.mu.
func (s *Server) agencySeesDirLocked(agencyID string, d *DirChannel) bool {
	if d == nil || !d.Enabled {
		return false
	}
	if agencyID == "" {
		return true
	}
	return s.agencies[agencyID] != nil && d.servesAgency(agencyID)
}

// consoleDirLocked: the shared channel on number n that console c keeps and
// may still see, or nil. Caller holds s.mu.
func (s *Server) consoleDirLocked(c *Client, n int) *DirChannel {
	if c == nil || !isDirChannel(n) {
		return nil
	}
	id, ok := c.DispatchDir[n]
	if !ok {
		return nil
	}
	d := s.dirChannelForNumberLocked(n)
	if d == nil || d.ID != id || !s.agencySeesDirLocked(c.AgencyID, d) {
		return nil
	}
	return d
}

// consoleListensDirLocked: does console c hear shared channel d (kept, still
// visible, and tuned to it or monitoring it)? Caller holds s.mu.
func (s *Server) consoleListensDirLocked(c *Client, d *DirChannel) bool {
	if s.consoleDirLocked(c, d.Number) == nil {
		return false
	}
	return (c.Channel == d.Number && !c.DispatchAllCall) || c.dispatchMonDir[d.Number]
}

// setConsoleMonitorLocked replaces a console's monitored channel keys and
// the shared-channel numbers among them (dispatchMonDir: the per-frame
// lookup, no key to build). Caller holds s.mu for writing.
func setConsoleMonitorLocked(c *Client, mon map[string]bool) {
	c.DispatchMonitor = mon
	var dirs map[int]bool
	for k, on := range mon {
		if n := channelFromKey(k); on && isDirChannel(n) && agencyFromKey(k) == c.AgencyID {
			if dirs == nil {
				dirs = map[int]bool{}
			}
			dirs[n] = true
		}
	}
	c.dispatchMonDir = dirs
}

// dirTalkAgenciesLocked: the agencies a console may talk as on d, at agency
// level (grants to single users never count for a console), owner first:
// its own agency, or for a super admin console every agency d reaches.
// Caller holds s.mu.
func (s *Server) dirTalkAgenciesLocked(c *Client, d *DirChannel) []string {
	cands := []string{c.AgencyID}
	if c.AgencyID == "" {
		cands = cands[:0]
		for id := range s.agencies {
			cands = append(cands, id)
		}
	}
	t := &txTarget{kind: "Shared", rule: d.txRule(), dir: d, guestsOK: d.AllowGuests}
	var ok []string
	for _, a := range cands {
		if d.servesAgency(a) && consoleMayTalkAs(t, a) {
			ok = append(ok, a)
		}
	}
	sortTalkAgencies(ok, d.OwnerAgencyID)
	return ok
}

// consoleDirRefusalLocked: why console c may not talk on the shared channel
// it is tuned to, or "" when it may. The texts are the phone's. Caller holds
// s.mu.
func (s *Server) consoleDirRefusalLocked(c *Client) string {
	if s.consoleDirLocked(c, c.Channel) == nil {
		return dirNotReachedText
	}
	t, ok := s.consoleTxTargetLocked(c)
	if t == nil {
		return dirNotReachedText
	}
	if len(ok) == 0 {
		return t.rule.refusalText(false)
	}
	return ""
}

func (s *Server) agencyNameLocked(id string) string {
	if a := s.agencies[id]; a != nil && a.Name != "" {
		return a.Name
	}
	return id
}

// dirTalkerLabelLocked: how console c names a talker on a shared channel:
// the callsign, with the agency's name when it is not the console's own.
func (s *Server) dirTalkerLabelLocked(c *Client, talkerAgency, user string) string {
	if c.AgencyID != "" && c.AgencyID == talkerAgency {
		return user
	}
	return user + " (" + s.agencyNameLocked(talkerAgency) + ")"
}

// fanOutDirToDispatchLocked sends one Opus frame heard on shared channel n
// from a talker of talkerAgency to every console that hears n, whatever its
// agency. The row it is shown on is the console's own agency. Caller holds
// s.mu (read is enough).
func (s *Server) fanOutDirToDispatchLocked(talkerAgency string, n int, sender string, opus []byte, skip map[string]bool) int {
	d := s.dirChannelForNumberLocked(n)
	if d == nil || !d.servesAgency(talkerAgency) {
		return 0
	}
	// Per frame, only what must be: the permission check per console (a
	// withdrawal stops audio at once) and one frame per row agency (the
	// frame carries it). The label depends only on the console's agency:
	// the plain callsign on the talker's own agency, else "callsign (Agency)",
	// built once.
	var frames map[string][]byte
	otherLabel := ""
	sent := 0
	for key, dc := range s.dispatchConns {
		c := s.clients[key]
		if c == nil || (c.Username == sender && (c.AgencyID == talkerAgency || c.AgencyID == "")) {
			continue // never hear yourself
		}
		if skip[key] || !s.consoleListensDirLocked(c, d) {
			continue
		}
		if skip != nil {
			skip[key] = true
		}
		f := frames[c.AgencyID]
		if f == nil {
			label := sender
			if c.AgencyID == "" || c.AgencyID != talkerAgency {
				if otherLabel == "" {
					otherLabel = sender + " (" + s.agencyNameLocked(talkerAgency) + ")"
				}
				label = otherLabel
			}
			if frames == nil {
				frames = make(map[string][]byte, 8)
			}
			f = dispatchAudioFrame(n, label, c.AgencyID, opus)
			frames[c.AgencyID] = f
		}
		select {
		case dc.Send <- f:
			sent++
		default: // console's send buffer is full: drop this frame
		}
	}
	return sent
}

// sendDirToConsoles queues one JSON message per console that keeps and still
// sees shared channel n, built for it: row is the console's agency (the row
// the channel sits on there), label the talker as it names him.
//
// started (unix ms) is when the recording began, for a recording or a
// transcript (0 for live activity): a console whose agency gained reach
// after it began, or that was created after it, is not sent it, as History
// would not list it (consoleRecordingFilter).
func (s *Server) sendDirToConsoles(talkerAgency string, n int, user string, started int64, build func(row, label string) map[string]interface{}) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d := s.dirChannelForNumberLocked(n)
	if d == nil {
		return
	}
	for key, dc := range s.dispatchConns {
		c := s.clients[key]
		if c == nil || s.consoleDirLocked(c, n) == nil {
			continue
		}
		if started > 0 && c.AgencyID != "" && c.AgencyID != talkerAgency {
			since, _ := s.dirReachSinceLocked(d, c.AgencyID)
			if started < since || started < s.agencyCreatedMsLocked(c.AgencyID) {
				continue
			}
		}
		data, err := json.Marshal(build(c.AgencyID, s.dirTalkerLabelLocked(c, talkerAgency, user)))
		if err != nil {
			continue
		}
		select {
		case dc.Text <- data:
		default:
		}
	}
}

// consoleKeepShared sets a console's kept shared channels from the ids its
// browser saved: only channels it may see, at most consoleKeepMax, in the
// order given. Returns the accepted ids.
func (s *Server) consoleKeepShared(key string, ids []string) []string {
	accepted := []string{}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.clients[key]
	if c == nil {
		return accepted
	}
	kept := map[int]string{}
	for _, id := range ids {
		if len(kept) >= consoleKeepMax {
			break
		}
		d := s.dirChannels[id]
		if d == nil || !s.agencySeesDirLocked(c.AgencyID, d) {
			continue
		}
		if _, dup := kept[d.Number]; dup {
			continue
		}
		kept[d.Number] = d.ID
		accepted = append(accepted, d.ID)
	}
	// A monitor or tuning left on a channel no longer kept hears nothing
	// (consoleListensDirLocked); drop the monitor keys too.
	mon := map[string]bool{}
	for k, on := range c.DispatchMonitor {
		if n := channelFromKey(k); !isDirChannel(n) || kept[n] != "" {
			mon[k] = on
		}
	}
	setConsoleMonitorLocked(c, mon)
	c.DispatchDir = kept
	s.emergencyMembersChanged()
	s.countsMarkAll() // the console flag (channel_counts.go)
	return accepted
}

func channelFromKey(k string) int {
	i := strings.LastIndexByte(k, ':')
	if i < 0 {
		return -1
	}
	n, err := strconv.Atoi(k[i+1:])
	if err != nil {
		return -1
	}
	return n
}

// consoleSharedRows: the console's kept shared channels as directory rows,
// sorted (area, name). Channels it may no longer see are left out (the
// withdrawal already told it).
func (s *Server) consoleSharedRows(key string) []dispatchChannel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := s.clients[key]
	if c == nil || len(c.DispatchDir) == 0 {
		return nil
	}
	out := make([]dispatchChannel, 0, len(c.DispatchDir))
	lp := s.newCountsPassLocked(time.Now()) // listener counts (channel_counts.go)
	for n := range c.DispatchDir {
		d := s.consoleDirLocked(c, n)
		if d == nil {
			continue
		}
		units := 0
		for a := range d.recAgencies {
			if (c.AgencyID == "" || a == c.AgencyID) && d.servesAgency(a) {
				if ch := s.channels[channelKey(a, n)]; ch != nil {
					ch.mu.RLock()
					units += len(ch.Clients)
					ch.mu.RUnlock()
				}
			}
		}
		talkAs := s.dirTalkAgenciesLocked(c, d)
		canTalk := len(talkAs) > 0
		radio, radioTx := s.consoleRadioLocked(d, talkAs)
		// Everyone the channel reaches hears the same frame, so any agency
		// with a record answers for a super admin console.
		ag := c.AgencyID
		if ag == "" {
			ag = s.dirAnyRecordAgencyLocked(d)
		}
		listening, _ := lp.consoleListening(ag, n)
		out = append(out, dispatchChannel{Agency: c.AgencyID, AgencyName: s.agencyNameLocked(c.AgencyID), Channel: n,
			Name: d.Name, Kind: "shared", Units: units, ID: d.ID, Area: d.Area, Service: d.Service,
			Owner: s.agencyNameLocked(d.OwnerAgencyID), CanTalk: &canTalk, Image: imageIDHex(s.effDirImageLocked(d)),
			Radio: radio, RadioTx: radioTx, Listening: listening})
	}
	sort.Slice(out, func(i, j int) bool {
		ki := strings.ToLower(out[i].Area) + "\x00" + strings.ToLower(out[i].Name) + "\x00" + out[i].ID
		kj := strings.ToLower(out[j].Area) + "\x00" + strings.ToLower(out[j].Name) + "\x00" + out[j].ID
		return ki < kj
	})
	return out
}

// --- the picker: GET /api/dispatch/shared-channels -----------------------------------

type consoleSharedEntry struct {
	ID      string `json:"id"`
	Number  int    `json:"number"`
	Name    string `json:"name"`
	Area    string `json:"area"`
	Service string `json:"service"`
	Owner   string `json:"owner"`
	CanTalk bool   `json:"can_talk"`
	Image   string `json:"image,omitempty"`    // effective channel image id (channel_images.go)
	Radio   bool   `json:"radio,omitempty"`    // an LMR radio is linked into it (lmr_shared_link.go)
	RadioTx bool   `json:"radio_tx,omitempty"` // this console's talk there also goes out over it
}

// handleDispatchSharedChannels lists the shared channels the caller's
// console may see: ?q= (name, area, owner, service), &offset=, &limit= (at
// most 50), sorted (area, name, id) like the phone catalog. Rate limited per
// account with the catalog's bucket (5 a second, bursts of 20).
func (s *Server) handleDispatchSharedChannels(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	session := s.getSession(r)
	if session == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if !s.catalogAllow("console:" + userKey(session.AgencyID, session.Username)) {
		writeJSONError(w, http.StatusTooManyRequests, "too many searches, slow down")
		return
	}
	q := r.URL.Query()
	search := q.Get("q")
	if len(search) > catalogMaxSearch {
		search = cutUTF8(search, catalogMaxSearch)
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	if offset < 0 {
		offset = 0
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > consoleSearchMax {
		limit = consoleSearchMax
	}

	// The visible list is immutable once built (catalog.go): filter and page
	// it without s.mu.
	s.mu.RLock()
	var all []*CatalogEntry
	if session.AgencyID == "" {
		all = s.catalogAllEntriesLocked()
	} else if s.agencies[session.AgencyID] != nil {
		all = s.agencyCatalogLocked(session.AgencyID).entries
	}
	s.mu.RUnlock()
	list := filterCatalog(all, &CatalogRequest{Kinds: catalogFilterDir, Search: search})
	total := len(list)
	if offset > total {
		offset = total
	}
	end := offset + limit
	if end > total {
		end = total
	}
	page := list[offset:end]

	out := make([]consoleSharedEntry, 0, len(page))
	probe := &Client{AgencyID: session.AgencyID}
	s.mu.RLock()
	for _, e := range page {
		d := s.dirChannels[e.ID]
		if !s.agencySeesDirLocked(session.AgencyID, d) {
			continue // changed since the list was built
		}
		talkAs := s.dirTalkAgenciesLocked(probe, d)
		radio, radioTx := s.consoleRadioLocked(d, talkAs)
		out = append(out, consoleSharedEntry{ID: d.ID, Number: d.Number, Name: d.Name, Area: d.Area,
			Service: d.Service, Owner: s.agencyNameLocked(d.OwnerAgencyID), CanTalk: len(talkAs) > 0,
			Image: imageIDHex(s.effDirImageLocked(d)), Radio: radio, RadioTx: radioTx})
	}
	s.mu.RUnlock()
	json.NewEncoder(w).Encode(map[string]interface{}{"total": total, "offset": offset, "items": out, "max_kept": consoleKeepMax})
}

// --- recordings ---------------------------------------------------------------------

type consoleRecVis struct {
	number int
	name   string
	since  int64 // unix ms: the console's agency reaches it from then (dirReachSinceLocked)
}

// consoleRecordingFilter: which recordings a console of scope ("" = super
// admin, everything) may list and play: its own agency's, on a shared
// channel it sees NOW every agency's (matched by channel id and number), and
// on an LMR bridge's channel those of every agency the bridge serves, by the
// bridge rule (lmr_history.go). Returns nil for "everything". The visibility
// snapshot is taken once, so the file scan runs without s.mu.
func (s *Server) consoleRecordingFilter(scope string) (func(*RecordingInfo) bool, map[string]consoleRecVis, lmrHistory) {
	vis := map[string]consoleRecVis{}
	s.mu.RLock()
	for _, d := range s.dirChannels {
		if s.agencySeesDirLocked(scope, d) {
			since := int64(0)
			if scope != "" {
				since, _ = s.dirReachSinceLocked(d, scope)
			}
			vis[d.ID] = consoleRecVis{d.Number, d.Name, since}
		}
	}
	created := s.agencyCreatedMsLocked(scope)
	bridges := s.lmrHistoryLocked(scope, -1)
	s.mu.RUnlock()
	if scope == "" {
		return nil, vis, nil
	}
	return func(info *RecordingInfo) bool {
		if info.Start < created {
			return false // an earlier agency under the same id
		}
		if info.Agency == scope {
			return true
		}
		if info.Dir == "" {
			return bridges.allows(info)
		}
		v, ok := vis[info.Dir]
		return ok && v.number == info.Channel && info.Start >= v.since
	}, vis, bridges
}

// dirChannelIDLocked: the id of the shared channel now on number n, or "".
func (s *Server) dirChannelIDLocked(n int) string {
	if d := s.dirByNumber[n]; d != nil && isDirChannel(n) {
		return d.ID
	}
	return ""
}

// decorateSharedRecording marks a recording made on a shared channel for the
// console: shared, the channel's current name, and the talker's agency name
// when it is not the console's.
func (s *Server) decorateSharedRecording(info *RecordingInfo, scope string, vis map[string]consoleRecVis) {
	if info.Dir == "" {
		return
	}
	info.Shared = true
	if v, ok := vis[info.Dir]; ok && v.number == info.Channel {
		info.ChannelName = v.name
	}
	if scope == "" || info.Agency != scope {
		s.mu.RLock()
		info.AgencyName = s.agencyNameLocked(info.Agency)
		s.mu.RUnlock()
	}
}

// logConsoleKeep logs a kept list once per change (not per update).
func logConsoleKeep(user, agency string, asked, kept int) {
	if asked != kept {
		log.Printf("Dispatch %q [%s]: kept %d of %d shared channel(s) (others not visible or over %d)", user, agency, kept, asked, consoleKeepMax)
	}
}

// consoleReplayAllowed: may a queued frame of a console (floor queue mode)
// go out now on the channel it was queued on (c.Channel)? The console's own
// rule, as for live audio: a shared channel it still keeps and sees, its
// agency allowed at agency level (and guests only where allowed), and the
// one-talker interlock under the console's id.
func (s *Server) consoleReplayAllowed(c *Client, key string) bool {
	s.mu.RLock()
	why := ""
	if isDirChannel(c.Channel) && s.consoleDirLocked(c, c.Channel) == nil {
		why = dirNotReachedText
	}
	t := s.txTargetLocked(c.AgencyID, c.Channel)
	if why == "" && t != nil && !consoleMayTalkAs(t, c.AgencyID) {
		why = t.rule.refusalText(t.radio())
	}
	name := s.agencyNameLocked(c.AgencyID)
	radio := "" // a linked radio this console would key (lmr_shared_link.go)
	if why == "" && t != nil && t.dir != nil {
		radio = s.radioSlotLocked(c)
	}
	s.mu.RUnlock()
	if why != "" {
		if s.lmrTxNote.note("replay#"+key+"#"+c.Username, time.Now()) {
			log.Printf("Dispatch %q [%s]: queued audio on ch %d not replayed: %s", c.Username, c.AgencyID, c.Channel, why)
		}
		return false
	}
	if t == nil {
		return true
	}
	id := lmrTalkerID(c.AgencyID, "", c.Username) + "\x00console"
	ok, _ := s.lmrTalk.takeAll([]string{t.slot, radio}, lmrTalkSlot{id: id, callsign: c.Username, agency: c.AgencyID, agencyName: name}, time.Now())
	return ok
}
