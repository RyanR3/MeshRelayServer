// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Dispatch console direct talk: the dispatcher's voice to ONE unit, not its
// channel ("Talk to unit" on the console).
//
// It reaches the unit as the packet phones already use to talk to one person
// over the server (0x07, server.go handleDirectAudioPacket), so released apps
// play it with no update. The 0x07 payload is the apps' DirectAudioPacket:
//   [0xDA][u16 len|sender][u16 len|recipient][i32 len][u8 1 = Opus][Opus]
// The sender is "Dispatch (<operator>)", the name the unit already sees on a
// dispatch text (dispatch_ops.go). It is sent in the clear: a unit whose
// selected channel is encrypted drops it, as it drops any clear direct audio.
//
// Reply: a unit answers that sender by 0x07 addressed to "Dispatch
// (<operator>)" (the Android app's "is calling you" banner opens a direct
// talk screen for it). The server routes that to the console of that name
// whose agency the unit is in; it is never relayed to a phone of the same
// name while that console is online.
//
// Rules (the same as phone-to-phone direct audio, plus the console's own):
//   - targets are phone / ATAK plugin sessions only (client kind android,
//     ios or atak-plugin), never a radio gateway, Pi bridge, Zello, SIP or a
//     TAK-only contact; never a disabled account or a guest whose inviter is
//     disabled or gone;
//   - a console reaches units of its own agency only (a super admin console:
//     any agency), as for a dispatch text;
//   - one target at a time; no floor control (phone-to-phone direct audio
//     has none); the 60 s transmit limit the console has toward a radio;
//   - not recorded, transcribed or sent to other consoles: phone-to-phone
//     direct audio is none of those either.
//
// WebSocket, browser -> server:
//   {"type":"direct","agency":A,"user":U}   talk to that unit from now on
//   {"type":"direct","user":""}             back to the channel
// server -> browser:
//   {"type":"direct","ok":true|false,"agency","user","why"}  answer to the above
//   {"type":"direct_end","agency","user","why"}               target lost (offline, refused)
//   {"type":"direct_unplayable","agency","user","why"}        a reply that cannot be played
//   0xA1 [0xA1][u16 len|sender][u16 len|agency][Opus]         a unit's direct reply

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"log"
	"net"
	"strings"
	"time"
)

const (
	dispatchFrameDirectOut byte = 0xA1 // server -> browser: a unit's direct reply

	// The apps' DirectAudioPacket (DirectAudioPacket.java) inside 0x07.
	directAudioMarker byte = 0xDA
	directAudioOpus   byte = 0x01
	// First byte of a payload the apps encrypted with a channel key
	// (EncryptionManager VERSION_V2).
	directEncryptedV2 byte = 0x02

	// directMaxFramesPerSec: a console sends one 20 ms frame at a time (50
	// a second); more than this is not a microphone and is dropped.
	directMaxFramesPerSec = 100
)

// directTarget is the one unit a console talks to directly.
type directTarget struct {
	agency, user string
}

// consoleDirectName is who a console's direct talk comes from, as a unit
// sees it: the name a dispatch text from that console carries.
func consoleDirectName(operator string) string {
	return "Dispatch (" + operator + ")"
}

// directUnitRefusalLocked: why u may not be talked to directly from a
// console ("" when it may). Only a real phone or ATAK plugin session.
// Caller holds s.mu (read).
func (s *Server) directUnitRefusalLocked(u *Client) string {
	if u == nil || u.Addr == nil {
		return "offline"
	}
	if isConsoleAddr(u.Addr) {
		return "a dispatch console, not a unit"
	}
	if isWebGuestAddr(u.Addr) {
		return "a web guest, reached on its channel only"
	}
	if _, ok := s.authenticatedAddrs[u.Addr.String()]; !ok {
		return "not signed in"
	}
	// A radio is reached on its channel only, under its rules (the 60 s
	// limit, floor control, one talker per radio, recording).
	if s.ownLMRBridge(u) != nil || s.gatewayPaused(u) {
		return "a radio gateway, reached on its channel only"
	}
	switch kind, _ := parseClientName(s.authSessions[u.Addr.String()].client); kind {
	case "android", "ios", "atak-plugin":
	default:
		return "not a phone or ATAK plugin (a gateway, bridge or unknown client)"
	}
	if acct := s.accountFor(u); acct != nil {
		if s.userDisabledLocked(acct) {
			return "account disabled"
		}
		if acct.GuestExpiresAt != nil && time.Now().After(*acct.GuestExpiresAt) {
			return "guest access expired"
		}
	}
	return ""
}

