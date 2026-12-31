// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// asRig: amRig with its groups saved: "Team" of a1u1 with a1u2, on channel ch.
func asRig(t *testing.T) (*Server, *secSink, map[string]*net.UDPAddr, http.Handler, int, string) {
	t.Helper()
	s, sink, p, h, ch, id := amRig(t)
	s.loadAdhocGroups() // no file yet
	if s.groupMgr.file == "" || groupCount(s) != 1 {
		t.Fatalf("no file to save to, or %d groups", groupCount(s))
	}
	s.groupMgr.save(time.Now())
	return s, sink, p, h, ch, id
}

// asRestart: the server started again on the files of s, after prep.
func asRestart(t *testing.T, s *Server, prep func(n *Server)) (*Server, *secSink) {
	t.Helper()
	n, sink := newSecTestServer(t)
	n.config = s.config
	n.monIndex = map[int]map[string]struct{}{}
	n.users, n.agencies, n.mutualAidLinks = s.users, s.agencies, s.mutualAidLinks
	for id := range n.agencies {
		n.ensureAgencyChannels(id)
	}
	if prep != nil {
		prep(n)
	}
	n.loadAdhocGroups()
	return n, sink
}

// asRows: the channel rows addr was told to add (+) or take off (-).
func asRows(t *testing.T, sink *secSink, addr *net.UDPAddr) string {
	t.Helper()
	var out []string
	for _, p := range sink.take(addr) {
		if len(p) > 0 && p[0] == PacketTypeChannelSwitch {
			if len(p) < 8 {
				t.Fatalf("short channel packet % x", p)
			}
			out = append(out, map[bool]string{true: "+", false: "-"}[p[1] == 1]+itoa(int(binary.BigEndian.Uint32(p[2:6])))+" "+string(p[8:]))
		}
	}
	return strings.Join(out, ",")
}

func asGroup(t *testing.T, s *Server) *adhocChannel {
	t.Helper()
	s.groupMgr.mu.Lock()
	defer s.groupMgr.mu.Unlock()
	if len(s.groupMgr.adhoc) != 1 {
		t.Fatalf("%d groups, want 1", len(s.groupMgr.adhoc))
	}
	for _, a := range s.groupMgr.adhoc {
		return a
	}
	return nil
}

func asSaved(t *testing.T, s *Server) string {
	t.Helper()
	b, err := os.ReadFile(s.adhocGroupsFile())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// After a restart the group is what it was, and each phone gets its row at
// its first JOIN without the user doing anything.
func TestAdhocGroupSurvivesRestart(t *testing.T) {
	s, _, p, h, ch, id := asRig(t)
	mustCode(t, doReq(h, "POST", fmt.Sprintf("/api/adhoc-groups/a1/%d/members", ch), "a1admin",
		`{"id":"`+id+`","members":[{"agency_id":"a1","username":"a1u3"},{"agency_id":"a2","username":"a2u1"}]}`), 200, "invite")
	amAccept(s, p, ch, "a2u1")
	s.groupMgr.save(time.Now())
	before := asGroup(t, s)
	if fi, err := os.Stat(s.adhocGroupsFile()); err != nil || fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("file mode %v %v", fi.Mode(), err)
	}

	n, sink := asRestart(t, s, nil)
	a := asGroup(t, n)
	if a.id != id || a.channel != ch || a.key != before.key || a.name != "Team" || a.createdBy != "a1u1" || a.creatorAcct != "a1:a1u1" ||
		a.groupType != before.groupType || !a.createdAt.Equal(before.createdAt) ||
		fmt.Sprint(a.memberKeys) != fmt.Sprint(before.memberKeys) || fmt.Sprint(a.invited) != fmt.Sprint(before.invited) {
		t.Fatalf("restored %+v\nwas %+v", a, before)
	}

	q := map[string]*net.UDPAddr{}
	want := "+" + itoa(ch) + " Team"
	for _, u := range []string{"a1u1", "a1u2", "a2u1", "a1u3", "a3u1"} {
		q[u] = xPhoneOn(t, n, sink, u[:2], u, 1, true)
		got := asRows(t, sink, q[u])
		if in := u != "a1u3" && u != "a3u1"; in != strings.Contains(got, want) {
			t.Fatalf("%s at its first JOIN: rows %q", u, got)
		}
	}
	// It works as before: heard on always listen, talked on when selected.
	n.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{ch}}, q["a1u2"])
	join(n, q["a2u1"], "a2u1", ch)
	join(n, q["a1u1"], "a1u1", ch)
	sink.reset()
	n.handleAudioPacket(rtpOpus("a1u1", 1), q["a1u1"])
	for u, hears := range map[string]int{"a1u2": 1, "a2u1": 1, "a1u3": 0, "a3u1": 0} {
		if got := len(parseAudio(sink.take(q[u]))); got != hears {
			t.Fatalf("%s heard %d, want %d", u, got, hears)
		}
	}
	// An invite still open is good after the restart.
	n.handleGroupInviteResponse(&GroupInviteResponse{Channel: ch, User: "a1u3", Accept: true}, q["a1u3"])
	if !strings.Contains(amUnits(n, false), "a1:a1u3") {
		t.Fatalf("open invite: %s", amUnits(n, false))
	}
	// The maker still is the maker, and the end is saved.
	n.handleGroupDisband(&GroupDisband{Channel: ch, User: "a1u1"}, q["a1u1"])
	if groupCount(n) != 0 || !strings.Contains(asRows(t, sink, q["a2u1"]), "-"+itoa(ch)) {
		t.Fatal("Remove group by the maker did nothing, or a partner's member was not told")
	}
	n.groupMgr.save(time.Now())
	if m, _ := asRestart(t, n, nil); groupCount(m) != 0 {
		t.Fatal("a removed group is back after a restart")
	}
}

