// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"strings"
	"testing"
)

func gotGroupTraffic(pk [][]byte) bool {
	for _, p := range pk {
		if len(p) > 0 && (p[0] == PacketTypeText || len(parseAudio([][]byte{p})) > 0) {
			return true
		}
	}
	return false
}

func nextAdhocChannel(s *Server, agency string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pickAdhocChannel(agency)
}

// S-B5 (a), (b): a unit sitting on the group's number (since T-B6 a group
// is never given a number in use, so the fixture puts it there after the
// group was made), and an uninvited unit of the invited partner agency
// (tuned or always-listening), get nothing of the group and reach none of
// its members.
func TestSB5AdhocPreTunedAndPartnerSide(t *testing.T) {
	s, sink := xServer(t)
	u1 := xPhoneOn(t, s, sink, "a1", "a1u1", 1, true)
	u2 := xPhoneOn(t, s, sink, "a2", "a2u1", 1, true) // invited partner
	ch := nextAdhocChannel(s, "a1")
	pre := xPhoneOn(t, s, sink, "a1", "a1u3", 1, true)  // will sit on the number
	ppre := xPhoneOn(t, s, sink, "a2", "a2u2", 1, true) // partner, uninvited
	pmon := xPhoneOn(t, s, sink, "a2", "a2u3", 1, true) // partner, always-listen
	s.handleGroupCreateAdhoc(&GroupCreateAdhoc{Creator: "a1u1", GroupName: "Team", Members: []string{"a2u1"}}, u1)
	if s.groupMgr.adhocInfo(channelKey("a1", ch)) == nil {
		t.Fatalf("fixture: the group is not on channel %d", ch)
	}
	s.mu.Lock()
	s.ensureSharedExtChannelLocked("a2", ch)
	for _, k := range []string{userKey("a1", "a1u3"), userKey("a2", "a2u2")} {
		c := s.clients[k]
		if rec := s.channels[channelKey(c.AgencyID, ch)]; rec != nil {
			rec.mu.Lock()
			rec.Clients[k] = c
			rec.mu.Unlock()
		}
	}
	s.mu.Unlock()
	s.handleGroupInviteResponse(&GroupInviteResponse{Channel: ch, User: "a2u1", Accept: true}, u2)
	join(s, u1, "a1u1", ch)
	join(s, u2, "a2u1", ch)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{ch}}, pmon)
	join(s, ppre, "a2u2", ch) // refused now, but may still sit on the record from before
	s.mu.Lock()
	if c := s.channels[channelKey("a2", ch)]; c != nil {
		c.mu.Lock()
		c.Clients[userKey("a2", "a2u2")] = s.clients[userKey("a2", "a2u2")]
		c.mu.Unlock()
	}
	s.mu.Unlock()
	sink.reset()

	s.handleAudioPacket(rtpOpus("a1u1", 1), u1)
	s.handleTextPacket(&TextMessagePacket{Sender: "a1u1", Content: "creator"}, u1)
	s.handleAudioPacket(rtpOpus("a2u1", 2), u2)
	s.handleTextPacket(&TextMessagePacket{Sender: "a2u1", Content: "member"}, u2)
	for name, a := range map[string]netAddr{"pre-tuned": pre, "partner tuned": ppre, "partner always-listen": pmon} {
		if gotGroupTraffic(sink.take(a)) {
			t.Fatalf("the %s non-member got the group's audio or text", name)
		}
	}
	if n := len(parseAudio(sink.take(u2))); n != 1 {
		t.Fatalf("the partner member heard %d of 1 frames from the creator", n)
	}
	sink.reset()
	s.handleAudioPacket(rtpOpus("a2u2", 3), ppre)
	s.handleTextPacket(&TextMessagePacket{Sender: "a2u2", Content: "intruder"}, ppre)
	s.handleAudioPacket(rtpOpus("a1u3", 4), pre)
	if gotGroupTraffic(sink.take(u2)) || gotGroupTraffic(sink.take(u1)) {
		t.Fatal("a non-member's audio or text reached a member")
	}
}

// S-B5 (c): an invitation is bound to the account that held the callsign
// when it was invited: another account that takes an invited callsign
// while its unit is offline (before or after it accepted) is not in.
func TestSB5AdhocInvitedCallsignTakenOver(t *testing.T) {
	s, sink := xServer(t)
	c := xPhoneOn(t, s, sink, "a1", "lead", 1, true)
	addUser(s, "a1", "acct7", "pw-acct7-123")
	addUser(s, "a1", "acct8", "pw-acct8-123")
	addUser(s, "a1", "evil", "pw-evil-1234")
	r7, r8 := udp(8401), udp(8402)
	mustLogin(t, s, sink, r7, "acct7", "a1", "pw-acct7-123")
	join(s, r7, "Rescue7", 1)
	mustLogin(t, s, sink, r8, "acct8", "a1", "pw-acct8-123")
	join(s, r8, "Rescue8", 1)
	s.handleGroupCreateAdhoc(&GroupCreateAdhoc{Creator: "lead", GroupName: "Team", Members: []string{"Rescue7", "Rescue8"}}, c)
	var ch int
	for _, a := range s.groupMgr.adhoc {
		ch = a.channel
	}
	s.handleGroupInviteResponse(&GroupInviteResponse{Channel: ch, User: "Rescue7", Accept: true}, r7)
	join(s, c, "lead", ch)
	s.handleLeave(r7)
	s.handleLeave(r8)
	for i, name := range []string{"Rescue7", "Rescue8"} {
		e := udp(8410 + i)
		mustLogin(t, s, sink, e, "evil", "a1", "pw-evil-1234")
		join(s, e, name, 1)
		s.handleGroupInviteResponse(&GroupInviteResponse{Channel: ch, User: name, Accept: true}, e)
		join(s, e, name, ch)
		sink.reset()
		s.handleAudioPacket(rtpOpus("lead", uint16(10+i)), c)
		if gotGroupTraffic(sink.take(e)) {
			t.Fatalf("another account under the invited callsign %q heard the group", name)
		}
		s.handleAudioPacket(rtpOpus(name, uint16(20+i)), e)
		if gotGroupTraffic(sink.take(c)) {
			t.Fatalf("another account under the invited callsign %q was heard in the group", name)
		}
	}
}

