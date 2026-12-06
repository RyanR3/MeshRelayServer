// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"strings"
	"testing"
)

// The creator of an ad-hoc group is told which invited units were not added
// (groups_mcx.go adhocInviteNote).

// inviteRig: a1 (creator a1u1, a1u2 online), a2 linked to a1 (a2u1 online),
// a3 not linked (a3u1 online).
func inviteRig(t *testing.T) (*Server, *secSink, map[string]*net.UDPAddr) {
	t.Helper()
	s, sink := xServer(t)
	p := map[string]*net.UDPAddr{}
	p["a1u1"] = xPhoneOn(t, s, sink, "a1", "a1u1", 1, true)
	p["a1u2"] = xPhoneOn(t, s, sink, "a1", "a1u2", 1, true)
	p["a2u1"] = xPhoneOn(t, s, sink, "a2", "a2u1", 1, true)
	p["a3u1"] = xPhoneOn(t, s, sink, "a3", "a3u1", 1, true)
	sink.reset()
	return s, sink, p
}

func createGroup(s *Server, by *net.UDPAddr, creator, name string, members ...string) {
	s.handleGroupCreateAdhoc(&GroupCreateAdhoc{Creator: creator, GroupName: name, Members: members}, by)
}

func groupCount(s *Server) int { return len(s.groupMgr.adhocGroupList()) }

func TestAdhocInviteNoteNoneInvited(t *testing.T) {
	s, sink, p := inviteRig(t)
	createGroup(s, p["a1u1"], "a1u1", "test", "ghost")
	if groupCount(s) != 1 {
		t.Fatal("the group must still be created")
	}
	got := serverTexts(sink, p["a1u1"])
	want := `Group "test" was created, but none of the units you invited are signed in to this server, so nobody was added.`
	if len(got) != 1 || got[0] != want {
		t.Fatalf("texts to creator = %q, want [%q]", got, want)
	}
}

func TestAdhocInviteNoteSomeInvited(t *testing.T) {
	s, sink, p := inviteRig(t)
	// a1u2 (own agency) and a2u1 (linked) are invited; ghost (unknown) and
	// a3u1 (online, unlinked agency) are not. The creator itself and a
	// repeated name are not counted.
	createGroup(s, p["a1u1"], "a1u1", "Team", "a1u2", "ghost", "a1u1", "a2u1", "a3u1", "ghost")
	if groupCount(s) != 1 {
		t.Fatal("the group must still be created")
	}
	got := serverTexts(sink, p["a1u1"])
	want := `Group "Team": 2 of 4 units you invited were not added. Not signed in to this server: ghost, a3u1.`
	if len(got) != 1 || got[0] != want {
		t.Fatalf("texts to creator = %q, want [%q]", got, want)
	}
	if n := sink.countType(p["a2u1"], PacketTypeGroupInvite); n != 1 {
		t.Fatalf("linked unit got %d invites", n)
	}
	if n := sink.countType(p["a3u1"], PacketTypeGroupInvite); n != 0 {
		t.Fatalf("unlinked unit got %d invites", n)
	}
}

func TestAdhocInviteNoteAllInvitedSendsNothing(t *testing.T) {
	s, sink, p := inviteRig(t)
	createGroup(s, p["a1u1"], "a1u1", "Team", "a1u2", "a2u1")
	if got := serverTexts(sink, p["a1u1"]); len(got) != 0 {
		t.Fatalf("all invited, but the creator was told %q", got)
	}
	// Nobody requested: nothing to tell either.
	createGroup(s, p["a1u1"], "a1u1", "Solo")
	if got := serverTexts(sink, p["a1u1"]); len(got) != 0 {
		t.Fatalf("no members requested, but the creator was told %q", got)
	}
}