// A phone that reconnects straight onto the group's channel is let on.
func TestAdhocRestartWithPhoneOnTheGroup(t *testing.T) {
	s, _, _, _, ch, _ := asRig(t)
	n, sink := asRestart(t, s, nil)
	a := xPhoneOn(t, n, sink, "a1", "a1u2", ch, true)
	n.mu.RLock()
	c := n.clients["a1:a1u2"]
	n.mu.RUnlock()
	if c == nil || c.Channel != ch || strings.Contains(asRows(t, sink, a), "-") {
		t.Fatalf("not on the group's channel: %+v", c)
	}
}

// asOff: name's unit times out.
func asOff(t *testing.T, s *Server, agency, name string) {
	t.Helper()
	s.mu.Lock()
	s.clients[userKey(agency, name)].LastHeartbeat = time.Now().Add(-time.Hour)
	s.mu.Unlock()
	s.checkHeartbeats()
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.clients[userKey(agency, name)] != nil {
		t.Fatalf("%s is still on", name)
	}
}

// Only "Remove group" is leaving: whatever else takes every member away from
// the group's channel, they stay members and have the row at the next JOIN.
func TestAdhocOnlyRemovingItIsLeaving(t *testing.T) {
	const all = "a1:a1u1,a1:a1u2,a2:a2u1"
	admin := func(h http.Handler, name, what string) {
		rec := doReq(h, "POST", "/api/users/"+name+"/"+what+"?agency="+name[:2], "super", `{}`)
		mustCode(t, rec, 200, what)
	}
	for what, away := range map[string]func(s *Server, p map[string]*net.UDPAddr, h http.Handler, u string){
		"signed out":         func(s *Server, p map[string]*net.UDPAddr, _ http.Handler, u string) { s.handleLeave(p[u]) },
		"connection lost":    func(s *Server, _ map[string]*net.UDPAddr, _ http.Handler, u string) { asOff(t, s, u[:2], u) },
		"on another channel": func(s *Server, p map[string]*net.UDPAddr, _ http.Handler, u string) { join(s, p[u], u, 1) },
		"disabled, then enabled": func(_ *Server, _ map[string]*net.UDPAddr, h http.Handler, u string) {
			admin(h, u, "disable")
			admin(h, u, "enable")
		},
		"signed out by an admin": func(s *Server, _ map[string]*net.UDPAddr, h http.Handler, u string) { admin(h, u, "sign-out-phones") },
	} {
		t.Run(what, func(t *testing.T) {
			s, sink, p, h, ch, id := asRig(t)
			mustCode(t, doReq(h, "POST", fmt.Sprintf("/api/adhoc-groups/a1/%d/members", ch), "a1admin", `{"id":"`+id+`","members":[{"agency_id":"a2","username":"a2u1"}]}`), 200, "invite")
			amAccept(s, p, ch, "a2u1")
			for _, u := range []string{"a1u1", "a1u2", "a2u1"} {
				join(s, p[u], u, ch)
			}
			for _, u := range []string{"a1u2", "a2u1", "a1u1"} {
				away(s, p, h, u)
				s.mu.RLock()
				c := s.clients[userKey(u[:2], u)]
				s.mu.RUnlock()
				if (c != nil) != (what == "on another channel") {
					t.Fatalf("%s: unit %+v", u, c)
				}
			}
			s.adhocPrune()
			if groupCount(s) != 1 || amUnits(s, false) != all {
				t.Fatalf("%d groups, members %q", groupCount(s), amUnits(s, false))
			}
			// Back, from another phone or address: the row is there.
			for _, u := range []string{"a1u1", "a1u2", "a2u1"} {
				if got := asRows(t, sink, xPhoneOn(t, s, sink, u[:2], u, 1, true)); !strings.Contains(got, "+"+itoa(ch)+" Team") {
					t.Fatalf("%s is back: rows %q", u, got)
				}
			}
		})
	}
}

