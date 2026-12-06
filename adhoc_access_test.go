// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"testing"
)

type netAddr = *net.UDPAddr

// adhocRig: a1u1 made a group inviting a1u2 (accepted); a1u3 of the same
// agency was not invited; a2 is a mutual-aid partner of a1.
func adhocRig(t *testing.T) (s *Server, sink *secSink, ch int, ph map[string]netAddr) {
	t.Helper()
	s, sink = xServer(t)
	p := map[string]netAddr{}
	u1 := xPhoneOn(t, s, sink, "a1", "a1u1", 1, true)
	u2 := xPhoneOn(t, s, sink, "a1", "a1u2", 1, true)
	u3 := xPhoneOn(t, s, sink, "a1", "a1u3", 1, true)
	p["a1u1"], p["a1u2"], p["a1u3"] = u1, u2, u3
	s.handleGroupCreateAdhoc(&GroupCreateAdhoc{Creator: "a1u1", GroupName: "Team", Members: []string{"a1u2"}}, u1)
	for k, a := range s.groupMgr.adhoc {
		if agencyFromKey(k) == "a1" {
			ch = a.channel
		}
	}
	if ch == 0 {
		t.Fatal("no group made")
	}
	s.handleGroupInviteResponse(&GroupInviteResponse{Channel: ch, User: "a1u2", Accept: true}, u2)
	join(s, u1, "a1u1", ch)
	join(s, u2, "a1u2", ch)
	sink.reset()
	return s, sink, ch, p
}

// R-B4 / B-07: a same-agency unit that was never invited cannot hear,
// monitor, talk or text into a private ad-hoc group, nor read its history.
func TestRB4AdhocGroupIsClosedToNonMembers(t *testing.T) {
	s, sink, ch, p := adhocRig(t)
	u1, u2, u3 := p["a1u1"], p["a1u2"], p["a1u3"]

	// Tuned to the group's channel.
	join(s, u3, "a1u3", ch)
	sink.reset()
	s.handleAudioPacket(rtpOpus("a1u1", 1), u1)
	if n := len(parseAudio(sink.take(u3))); n != 0 {
		t.Fatalf("a non-member tuned to the group heard %d frames", n)
	}
	if n := len(parseAudio(sink.take(u2))); n != 1 {
		t.Fatalf("the member heard %d of 1 frames", n)
	}
	// Its own audio and text do not reach the members.
	s.handleAudioPacket(rtpOpus("a1u3", 2), u3)
	s.handleTextPacket(&TextMessagePacket{Sender: "a1u3", Content: "hi"}, u3)
	for _, pk := range sink.take(u2) {
		if len(pk) > 0 && (pk[0] == PacketTypeText || len(parseAudio([][]byte{pk})) > 0) {
			t.Fatalf("a non-member's packet 0x%02X reached a member", pk[0])
		}
	}
	// Always-listening from another channel.
	join(s, u3, "a1u3", 1)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{ch}}, u3)
	sink.reset()
	s.handleAudioPacket(rtpOpus("a1u1", 3), u1)
	if n := len(parseAudio(sink.take(u3))); n != 0 {
		t.Fatalf("a non-member always-listening to the group heard %d frames", n)
	}
	// History: the group's recordings are for its members.
	gid := s.groupMgr.groupIDAt(channelKey("a1", ch))
	rec := &RecordingInfo{Agency: "a1", Channel: ch, Group: gid}
	if s.adhocRecordingVisible(rec, "a1", "a1u3", s.clients[userKey("a1", "a1u3")].Account) {
		t.Fatal("a non-member may read the group's recordings")
	}
	if !s.adhocRecordingVisible(rec, "a1", "a1u2", s.clients[userKey("a1", "a1u2")].Account) {
		t.Fatal("a member may not read the group's recordings")
	}
}

// R-B4: a partner unit JOINed under the creator's callsign is not the
// creator, and a case variant of an invited callsign is not invited.
func TestRB4AdhocCreatorNameAndCaseVariant(t *testing.T) {
	s, sink, ch, p := adhocRig(t)
	u2 := p["a1u2"]
	// a2's own "a1u1" (not an account name there).
	addUser(s, "a2", "a2u9", "a2u9-password-123")
	x := udp(7501)
	mustLogin(t, s, sink, x, "a2u9", "a2", "a2u9-password-123")
	join(s, x, "a1u1", ch)
	sink.reset()
	s.handleGroupInviteResponse(&GroupInviteResponse{Channel: ch, User: "a1u1", Accept: true}, x)
	if len(sink.take(x)) != 0 {
		t.Fatal("the partner's accept under the creator's name was answered")
	}
	s.handleAudioPacket(rtpOpus("a1u1", 9), x)
	if n := len(parseAudio(sink.take(u2))); n != 0 {
		t.Fatalf("a partner unit posing as the creator was heard by a member (%d frames)", n)
	}

	// Invited as "Engine5"; "ENGINE5" (another phone) is not invited.
	e := xPhoneOn(t, s, sink, "a1", "a1u5", 1, true)
	join(s, e, "Engine5", 1)
	s.groupMgr.mu.Lock()
	for _, a := range s.groupMgr.adhoc {
		a.invited[userKey("a1", "Engine5")] = ""
	}
	s.groupMgr.mu.Unlock()
	if !s.groupMgr.wasInvited(channelKey("a1", ch), "a1", "Engine5", "") {
		t.Fatal("fixture: Engine5 not invited")
	}
	if s.groupMgr.wasInvited(channelKey("a1", ch), "a1", "ENGINE5", "") {
		t.Fatal("a case variant of an invited callsign counts as invited")
	}
}