// consoleDirectRefusalLocked: why console may not talk directly to u ("" when
// it may): the unit rules above and the agency rule of a dispatch text.
// Caller holds s.mu (read).
func (s *Server) consoleDirectRefusalLocked(console, u *Client) string {
	if console == nil {
		return "console offline"
	}
	if u != nil && console.AgencyID != "" && console.AgencyID != u.AgencyID {
		return "not a unit of your agency"
	}
	return s.directUnitRefusalLocked(u)
}

// consoleText sends one JSON message to the console with this key.
func (s *Server) consoleText(key string, msg map[string]interface{}) {
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	s.mu.RLock()
	dc := s.dispatchConns[key]
	s.mu.RUnlock()
	if dc == nil {
		return
	}
	select {
	case dc.Text <- data:
	default:
	}
}

// consoleSetDirect points a console's talk at one unit (user "" = back to
// its channel). A transmission in progress ends first. Answers the browser.
func (s *Server) consoleSetDirect(key string, tx *dispatchTX, agency, user string) {
	s.dispatchPTT(key, tx, false) // a change of target ends the transmission
	if user == "" {
		tx.mu.Lock()
		was := tx.direct
		tx.direct = nil
		tx.mu.Unlock()
		if was != nil {
			log.Printf("Dispatch %s: direct talk to %q [%s] ended, back to channel", logConsoleKey(key), was.user, was.agency)
		}
		s.consoleText(key, map[string]interface{}{"type": "direct", "ok": true, "agency": "", "user": ""})
		return
	}
	s.mu.RLock()
	c := s.clients[key]
	why := s.consoleDirectRefusalLocked(c, s.clients[userKey(agency, user)])
	s.mu.RUnlock()
	if c == nil {
		return
	}
	tx.mu.Lock()
	if why == "" {
		tx.direct = &directTarget{agency: agency, user: user}
	} else {
		tx.direct = nil
	}
	tx.mu.Unlock()
	if why == "" {
		tx.noteDirect(directTarget{agency: agency, user: user})
	}
	if why != "" {
		log.Printf("Dispatch %q [%s]: direct talk to %q [%s] refused: %s", c.Username, c.AgencyID, user, agency, why)
	} else {
		log.Printf("Dispatch %q [%s]: talking direct to %q [%s]", c.Username, c.AgencyID, user, agency)
	}
	s.consoleText(key, map[string]interface{}{"type": "direct", "ok": why == "", "agency": agency, "user": user, "why": why})
}

// logConsoleKey names a console in the log by its key.
func logConsoleKey(key string) string {
	if a := consoleAccountKey(key); a != key {
		return "console " + a + " (in another web app)"
	}
	return "console " + key
}

// directTargetOf returns the console's direct target (nil: its channel).
func (tx *dispatchTX) directTargetOf() *directTarget {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	return tx.direct
}

// endDirect drops a console's direct target that can no longer be reached
// and tells the browser, which goes back to its channel.
func (s *Server) endDirect(key string, tx *dispatchTX, t *directTarget, why string) {
	tx.mu.Lock()
	if tx.direct != t {
		tx.mu.Unlock()
		return // already changed
	}
	tx.direct = nil
	tx.keyed = false
	tx.mu.Unlock()
	log.Printf("Dispatch %s: direct talk to %q [%s] ended: %s", logConsoleKey(key), t.user, t.agency, why)
	s.consoleText(key, map[string]interface{}{"type": "direct_end", "agency": t.agency, "user": t.user, "why": why})
}

// directPTT keys or unkeys a console talking to one unit. No floor: direct
// audio between phones has none. The browser is answered with the packets
// a channel key gets (granted / denied), on the console's channel number.
func (s *Server) directPTT(key string, tx *dispatchTX, t *directTarget, down bool) {
	s.mu.RLock()
	c := s.clients[key]
	var why, username, agency string
	var channel int
	if c != nil {
		username, agency, channel = c.Username, c.AgencyID, c.Channel
		why = s.consoleDirectRefusalLocked(c, s.clients[userKey(t.agency, t.user)])
	}
	s.mu.RUnlock()
	if c == nil {
		return
	}
	tx.mu.Lock()
	wasKeyed := tx.keyed
	tx.keyed = down && why == ""
	if tx.keyed && !wasKeyed {
		tx.frames = 0
		tx.keyedAt = time.Now()
	}
	frames, since := tx.frames, time.Since(tx.keyedAt)
	tx.mu.Unlock()
	if !down {
		if wasKeyed {
			log.Printf("Dispatch %q [%s] unkeyed direct to %q [%s]: %d frames in %.1fs", username, agency, t.user, t.agency, frames, since.Seconds())
		}
		return
	}
	if why != "" {
		deliverToDispatch(buildFloorDenied(channel, FloorDenyNoPermission, 0, t.user+": "+why), c.Addr)
		if why == "offline" {
			s.endDirect(key, tx, t, why)
		}
		return
	}
	tx.noteDirect(*t)
	deliverToDispatch(buildFloorGranted(channel, username, 0, 0), c.Addr)
}

