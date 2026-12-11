// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Channel history on the phones (channel ⋮ menu → History): the server's
// recordings of a channel, with their transcripts, so a unit can catch up on
// traffic it missed (offline, muted while Busy, or not listening).
//
// A phone asks for a channel's recent recordings and, while its screen is
// open, is sent new ones as they finish and are transcribed:
//
//	TranscriptRequest (0x33, phone→server): i32 channel | u8 subscribe | u16 limit
//	    subscribe 1 = also send me new transcripts on this channel for the next
//	    90 s (the phone repeats the request while the screen is open);
//	    0 = stop. limit 0 = only (un)subscribe, no history.
//
//	Transcripts (0x34, server→phone): i32 channel | u8 flags | u16 n | n × entry
//	    flags: 1 = transcription is on for the agency, 2 = live update (not
//	    history), 4 = last packet of the history answer, 8 = recording is on
//	    entry: str id | str user | i64 start ms | u32 duration ms | u8 state | str text
//	    state: 0 = transcript, 1 = being transcribed, 2 = no speech (drop it),
//	    3 = recorded, not transcribed
//
//	RecordingAudioRequest (0x35, phone→server): str id | u16 first | u16 count
//	    the recording's audio, chunks first..first+count-1 (count 0 = all)
//	RecordingAudio (0x36, server→phone): str id | u16 seq | u16 total | bytes
//	    one chunk of the .mrr file ([u32 ms][u16 len][Opus] frames); total 0 =
//	    not found / not allowed. The phone asks again for chunks it missed.
//
// History is newest first, sent in packets of ~1 KB. A phone sees its own
// agency's recordings on that channel and, on an LMR bridge's channel, those
// of every agency the bridge serves (the radio's traffic is recorded under
// the bridge's owner), from when the bridge began to reach the phone's agency
// (lmr_history.go): the same people who heard the traffic. Ad-hoc group
// recordings stay members only. Older phones never ask.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	PacketTypeTranscriptRequest   byte = 0x33
	PacketTypeTranscripts         byte = 0x34
	PacketTypeRecordingAudioReq   byte = 0x35
	PacketTypeRecordingAudioChunk byte = 0x36

	trFlagEnabled = 1
	trFlagLive    = 2
	trFlagLast    = 4
	trFlagRecords = 8

	trStateDone    = 0
	trStatePending = 1
	trStateEmpty   = 2
	trStatePlain   = 3

	trAudioChunk = 1000

	trPhoneMaxLimit = 100
	trSubscription  = 90 * time.Second
	trPacketBudget  = 1000
)

type TranscriptRequest struct {
	Channel   int32
	Subscribe bool
	Limit     int
}

func ParseTranscriptRequest(data []byte) (*TranscriptRequest, error) {
	if len(data) < 7 {
		return nil, errors.New("transcript request too short")
	}
	return &TranscriptRequest{
		Channel:   int32(binary.BigEndian.Uint32(data[0:4])),
		Subscribe: data[4] == 1,
		Limit:     int(binary.BigEndian.Uint16(data[5:7])),
	}, nil
}

type phoneTranscript struct {
	ID, User, Text string
	Start          int64
	DurationMs     int64
	State          byte
}

func putTranscriptEntry(b *bytes.Buffer, e phoneTranscript) {
	putStr(b, e.ID)
	putStr(b, e.User)
	binary.Write(b, binary.BigEndian, e.Start)
	binary.Write(b, binary.BigEndian, uint32(e.DurationMs))
	b.WriteByte(e.State)
	putStr(b, e.Text)
}

