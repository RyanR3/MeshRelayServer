// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Radio duty rules, on top of the 60-second limit per transmission
// (bridge_tx.go). That limit is counted per login account, so a 2-second
// pause gave the same account a fresh 60 seconds, and two accounts taking
// turns kept a radio keyed without a break for as long as they liked.
//
//   - Continuous keying per radio, whoever talks: when frames for one radio
//     have followed each other with no gap of more than a second (the
//     gateways' own unkey hold is 0.9 s, so the radio never unkeyed) for
//     radio_max_continuous_s (default 120), every talker is held off for 2
//     seconds so the radio unkeys. Units answering each other leave the
//     radio unkeyed between overs and are not affected.
//   - Airtime per phone and radio: each phone (sign-in session; a console
//     or a lost sign-in by its address) has radio_airtime_per_phone_s
//     seconds (default 180) of keying on one radio, refilled at one second
//     for every two that pass, so one phone pausing 2 seconds between full
//     overs does not get a fresh minute for ever. Once spent, the phone may
//     key that radio again when 10 seconds have refilled (about 20 seconds
//     of rest). It is counted per phone, not per login, so colleagues on a
//     shared crew login never spend each other's airtime. Ordinary traffic,
//     even a heavy talker's (overs of up to a minute with short pauses for
//     several minutes), never comes near.
//
// Both refusals use the existing FLOOR_PREEMPTED "Transmit limit" packet
// (shown by every published app) at the frame that is cut, once per
// lockout, a text from "Server" saying why, and a log line and activity
// entry. Emergency audio forwarded to an emergency LMR bridge has its own
// segmenting (bridge_tx.go) and is not counted here.

import (
	"fmt"
	"log"
	"strconv"
	"sync"
	"time"
)

const (
	defaultRadioAirtime       = 180 // seconds per phone and radio
	radioAirtimeRefill        = 1.0 / 2
	radioAirtimeResume        = 10  // seconds of airtime needed to key again once spent
	defaultRadioMaxContinuous = 120 // seconds
)

type radioAirtime struct {
	tokens  float64 // seconds
	last    time.Time
	lastTx  time.Time // last frame that passed
	resting bool
	told    bool
}

type radioDuty struct {
	mu sync.Mutex
	m  map[string]*radioAirtime
}

// take: may a frame of the phone (key) on its radio pass now? burst: the
// airtime in seconds. firstDrop: the frame that starts a rest.
func (d *radioDuty) take(key string, now time.Time, burst float64) (ok, firstDrop bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.m == nil {
		d.m = map[string]*radioAirtime{}
	}
	a := d.m[key]
	if a == nil {
		if len(d.m) > 4096 {
			for k, v := range d.m {
				if now.Sub(v.last).Seconds()*radioAirtimeRefill > burst {
					delete(d.m, k)
				}
			}
		}
		a = &radioAirtime{tokens: burst, last: now}
		d.m[key] = a
	}
	if el := now.Sub(a.last).Seconds(); el > 0 {
		a.tokens = min(burst, a.tokens+el*radioAirtimeRefill)
	}
	a.last = now
	if a.resting {
		if a.tokens < radioAirtimeResume {
			return false, false
		}
		a.resting, a.told = false, false
		a.lastTx = time.Time{}
	}
	// The time since the previous frame of the same over is airtime.
	if !a.lastTx.IsZero() {
		if gap := now.Sub(a.lastTx); gap > 0 && gap <= bridgeTxNewAfter {
			a.tokens -= gap.Seconds()
		}
	}
	if a.tokens <= 0 {
		a.resting = true
		first := !a.told
		a.told = true
		return false, first
	}
	a.lastTx = now
	return true, false
}

func (s *Server) radioAirtimeSeconds() float64 {
	if n := s.config.RadioAirtimePerPhoneS; n > 0 {
		return float64(n)
	}
	return defaultRadioAirtime
}

func (s *Server) radioMaxContinuous() time.Duration {
	if n := s.config.RadioMaxContinuousS; n > 0 {
		return time.Duration(n) * time.Second
	}
	return defaultRadioMaxContinuous * time.Second
}