// buildConsoleDirectAudio is the 0x07 packet a unit gets for one Opus frame
// from a console: the apps' DirectAudioPacket (0xDA, Opus flag) inside.
func buildConsoleDirectAudio(from, to string, opus []byte) []byte {
	var in bytes.Buffer
	in.WriteByte(directAudioMarker)
	binary.Write(&in, binary.BigEndian, int16(len(from)))
	in.WriteString(from)
	binary.Write(&in, binary.BigEndian, int16(len(to)))
	in.WriteString(to)
	binary.Write(&in, binary.BigEndian, int32(len(opus)))
	in.WriteByte(directAudioOpus)
	in.Write(opus)
	out, _ := CreateDirectAudioPacket(&DirectAudioPacket{Sender: from, Recipient: to, AudioData: in.Bytes()})
	return out
}

// directAudioIn relays one Opus frame from a console to its direct target
// only. Checked per frame: a unit that goes offline, is disabled or turns
// out not to be a phone gets nothing more.
func (s *Server) directAudioIn(key string, tx *dispatchTX, t *directTarget, opus []byte) {
	if len(opus) == 0 || len(opus) > 1500 {
		return
	}
	now := time.Now()
	tx.mu.Lock()
	if now.Sub(tx.directRateAt) >= time.Second {
		tx.directRateAt, tx.directRateN = now, 0
	}
	tx.directRateN++
	over := tx.directRateN > directMaxFramesPerSec
	tx.mu.Unlock()
	if over {
		return
	}

	s.mu.RLock()
	c := s.clients[key]
	if c == nil {
		s.mu.RUnlock()
		return
	}
	u := s.clients[userKey(t.agency, t.user)]
	why := s.consoleDirectRefusalLocked(c, u)
	from, consoleAddr, channel := consoleDirectName(c.Username), c.Addr, c.Channel
	username, agency := c.Username, c.AgencyID
	var to string
	var unitAddr *net.UDPAddr
	if why == "" {
		to, unitAddr = u.Username, u.Addr
	}
	s.mu.RUnlock()

	if why != "" {
		if u == nil {
			s.endDirect(key, tx, t, "offline")
			return
		}
		if s.lmrTxNote.note("console-direct#"+key, now) {
			log.Printf("Dispatch %q [%s]: direct talk to %q [%s] refused: %s", username, agency, t.user, t.agency, why)
			deliverToDispatch(buildFloorDenied(channel, FloorDenyNoPermission, 0, t.user+": "+why), consoleAddr)
		}
		return
	}
	// The console's 60 s limit toward a radio, here too (bridge_tx.go): a
	// stuck PTT cannot hold a unit's speaker open.
	ok, first := s.bridgeTx.allow("console-direct#"+key, now, true)
	if first {
		log.Printf("Dispatch %q [%s]: reached the %s transmit limit talking direct to %q — dropped until it unkeys",
			username, agency, bridgeMaxTx, t.user)
		s.addActivity("direct_tx_limit", username, "Transmit limit reached talking direct to "+t.user+" (dispatch console)", t.agency)
		deliverToDispatch(buildFloorPreempted(channel, "Transmit limit", 0), consoleAddr)
	}
	if !ok {
		return
	}
	tx.mu.Lock()
	if tx.keyed {
		tx.frames++
	}
	tx.mu.Unlock()
	s.sendPacket(buildConsoleDirectAudio(from, to, opus), unitAddr)
	if s.directLogNote.note(key+"#"+t.agency+":"+t.user, now) {
		log.Printf("Dispatch %q [%s] talking direct to %q [%s]", username, agency, to, t.agency)
	}
}

