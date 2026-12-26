// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Always-listen index: which clients monitor which channel.
//
// relayAudioData used to find always-listen phones by walking every client
// for every frame, once for the sender's agency and again for each partner
// agency: with a channel shared with every agency that is agencies x clients
// per frame. monIndex maps a channel number to the keys (in s.clients) of the
// clients whose MonitoredChannels names it.
//
// One place changes MonitoredChannels: setMonitoredLocked. Entries are
// checked when read (the client must still be in s.clients under that key and
// still list the channel), so a client removed or replaced anywhere else
// simply stops matching; nothing else needs to know the index exists.
//
// A server built without NewServer (most tests) has no index and keeps the
// old scan, which gives the same recipients.

// setMonitoredLocked replaces a client's always-listen list. key is its key
// in s.clients. Caller holds s.mu for writing.
func (s *Server) setMonitoredLocked(key string, c *Client, chans []int) {
	if s.counts.n.Load() > 0 { // listener counts (channel_counts.go)
		s.countsMark(c.MonitoredChannels...)
		s.countsMark(chans...)
		s.countsTouch(key)
	}
	if s.monIndex != nil {
		for _, ch := range c.MonitoredChannels {
			if set := s.monIndex[ch]; set != nil {
				delete(set, key)
				if len(set) == 0 {
					delete(s.monIndex, ch)
				}
			}
		}
		for _, ch := range chans {
			set := s.monIndex[ch]
			if set == nil {
				set = map[string]struct{}{}
				s.monIndex[ch] = set
			}
			set[key] = struct{}{}
		}
	}
	c.MonitoredChannels = chans
	s.emergencyMembersChanged()
}

// monitorsOfLocked calls fn for every client monitoring ch, as the old scan
// over s.clients did (that scan's own filters are the caller's). Caller holds
// s.mu (read is enough).
func (s *Server) monitorsOfLocked(ch int, fn func(c *Client)) {
	if s.monIndex == nil {
		for _, c := range s.clients {
			if containsInt(c.MonitoredChannels, ch) {
				fn(c)
			}
		}
		return
	}
	for key := range s.monIndex[ch] {
		if c := s.clients[key]; c != nil && containsInt(c.MonitoredChannels, ch) {
			fn(c)
		}
	}
}

// dropClientLocked removes a client record from s.clients, clearing its
// always-listen index entries first. Every removal goes through here so the
// index never keeps a departed client. Caller holds s.mu for writing.
func (s *Server) dropClientLocked(key string) {
	if c := s.clients[key]; c != nil {
		s.setMonitoredLocked(key, c, nil)
		s.countsClientGoneLocked(key, c)
	}
	if c := s.clients[key]; c != nil {
		s.bodycamGoneLocked(c) // its body cam flag goes with it, now
		s.seen.Delete(c)
		s.forgetSSRC(key, c.Username)
		s.unindexClientLocked(key, c) // agency_index.go
	}
	delete(s.clients, key)
	s.emergencyMembersChanged()
}

// monitorableChannel: a number some channel kind can sit on (talkgroups,
// the shared block and its extension, EMERGENCY, LMR, Zello, shared
// channels). Nothing can ever carry audio on any other number, so dropping
// those from an always-listen list changes no delivery.
func monitorableChannel(ch int) bool {
	return isTalkgroupChannel(ch) || isSharedChannel(ch) || ch == EmergencyChannel ||
		isLMRChannel(ch) || isZelloChannel(ch) || isDirChannel(ch)
}

// handleMonitorChannelsLocked is the body of handleMonitorChannels: set the
// list, and give the client's agency the record of each shared channel in it
// that reaches the agency (dir_channels.go), so always-listen hears it.
func (s *Server) handleMonitorChannelsLocked(key string, c *Client, chans []int) {
	// A radio gateway never always-listens to a shared channel: what it
	// hears goes out over its radio, and a shared channel reaches its radio
	// only through a link, under the link's transmit switch and the radio's
	// one-talker rule (lmr_shared_link.go). The gateway apps never send one.
	gateway := s.isGatewayLogin(c)
	kept := chans[:0:0]
	for _, ch := range chans {
		if gateway && isDirChannel(ch) {
			continue
		}
		if monitorableChannel(ch) && !containsInt(kept, ch) {
			kept = append(kept, ch)
		}
	}
	chans = kept
	s.setMonitoredLocked(key, c, chans)
	for _, ch := range chans {
		if isDirChannel(ch) {
			s.ensureDirRecordLocked(c.AgencyID, ch)
		}
	}
	s.logEvery("mon#"+key, "Client %q [%s] monitoring channels %v", c.Username, c.AgencyID, chans)
}
