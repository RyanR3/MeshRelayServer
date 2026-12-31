// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"
)

// amRig: inviteRig with a group "Team" made by a1u1, a1u2 in it, and the
// dashboard.
func amRig(t *testing.T) (*Server, *secSink, map[string]*net.UDPAddr, http.Handler, int, string) {
	t.Helper()
	s, sink, p := inviteRig(t)
	p["a1u3"] = xPhoneOn(t, s, sink, "a1", "a1u3", 2, true)
	addTestSession(s, "super", "root", "super_admin", "")
	addTestSession(s, "a1admin", "chief", "agency_admin", "a1")
	addTestSession(s, "a2admin", "boss", "agency_admin", "a2")
	createGroup(s, p["a1u1"], "a1u1", "Team", "a1u2")
	g := s.groupMgr.adhocGroupList()[0]
	ch := g["channel"].(int)
	amAccept(s, p, ch, "a1u2")
	sink.reset()
	return s, sink, p, s.webHandler(), ch, g["id"].(string)
}

func amAccept(s *Server, p map[string]*net.UDPAddr, ch int, name string) {
	s.handleGroupInviteResponse(&GroupInviteResponse{Channel: ch, User: name, Accept: true}, p[name])
}

func amUnits(s *Server, pending bool) string {
	var out []string
	for _, g := range s.adhocGroupsFor("") {
		for _, u := range g["units"].([]adhocUnitJSON) {
			if u.Invited == pending {
				out = append(out, u.AgencyID+":"+u.Username)
			}
		}
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

func TestAdhocAddMembers(t *testing.T) {
	s, sink, p, h, ch, id := amRig(t)
	base := fmt.Sprintf("/api/adhoc-groups/a1/%d", ch)

	rec := doReq(h, "GET", base+"/people", "a1admin", "")
	mustCode(t, rec, 200, "people")
	var people []adhocUnitJSON
	json.Unmarshal(rec.Body.Bytes(), &people)
	got := ""
	for _, u := range people {
		got += u.AgencyID + ":" + u.Username + " "
	}
	if got != "a1:a1u3 a2:a2u1 " { // not the members, not the unlinked a3u1
		t.Fatalf("people: %s", got)
	}

	rec = doReq(h, "POST", base+"/members", "a1admin", `{"id":"`+id+`","members":[{"agency_id":"a1","username":"a1u3"},{"agency_id":"a2","username":"a2u1"},{"agency_id":"a1","username":"a1u2"},{"agency_id":"a1","username":"ghost"},{"agency_id":"a3","username":"a3u1"}]}`)
	mustCode(t, rec, 200, "invite")
	if b := rec.Body.String(); !strings.Contains(b, `"invited":2`) || !strings.Contains(b, `"not_online":["ghost","a3u1"]`) {
		t.Fatalf("invite: %s", b)
	}
	for name, want := range map[string]int{"a1u3": 1, "a2u1": 1, "a1u1": 0, "a1u2": 0, "a3u1": 0} {
		if n := sink.countType(p[name], PacketTypeGroupInvite); n != want {
			t.Errorf("%s got %d invites, want %d", name, n, want)
		}
	}
	// Invited is not in: nothing changed for the members.
	if amUnits(s, false) != "a1:a1u1,a1:a1u2" || amUnits(s, true) != "a1:a1u3,a2:a2u1" {
		t.Fatalf("after the invite: %s / %s", amUnits(s, false), amUnits(s, true))
	}
	amAccept(s, p, ch, "a1u3")
	amAccept(s, p, ch, "a2u1")
	if n := sink.countType(p["a2u1"], PacketTypeChannelSwitch); n != 1 {
		t.Fatalf("the channel was sent %d times to the partner", n)
	}
	if n := sink.countType(p["a1u1"], PacketTypeChannelSwitch) + sink.countType(p["a1u2"], PacketTypeChannelSwitch); n != 0 {
		t.Fatal("the members were told something")
	}
	if amUnits(s, false) != "a1:a1u1,a1:a1u2,a1:a1u3,a2:a2u1" {
		t.Fatalf("members: %s", amUnits(s, false))
	}
	if !activityHas(s, "group_members_invited", fmt.Sprintf("Invited to group Team (channel %d) by chief: a1u3, a2u1 (Agency a2)", ch)) {
		t.Fatal("no activity entry")
	}

	// They hear the group, and so do the counts and CHANNEL_MEMBERS say.
	join(s, p["a1u1"], "a1u1", ch)
	join(s, p["a2u1"], "a2u1", ch)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{ch}}, p["a1u3"])
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{ch}}, p["a1u2"])
	sink.reset()
	seq := uint16(0)
	talk := func(name string) { seq++; s.handleAudioPacket(rtpOpus(name, seq), p[name]) }
	heard := func(name string) int { return len(parseAudio(sink.take(p[name]))) }
	talk("a1u1")
	if heard("a2u1") != 1 || heard("a1u3") != 1 {
		t.Fatal("an added member does not hear the group")
	}
	sees := func() string {
		s.mu.RLock()
		defer s.mu.RUnlock()
		return fmt.Sprint(s.channelMembersLocked(s.clients["a1:a1u1"], ch, time.Now()))
	}
	if !strings.Contains(sees(), "a2u1 (Agency a2)") {
		t.Fatalf("members list: %s", sees())
	}

	// Taken out: told so, hears and says nothing, cannot accept again.
	mustCode(t, doReq(h, "POST", base+"/members/remove", "a1admin", `{"id":"`+id+`","agency_id":"a2","username":"a2u1"}`), 200, "remove")
	if sink.countType(p["a2u1"], PacketTypeChannelSwitch) != 1 {
		t.Fatal("not told that the channel is gone")
	}
	sink.reset()
	talk("a1u1")
	talk("a2u1")
	if heard("a2u1") != 0 || heard("a1u2") != 1 {
		t.Fatal("a removed member still hears or is heard")
	}
	if strings.Contains(sees(), "a2u1") {
		t.Fatalf("still listed: %s", sees())
	}
	amAccept(s, p, ch, "a2u1")
	if amUnits(s, false) != "a1:a1u1,a1:a1u2,a1:a1u3" {
		t.Fatalf("back in by an old invite: %s", amUnits(s, false))
	}
	// Invited anew it can.
	mustCode(t, doReq(h, "POST", base+"/members", "super", `{"id":"`+id+`","members":[{"agency_id":"a2","username":"a2u1"}]}`), 200, "invite again")
	amAccept(s, p, ch, "a2u1")
	if !strings.Contains(amUnits(s, false), "a2:a2u1") {
		t.Fatal("a new invite did not work")
	}
}