// A member that removes the group is out of it; the others stay. When the
// last one does, or is taken out by an admin, the group ends at once.
func TestAdhocLastMemberRemovesIt(t *testing.T) {
	s, sink, p, _, ch, _ := asRig(t)
	s.handleGroupDisband(&GroupDisband{Channel: ch, User: "a1u2"}, p["a1u2"])
	if groupCount(s) != 1 || amUnits(s, false) != "a1:a1u1" {
		t.Fatalf("members %s", amUnits(s, false))
	}
	sink.reset()
	join(s, p["a1u2"], "a1u2", 2)
	if got := asRows(t, sink, p["a1u2"]); strings.Contains(got, "Team") {
		t.Fatalf("back without an invite: %q", got)
	}

	for _, admin := range []bool{false, true} {
		s, _, p, h, ch, id := asRig(t)
		s.mu.Lock()
		delete(s.users, "a1:a1u1")
		s.mu.Unlock()
		s.adhocPrune()
		if amUnits(s, false) != "a1:a1u2" {
			t.Fatalf("the maker's account is gone: %s", amUnits(s, false))
		}
		if admin {
			mustCode(t, doReq(h, "POST", fmt.Sprintf("/api/adhoc-groups/a1/%d/members/remove", ch), "a1admin", `{"id":"`+id+`","agency_id":"a1","username":"a1u2"}`), 200, "remove")
		} else {
			s.handleGroupDisband(&GroupDisband{Channel: ch, User: "a1u2"}, p["a1u2"])
		}
		if groupCount(s) != 0 {
			t.Fatalf("admin=%v: a group with no member is still there", admin)
		}
	}
}

