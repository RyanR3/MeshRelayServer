// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"strings"
	"testing"
)

// R-B2: GROUP_CREATE packets are bounded (size, count per account and in
// all, rate) and go to the group's members only, not the whole agency.
func TestRB2LegacyGroupsAreBounded(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "unit1", "pw-unit1")
	addUser(s, "a1", "unit2", "pw-unit2")
	addUser(s, "a1", "unit3", "pw-unit3")
	a1, a2, a3 := udp(7101), udp(7102), udp(7103)
	mustLogin(t, s, sink, a1, "unit1", "a1", "pw-unit1")
	mustLogin(t, s, sink, a2, "unit2", "a1", "pw-unit2")
	mustLogin(t, s, sink, a3, "unit3", "a1", "pw-unit3")
	s.handleJoin(&JoinPacket{Username: "unit1", Channel: 1}, a1)
	s.handleJoin(&JoinPacket{Username: "unit2", Channel: 1}, a2)
	s.handleJoin(&JoinPacket{Username: "unit3", Channel: 2}, a3)
	sink.reset()

	// A normal group: the member gets it, a non-member colleague does not.
	s.handleGroupCreate(&GroupPacket{GroupID: "unit1_Team_1", GroupName: "Team", Creator: "unit1",
		Members: []string{"unit2"}}, a1)
	if sink.countType(a2, PacketTypeGroupCreate) != 1 {
		t.Fatal("the member did not get the group")
	}
	if sink.countType(a3, PacketTypeGroupCreate) != 0 {
		t.Fatal("a colleague outside the group was sent it")
	}

	// Another account cannot overwrite the group.
	s.handleGroupUpdate(&GroupPacket{GroupID: "unit1_Team_1", GroupName: "Mine", Creator: "unit2"}, a2)
	if g := s.groups[legacyGroupKey("a1", "unit1_Team_1")]; g == nil || g.GroupName != "Team" {
		t.Fatal("another account rewrote the group")
	}

	// A flood: few are stored, few are relayed.
	big := strings.Repeat("x", 500)
	for i := 0; i < 2000; i++ {
		s.handleGroupCreate(&GroupPacket{GroupID: big[:200] + itoa(i), GroupName: "G", Creator: "unit1",
			Members: []string{"unit2"}}, a1)
	}
	if n := len(s.groups); n > legacyGroupsPerAccount {
		t.Fatalf("%d groups stored from one account", n)
	}
	if n := sink.countType(a2, PacketTypeGroupCreate); n > legacyGroupBurst {
		t.Fatalf("member was sent %d group packets in a flood", n)
	}
	// Oversized ids are refused.
	s.groupRate = nil
	s.handleGroupCreate(&GroupPacket{GroupID: big, GroupName: "G", Creator: "unit1"}, a1)
	if _, ok := s.groups[legacyGroupKey("a1", big)]; ok {
		t.Fatal("an oversized group id was stored")
	}
}
