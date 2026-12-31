// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Where a console's voice goes. It never goes wider or elsewhere than the
// person chose:
//
//   - a super admin's console is on no channel until it picks one of an
//     agency (or a shared channel), and a channel of an agency the server
//     does not have is refused, not taken as "every agency";
//   - {"type":"ptt","down":true} may say what the person sees as the target;
//     when the console is on something else by now, the press is refused.

import (
	"encoding/json"
	"log"
)

const (
	// consoleNoChannel: a console that is tuned to nothing. No channel has
	// this number, so it hears only what it monitors, and EMERGENCY.
	consoleNoChannel     = -1
	consoleNoChannelText = "Choose a channel first"

	// consoleMonitorMax: monitored channels per console.
	consoleMonitorMax = 64

	// What a press for another target than the console's is told.
	consoleTargetText = "Not sent: the channel or unit you talk to has changed. Check it and press again"
)

// consoleTalkAgency: the agency a console talks in ("" = a super admin's on
// a shared channel or on none).
func consoleTalkAgency(c *Client) string {
	if c.AgencyID != "" {
		return c.AgencyID
	}
	return c.DispatchTxAgency
}

// consoleSetChannel tunes a console and answers it. Refused, it is on no
// channel: staying on the last one would send the next words there while the
// person sees the new one. A transmission has ended before (the caller).
func (s *Server) consoleSetChannel(key string, session *WebSession, agency string, channel int, allCall bool) {
	why := ""
	s.mu.Lock()
	c := s.clients[key]
	if c == nil {
		s.mu.Unlock()
		return
	}
	_, known := s.agencies[agency]
	switch {
	case channel < 0:
		why = "no such channel"
	case c.AgencyID != "":
		if agency != "" && agency != c.AgencyID {
			why = "not a channel of your agency"
		}
	case !known && (agency != "" || allCall || !isDirChannel(channel)):
		why = "no such agency"
	}
	if why == "" {
		c.Channel, c.DispatchAllCall = channel, allCall
		if c.AgencyID == "" {
			c.DispatchTxAgency = agency // "" on a shared channel only
		}
	} else {
		c.Channel, c.DispatchAllCall, c.DispatchTxAgency = consoleNoChannel, false, ""
	}
	if c.AgencyID != "" {
		agency = c.AgencyID
	}
	s.emergencyMembersChanged()
	s.countsMarkAll() // the console flag (channel_counts.go)
	s.mu.Unlock()

	if why == "" {
		log.Printf("Dispatch %q switched to channel %d [%q]", session.Username, channel, agency)
	} else {
		log.Printf("Dispatch %q: channel %d [%q] refused: %s", session.Username, channel, clipUTF8(agency, 64), why)
	}
	s.consoleText(key, map[string]interface{}{"type": "channel", "ok": why == "", "agency": agency,
		"channel": channel, "allcall": allCall, "why": why})
}

// consoleTargetOK checks a press that names its target against the
// console's own; msg is the "ptt" message. A press without "target" (older
// consoles) passes. Refused, a transmission in progress ends too, and the
// console is told with a denial, as for any refused press.
func (s *Server) consoleTargetOK(key string, tx *dispatchTX, msg []byte) bool {
	var want struct {
		Target  *string        `json:"target"`
		Agency  string         `json:"agency"`
		Channel *int           `json:"channel"`
		AllCall bool           `json:"allcall"`
		Unit    *messageTarget `json:"unit"`
	}
	err := json.Unmarshal(msg, &want)
	if err == nil && want.Target == nil {
		return true
	}
	s.mu.RLock()
	c := s.clients[key]
	var on Client
	if c != nil {
		on = *c
	}
	s.mu.RUnlock()
	if c == nil {
		return false
	}
	direct := tx.directTargetOf()
	ok := false
	if err == nil {
		switch *want.Target {
		case "channel":
			ok = direct == nil && want.AllCall == on.DispatchAllCall && want.Agency == consoleTalkAgency(&on) &&
				(on.DispatchAllCall || want.Channel != nil && *want.Channel == on.Channel)
		case "direct":
			ok = direct != nil && want.Unit != nil && want.Unit.Agency == direct.agency && want.Unit.User == direct.user
		}
	}
	if ok {
		return true
	}
	s.dispatchPTT(key, tx, false)
	log.Printf("Dispatch %s: press refused, it was for another target than the console is on", logConsoleKey(key))
	deliverToDispatch(buildFloorDenied(on.Channel, FloorDenyNoPermission, 0, consoleTargetText), on.Addr)
	return false
}