// buildTranscriptPackets splits entries into packets of about trPacketBudget
// bytes. At least one packet is returned (an empty history says "none").
func buildTranscriptPackets(channel int32, flags byte, entries []phoneTranscript, history bool) [][]byte {
	var out [][]byte
	var body bytes.Buffer
	n := 0
	flush := func(last bool) {
		var p bytes.Buffer
		p.WriteByte(PacketTypeTranscripts)
		binary.Write(&p, binary.BigEndian, channel)
		f := flags
		if last && history {
			f |= trFlagLast
		}
		p.WriteByte(f)
		binary.Write(&p, binary.BigEndian, uint16(n))
		p.Write(body.Bytes())
		out = append(out, p.Bytes())
		body.Reset()
		n = 0
	}
	for _, e := range entries {
		if len(e.Text) > 900 {
			e.Text = e.Text[:900] + "…"
		}
		var one bytes.Buffer
		putTranscriptEntry(&one, e)
		if n > 0 && body.Len()+one.Len() > trPacketBudget {
			flush(false)
		}
		body.Write(one.Bytes())
		n++
	}
	flush(true)
	return out
}

// Subscriptions: which phones want live transcripts of which channel.
type trSub struct {
	agency  string
	channel int32
	addr    *net.UDPAddr
	until   time.Time
}

var (
	trSubsMu sync.Mutex
	trSubs   = map[string]trSub{} // userKey → subscription
)

func (s *Server) handleTranscriptRequest(req *TranscriptRequest, addr *net.UDPAddr) {
	if !s.isAuthenticated(addr) {
		return
	}
	s.mu.RLock()
	c, _ := s.findClientByAddr(addr)
	var agency, user, account string
	enabled, recording := false, false
	var bridge lmrHistory // the bridge rule's snapshot (lmr_history.go)
	if c != nil {
		agency, user, account = c.AgencyID, c.Username, c.Account
		if a := s.agencies[agency]; a != nil {
			enabled = a.Transcribe && !a.NoRecording
			recording = !a.NoRecording && s.recorder != nil
		}
		// A bridge channel: the radio's traffic is recorded (and
		// transcribed) as the bridge's owner sets it (lmr_history.go).
		bridge = s.lmrHistoryLocked(agency, int(req.Channel))
		if v := bridge[int(req.Channel)]; v != nil && v.ownerRecords {
			enabled = enabled || v.ownerTranscribes
			recording = recording || s.recorder != nil
		}
	}
	s.mu.RUnlock()
	if c == nil {
		return
	}
	if req.Limit > 0 && !s.recFetch.request(addr.String(), nil, time.Now()) {
		return // more list requests than any app makes (recording_limits.go)
	}
	if ok, _ := s.transcriber.ready(); !ok {
		enabled = false
	}

	key := userKey(agency, user)
	// A private ad-hoc group's channel: members only (adhoc_access.go).
	groupKey := channelKey(agency, int(req.Channel))
	closed := s.groupMgr != nil && s.groupMgr.adhocInfo(groupKey) != nil &&
		!s.groupMgr.isMember(groupKey, agency, user, account)
	trSubsMu.Lock()
	if req.Subscribe && !closed {
		trSubs[key] = trSub{agency: agency, channel: req.Channel, addr: addr, until: time.Now().Add(trSubscription)}
	} else {
		delete(trSubs, key)
	}
	trSubsMu.Unlock()

	if req.Limit <= 0 {
		return
	}
	limit := req.Limit
	if limit > trPhoneMaxLimit {
		limit = trPhoneMaxLimit
	}
	var entries []phoneTranscript
	// This agency's own recordings, and none older than the agency (an
	// agency deleted and created again under the same id inherits nothing).
	// On a shared channel only those made on the channel now on the number:
	// a recording without a channel id (made before ids were kept) is never
	// shown there, as it cannot be told apart from an earlier channel that
	// had the number. On an LMR bridge's channel also those of the other
	// agencies the bridge serves, by the bridge rule (lmr_history.go).
	s.mu.RLock()
	created := s.agencyCreatedMsLocked(agency)
	dirID := ""
	if isDirChannel(int(req.Channel)) {
		dirID = s.dirChannelIDLocked(int(req.Channel))
	}
	s.mu.RUnlock()
	allow := func(info *RecordingInfo) bool {
		if info.Agency != agency {
			return bridge.allows(info)
		}
		if info.Start < created {
			return false
		}
		if !s.adhocRecordingVisible(info, agency, user, account) {
			return false
		}
		return !isDirChannel(info.Channel) || (info.Dir != "" && info.Dir == dirID)
	}
	if s.recorder != nil && !closed {
		now := time.Now()
		for _, day := range []string{now.Format(recDayFmt), now.AddDate(0, 0, -1).Format(recDayFmt)} {
			for _, r := range s.recorder.QueryAllowed(day, allow, "", int(req.Channel), "", 0) {
				state := byte(trStatePlain)
				if r.Transcribed {
					if r.Text == "" {
						continue // no speech: a key-up or squelch noise
					}
					state = trStateDone
				} else if enabled && time.Since(time.UnixMilli(r.Start)) < 2*time.Minute {
					state = trStatePending
				}
				entries = append(entries, phoneTranscript{ID: r.ID, User: r.User, Text: r.Text,
					Start: r.Start, DurationMs: r.DurationMs, State: state})
				if len(entries) >= limit {
					break
				}
			}
			if len(entries) >= limit {
				break
			}
		}
	}
	flags := byte(0)
	if enabled {
		flags |= trFlagEnabled
	}
	if recording {
		flags |= trFlagRecords
	}
	for _, p := range buildTranscriptPackets(req.Channel, flags, entries, true) {
		s.sendTranscriptPacket(p, addr)
	}
}