// radioDutyAllowed applies the rules above to a frame of client (login
// account acct, for the log) that keys radio. Called after the per-
// transmission limit passed it.
func (s *Server) radioDutyAllowed(client *Client, acct, radio, kind string, now time.Time) bool {
	ok, first := s.bridgeTx.allowFor("radiocont#"+radio, now, s.radioMaxContinuous(), false)
	why := "continuous"
	if ok {
		ok, first = s.radioAir.take(radio+"#"+s.radioPhoneKey(client), now, s.radioAirtimeSeconds())
		why = "airtime"
	}
	if first {
		fkey := channelKey(client.AgencyID, client.Channel)
		if why == "airtime" {
			log.Printf("%s bridge ch %d [%s]: %q (account %q) used this phone's airtime on this radio (%.0f s, refilled 1 s every 2 s) — held off until %d s have refilled",
				kind, client.Channel, client.AgencyID, client.Username, acct, s.radioAirtimeSeconds(), radioAirtimeResume)
			s.addActivity("bridge_tx_limit", client.Username,
				"Radio airtime used up on "+kind+" bridge channel "+itoa(client.Channel)+": held off about 20 s", client.AgencyID)
		} else {
			log.Printf("%s bridge ch %d [%s]: radio %s keyed without a break for %v — every talker held off %v so it unkeys (cut %q)",
				kind, client.Channel, client.AgencyID, radio, s.radioMaxContinuous(), bridgeTxGap, client.Username)
			s.addActivity("bridge_tx_limit", client.Username,
				"Radio keyed without a break for "+s.radioMaxContinuous().String()+" on "+kind+" bridge channel "+itoa(client.Channel)+": short pause enforced", client.AgencyID)
		}
		if s.floor != nil {
			s.floor.Release(fkey, client.Channel, client.Username)
		}
		s.sendFloorToUserIn(fkey, client.Username, buildFloorPreempted(client.Channel, "Transmit limit", 0))
		if why == "airtime" {
			s.tellRadioCut(client, fmt.Sprintf("Your transmission on channel %d was cut: this phone has used its airtime on "+
				"the radio (%.0f seconds). You can key it again in about %d seconds.", client.Channel, s.radioAirtimeSeconds(),
				int(radioAirtimeResume/radioAirtimeRefill)))
		} else {
			s.tellRadioCut(client, fmt.Sprintf("Your transmission on channel %d was cut: the radio had been keyed without a "+
				"break for %d seconds and must unkey. Key again in a few seconds.", client.Channel, int(s.radioMaxContinuous().Seconds())))
		}
	}
	return ok
}

// tellRadioCut sends the phone of client a text from "Server" (shown by
// every published app) saying why its transmission onto a radio was cut,
// next to the FLOOR_PREEMPTED "Transmit limit" packet that only some apps
// show with a reason. Called once per cut.
func (s *Server) tellRadioCut(client *Client, why string) {
	if client.Addr == nil {
		return
	}
	s.sendPacket(SerializeTextPacket(&TextMessagePacket{Sender: "Server", Recipient: client.Username,
		Content: why, Timestamp: time.Now().UnixMilli()}), client.Addr)
}

// radioPhoneKey: the phone client sends from (its sign-in session, which
// survives an address change), or its address, or its callsign.
func (s *Server) radioPhoneKey(client *Client) string {
	if client.Addr == nil {
		return "unit:" + userKey(client.AgencyID, client.Username)
	}
	s.mu.RLock()
	sid := s.authSessions[client.Addr.String()].sid
	s.mu.RUnlock()
	if sid != 0 {
		return "sid:" + strconv.FormatUint(sid, 10)
	}
	return "addr:" + client.Addr.String()
}

func init() {
	configEditable["radio_airtime_per_phone_s"] = setNonNegInt(func(c *Config) *int { return &c.RadioAirtimePerPhoneS }, 3600)
	configEditable["radio_max_continuous_s"] = setNonNegInt(func(c *Config) *int { return &c.RadioMaxContinuousS }, 3600)
}
