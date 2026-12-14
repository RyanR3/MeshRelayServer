// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Relayed heartbeats.
//
// Every heartbeat used to be copied to every other unit on the sender's
// channel (and its mutual-aid partners' same channel): N^2 packets per
// channel, the largest steady cost of the server (38% of its CPU at 10,000
// units) and what limited a big channel to about 500 normal-mode listeners.
//
// What the copies are used for (read from the client sources, 2026-12):
//   - ATAK plugin: its online list is the roster plus anyone heard by a
//     heartbeat in the last 75 s, so a partner's unit heard only that way
//     shows up. It needs them.
//   - Android app: only while it has no roster (ContactManager returns at
//     once in roster mode); iOS app: never (the roster is its only source).
//   - Gateway app, Pi bridge, meshpttd: never.
//   - Every client: any packet from the server counts as "server alive";
//     the echo of its own heartbeat already gives it that.
//
// So: a client on roster v2 (HeartbeatFlagRoster2) gets presence from the
// roster and is sent no copies (a relayed heartbeat carries only a callsign,
// nothing it lacks). Low-power clients never were. Every other client keeps
// today's behaviour. A radio gateway's heartbeats are not copied at all: it
// is not a unit and is not in the roster (rosterNamesLocked, roster2.go).
//
// A unit's heartbeats are copied at most once every heartbeatRelayGap (a
// phone sends one every 10 s): two sessions of one login sending
// heartbeats for one callsign as fast as they could made the server copy
// tens of thousands a second to everyone on the channel. Its own echo is
// sent for every heartbeat as before.

import (
	"log"
	"net"
	"sync/atomic"
	"time"
)

// heartbeatRelayGap: at most one relayed heartbeat per unit in this time.
const heartbeatRelayGap = time.Second

// heartbeatRelayTargetsLocked: who gets a copy of username's heartbeat on
// channel chNum of agencyID. Caller holds s.mu.
func (s *Server) heartbeatRelayTargetsLocked(channel *Channel, agencyID string, chNum int, username string) []*net.UDPAddr {
	var relayTo []*net.UDPAddr
	channel.mu.RLock()
	for _, otherClient := range channel.Clients {
		// Low-power clients take presence from the roster instead: relaying
		// every heartbeat to them kept their phone's cellular radio from ever
		// idling. Roster v2 clients take it from the roster too.
		if otherClient.Username != username && !otherClient.LowPower && !otherClient.Roster2 {
			relayTo = append(relayTo, otherClient.Addr)
		}
	}
	channel.mu.RUnlock()
	// Mutual aid partners — also relay heartbeat to partner agencies' same
	// channel. Presence crosses agencies only where they are linked on
	// purpose (presencePartnersLocked): never on a shared channel, and on an
	// LMR bridge only between agencies on its explicit list.
	for _, partnerAgency := range s.presencePartnersLocked(agencyID, chNum) {
		if partnerChannel := s.channels[channelKey(partnerAgency, chNum)]; partnerChannel != nil {
			partnerChannel.mu.RLock()
			for _, otherClient := range partnerChannel.Clients {
				if !otherClient.LowPower && !otherClient.Roster2 {
					relayTo = append(relayTo, otherClient.Addr)
				}
			}
			partnerChannel.mu.RUnlock()
		}
	}
	return relayTo
}

// hbRelayLog sums relayed heartbeats into one line a minute (it was one line
// per heartbeat).
type hbRelayLog struct {
	beats  atomic.Int64
	copies atomic.Int64
	last   atomic.Int64 // unix nanos of the last line
}

func (s *Server) noteHeartbeatRelay(copies int) {
	if copies == 0 {
		return
	}
	g := &s.hbRelays
	g.beats.Add(1)
	g.copies.Add(int64(copies))
	now := time.Now().UnixNano()
	last := g.last.Load()
	if last == 0 {
		g.last.CompareAndSwap(0, now)
		return
	}
	if now-last < int64(time.Minute) || !g.last.CompareAndSwap(last, now) {
		return
	}
	b, c := g.beats.Swap(0), g.copies.Swap(0)
	log.Printf("Relayed %d heartbeats as %d copies in the last %v", b, c, time.Duration(now-last).Round(time.Second))
}
