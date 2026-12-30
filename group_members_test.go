// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

var gmResultNames = []string{"done", "member", "waiting", "none", "maker"}

// gmShow: an answer as text: "status flags | results | units", a unit with
// its flags (M maker, W waiting, O online, S self).
func gmShow(m groupMembers) string {
	var res, units []string
	for _, r := range m.results {
		res = append(res, gmResultNames[r])
	}
	for _, u := range m.units {
		f := ""
		for i, l := range "MWOS" {
			if u.flags&(1<<i) != 0 {
				f += string(l)
			}
		}
		units = append(units, u.name+"/"+f)
	}
	return fmt.Sprintf("%d %d | %s | %s", m.status, m.flags, strings.Join(res, " "), strings.Join(units, ", "))
}

var gmID uint16

// gmSend sends a request inside the phone's session and returns the answer,
// "" for none. The allowance is reset first.
func gmSend(t *testing.T, s *Server, sink *secSink, addr *net.UDPAddr, pkt []byte) string {
	t.Helper()
	s.mu.Lock()
	if c, _ := s.findClientByAddr(addr); c != nil {
		c.groupReq.tokens = 0
	}
	s.mu.Unlock()
	sink.take(addr)
	deliver(s, sink, addr, pkt)
	return gmTake(t, sink, addr)
}

func gmTake(t *testing.T, sink *secSink, addr *net.UDPAddr) string {
	t.Helper()
	var m groupMembers
	got := 0
	for _, p := range sink.take(addr) {
		if p[0] != PacketTypeGroupMembers {
			continue
		}
		a, err := ParseGroupMembers(p)
		if err != nil || a.PageIndex != got {
			t.Fatalf("page %d: %v % x", got, err, p)
		}
		got++
		m.status, m.flags, m.results = a.Status, a.Flags, a.Results
		m.units = append(m.units, a.Units...)
	}
	if got == 0 {
		return ""
	}
	return gmShow(m)
}

func gmAsk(t *testing.T, s *Server, sink *secSink, addr *net.UDPAddr, op byte, ch int, names ...string) string {
	t.Helper()
	gmID++
	return gmSend(t, s, sink, addr, SerializeGroupMembersRequest(gmID, op, ch, names...))
}

func gmWant(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s:\n got  %s\n want %s", what, got, want)
	}
}

func TestGroupMembersInviteFromTheMaker(t *testing.T) {
	s, sink, p, _, ch, _ := amRig(t)
	maker := p["a1u1"]
	gmWant(t, "list", gmAsk(t, s, sink, maker, groupOpList, ch), "0 1 |  | a1u1/MOS, a1u2/O")
	invites := func(name string) int { return sink.countType(p[name], PacketTypeGroupInvite) }
	sink.reset()
	got := gmAsk(t, s, sink, maker, groupOpInvite, ch, "a1u3", "a2u1 (Agency a2)", "a1u2", "ghost", "a3u1 (Agency a3)", "a1u3", "a1u1", "")
	gmWant(t, "invite", got, "0 1 | done done member none none done member none | a1u1/MOS, a1u2/O, a1u3/WO, a2u1 (Agency a2)/WO")
	for name, want := range map[string]int{"a1u3": 1, "a2u1": 1, "a1u2": 0, "a3u1": 0, "a1u1": 0} {
		if n := invites(name); n != want {
			t.Errorf("%s got %d invites, want %d", name, n, want)
		}
	}
	if !activityHas(s, "group_members_invited", fmt.Sprintf("Invited to group Team (channel %d) by a1u1: a1u3, a2u1 (Agency a2)", ch)) {
		t.Error("no activity entry")
	}
	// The invite is the ordinary one: accepted, the unit is in and gets the channel.
	sink.reset()
	amAccept(s, p, ch, "a2u1")
	if switches(sink, p["a2u1"], ch) != "+Team" {
		t.Fatal("the new member did not get the channel")
	}
	// Asked again at once: no second invite; later: one more.
	sink.reset()
	gmWant(t, "again", gmAsk(t, s, sink, maker, groupOpInvite, ch, "a1u3", "a2u1 (Agency a2)"),
		"0 1 | waiting member | a1u1/MOS, a1u2/O, a2u1 (Agency a2)/O, a1u3/WO")
	if invites("a1u3") != 0 {
		t.Fatal("invited twice at once")
	}
	a := s.groupMgr.adhocInfo(channelKey("a1", ch))
	a.invitedAt["a1:a1u3"] = time.Now().Add(-groupInviteAgain - time.Second)
	gmWant(t, "later", gmAsk(t, s, sink, maker, groupOpInvite, ch, "a1u3"), "0 1 | done | a1u1/MOS, a1u2/O, a2u1 (Agency a2)/O, a1u3/WO")
	if invites("a1u3") != 1 {
		t.Fatal("not invited again later")
	}
	// Declined: no longer waiting, and it can be invited again.
	s.handleGroupInviteResponse(&GroupInviteResponse{Channel: ch, User: "a1u3"}, p["a1u3"])
	gmWant(t, "declined", gmAsk(t, s, sink, maker, groupOpList, ch), "0 1 |  | a1u1/MOS, a1u2/O, a2u1 (Agency a2)/O")
	amAccept(s, p, ch, "a1u3")
	if strings.Contains(amUnits(s, false), "a1u3") {
		t.Fatal("in after declining")
	}
	gmWant(t, "invited after declining", gmAsk(t, s, sink, maker, groupOpInvite, ch, "a1u3"), "0 1 | done | a1u1/MOS, a1u2/O, a2u1 (Agency a2)/O, a1u3/WO")
	// A member that says no to an old invite stays in.
	s.handleGroupInviteResponse(&GroupInviteResponse{Channel: ch, User: "a2u1"}, p["a2u1"])
	if !strings.Contains(amUnits(s, false), "a2:a2u1") {
		t.Fatal("a member was put out by a late decline")
	}
	// Offline members are listed as such.
	s.handleLeave(p["a2u1"])
	gmWant(t, "offline", gmAsk(t, s, sink, maker, groupOpList, ch), "0 1 |  | a1u1/MOS, a1u2/O, a2u1 (Agency a2)/, a1u3/WO")
}

