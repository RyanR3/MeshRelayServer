// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Channel number ranges, and the one place that says what a number is.
//
// The original blocks (server.go: talkgroups 0-49, shared 50-98, EMERGENCY 99,
// LMR 100-149, Zello 150-199) are unchanged. Each server-allocated category
// also has an extension block of 5000 numbers, used only when its original
// block is full AND the operator has switched on extended_channels:
//
//	10000 - 14999  mutual-aid patches and ad-hoc groups (extension)
//	15000 - 19999  LMR bridges (extension)
//	20000 - 24999  Zello bridges (extension)
//
// Shared ("directory") channels have a block of their own, 25000-29999
// (dir_channels.go). It is always used, switch or not: only phones that
// declare the catalog capability ever learn a number in it.
//
// 200-9999 and 30000 and up are unassigned.
//
// Every extension number stays below 32768 on purpose: the phone app's local
// mesh packets (phone to phone, not through this server) carry the channel as
// a signed 16-bit value. The server's own packets use 32 bits.
//
// The switch exists because released phone apps, both ATAK plugins and the
// gateway app recognise a radio channel by "100-149" (and the other original
// ranges); a server must not hand out a higher number until its operator
// knows the clients are updated. A number already stored in a file is always
// accepted, whatever the switch says, so turning it off never orphans a
// bridge, link or mapping.

import "fmt"

const (
	SharedExtChannelMin = 10000
	SharedExtChannelMax = 14999
	LMRExtChannelMin    = 15000
	LMRExtChannelMax    = 19999
	ZelloExtChannelMin  = 20000
	ZelloExtChannelMax  = 24999
	DirChannelMin       = 25000
	DirChannelMax       = 29999
)

// channelBlock is one server-allocated category: its original block and its
// extension block.
type channelBlock struct {
	min, max       int
	extMin, extMax int
}

var (
	sharedBlock = channelBlock{SharedChannelMin, SharedChannelMax, SharedExtChannelMin, SharedExtChannelMax}
	lmrBlock    = channelBlock{LMRChannelMin, LMRChannelMax, LMRExtChannelMin, LMRExtChannelMax}
	zelloBlock  = channelBlock{ZelloChannelMin, ZelloChannelMax, ZelloExtChannelMin, ZelloExtChannelMax}
)

func (b channelBlock) original(ch int) bool  { return ch >= b.min && ch <= b.max }
func (b channelBlock) extension(ch int) bool { return ch >= b.extMin && ch <= b.extMax }

// contains: either block. This is what a channel IS; whether a new number
// may be handed out from the extension is allowedLocked's question.
func (b channelBlock) contains(ch int) bool { return b.original(ch) || b.extension(ch) }

// isTalkgroupChannel: an agency's own talkgroup (0-49). The only channels an
// agency configures; nothing here widens that.
func isTalkgroupChannel(ch int) bool { return ch >= 0 && ch < MaxAgencyTalkgroups }

// isSharedChannel: mutual aid and ad-hoc groups, 50-98 or 10000-14999.
func isSharedChannel(ch int) bool { return sharedBlock.contains(ch) }

// isLMRChannel: LMR bridges, 100-149 or 15000-19999.
func isLMRChannel(ch int) bool { return lmrBlock.contains(ch) }

// isZelloChannel: Zello bridges, 150-199 or 20000-24999.
func isZelloChannel(ch int) bool { return zelloBlock.contains(ch) }

// isDirChannel: shared ("directory") channels, 25000-29999.
func isDirChannel(ch int) bool { return ch >= DirChannelMin && ch <= DirChannelMax }

// extendedChannels reports whether the operator allows extension numbers to
// be handed out (config extended_channels).
func (s *Server) extendedChannels() bool {
	return s != nil && s.config != nil && s.config.ExtendedChannels
}

// channelChoiceOK: may a NEW channel in this category be put on number ch
// (an allocator's pick, or an explicit choice in an API)? The original block
// always; the extension only with extended_channels on.
func (s *Server) channelChoiceOK(b channelBlock, ch int) bool {
	return b.original(ch) || (s.extendedChannels() && b.extension(ch))
}

// pickChannel returns the first number free() accepts: the original block
// first (descending from max when down is set, else ascending from min), then
// the extension block in the same direction if extended_channels is on.
// Returns ok=false when nothing is free.
func (s *Server) pickChannel(b channelBlock, down bool, free func(int) bool) (int, bool) {
	scan := func(lo, hi int) (int, bool) {
		if down {
			for ch := hi; ch >= lo; ch-- {
				if free(ch) {
					return ch, true
				}
			}
			return 0, false
		}
		for ch := lo; ch <= hi; ch++ {
			if free(ch) {
				return ch, true
			}
		}
		return 0, false
	}
	if ch, ok := scan(b.min, b.max); ok {
		return ch, true
	}
	if s.extendedChannels() {
		return scan(b.extMin, b.extMax)
	}
	return 0, false
}

// blockFullText names the full range(s) in an allocator's error: the
// original block alone with extended_channels off (the message is then the
// same as before the extension existed), both blocks with it on.
func (s *Server) blockFullText(b channelBlock) string {
	if s.extendedChannels() {
		return fmt.Sprintf("blocks %d-%d and %d-%d are full", b.min, b.max, b.extMin, b.extMax)
	}
	return fmt.Sprintf("block %d-%d is full", b.min, b.max)
}

// sharedFullError is the mutual-aid request paths' message when no shared
// channel is free: unchanged with extended_channels off.
func (s *Server) sharedFullError() string {
	if s.extendedChannels() {
		return "no free mutual-aid channel — the shared " + s.blockFullText(sharedBlock)
	}
	return "no free mutual-aid channel — the shared block is full"
}

// ensureSharedExtChannelLocked creates the channel record for a shared
// channel in the extension block. The original block's records exist for
// every agency already (ensureAgencyChannels makes 0-99); extension numbers
// get theirs when a link or group puts them in use. Caller holds s.mu.
func (s *Server) ensureSharedExtChannelLocked(agencyID string, ch int) {
	if agencyID == "" || !sharedBlock.extension(ch) {
		return
	}
	key := channelKey(agencyID, ch)
	if _, ok := s.channels[key]; ok {
		return
	}
	s.channels[key] = &Channel{ID: ch, Name: fmt.Sprintf("Channel %d", ch), Clients: make(map[string]*Client)}
}

// ensureLinkExtChannelsLocked creates the extension-block channel records of
// every active mutual-aid link the agency is part of (all agencies when ""),
// so a link stored on an extension number works after a restart, and for an
// agency added to it. Caller holds s.mu for writing.
func (s *Server) ensureLinkExtChannelsLocked(agencyID string) {
	for _, l := range s.mutualAidLinks {
		if !l.Active || !sharedBlock.extension(l.Channel) {
			continue
		}
		for _, a := range l.Agencies {
			if agencyID == "" || a == agencyID {
				s.ensureSharedExtChannelLocked(a, l.Channel)
			}
		}
	}
}