func (s *Server) sendTranscriptPacket(p []byte, addr *net.UDPAddr) {
	if s.testFloorSink != nil {
		s.testFloorSink(addr, p)
		return
	}
	s.sendPacket(p, addr)
}

// pushTranscriptToPhones sends one entry to the phones watching that channel:
// of the recording's agency, and on an LMR bridge's channel of every other
// agency that may see it now (lmr_history.go).
func (s *Server) pushTranscriptToPhones(info RecordingInfo, state byte, text string) {
	now := time.Now()
	var addrs []*net.UDPAddr
	var others []trSub // other agencies' phones on a bridge channel
	bridgeCh := lmrSharedRecording(&info)
	trSubsMu.Lock()
	for k, sub := range trSubs {
		if now.After(sub.until) {
			delete(trSubs, k)
			continue
		}
		if bridgeCh && sub.agency != info.Agency && sub.channel == int32(info.Channel) {
			others = append(others, sub)
			continue
		}
		if sub.agency == info.Agency && sub.channel == int32(info.Channel) {
			if info.Group != "" {
				_, name := splitUserKey(k)
				if !s.adhocRecordingVisible(&info, sub.agency, name, "") {
					continue // a private group's recording: members only
				}
			}
			addrs = append(addrs, sub.addr)
		}
	}
	trSubsMu.Unlock()
	if len(others) > 0 {
		// Checked now, not when the phone subscribed: an agency taken off
		// the bridge stops getting its traffic at once.
		s.mu.RLock()
		views := map[string]lmrHistory{}
		for _, sub := range others {
			h, ok := views[sub.agency]
			if !ok {
				h = s.lmrHistoryLocked(sub.agency, info.Channel)
				views[sub.agency] = h
			}
			if h.allows(&info) {
				addrs = append(addrs, sub.addr)
			}
		}
		s.mu.RUnlock()
	}
	if len(addrs) == 0 {
		return
	}
	e := phoneTranscript{ID: info.ID, User: info.User, Text: text, Start: info.Start, DurationMs: info.DurationMs, State: state}
	flags := byte(trFlagLive | trFlagRecords)
	if state != trStatePlain {
		flags |= trFlagEnabled
	}
	pkts := buildTranscriptPackets(int32(info.Channel), flags, []phoneTranscript{e}, false)
	for _, a := range addrs {
		for _, p := range pkts {
			s.sendTranscriptPacket(p, a)
		}
	}
}

// --- recording audio for the phones ---------------------------------------------

type RecordingAudioRequest struct {
	ID           string
	First, Count int
}

func ParseRecordingAudioRequest(data []byte) (*RecordingAudioRequest, error) {
	r := bytes.NewReader(data)
	id, err := getStr(r)
	if err != nil {
		return nil, err
	}
	var first, count uint16
	if binary.Read(r, binary.BigEndian, &first) != nil || binary.Read(r, binary.BigEndian, &count) != nil {
		return nil, errors.New("recording audio request too short")
	}
	return &RecordingAudioRequest{ID: id, First: int(first), Count: int(count)}, nil
}