func TestGroupMembersRemoveByTheMaker(t *testing.T) {
	s, sink, p, _, ch, _ := amRig(t)
	maker := p["a1u1"]
	gmAsk(t, s, sink, maker, groupOpInvite, ch, "a1u3", "a2u1 (Agency a2)")
	amAccept(s, p, ch, "a2u1")
	join(s, p["a2u1"], "a2u1", ch)
	s.handleLeave(p["a1u2"]) // offline, removed all the same
	sink.reset()
	gmWant(t, "remove", gmAsk(t, s, sink, maker, groupOpRemove, ch, "a2u1 (Agency a2)", "a1u2", "a1u3", "a1u1", "a2u1", "ghost"),
		"0 1 | done done done maker none none | a1u1/MOS")
	if switches(sink, p["a2u1"], ch) != "-Team" {
		t.Fatal("the removed member was not told")
	}
	if sink.countType(p["a1u3"], PacketTypeChannelSwitch) != 0 {
		t.Fatal("a unit that never accepted was told something")
	}
	join(s, maker, "a1u1", ch)
	sink.reset()
	xTalk(s, maker, "a1u1", 1)
	if len(parseAudio(sink.take(p["a2u1"]))) != 0 {
		t.Fatal("a removed member still hears the group")
	}
	for _, n := range []string{"a1u3", "a2u1"} {
		amAccept(s, p, ch, n)
	}
	if amUnits(s, false) != "a1:a1u1" {
		t.Fatalf("back in by an old invite: %s", amUnits(s, false))
	}
	// Taken out by mistake: invited again at once.
	gmWant(t, "invite after a remove", gmAsk(t, s, sink, maker, groupOpInvite, ch, "a1u3"), "0 1 | done | a1u1/MOS, a1u3/WO")
}

func TestGroupMembersWhoMayAsk(t *testing.T) {
	s, sink, p, _, ch, _ := amRig(t)
	gmAsk(t, s, sink, p["a1u1"], groupOpInvite, ch, "a2u1 (Agency a2)")
	const none, notMaker = "1 0 |  | ", "2 0 |  | "
	gmWant(t, "invited, not in", gmAsk(t, s, sink, p["a2u1"], groupOpList, ch), none)
	amAccept(s, p, ch, "a2u1")
	gmAsk(t, s, sink, p["a1u1"], groupOpInvite, ch, "a1u3")
	// A member sees who is in it, without the waiting invites.
	gmWant(t, "member lists", gmAsk(t, s, sink, p["a1u2"], groupOpList, ch), "0 0 |  | a1u1/MO, a1u2/OS, a2u1 (Agency a2)/O")
	gmWant(t, "partner lists", gmAsk(t, s, sink, p["a2u1"], groupOpList, ch), "0 0 |  | a1u1 (Agency a1)/MO, a2u1/OS, a1u2 (Agency a1)/O")
	before := amUnits(s, false) + "|" + amUnits(s, true)
	for name, want := range map[string]string{"a1u2": notMaker, "a2u1": notMaker, "a1u3": none, "a3u1": none} {
		for _, op := range []byte{groupOpInvite, groupOpRemove} {
			gmWant(t, name, gmAsk(t, s, sink, p[name], op, ch, "a1u2", "a1u3"), want)
		}
	}
	// The maker's callsign in the partner agency is not the maker.
	twin := xPhoneOn(t, s, sink, "a2", "a1u1", 1, true)
	gmWant(t, "the maker's name elsewhere", gmAsk(t, s, sink, twin, groupOpRemove, ch, "a1u2"), none)
	if got := amUnits(s, false) + "|" + amUnits(s, true); got != before {
		t.Fatalf("someone else changed the group: %s -> %s", before, got)
	}
	// No group there: a number never used, a talkgroup, a mutual-aid channel, EMERGENCY.
	for _, n := range []int{ch + 5, 0, xMA, EmergencyChannel, -1, 1 << 30} {
		gmWant(t, fmt.Sprint("channel ", n), gmAsk(t, s, sink, p["a1u1"], groupOpInvite, n, "a1u3"), none)
	}
	gmWant(t, "unknown op", gmAsk(t, s, sink, p["a1u1"], 9, ch), none)
	// Ended.
	s.handleGroupDisband(&GroupDisband{Channel: ch, User: "a1u1"}, p["a1u1"])
	gmWant(t, "ended", gmAsk(t, s, sink, p["a1u1"], groupOpInvite, ch, "a1u3"), none)
}

