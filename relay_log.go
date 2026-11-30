// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// One log line per talk burst.
//
// relayAudioData used to log every frame (50 a second per talker, plus one
// line per partner agency): with a channel shared by hundreds of agencies the
// log was most of the server's work. It now logs when a talker starts (after
// relayBurstGap of silence) with the recipient count of that first frame.

import (
	"log"
	"sync"
	"time"
)

const relayBurstGap = time.Second

type relayBurstLog struct {
	mu   sync.Mutex
	last map[string]time.Time
}

// noteRelayBurst logs the first frame of a burst.
func (s *Server) noteRelayBurst(client *Client, sender string, recipients, partners int) {
	now := time.Now()
	k := client.AgencyID + "\x00" + itoa(client.Channel) + "\x00" + sender
	g := &s.relayBursts
	g.mu.Lock()
	if g.last == nil || len(g.last) > 4096 {
		g.last = map[string]time.Time{}
	}
	prev, seen := g.last[k]
	g.last[k] = now
	g.mu.Unlock()
	if seen && now.Sub(prev) < relayBurstGap {
		return
	}
	if partners > 0 {
		log.Printf("Audio from %q [%s] on channel %d: %d recipient(s), %d partner agenc(ies)",
			sender, client.AgencyID, client.Channel, recipients, partners)
		return
	}
	log.Printf("Audio from %q [%s] on channel %d: %d recipient(s)", sender, client.AgencyID, client.Channel, recipients)
}
