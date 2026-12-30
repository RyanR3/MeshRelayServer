// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"net"
	"sort"
	"strings"
	"testing"
)

// switches: what addr was told about channel ch (0x0A): "+Name" added,
// "-Name" removed. Clears what it was sent.
func switches(sink *secSink, addr *net.UDPAddr, ch int) string {
	var out []string
	for _, p := range sink.take(addr) {
		if len(p) < 8 || p[0] != PacketTypeChannelSwitch || int(p[2])<<24|int(p[3])<<16|int(p[4])<<8|int(p[5]) != ch {
			continue
		}
		sign := "-"
		if p[1] == 1 {
			sign = "+"
		}
		out = append(out, sign+string(p[8:]))
	}
	return strings.Join(out, " ")
}

// A member elsewhere hears nothing; with always-listen it hears the group
// tagged with the group's channel; the same for a partner agency's member; a
// non-member never. An emergency from the group still reaches its agency.
func TestAdhocMemberHearsOnlyWhatItListensTo(t *testing.T) {
	s, sink, p, h, ch, id := amRig(t)
	mustCode(t, doReq(h, "POST", fmt.Sprintf("/api/adhoc-groups/a1/%d/members", ch), "super",
		`{"id":"`+id+`","members":[{"agency_id":"a2","username":"a2u1"}]}`), 200, "invite")
	amAccept(s, p, ch, "a2u1")
	join(s, p["a1u1"], "a1u1", ch)
	cmMon(s, p["a1u3"], ch) // not a member
	cmMon(s, p["a3u1"], ch) // not a member, unlinked
	seq := uint16(0)
	want := func(what, name string, n int, tagged bool) {
		t.Helper()
		sink.reset()
		seq++
		xTalk(s, p["a1u1"], "a1u1", seq)
		fr := parseAudio(sink.take(p[name]))
		if len(fr) != n || n == 1 && (fr[0].tagged != tagged || tagged && fr[0].ch != ch) {
			t.Fatalf("%s, %s: %+v, want %d (tagged %v)", what, name, fr, n, tagged)
		}
		for _, o := range []string{"a1u3", "a3u1"} {
			if len(parseAudio(sink.take(p[o]))) != 0 {
				t.Fatalf("%s: non-member %s heard the group", what, o)
			}
		}
	}
	for _, name := range []string{"a1u2", "a2u1"} {
		want("on another channel", name, 0, false)
		cmMon(s, p[name], ch)
		want("always listening", name, 1, true)
		join(s, p[name], name, ch)
		want("on it and always listening", name, 1, false)
		cmMon(s, p[name])
		want("on it", name, 1, false)
		join(s, p[name], name, 1)
		want("left it", name, 0, false)
	}
	xEmergency(s, p["a1u1"], "a1u1", ch, true)
	for _, name := range []string{"a1u2", "a1u3"} {
		sink.reset()
		seq++
		xTalk(s, p["a1u1"], "a1u1", seq)
		if fr := parseAudio(sink.take(p[name])); len(fr) != 1 || fr[0].ch != EmergencyChannel {
			t.Fatalf("emergency from the group, %s: %+v", name, fr)
		}
	}
}