// consolesAddressedLocked: the consoles a unit's 0x07 to recipient is for —
// "Dispatch (<operator>)" of a console that may talk directly to that unit.
// Caller holds s.mu.
func (s *Server) consolesAddressedLocked(sender *Client, recipient string) []*DispatchConn {
	if sender == nil || !strings.HasPrefix(recipient, "Dispatch (") || !strings.HasSuffix(recipient, ")") {
		return nil
	}
	var out []*DispatchConn
	for key, dc := range s.dispatchConns {
		c := s.clients[key]
		if c == nil || consoleDirectName(c.Username) != recipient {
			continue
		}
		if s.consoleDirectRefusalLocked(c, sender) != "" {
			continue
		}
		// The operator's other console talked to this unit after this one
		// did: the reply is for that one only (console_slots.go).
		if o := s.dispatchConns[otherConsoleKey(key)]; o != nil {
			unit := directTarget{agency: sender.AgencyID, user: sender.Username}
			if o.tx.directAt(unit).After(dc.tx.directAt(unit)) {
				continue
			}
		}
		out = append(out, dc)
	}
	return out
}

// directOpusFrom takes the Opus frame out of a unit's 0x07 payload addressed
// to a console. why is set for a talk burst the console cannot play (to say
// so); both empty for anything else on that relay (receipts, positions,
// call signalling), which a console has no use for.
func directOpusFrom(payload []byte, sender, recipient string) (opus []byte, why string) {
	if len(payload) == 0 {
		return nil, ""
	}
	switch payload[0] {
	case directEncryptedV2:
		if len(payload) > 13 {
			return nil, "encrypted with the unit's channel key; a console cannot open it (talk to the unit on a channel without encryption)"
		}
		return nil, ""
	case directAudioMarker:
	default:
		return nil, ""
	}
	p, err := ParseDirectAudioPacket(payload[1:])
	if err != nil {
		return nil, ""
	}
	// The flag byte follows the audio length when present (the apps'
	// format); p.AudioData read without it starts with the flag then.
	hdr := 1 + 2 + len(p.Sender) + 2 + len(p.Recipient) + 4
	var flag byte
	audio := payload[hdr:]
	if len(audio) == len(p.AudioData)+1 {
		flag, audio = audio[0], audio[1:]
	} else if len(audio) != len(p.AudioData) {
		return nil, ""
	}
	if p.Sender != sender || p.Recipient != recipient {
		return nil, "" // not the relay's sender: never played as them
	}
	if flag != directAudioOpus {
		return nil, "uncompressed audio (the unit's audio compression is off); a console plays Opus only"
	}
	if len(audio) == 0 || len(audio) > 1500 {
		return nil, ""
	}
	return audio, ""
}

// dispatchDirectFrame builds the 0xA1 frame for one Opus frame of a reply.
func dispatchDirectFrame(sender, agency string, opus []byte) []byte {
	out := make([]byte, 0, 1+2+len(sender)+2+len(agency)+len(opus))
	out = append(out, dispatchFrameDirectOut)
	out = binary.BigEndian.AppendUint16(out, uint16(len(sender)))
	out = append(out, sender...)
	out = binary.BigEndian.AppendUint16(out, uint16(len(agency)))
	out = append(out, agency...)
	return append(out, opus...)
}

// deliverDirectToConsoles hands a unit's direct reply to the consoles it was
// addressed to. Not recorded, transcribed or shown to other consoles, as
// for direct audio between phones.
func (s *Server) deliverDirectToConsoles(consoles []*DispatchConn, user, agency, recipient string, payload []byte) {
	opus, why := directOpusFrom(payload, user, recipient)
	now := time.Now()
	if opus == nil {
		if why != "" && s.directLogNote.noteEvery("reply-unplayable#"+userKey(agency, user)+"#"+recipient, now, 5*time.Second) {
			log.Printf("Direct reply from %q [%s] to %q not playable: %s", user, agency, recipient, why)
			data, _ := json.Marshal(map[string]interface{}{"type": "direct_unplayable", "agency": agency, "user": user, "why": why})
			for _, dc := range consoles {
				select {
				case dc.Text <- data:
				default:
				}
			}
		}
		return
	}
	frame := dispatchDirectFrame(user, agency, opus)
	for _, dc := range consoles {
		select {
		case dc.Send <- frame:
		default:
		}
	}
	if s.directLogNote.note("reply#"+userKey(agency, user)+"#"+recipient, now) {
		log.Printf("Direct reply from %q [%s] to %q (%d console(s))", user, agency, recipient, len(consoles))
	}
}