func TestAdhocMembersPermissions(t *testing.T) {
	s, sink, p, h, ch, id := amRig(t)
	base := fmt.Sprintf("/api/adhoc-groups/a1/%d", ch)
	inv := `{"id":"` + id + `","members":[{"agency_id":"a1","username":"a1u3"}]}`
	rem := `{"id":"` + id + `","agency_id":"a1","username":"a1u2"}`
	if b := doReq(h, "GET", "/api/adhoc-groups", "a2admin", "").Body.String(); strings.TrimSpace(b) != "[]" {
		t.Fatalf("another agency's admin sees %s", b)
	}
	if b := doReq(h, "GET", "/api/adhoc-groups", "a1admin", "").Body.String(); !strings.Contains(b, `"Team"`) || !strings.Contains(b, `"creator":true`) {
		t.Fatalf("own admin: %s", b)
	}
	for _, r := range [][3]string{{"GET", "/people", ""}, {"POST", "/members", inv}, {"POST", "/members/remove", rem}} {
		mustCode(t, doReq(h, r[0], base+r[1], "a2admin", r[2]), 404, "another agency's admin "+r[1])
		mustCode(t, doReq(h, r[0], base+r[1], "", r[2]), 401, "nobody "+r[1])
	}
	mustCode(t, doReq(h, "DELETE", base, "a2admin", ""), 404, "another agency's admin removes a group")
	mustCode(t, doReq(h, "DELETE", base, "", ""), 401, "nobody removes a group")
	// The maker stays; a group that ended and a new one on its number are told apart.
	mustCode(t, doReq(h, "POST", base+"/members/remove", "a1admin", `{"id":"`+id+`","agency_id":"a1","username":"a1u1"}`), 409, "the maker")
	mustCode(t, doReq(h, "POST", base+"/members/remove", "a1admin", `{"id":"`+id+`","agency_id":"a1","username":"ghost"}`), 404, "no member")
	mustCode(t, doReq(h, "POST", base+"/members", "a1admin", `{"id":"old","members":[{"agency_id":"a1","username":"a1u3"}]}`), 404, "another group")
	mustCode(t, doReq(h, "POST", base+"/members", "a1admin", `{"id":"`+id+`","members":[]}`), 400, "nobody named")
	if n := sink.countType(p["a1u3"], PacketTypeGroupInvite); n != 0 || amUnits(s, false) != "a1:a1u1,a1:a1u2" {
		t.Fatal("a refused request did something")
	}
	// Withdrawn before it was accepted.
	mustCode(t, doReq(h, "POST", base+"/members", "a1admin", inv), 200, "invite")
	mustCode(t, doReq(h, "POST", base+"/members/remove", "a1admin", `{"id":"`+id+`","agency_id":"a1","username":"a1u3"}`), 200, "withdraw")
	amAccept(s, p, ch, "a1u3")
	if amUnits(s, false) != "a1:a1u1,a1:a1u2" {
		t.Fatal("a withdrawn invite was accepted")
	}
	mustCode(t, doReq(h, "DELETE", base, "a1admin", ""), 200, "own agency's admin removes a group")
	if groupCount(s) != 0 || sink.countType(p["a1u2"], PacketTypeChannelSwitch) != 1 {
		t.Fatal("the group is not gone, or its member was not told")
	}
}
