// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// R-B3: JOINs under ever new callsigns do not grow the last-channel list
// (or the server) without bound.
func TestRB3NewCallsignsDoNotGrowLastChannels(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "unit1", "pw-unit1")
	a := udp(7201)
	mustLogin(t, s, sink, a, "unit1", "a1", "pw-unit1")
	for i := 0; i < 3000; i++ {
		s.handleJoin(&JoinPacket{Username: "rot" + itoa(i), Channel: 1}, a)
	}
	if n := len(s.lastChannel); n > defaultMaxUnitsPerAccount+1 {
		t.Fatalf("%d last-channel entries after a JOIN flood from one account", n)
	}
	// The account's own name is never held back by the new-callsign rate.
	s.handleJoin(&JoinPacket{Username: "unit1", Channel: 2}, a)
	if c := s.clients[userKey("a1", "unit1")]; c == nil || c.Channel != 2 {
		t.Fatal("the account's own callsign was refused after a flood")
	}
	// Past the rate, the per-account bound still holds.
	now := time.Now()
	s.mu.Lock()
	for i := 0; i < 3000; i++ {
		s.rememberLastChannelLocked(userKey("a1", "x"+itoa(i)), 1, userKey("a1", "unit1"), now.Add(time.Duration(i)))
	}
	n := len(s.lastChannel)
	s.mu.Unlock()
	if n > lastChannelsPerAccount+1 {
		t.Fatalf("%d last-channel entries for one account", n)
	}
	// Idle entries expire; the account's own name stays.
	s.mu.Lock()
	s.rememberLastChannelLocked(userKey("a1", "unit1"), 3, userKey("a1", "unit1"), now)
	s.pruneLastChannelsLocked(now.Add(lastChannelsIdle + time.Hour))
	_, kept := s.lastChannel[userKey("a1", "unit1")]
	left := len(s.lastChannel)
	s.mu.Unlock()
	if !kept || left != 1 {
		t.Fatalf("after expiry: account name kept %v, %d entries left", kept, left)
	}
}

// R-B3: an oversized last_channels.json from an older server is cut down
// at start-up, keeping every account's own name.
func TestRB3OversizedFileIsPrunedOnLoad(t *testing.T) {
	s, _ := newSecTestServer(t)
	dir := t.TempDir()
	wd, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(wd)
	m := map[string]int{}
	for i := 0; i < lastChannelsOthers+5000; i++ {
		m[userKey("a1", "junk"+itoa(i))] = 1
	}
	m[userKey("a1", "zzunit")] = 7
	m[userKey("a1", "Engine 5")] = 4
	data, _ := json.Marshal(m)
	os.WriteFile(filepath.Join(dir, "last_channels.json"), data, 0o600)
	addUser(s, "a1", "zzunit", "pw")
	s.loadLastChannels()
	s.pruneLastChannelsAfterLoad()
	if n := len(s.lastChannel); n > lastChannelsOthers+1 {
		t.Fatalf("%d entries kept", n)
	}
	if s.lastChannel[userKey("a1", "zzunit")] != 7 {
		t.Fatal("an account's own entry was lost")
	}
	if s.lastChannel[userKey("a1", "Engine 5")] != 4 {
		t.Fatal("a real unit's entry was lost")
	}
}

// S-B7: one agency filling the remembered-callsign list pushes out its own
// oldest names, not other agencies'; an oversized file is cut from the
// agency with the most names first.
func TestSB7LastChannelsFairPerAgency(t *testing.T) {
	s, _ := newSecTestServer(t)
	s.lastChannelMeta = map[string]lastChannelMeta{}
	old := time.Now().Add(-time.Hour)
	for i := 0; i < 10; i++ {
		k := userKey("a1", "Squad "+itoa(60+i))
		s.lastChannel[k] = 1
		s.lastChannelMeta[k] = lastChannelMeta{at: old}
	}
	for i := 0; i < lastChannelsOthers-10; i++ {
		k := userKey("a2", "x"+itoa(i))
		s.lastChannel[k] = 1
		s.lastChannelMeta[k] = lastChannelMeta{at: time.Now()}
	}
	s.mu.Lock()
	s.rememberLastChannelLocked(userKey("a2", "new-one"), 1, "a2:flood", time.Now())
	s.mu.Unlock()
	for i := 0; i < 10; i++ {
		if _, ok := s.lastChannel[userKey("a1", "Squad "+itoa(60+i))]; !ok {
			t.Fatal("another agency's remembered name was pushed out by a flooding agency")
		}
	}

	// An oversized file from an older server.
	s2, _ := newSecTestServer(t)
	for i := 0; i < 25000; i++ {
		s2.lastChannel[userKey("a2", "!"+itoa(i))] = 1
	}
	for _, n := range []string{"Squad 61", "Engine 51", "Rescue 9"} {
		s2.lastChannel[userKey("a1", n)] = 1
	}
	s2.mu.Lock()
	s2.pruneLastChannelsLocked(time.Now())
	s2.mu.Unlock()
	for _, n := range []string{"Squad 61", "Engine 51", "Rescue 9"} {
		if _, ok := s2.lastChannel[userKey("a1", n)]; !ok {
			t.Fatalf("%q was dropped when an oversized file was cut", n)
		}
	}
	if len(s2.lastChannel) > lastChannelsOthers {
		t.Fatalf("%d entries kept", len(s2.lastChannel))
	}
}