// A unit of an unrelated agency that is signed in must read exactly like a
// name nobody has: no cross-agency existence oracle.
func TestAdhocInviteNoteOtherAgencyLooksUnknown(t *testing.T) {
	s, sink, p := inviteRig(t)
	ask := func(group, name string) string {
		createGroup(s, p["a1u1"], "a1u1", group, "a1u2", name)
		got := serverTexts(sink, p["a1u1"])
		if len(got) != 1 {
			t.Fatalf("%s: texts %q", name, got)
		}
		return strings.ReplaceAll(got[0], name, "NAME")
	}
	// Same-length group names (the gate is per group name), compared alike.
	found := strings.Replace(ask("G1", "a3u1"), `"G1"`, `"X"`, 1)
	label := strings.Replace(ask("G2", "a3u1 (Agency a3)"), `"G2"`, `"X"`, 1)
	none := strings.Replace(ask("G3", "a3u9"), `"G3"`, `"X"`, 1)
	if found != none || label != none {
		t.Fatalf("other agency's unit is distinguishable:\n%q\n%q\n%q", found, label, none)
	}
}

func TestAdhocInviteNoteIsCapped(t *testing.T) {
	s, sink, p := inviteRig(t)
	var members []string
	for i := 0; i < 40; i++ {
		members = append(members, "u"+itoa(i)+strings.Repeat("x", 300)+"‮\n")
	}
	members = append(members, "a1u2")
	createGroup(s, p["a1u1"], "a1u1", strings.Repeat("N", 500), members...)
	got := serverTexts(sink, p["a1u1"])
	if len(got) != 1 {
		t.Fatalf("texts %q", got)
	}
	txt := got[0]
	if !strings.Contains(txt, "40 of 41 units") || !strings.HasSuffix(txt, " and 35 more.") {
		t.Fatalf("text not capped: %q", txt)
	}
	if strings.ContainsAny(txt, "‮\n") || strings.Count(txt, ", ") != 4 {
		t.Fatalf("names not cleaned or not limited to 5: %q", txt)
	}
	if strings.Contains(txt, strings.Repeat("x", adhocInviteNoteNameMax)) || len(txt) > 600 {
		t.Fatalf("names not cut (%d bytes): %q", len(txt), txt)
	}
	// Whatever comes in, the text stays under the text packet's limit.
	huge := []string{strings.Repeat("一", 20000), strings.Repeat("y", 20000)}
	for _, n := range []string{"", strings.Repeat("一", 20000)} {
		for _, all := range []int{2, 3} {
			if note := adhocInviteNote(n, huge, all); note == "" || len(note) >= adhocInviteNoteMaxLen {
				t.Fatalf("note length %d", len(note))
			}
		}
	}
	pk := SerializeTextPacket(&TextMessagePacket{Sender: "Server", Recipient: "a1u1", Content: txt})
	if _, err := ParseTextPacket(pk[1:]); err != nil {
		t.Fatalf("the notice does not parse as a text packet: %v", err)
	}
}

// Like the refusals next to it: once a minute per device and group name.
func TestAdhocInviteNoteIsRateLimited(t *testing.T) {
	s, sink, p := inviteRig(t)
	createGroup(s, p["a1u1"], "a1u1", "Same", "ghost")
	createGroup(s, p["a1u1"], "a1u1", "Same", "ghost")
	if got := serverTexts(sink, p["a1u1"]); len(got) != 1 {
		t.Fatalf("repeated create of the same group told %d times", len(got))
	}
	if groupCount(s) != 2 {
		t.Fatalf("%d groups; the limit must not stop the create", groupCount(s))
	}
	// Another group is news.
	createGroup(s, p["a1u1"], "a1u1", "Other", "ghost")
	if got := serverTexts(sink, p["a1u1"]); len(got) != 1 {
		t.Fatalf("a different group told %d times", len(got))
	}
	// Another device's group of the same name is told: the gate is not shared.
	createGroup(s, p["a1u2"], "a1u2", "Same", "ghost")
	if got := serverTexts(sink, p["a1u2"]); len(got) != 1 {
		t.Fatalf("another device was told %d times", len(got))
	}
}