func TestGroupMembersIgnoredAndLimited(t *testing.T) {
	s, sink, p, _, ch, _ := amRig(t)
	maker := p["a1u1"]
	ok := SerializeGroupMembersRequest(900, groupOpInvite, ch, "a1u3")
	v2 := bytes.Clone(ok)
	v2[1] = 2
	many := bytes.Clone(ok)
	many[9] = groupReqNames + 1
	beyond := bytes.Clone(ok)
	beyond[10] = 0xFF
	for what, pkt := range map[string][]byte{"other version": v2, "too many names": many, "name beyond the packet": beyond,
		"truncated": ok[:len(ok)-1], "head only": ok[:9], "type only": ok[:1],
		"too long": append(bytes.Clone(ok), make([]byte, groupReqMaxBody)...)} {
		gmWant(t, what, gmSend(t, s, sink, maker, pkt), "")
	}
	for i := range ok {
		ParseGroupMembersRequest(ok[1 : i+1])
	}
	// In plaintext, or from nobody: nothing.
	s.handlePacket(ok, maker)
	s.handlePacket(ok, udp(9911))
	if gmTake(t, sink, maker) != "" || amUnits(s, true) != "" {
		t.Fatal("a request outside the session was carried out")
	}
	// Later fields are ignored.
	sink.reset()
	gmWant(t, "trailing bytes", gmSend(t, s, sink, maker, append(bytes.Clone(ok), 1, 2, 3)), "0 1 | done | a1u1/MOS, a1u2/O, a1u3/WO")

	// The same request again (its answer was lost): the same results, done once.
	again := SerializeGroupMembersRequest(901, groupOpRemove, ch, "a1u3")
	gmWant(t, "remove", gmSend(t, s, sink, maker, again), "0 1 | done | a1u1/MOS, a1u2/O")
	gmWant(t, "remove, repeated", gmSend(t, s, sink, maker, again), "0 1 | done | a1u1/MOS, a1u2/O")
	again[3]++
	gmWant(t, "remove, a new request", gmSend(t, s, sink, maker, again), "0 1 | none | a1u1/MOS, a1u2/O")
	again = SerializeGroupMembersRequest(903, groupOpInvite, ch, "a1u3")
	sink.reset()
	for i := 0; i < 2; i++ {
		gmWant(t, "invite, repeated", gmSend(t, s, sink, maker, again), "0 1 | done | a1u1/MOS, a1u2/O, a1u3/WO")
	}
	if n := sink.countType(p["a1u3"], PacketTypeGroupInvite); n != 1 {
		t.Fatalf("%d invites for one request sent twice", n)
	}

	// The allowance: a burst, then one every groupReqEvery.
	s.mu.Lock()
	c, _ := s.findClientByAddr(maker)
	c.groupReq = groupReqState{}
	s.mu.Unlock()
	sink.reset()
	for i := 0; i < 3*groupReqBurst; i++ {
		deliver(s, sink, maker, SerializeGroupMembersRequest(uint16(1000+i), groupOpList, ch))
	}
	if n := sink.countType(maker, PacketTypeGroupMembers); n != groupReqBurst {
		t.Fatalf("%d answers at once, want %d", n, groupReqBurst)
	}
	s.mu.Lock()
	c.groupReq.at = c.groupReq.at.Add(-groupReqEvery)
	s.mu.Unlock()
	sink.reset()
	deliver(s, sink, maker, SerializeGroupMembersRequest(2000, groupOpList, ch))
	if n := sink.countType(maker, PacketTypeGroupMembers); n != 1 {
		t.Fatal("no answer after the pause")
	}
}

// Two partner agencies of one name with a unit of one callsign: a name that
// fits both takes nobody out.
func TestGroupMembersRemoveIsNeverAGuess(t *testing.T) {
	s, sink, p, _, ch, _ := amRig(t)
	s.mu.Lock()
	s.agencies["a3"].Name = s.agencies["a2"].Name
	s.mutualAidLinks["l1"].Agencies = []string{"a1", "a2", "a3"}
	s.mu.Unlock()
	key := channelKey("a1", ch)
	s.groupMgr.addMember(key, "a2", "x")
	s.groupMgr.addMember(key, "a3", "x")
	got := gmAsk(t, s, sink, p["a1u1"], groupOpRemove, ch, "x (Agency a2)")
	if !strings.HasPrefix(got, "0 1 | none |") || strings.Count(amUnits(s, false), ":x") != 2 {
		t.Fatalf("%s; %s", got, amUnits(s, false))
	}
}