func recordingAudioChunk(id string, seq, total int, data []byte) []byte {
	var b bytes.Buffer
	b.WriteByte(PacketTypeRecordingAudioChunk)
	putStr(&b, id)
	binary.Write(&b, binary.BigEndian, uint16(seq))
	binary.Write(&b, binary.BigEndian, uint16(total))
	b.Write(data)
	return b.Bytes()
}

// handleRecordingAudioRequest sends (part of) a recording to a phone of the
// recording's agency, or of an agency that sees it through an LMR bridge
// (lmr_history.go).
func (s *Server) handleRecordingAudioRequest(req *RecordingAudioRequest, addr *net.UDPAddr) {
	if !s.isAuthenticated(addr) {
		return
	}
	s.mu.RLock()
	c, _ := s.findClientByAddr(addr)
	agency := ""
	account := s.authAccounts[addr.String()]
	var caller Client
	if c != nil {
		agency = c.AgencyID
		caller = *c
	}
	s.mu.RUnlock()
	if c == nil || s.recorder == nil {
		return
	}
	fetchKey := addr.String()
	if account == "" {
		account = userKey(c.AgencyID, c.Username)
	}
	// A request rate per session; a request while a stream runs waits for it
	// (only the newest one waits).
	if !s.recFetch.request(fetchKey, req, time.Now()) {
		return
	}
	info := s.recorder.Find(req.ID)
	s.mu.RLock()
	created := s.agencyCreatedMsLocked(agency)
	var bridge lmrHistory
	if info != nil && info.Agency != agency && lmrSharedRecording(info) {
		bridge = s.lmrHistoryLocked(agency, info.Channel)
	}
	s.mu.RUnlock()
	var data []byte
	if info != nil && ((info.Agency == agency && info.Start >= created &&
		s.adhocRecordingVisible(info, agency, caller.Username, caller.Account)) || bridge.allows(info)) {
		data, _ = os.ReadFile(filepath.Join(s.recorder.dir, filepath.Clean(info.File)))
	}
	total := (len(data) + trAudioChunk - 1) / trAudioChunk
	if len(data) == 0 || total > 0xFFFF {
		s.sendTranscriptPacket(recordingAudioChunk(req.ID, 0, 0, nil), addr)
		return
	}
	first, count := req.First, req.Count
	if count <= 0 || first+count > total {
		count = total - first
	}
	if first < 0 || first >= total {
		return
	}
	// One stream per session at a time, within the account's byte budget
	// (recording_limits.go).
	nbytes := count * trAudioChunk
	if first+count == total {
		nbytes = len(data) - first*trAudioChunk
	}
	if ok, over := s.recFetch.start(fetchKey, account, nbytes, req, time.Now()); !ok {
		if over && s.bridgeTextNote.noteEvery("recbudget#"+fetchKey, time.Now(), time.Minute) {
			s.logEvery("recbudget#"+account, "Recording %q for %q [%s] at %s not sent: the phone's or its account's download budget is spent",
				req.ID, caller.Username, agency, addr)
			s.sendPacket(SerializeTextPacket(&TextMessagePacket{Sender: "Server", Recipient: caller.Username,
				Content:   "Recordings: this phone has downloaded a lot of audio in a short time. Try again in a minute.",
				Timestamp: time.Now().UnixMilli()}), addr)
		}
		return
	}
	go func() {
		defer func() {
			if next := s.recFetch.finish(fetchKey); next != nil {
				s.handleRecordingAudioRequest(next, addr)
			}
		}()
		for seq := first; seq < first+count; seq++ {
			end := (seq + 1) * trAudioChunk
			if end > len(data) {
				end = len(data)
			}
			s.sendTranscriptPacket(recordingAudioChunk(req.ID, seq, total, data[seq*trAudioChunk:end]), addr)
			if s.testFloorSink == nil && seq%8 == 7 {
				time.Sleep(2 * time.Millisecond) // don't burst a long recording into a phone's socket
			}
		}
	}()
}
