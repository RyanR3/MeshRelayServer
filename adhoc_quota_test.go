// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

func adhocServer(t *testing.T) (*Server, *secSink, *net.UDPAddr) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "unit1", "pw-unit1")
	a := udp(6301)
	mustLogin(t, s, sink, a, "unit1", "a1", "pw-unit1")
	s.handleJoin(&JoinPacket{Username: "unit1", Channel: 1}, a)
	return s, sink, a
}

// One user cannot take the whole 50-98 block with ad-hoc groups.
func TestAdhocGroupsHaveAQuota(t *testing.T) {
	s, _, a := adhocServer(t)
	for i := 0; i < 60; i++ {
		s.handleGroupCreateAdhoc(&GroupCreateAdhoc{Creator: "unit1", GroupName: "g" + itoa(i)}, a)
	}
	if n := len(s.groupMgr.adhocGroupList()); n > adhocMaxPerAccount {
		t.Fatalf("one user holds %d ad-hoc groups", n)
	}
	s.mu.Lock()
	ch := s.pickMutualAidChannel()
	s.mu.Unlock()
	if ch < 0 {
		t.Fatal("no channel left for a mutual-aid link")
	}
}

// A group nobody joins is dissolved, and the super admin can dissolve any.
func TestAdhocGroupsAreReleased(t *testing.T) {
	s, _, a := adhocServer(t)
	s.handleGroupCreateAdhoc(&GroupCreateAdhoc{Creator: "unit1", GroupName: "lonely"}, a)
	s.groupMgr.mu.Lock()
	for _, g := range s.groupMgr.adhoc {
		g.createdAt = time.Now().Add(-adhocNoJoinExpire - time.Minute)
	}
	s.groupMgr.mu.Unlock()
	s.groupMgr.Tick()
	if n := len(s.groupMgr.adhocGroupList()); n != 0 {
		t.Fatalf("%d unjoined groups survived", n)
	}
	s.handleGroupCreateAdhoc(&GroupCreateAdhoc{Creator: "unit1", GroupName: "x"}, a)
	list := s.groupMgr.adhocGroupList()
	if len(list) != 1 {
		t.Fatal("group not created")
	}
	r := mux.NewRouter()
	r.HandleFunc("/adhoc-groups/{agency}/{channel}", s.handleDissolveAdhocGroup).Methods("DELETE")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("DELETE", "/adhoc-groups/a1/"+itoa(list[0]["channel"].(int)), nil))
	if rec.Code != http.StatusOK || len(s.groupMgr.adhocGroupList()) != 0 {
		t.Fatalf("dissolve: %d, %d left", rec.Code, len(s.groupMgr.adhocGroupList()))
	}
}

// An accept (0x29) without an invitation does not join a private group,
// for a user of the same agency or of a mutual-aid partner.
func TestUninvitedAcceptIsRefused(t *testing.T) {
	s, sink, a := adhocServer(t)
	s.mutualAidLinks["l"] = &MutualAidLink{ID: "l", Agencies: []string{"a1", "a2"}, Channel: 1, Active: true}
	addUser(s, "a1", "unit2", "pw-unit2")
	addUser(s, "a1", "unit3", "pw-unit3")
	addUser(s, "a2", "peer", "pw-peer")
	u2, u3, peer := udp(6302), udp(6303), udp(6304)
	mustLogin(t, s, sink, u2, "unit2", "a1", "pw-unit2")
	mustLogin(t, s, sink, u3, "unit3", "a1", "pw-unit3")
	mustLogin(t, s, sink, peer, "peer", "a2", "pw-peer")
	s.handleJoin(&JoinPacket{Username: "unit2", Channel: 1}, u2)
	s.handleJoin(&JoinPacket{Username: "unit3", Channel: 1}, u3)
	s.handleJoin(&JoinPacket{Username: "peer", Channel: 5}, peer)
	s.handleGroupCreateAdhoc(&GroupCreateAdhoc{Creator: "unit1", GroupName: "private", Members: []string{"unit2"}}, a)
	ch := s.groupMgr.adhocGroupList()[0]["channel"].(int)
	key := channelKey("a1", ch)
	s.handleGroupInviteResponse(&GroupInviteResponse{Channel: ch, User: "unit3", Accept: true}, u3)
	s.handleGroupInviteResponse(&GroupInviteResponse{Channel: ch, User: "peer", Accept: true}, peer)
	for _, m := range s.groupMgr.adhocMembersOf(key) {
		if m == "unit3" || m == "peer" {
			t.Fatalf("uninvited %q joined the group", m)
		}
	}
	s.handleGroupInviteResponse(&GroupInviteResponse{Channel: ch, User: "unit2", Accept: true}, u2)
	found := false
	for _, m := range s.groupMgr.adhocMembersOf(key) {
		found = found || m == "unit2"
	}
	if !found {
		t.Fatal("the invited member could not join")
	}
}