// Members that are off count as members, not as listening.
func TestAdhocOfflineMembersDoNotListen(t *testing.T) {
	s, sink, p, _, ch, _ := asRig(t)
	join(s, p["a1u1"], "a1u1", ch)
	join(s, p["a1u2"], "a1u2", ch)
	listening := func() int {
		_, rows := s.dispatchDirectory("a1")
		for _, r := range rows {
			if r.Channel == ch && r.Listening != nil {
				return *r.Listening
			}
		}
		return -1
	}
	if n := listening(); n != 2 {
		t.Fatalf("%d listening, want 2", n)
	}
	asOff(t, s, "a1", "a1u2")
	if n := listening(); n != 1 {
		t.Fatalf("%d listening with one off, want 1", n)
	}
	s.mu.RLock()
	seen := fmt.Sprint(s.channelMembersLocked(s.clients["a1:a1u1"], ch, time.Now()))
	s.mu.RUnlock()
	if strings.Contains(seen, "a1u2") {
		t.Fatalf("an offline member is on the channel's list: %s", seen)
	}
	sink.reset()
	s.handleAudioPacket(rtpOpus("a1u1", 1), p["a1u1"]) // to nobody: no trouble
	if g := s.groupMgr.adhocGroupList(); g[0]["members"] != 2 {
		t.Fatalf("%v members", g[0]["members"])
	}
	s.handleLeave(p["a1u1"])
	if n := listening(); n != 0 {
		t.Fatalf("%d listening with all off", n)
	}
	// Its maker's limit still counts it.
	a := xPhoneOn(t, s, sink, "a1", "a1u1", 1, true)
	createGroup(s, a, "a1u1", "B")
	createGroup(s, a, "a1u1", "C")
	sink.reset()
	createGroup(s, a, "a1u1", "D")
	if got := strings.Join(serverTexts(sink, a), "|"); groupCount(s) != 3 || !strings.Contains(got, `"Team"`) {
		t.Fatalf("%d groups, told %q", groupCount(s), got)
	}
}

// The user changes the callsign in the app: still in the group when the login
// has one phone, whether or not the group's channel was selected.
func TestAdhocFollowsTheUsersCallsign(t *testing.T) {
	s, sink, _, _, ch, _ := asRig(t)
	_, key := enrollSecure(t, s, sink, 8611, "a1u1", "a1")
	addr := udp(8612)
	mustLogin(t, s, sink, addr, "a1u1", "a1", key)
	join(s, addr, "a1u1", ch)
	s.handleLeave(addr)
	addr = udp(8613)
	mustLogin(t, s, sink, addr, "a1u1", "a1", key)
	sink.reset()
	join(s, addr, "medic nine", 1)
	if got := asRows(t, sink, addr); !strings.Contains(got, "+"+itoa(ch)+" Team") || amUnits(s, false) != "a1:a1u2,a1:medic nine" {
		t.Fatalf("rows %q, members %s", got, amUnits(s, false))
	}

	// A login several phones share: another phone is another unit.
	s, sink, p, _, _, _ := asRig(t)
	enrollSecure(t, s, sink, 8614, "a1u2", "a1")
	s.handleLeave(p["a1u2"])
	_, key = enrollSecure(t, s, sink, 8615, "a1u2", "a1")
	addr = udp(8616)
	mustLogin(t, s, sink, addr, "a1u2", "a1", key)
	join(s, addr, "truck two", 1)
	if amUnits(s, false) != "a1:a1u1,a1:a1u2" {
		t.Fatalf("members %s", amUnits(s, false))
	}
}

// The number has another use by now: the group gets another one.
func TestAdhocRestartNumberTaken(t *testing.T) {
	s, _, _, _, ch, id := asRig(t)
	n, sink := asRestart(t, s, func(n *Server) {
		n.mutualAidLinks["l9"] = &MutualAidLink{ID: "l9", Agencies: []string{"a1", "a2"}, Channel: ch, ChannelName: "MA new", Active: true}
	})
	a := asGroup(t, n)
	if a.channel == ch || a.id != id || a.key != channelKey("a1", a.channel) || n.channels[a.key] == nil {
		t.Fatalf("not moved: %+v", a)
	}
	if got := asRows(t, sink, xPhoneOn(t, n, sink, "a1", "a1u2", 1, true)); !strings.Contains(got, "+"+itoa(a.channel)+" Team") {
		t.Fatalf("rows %q", got)
	}
	n.groupMgr.save(time.Now())
	if m, _ := asRestart(t, n, nil); asGroup(t, m).channel != a.channel {
		t.Fatal("the new number was not saved")
	}

	// No number is free: the group ends, the link keeps its channel.
	delete(s.mutualAidLinks, "l9")
	full, _ := asRestart(t, s, func(n *Server) {
		for c := 50; c <= 98; c++ {
			id := "x" + itoa(c)
			n.mutualAidLinks[id] = &MutualAidLink{ID: id, Agencies: []string{"a1", "a2"}, Channel: c, Active: true}
		}
	})
	if groupCount(full) != 0 {
		t.Fatal("two uses of one number")
	}
}