// T-B6: a private group is never given a channel number that units are
// using (in any agency), that an agency has named, or that a radio bridge
// is linked to; the units already there keep hearing each other.
func TestTB6AdhocAvoidsChannelsInUse(t *testing.T) {
	s, sink := xServer(t)
	u1 := xPhoneOn(t, s, sink, "a1", "a1u1", 1, true)
	xPhoneOn(t, s, sink, "a2", "a2u1", 1, true) // to be invited
	first := nextAdhocChannel(s, "a1")
	p1 := xPhoneOn(t, s, sink, "a2", "a2p1", first, true)
	p2 := xPhoneOn(t, s, sink, "a2", "a2p2", first, true)
	s.mu.Lock()
	s.agencies["a2"].ChannelNames = map[int]string{first + 1: "Fireground"} // a linked agency's name
	s.mu.Unlock()
	s.handleGroupCreateAdhoc(&GroupCreateAdhoc{Creator: "a1u1", GroupName: "Team", Members: []string{"a2u1"}}, u1)
	got := -1
	for ch := first; ch < first+10; ch++ {
		if s.groupMgr.adhocInfo(channelKey("a1", ch)) != nil {
			got = ch
		}
	}
	if got == -1 {
		t.Fatal("the group was not made")
	}
	if got == first || got == first+1 {
		t.Fatalf("the group was given channel %d, which is in use or named", got)
	}
	sink.reset()
	s.handleAudioPacket(rtpOpus("a2p1", 1), p1)
	if n := len(parseAudio(sink.take(p2))); n != 1 {
		t.Fatalf("the units on channel %d heard %d of 1 frames after the group was made", first, n)
	}
}

// U-B5: only the creating agency and the agencies linked to it can make a
// number busy for a private group, and only by being tuned to it, a bridge
// or a name. One phone of an unrelated agency that monitors every number of
// the block, or is tuned to one, changes nothing for any agency; a unit of
// the creator's own agency that only monitors does not block a number. An
// agency that named every number is told why its group cannot be made.
func TestUB5AdhocBusyOnlyRelatedAgencies(t *testing.T) {
	s, sink := xServer(t)
	u1 := xPhoneOn(t, s, sink, "a1", "a1u1", 1, true)
	first := nextAdhocChannel(s, "a1")
	firstA3 := nextAdhocChannel(s, "a3")

	all := make([]int, 0, 49)
	for ch := 50; ch <= 98; ch++ {
		all = append(all, ch)
	}
	o1 := xPhoneOn(t, s, sink, "a3", "a3u1", 1, true)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: all}, o1)
	if got := nextAdhocChannel(s, "a3"); got != firstA3 {
		t.Fatalf("a3's own monitoring phone moved its group from %d to %d", firstA3, got)
	}
	xPhoneOn(t, s, sink, "a3", "a3u2", first, true) // unrelated, tuned
	m1 := xPhoneOn(t, s, sink, "a1", "a1mon", 1, true)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: all}, m1) // own agency, monitoring only
	if got := nextAdhocChannel(s, "a1"); got != first {
		t.Fatalf("monitoring or an unrelated agency moved a1's group from %d to %d", first, got)
	}
	sink.reset()
	s.handleGroupCreateAdhoc(&GroupCreateAdhoc{Creator: "a1u1", GroupName: "Team"}, u1)
	if s.groupMgr.adhocInfo(channelKey("a1", first)) == nil {
		t.Fatalf("the group was not made on %d", first)
	}

	// An agency that named every number of the block: told why.
	names := map[int]string{}
	for _, ch := range all {
		names[ch] = "Named " + itoa(ch)
	}
	s.mu.Lock()
	s.agencies["a3"].ChannelNames = names
	s.mu.Unlock()
	sink.reset()
	s.handleGroupCreateAdhoc(&GroupCreateAdhoc{Creator: "a3u1", GroupName: "Team3"}, o1)
	told := false
	for _, txt := range serverTexts(sink, o1) {
		if strings.Contains(txt, "Group not created") && strings.Contains(txt, "channel has a name") {
			told = true
		}
	}
	if !told {
		t.Fatal("the creator was not told why no group could be made")
	}
	// a1 is not related to a3: its next group still finds a number.
	if nextAdhocChannel(s, "a1") < 0 {
		t.Fatal("another agency's names blocked a1's groups")
	}
}