// For every member of a group across two agencies, whatever each unit is
// doing: the count told, the units named and the phones the relay reaches are
// the same. A non-member is told 0 and refused the names.
func TestAdhocCountsAndNamesMatchTheRelay(t *testing.T) {
	s, sink := ccServer(t)
	s.mutualAidLinks["l1"] = &MutualAidLink{ID: "l1", Agencies: []string{"a1", "a2"}, Channel: 50, ChannelName: "MA", Active: true}
	const ch = 60
	ph := map[string]*net.UDPAddr{}
	at := map[string]int{}
	add := func(agency, name string, on int, listen, member bool) {
		k := userKey(agency, name)
		ph[k], at[k] = ccPhone(t, s, sink, agency, name, on, 0), on
		if listen {
			cmMon(s, ph[k], ch)
		}
		if member {
			s.groupMgr.addMember(channelKey("a1", ch), agency, name)
		}
	}
	// Tuned to the number before there was a group: never in it.
	add("a1", "early", ch, false, false)
	add("a2", "early", ch, true, false)
	s.groupMgr.CreateAdhoc(channelKey("a1", ch), ch, "Group", GroupTypeAdhoc, "maker", 0)
	add("a1", "maker", 0, false, false)
	for _, a := range []string{"a1", "a2"} {
		s.groupMgr.addMember(channelKey("a1", ch), a, "on") // so that it may JOIN
		s.groupMgr.addMember(channelKey("a1", ch), a, "onlisten")
		add(a, "on", ch, false, true)
		add(a, "onlisten", ch, true, true)
		add(a, "listen", 1, true, true)
		add(a, "away", 1, false, true)
		add(a, "out", 1, true, false)
		add(a, "outaway", 1, false, false)
	}
	add("a2", "maker", 1, true, false) // the creator's callsign in the other agency
	s.mu.RLock()
	names := map[string]string{" (" + s.agencyNameLocked("a1") + ")": "a1", " (" + s.agencyNameLocked("a2") + ")": "a2"}
	s.mu.RUnlock()

	seq, talked := uint16(0), 0
	for k, addr := range ph {
		agency, name := splitUserKey(k)
		s.mu.RLock()
		c := s.clients[k]
		member := s.groupMgr.isMember(channelKey("a1", ch), agency, name, c.Account)
		s.mu.RUnlock()
		v, m := ccValue(s, agency, name, ch), cmAsk(s, agency, name, ch)
		var named []string
		for i, n := range append(append([]string(nil), m.tuned...), m.listening...) {
			who := agency + ":" + n
			for suffix, a := range names {
				if strings.HasSuffix(n, suffix) {
					who = a + ":" + strings.TrimSuffix(n, suffix)
				}
			}
			if (at[who] == ch) != (i < len(m.tuned)) {
				t.Errorf("%s: %s is in the wrong list", k, who)
			}
			named = append(named, who)
		}
		sort.Strings(named)

		join(s, addr, name, ch)
		sink.reset()
		seq++
		s.handleAudioPacket(rtpOpus(name, seq), addr)
		var heard []string
		for o, a := range ph {
			if len(parseAudio(sink.take(a))) > 0 {
				heard = append(heard, o)
			}
		}
		sort.Strings(heard)
		join(s, addr, name, at[k])
		if fmt.Sprint(heard) != fmt.Sprint(named) || int(v.n) != len(heard) || v.f != 0 {
			t.Errorf("%s: heard by %v, named %v, count %+v", k, heard, named, v)
		}
		if (m.status == membersOK) != member || !member && len(heard) != 0 {
			t.Errorf("%s: member %v, status %d, heard by %v", k, member, m.status, heard)
		}
		if len(heard) >= 5 {
			talked++
		}
	}
	if talked < 9 {
		t.Fatalf("only %d members were heard: the fixture is wrong", talked)
	}
}