func TestAdhocDamagedFile(t *testing.T) {
	s, _, _, _, _, _ := asRig(t)
	bad := asSaved(t, s)[:40]
	if err := os.WriteFile(s.adhocGroupsFile(), []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	n, sink := asRestart(t, s, nil)
	if groupCount(n) != 0 {
		t.Fatal("groups from a damaged file")
	}
	aside, _ := filepath.Glob(s.adhocGroupsFile() + ".damaged-*")
	if len(aside) != 1 {
		t.Fatalf("copies: %v", aside)
	}
	if b, _ := os.ReadFile(aside[0]); string(b) != bad {
		t.Fatalf("copy holds %q", b)
	}
	// New groups are made and saved.
	a := xPhoneOn(t, n, sink, "a1", "a1u1", 1, true)
	createGroup(n, a, "a1u1", "Fresh")
	n.groupMgr.save(time.Now())
	if !strings.Contains(asSaved(t, n), `"Fresh"`) {
		t.Fatal("not saved after a damaged file")
	}

	// Single entries that make no sense are left out; the good one stays.
	good := asSaved(t, n)
	i := strings.Index(good, "[") + 1
	os.WriteFile(n.adhocGroupsFile(), []byte(good[:i]+`{"id":"q","agency_id":"a1","channel":3,"name":"low","members":[{"agency_id":"a1","username":"a1u1"}]},{"id":"","agency_id":"a1","channel":60},`+good[i:]), 0o600)
	m, _ := asRestart(t, n, nil)
	if g := asGroup(t, m); g.name != "Fresh" {
		t.Fatalf("kept %q", g.name)
	}
}

// Accounts and agencies that went away while the server was off, or on.
func TestAdhocGoneAccountsAndAgencies(t *testing.T) {
	s, _, _, _, ch, _ := asRig(t)
	s.users["a1:a1u2"].Disabled = &AccountDisabled{} // disabled: stays
	n, _ := asRestart(t, s, nil)
	if got := amUnits(n, false); got != "a1:a1u1,a1:a1u2" {
		t.Fatalf("a disabled account: %s", got)
	}

	// Deleted while the server ran, and made again: not in the group.
	n.mu.Lock()
	delete(n.users, "a1:a1u2")
	n.mu.Unlock()
	n.adhocPrune()
	if got := amUnits(n, false); got != "a1:a1u1" {
		t.Fatalf("a deleted account: %s", got)
	}
	addUser(n, "a1", "a1u2", "a1u2-password-123")
	n.groupMgr.save(time.Now())

	// The users file could not be read: nobody is gone.
	b, _ := asRestart(t, n, func(n *Server) {
		n.users = map[string]*UserAccount{}
		n.config = &Config{UsersFile: s.config.UsersFile, AgenciesFile: s.config.AgenciesFile, WebAdminsFile: s.config.WebAdminsFile}
		blockedWrites.Store(storeKey(n.config.UsersFile), &damagedStore{Path: n.config.UsersFile})
		blockedCount.Add(1)
	})
	blockedWrites.Delete(storeKey(s.config.UsersFile))
	blockedCount.Add(-1)
	if got := amUnits(b, false); got != "a1:a1u1" {
		t.Fatalf("damaged users file: %q", got)
	}

	// The maker's account is gone: the others keep the group, nobody owns it.
	s2, _, p2, h2, ch2, _ := asRig(t)
	s2.mu.Lock()
	delete(s2.users, "a1:a1u1")
	s2.mu.Unlock()
	s2.adhocPrune()
	if a := asGroup(t, s2); a.creatorAcct != adhocNoAccount || amUnits(s2, false) != "a1:a1u2" {
		t.Fatalf("maker gone: %+v", a)
	}
	addUser(s2, "a1", "a1u1", "a1u1-password-123")
	s2.handleGroupDisband(&GroupDisband{Channel: ch2, User: "a1u1"}, p2["a1u1"])
	if groupCount(s2) != 1 {
		t.Fatal("a new account under the maker's name removed the group")
	}
	mustCode(t, doReq(h2, "DELETE", "/api/adhoc-groups/a1/"+itoa(ch2), "a1admin", ""), 200, "admin removes it")

	// The agency is gone: so is its group.
	n2, _ := asRestart(t, n, func(n *Server) { delete(n.agencies, "a1") })
	if groupCount(n2) != 0 {
		t.Fatalf("group on ch %d of an agency that is gone", ch)
	}
}

// A login renamed on the dashboard: its phone is in the group under the new
// name. Moved to another agency it is out.
func TestAdhocMemberRenamedAndMoved(t *testing.T) {
	s, sink, _, h, ch, _ := asRig(t)
	_, key := enrollSecure(t, s, sink, 8601, "a1u1", "a1")
	mustCode(t, doReq(h, "PUT", "/api/users/a1u1?agency=a1", "super", `{"new_username":"a1new"}`), 200, "rename")
	a := asGroup(t, s)
	if a.creatorAcct != "a1:a1new" {
		t.Fatalf("maker's account %q", a.creatorAcct)
	}
	s.adhocPrune()
	s.groupMgr.save(time.Now())
	// Its phone signs in with its key, first under the callsign it still has,
	// then under the new one.
	addr := udp(8602)
	if ok, msg := loginWith(t, s, sink, addr, "a1u1", "a1", key); !ok {
		t.Fatal(msg)
	}
	for _, name := range []string{"a1u1", "a1new"} {
		sink.reset()
		join(s, addr, name, 1)
		if got := asRows(t, sink, addr); !strings.Contains(got, "+"+itoa(ch)+" Team") {
			t.Fatalf("rows as %s after the rename %q, members %s", name, got, amUnits(s, false))
		}
	}
	if got := amUnits(s, false); got != "a1:a1new,a1:a1u2" {
		t.Fatalf("members %s", got)
	}
	s.handleGroupDisband(&GroupDisband{Channel: ch, User: "a1new"}, addr)
	if groupCount(s) != 0 {
		t.Fatal("the renamed maker cannot remove the group")
	}

	s, _, _, h, _, _ = asRig(t)
	mustCode(t, doReq(h, "PUT", "/api/users/a1u2?agency=a1", "super", `{"new_agency_id":"a2"}`), 200, "move")
	s.adhocPrune()
	if got := amUnits(s, false); got != "a1:a1u1" {
		t.Fatalf("after a move: %s", got)
	}
}

func TestAdhocSaveRetriesAndShutdownSaves(t *testing.T) {
	s, _, p, _, _, _ := asRig(t)
	file, now := s.groupMgr.file, time.Now()
	s.groupMgr.file = filepath.Join(filepath.Dir(file), "missing", "adhoc_groups.json")
	createGroup(s, p["a1u1"], "a1u1", "Second")
	s.groupMgr.save(now)
	if !s.groupMgr.saveFailed || !s.groupMgr.dirty {
		t.Fatal("a failed write is not kept for later")
	}
	s.groupMgr.file = file
	s.groupMgr.save(now.Add(time.Second)) // too soon
	if strings.Contains(asSaved(t, s), "Second") {
		t.Fatal("tried again at once")
	}
	s.shutdown = make(chan struct{})
	s.Shutdown()
	if !strings.Contains(asSaved(t, s), "Second") || s.groupMgr.saveFailed {
		t.Fatal("not saved at shutdown")
	}
}

// Whoever runs into a limit is told which groups and what to do.
func TestAdhocLimitTexts(t *testing.T) {
	s, sink, p := inviteRig(t)
	for _, n := range []string{"One", "Two", "Three", "Four"} {
		createGroup(s, p["a1u1"], "a1u1", n)
	}
	got := strings.Join(serverTexts(sink, p["a1u1"]), "|")
	for _, w := range []string{"Group not created", `"One", "Three", "Two"`, "Remove group"} {
		if !strings.Contains(got, w) {
			t.Errorf("login limit: %q lacks %q", got, w)
		}
	}
	for i := 0; groupCount(s) < adhocMaxPerAgency; i++ {
		c := 80 + i
		s.groupMgr.CreateAdhoc(channelKey("a1", c), c, "g"+itoa(c), GroupTypePreconfigured, "a1u9")
	}
	sink.reset()
	createGroup(s, p["a1u2"], "a1u2", "Five")
	got = strings.Join(serverTexts(sink, p["a1u2"]), "|")
	for _, w := range []string{"Group not created", "your agency already has 10 groups", "ask an admin"} {
		if !strings.Contains(got, w) {
			t.Errorf("agency limit: %q lacks %q", got, w)
		}
	}
	if groupCount(s) != adhocMaxPerAgency {
		t.Fatalf("%d groups", groupCount(s))
	}
}

// Saving and tidying beside phones that JOIN, make and leave groups, accounts
// that come and go, and consoles that list: nothing waits for ever.
func TestAdhocSaveBesideEverything(t *testing.T) {
	s, _, p, h, ch, _ := asRig(t)
	stop := make(chan struct{})
	var busy sync.WaitGroup
	loop := func(fn func(i int)) {
		busy.Add(1)
		go func() {
			defer busy.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					fn(i)
				}
			}
		}()
	}
	loop(func(int) { join(s, p["a1u1"], "a1u1", ch); join(s, p["a1u1"], "a1u1", 1) })
	loop(func(int) { join(s, p["a1u2"], "a1u2", ch); amAccept(s, p, ch, "a1u2"); join(s, p["a1u2"], "a1u2", 1) })
	loop(func(int) {
		createGroup(s, p["a1u3"], "a1u3", "Short", "a1u2", "a2u1")
		for _, g := range s.groupMgr.adhocGroupList() {
			if g["name"] == "Short" {
				s.handleGroupDisband(&GroupDisband{Channel: g["channel"].(int), User: "a1u3"}, p["a1u3"])
			}
		}
	})
	loop(func(int) {
		s.mu.Lock()
		s.users["a1:temp"] = &UserAccount{Username: "temp", AgencyID: "a1", Role: "user"}
		s.mu.Unlock()
		s.mu.Lock()
		delete(s.users, "a1:temp")
		s.mu.Unlock()
		s.groupMgr.accountRenamed("a1:temp", "a1:temp2")
	})
	loop(func(int) { s.adhocPrune() })
	loop(func(int) { s.groupMgr.save(time.Now()) })
	mustFinish(t, "consoles and the dashboard beside saves", 60*time.Second, func() {
		for i := 0; i < 300; i++ {
			s.dispatchDirectory("")
			s.dispatchDirectory("a1")
			doReq(h, "GET", "/api/adhoc-groups", "a1admin", "")
		}
	})
	close(stop)
	mustFinish(t, "the phones", 20*time.Second, busy.Wait)
	if !strings.Contains(amUnits(s, false), "a1:a1u1,a1:a1u2") {
		t.Fatalf("members %s", amUnits(s, false))
	}
}

// A handset that gets another callsign while it is on the group is in it
// under the new one, and the group does not end over it.
func TestAdhocFollowsAHandsetsCallsign(t *testing.T) {
	s, sink, h, p := hsaServer(t)
	join(s, p.addr, "SD7U1", 1)
	createGroup(s, p.addr, "SD7U1", "Team")
	ch := s.groupMgr.adhocGroupList()[0]["channel"].(int)
	join(s, p.addr, "SD7U1", ch)
	hsaAssign(t, h, "jsmith", "SD7U1-SMITH")
	p.sendInner([]byte{PacketTypeLeave}) // asked to sign in again
	p = hsaSignIn(t, s, sink, 7820, "SD7U1", "handset-password-1", "SD7U1", "SD7U1-SMITH")
	if groupCount(s) != 1 || amUnits(s, false) != "a1:SD7U1-SMITH" {
		t.Fatalf("%d groups, members %s", groupCount(s), amUnits(s, false))
	}
	s.handleGroupDisband(&GroupDisband{Channel: ch, User: "SD7U1-SMITH"}, p.addr)
	if groupCount(s) != 0 {
		t.Fatal("the maker cannot remove it under the new callsign")
	}
}