// Every JOIN of a member announces the group again, so a restarted phone has
// its row back without a new invite and an app never takes a kept row away.
// Nobody else is told.
func TestAdhocGroupAnnouncedAgainToItsMembers(t *testing.T) {
	s, sink, p, _, ch, _ := amRig(t)
	createGroup(s, p["a1u1"], "a1u1", "Second", "a2u1")
	var ch2 int
	for _, g := range s.groupMgr.adhocGroupList() {
		if c := g["channel"].(int); c != ch {
			ch2 = c
		}
	}
	amAccept(s, p, ch2, "a2u1")
	again := func(what, name string, on, about int, want string) {
		t.Helper()
		sink.reset()
		join(s, p[name], name, on)
		for _, pk := range sink.sent[p[name].String()] {
			if pk[0] == PacketTypeGroupInvite {
				t.Fatalf("%s: %s was invited again", what, name)
			}
		}
		if got := switches(sink, p[name], about); got != want {
			t.Fatalf("%s: %s was told %q about channel %d, want %q", what, name, got, about, want)
		}
	}
	again("maker", "a1u1", 2, ch, "+Team")
	again("maker, second group", "a1u1", 2, ch2, "+Second")
	again("member", "a1u2", 2, ch, "+Team")
	again("member, on the group's channel", "a1u2", ch, ch, "+Team")
	again("partner member", "a2u1", 1, ch2, "+Second")
	again("not in this one", "a2u1", 1, ch, "")
	again("not a member", "a1u3", 1, ch, "")

	// A phone that restarts while it is on the group's channel.
	restart := func(name, agency string) {
		s.handleLeave(p[name])
		p[name] = xPhoneOn(t, s, sink, agency, name, 1, true)
	}
	restart("a1u2", "a1")
	again("restarted", "a1u2", ch, ch, "+Team")
	again("restarted partner", "a2u1", ch2, ch2, "+Second")
	restart("a2u1", "a2")
	again("restarted partner", "a2u1", ch2, ch2, "+Second")
	sink.reset()
	xTalk(s, p["a1u2"], "a1u2", 1)
	join(s, p["a1u1"], "a1u1", ch)
	sink.reset()
	xTalk(s, p["a1u1"], "a1u1", 2)
	if len(parseAudio(sink.take(p["a1u2"]))) != 1 {
		t.Fatal("a restarted member is not in the group")
	}
	// It keeps the group alive when the maker's phone restarts.
	restart("a1u1", "a1")
	again("restarted maker", "a1u1", 1, ch, "+Team")

	// While the two agencies are not linked the partner has no use of it.
	link := s.mutualAidLinks["l1"]
	link.Active = false
	again("link off", "a2u1", 1, ch2, "")
	link.Active = true
	again("link on", "a2u1", 1, ch2, "+Second")

	// "Remove group" on a member's phone: it is out, and not told again; the
	// partner agency's member too.
	for _, x := range []struct {
		name string
		ch   int
		text string
	}{{"a1u2", ch, "-Team"}, {"a2u1", ch2, "-Second"}} {
		sink.reset()
		s.handleGroupDisband(&GroupDisband{Channel: x.ch, User: x.name}, p[x.name])
		if got := switches(sink, p[x.name], x.ch); got != x.text {
			t.Fatalf("%s left: told %q", x.name, got)
		}
		again("left", x.name, 1, x.ch, "")
	}
	if amUnits(s, false) != "a1:a1u1,a1:a1u1" {
		t.Fatalf("members: %s", amUnits(s, false))
	}
	// Someone who is not in it changes nothing.
	s.handleGroupDisband(&GroupDisband{Channel: ch, User: "a1u3"}, p["a1u3"])
	if s.groupMgr.adhocInfo(channelKey("a1", ch)) == nil {
		t.Fatal("a non-member ended the group")
	}
	// Ended: nobody is told of it any more.
	s.handleGroupDisband(&GroupDisband{Channel: ch, User: "a1u1"}, p["a1u1"])
	again("ended", "a1u1", 1, ch, "")
}

// Another account that takes a member's callsign is not told of the group.
func TestAdhocGroupNotAnnouncedToAnotherAccount(t *testing.T) {
	s, sink := xServer(t)
	lead := xPhoneOn(t, s, sink, "a1", "lead", 1, true)
	sign := func(acct, callsign string, port int) *net.UDPAddr {
		if s.users[userKey("a1", acct)] == nil {
			addUser(s, "a1", acct, "pw-"+acct+"-123")
		}
		a := udp(port)
		mustLogin(t, s, sink, a, acct, "a1", "pw-"+acct+"-123")
		join(s, a, callsign, 1)
		return a
	}
	r := sign("acct7", "Rescue7", 8451)
	createGroup(s, lead, "lead", "Team", "Rescue7")
	ch := s.groupMgr.adhocGroupList()[0]["channel"].(int)
	s.handleGroupInviteResponse(&GroupInviteResponse{Channel: ch, User: "Rescue7", Accept: true}, r)
	s.handleLeave(r)
	sink.reset()
	if other := sign("acct8", "Rescue7", 8452); switches(sink, other, ch) != "" {
		t.Fatal("another account under the callsign was given the group")
	} else {
		s.handleLeave(other)
	}
	sink.reset()
	if back := sign("acct7", "Rescue7", 8453); switches(sink, back, ch) != "+Team" {
		t.Fatal("the member did not get its group back")
	}
}
