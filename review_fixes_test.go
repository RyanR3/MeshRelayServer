// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- 1: offsets on 32-bit builds, and a panic in a handler --------------------------

// catalogPageStart compares in 64 bits before converting: an offset of 2^31
// or more can never become a negative index (int is 32 bits on armv6/armv7
// and 386, where int(uint32(0x80000000)) is negative).
func TestCatalogHugeOffsetIsAnEmptyPage(t *testing.T) {
	for _, c := range []struct {
		off  uint32
		n    int
		want int
		ok   bool
	}{
		{0, 10, 0, true}, {9, 10, 9, true}, {10, 10, 0, false},
		{0x7fffffff, 10, 0, false}, {0x80000000, 10, 0, false}, {0xffffffff, 10, 0, false},
		{0, 0, 0, false}, {0x80000000, 1 << 30, 0, false},
	} {
		got, ok := catalogPageStart(c.off, c.n)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("catalogPageStart(%#x, %d) = %d, %v", c.off, c.n, got, ok)
		}
		// What a 32-bit build would see if the offset were converted first.
		if int32(c.off) < 0 && ok {
			t.Errorf("offset %#x would index from a negative position on a 32-bit build", c.off)
		}
	}
	s, sink, addrs := catalogServer(t)
	addDir(t, s, dirCreateSpec{Name: "One", Owner: "a1", TxPolicy: txEveryone})
	for _, off := range []uint32{0x80000000, 0xffffffff, 1} {
		r := fetchCatalog(t, s, sink, addrs["alice"], "alice", CatalogRequest{Offset: off})
		if r == nil || len(r.Entries) != 0 || r.Total != 1 || r.Offset != off {
			t.Fatalf("offset %#x: %+v", off, r)
		}
	}
}

// A panic in any packet handler is caught: logged, and the server goes on.
func TestPacketPanicIsRecovered(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.testPacketHook = func(data []byte) {
		if data[0] == PacketTypeHeartbeat {
			panic("handler bug")
		}
	}
	addr := udp(7500)
	for i := 0; i < 3; i++ {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("panic escaped handlePacket: %v", r)
				}
			}()
			s.handlePacket([]byte{PacketTypeHeartbeat, 0, 1, 'x'}, addr)
		}()
	}
	if _, logged := s.packetPanics.Load(PacketTypeHeartbeat); !logged {
		t.Fatal("the panic was not recorded")
	}
	// Other packets are still handled.
	s.testPacketHook = nil
	s.handlePacket(append([]byte{PacketTypeAuthChallengeReq}, []byte{0, 1, 'x', 0, 2, 'a', '1'}...), addr)
	_ = sink.take(addr)
}

// --- 2: (the gateway-exemption test lives in bridge_fixes_test.go) -------------

// --- 3: quotas and reuse of retired numbers ------------------------------------------

func TestDirQuotaAndRetiredReuse(t *testing.T) {
	s := newWebTestServer(t)
	s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	s.config.DirChannelsPerAgency = 3
	h := s.webHandler()
	for i := 0; i < 3; i++ {
		if r := doReq(h, "POST", "/api/my-agency/dir-channels", "fireadmin", fmt.Sprintf(`{"name":"C%d"}`, i)); r.Code != http.StatusOK {
			t.Fatalf("create %d: %d %s", i, r.Code, r.Body.String())
		}
	}
	if r := doReq(h, "POST", "/api/my-agency/dir-channels", "fireadmin", `{"name":"C4"}`); r.Code != http.StatusConflict {
		t.Fatalf("over the per-agency cap: %d", r.Code)
	}
	if r := doReq(h, "POST", "/api/dir-channels", "super", `{"name":"Admin made","owner_agency_id":"fire"}`); r.Code != http.StatusOK {
		t.Fatalf("server admin is not capped: %d", r.Code)
	}
	s.config.DirChannelsPerAgency = 500
	lines := strings.Repeat("x\n", dirAgencyBulkMax+1)
	if r := doReq(h, "POST", "/api/my-agency/dir-channels/bulk", "fireadmin", `{"lines":"`+strings.ReplaceAll(lines, "\n", `\n`)+`"}`); r.Code != http.StatusBadRequest {
		t.Fatalf("agency bulk over %d: %d", dirAgencyBulkMax, r.Code)
	}

	// Retired numbers: only when nothing never-used is left, 30 days on,
	// oldest first.
	s2 := newWebTestServer(t)
	s2.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	s2.mu.Lock()
	s2.dirInitLocked()
	for n := DirChannelMin; n <= DirChannelMax; n++ {
		d := &DirChannel{ID: fmt.Sprintf("x%d", n), Number: n, Name: "N", OwnerAgencyID: "fire", Enabled: true}
		s2.dirChannels[d.ID], s2.dirByNumber[n] = d, d
	}
	old := time.Now().Add(-40 * 24 * time.Hour).Format(time.RFC3339)
	older := time.Now().Add(-50 * 24 * time.Hour).Format(time.RFC3339)
	recent := time.Now().Add(-2 * 24 * time.Hour).Format(time.RFC3339)
	for _, r := range []dirRetired{{Number: 25010, DeletedAt: recent}, {Number: 25020, DeletedAt: old}, {Number: 25030, DeletedAt: older}} {
		d := s2.dirByNumber[r.Number]
		delete(s2.dirChannels, d.ID)
		delete(s2.dirByNumber, r.Number)
		s2.dirRetired = append(s2.dirRetired, r)
	}
	got := []int{s2.pickDirNumberLocked()}
	s2.dirByNumber[got[0]] = &DirChannel{Number: got[0]}
	got = append(got, s2.pickDirNumberLocked())
	s2.dirByNumber[got[1]] = &DirChannel{Number: got[1]}
	got = append(got, s2.pickDirNumberLocked())
	s2.mu.Unlock()
	if got[0] != 25030 || got[1] != 25020 || got[2] != 0 {
		t.Fatalf("retired reuse order %v, want 25030, 25020, then none (25010 retired 2 days ago)", got)
	}
	// While a never-used number exists, a retired one is never taken.
	s3 := newWebTestServer(t)
	s3.mu.Lock()
	s3.dirRetired = []dirRetired{{Number: DirChannelMin, DeletedAt: older}}
	n := s3.pickDirNumberLocked()
	s3.mu.Unlock()
	if n != DirChannelMin+1 {
		t.Fatalf("picked %d while never-used numbers remain", n)
	}
}

// --- 4: the always-listen index forgets departed clients -----------------------------

func TestMonitorIndexEmptiesAfterLeaving(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.monIndex = map[int]map[string]struct{}{}
	for i := 0; i < 20; i++ {
		addUser(s, "a1", fmt.Sprintf("u%d", i), "password-123456")
	}
	for cycle := 0; cycle < 5; cycle++ {
		for i := 0; i < 20; i++ {
			a := &net.UDPAddr{IP: net.IPv4(10, 0, 5, byte(i)), Port: 8000 + cycle}
			name := fmt.Sprintf("u%d", i)
			loginWith(t, s, sink, a, name, "a1", "password-123456", 0)
			join(s, a, name, i%3)
			s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{1, 50, 100, DirChannelMin + i}}, a)
			s.handleLeave(a)
		}
	}
	if len(s.monIndex) != 0 {
		t.Fatalf("index keeps %d channel(s) after every client left", len(s.monIndex))
	}
	// Numbers no channel kind can sit on are dropped; every real kind kept.
	a := udp(8100)
	loginWith(t, s, sink, a, "u0", "a1", "password-123456", 0)
	join(s, a, "u0", 0)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{1, 500, 30000, -1, 50, 99, 100, 150, 10000, 15000, 20000, 25000, 1}}, a)
	got := s.clients[userKey("a1", "u0")].MonitoredChannels
	if fmt.Sprint(got) != "[1 50 99 100 150 10000 15000 20000 25000]" {
		t.Fatalf("monitor list kept %v", got)
	}
	// A kicked client (bridge delete path) leaves no index entry either.
	s.mu.Lock()
	s.dropClientLocked(userKey("a1", "u0"))
	s.mu.Unlock()
	if len(s.monIndex) != 0 {
		t.Fatal("dropping a client left index entries")
	}
}

// --- 5: presence does not cross agencies on shared reach -------------------------------

// The LMR share-all half of this lives in bridge_fixes_test.go
// (TestPresenceNotRelayedAcrossShareAll).
func TestPresenceNotRelayedOnSharedChannel(t *testing.T) {
	// A shared channel: no presence across agencies at all, audio still.
	ds, sink, d, ph := dirSetup(t)
	ds.mu.Lock()
	d.TxPolicy = txEveryone
	ds.mu.Unlock()
	ds.handleHeartbeat(&HeartbeatPacket{Username: "alice", Flags: HeartbeatFlagCatalog}, ph["alice"].addr)
	if sink.countType(ph["bob"].addr, PacketTypeHeartbeat) != 0 {
		t.Fatal("presence crossed agencies on a shared channel")
	}
	ds.handleAudioPacket(rtpOpus("alice", 9), ph["alice"].addr)
	if u, _ := audioCount(sink.take(ph["bob"].addr)); u != 1 {
		t.Fatal("audio stopped crossing agencies on a shared channel")
	}
}

// --- 6: channel text on a shared channel follows the talk rules -------------------------

func TestDirChannelTextFollowsTalkRules(t *testing.T) {
	s, sink, d, ph := dirSetup(t)
	texts := func(a *net.UDPAddr, from string) int {
		n := 0
		for _, p := range sink.take(a) {
			if p[0] == PacketTypeText && strings.Contains(string(p), from) {
				n++
			}
		}
		return n
	}
	// bob (a2) is listen only here.
	s.handleTextPacket(&TextMessagePacket{Sender: "bob", Content: "hello"}, ph["bob"].addr)
	s.handleTextPacket(&TextMessagePacket{Sender: "bob", Content: "again"}, ph["bob"].addr)
	if texts(ph["alice"].addr, "hello") != 0 {
		t.Fatal("a listen-only phone's text was relayed")
	}
	if n := texts(ph["bob"].addr, "Server"); n != 1 {
		t.Fatalf("the sender was told %d times, want once", n)
	}
	// eve's agency is not reached.
	s.handleTextPacket(&TextMessagePacket{Sender: "eve", Content: "x"}, ph["eve"].addr)
	if texts(ph["alice"].addr, "eve") != 0 {
		t.Fatal("an unreached agency's text was relayed")
	}
	// alice may talk: her text reaches the other agency.
	s.handleTextPacket(&TextMessagePacket{Sender: "alice", Content: "status"}, ph["alice"].addr)
	if texts(ph["bob"].addr, "status") != 1 {
		t.Fatal("a permitted phone's text did not reach the other agency")
	}
	// A guest of a1 where guests may not talk.
	exp := time.Now().Add(time.Hour)
	s.users[userKey("a1", "alice")].GuestExpiresAt = &exp
	s.handleTextPacket(&TextMessagePacket{Sender: "alice", Content: "guest says"}, ph["alice"].addr)
	if texts(ph["bob"].addr, "guest says") != 0 {
		t.Fatal("a guest's text was relayed where guests may not talk")
	}
	s.mu.Lock()
	d.AllowGuests = true
	s.mu.Unlock()
	s.handleTextPacket(&TextMessagePacket{Sender: "alice", Content: "guest ok"}, ph["alice"].addr)
	if texts(ph["bob"].addr, "guest ok") != 1 {
		t.Fatal("a guest's text was refused where guests may talk")
	}
}

// --- 7: the limiter is per login account and evicts the least recently used ----------

func TestCatalogLimiterPerAccountAndLRU(t *testing.T) {
	s, sink, addrs := catalogServer(t)
	for i := 0; i < 40; i++ {
		s.handleCatalogRequest(&CatalogRequest{Callsign: "alice", WireLen: 400}, addrs["alice"])
	}
	n := sink.countType(addrs["alice"], PacketTypeCatalogResponse)
	if n > catalogReqBurst+2 {
		t.Fatalf("%d answers", n)
	}
	if _, ok := s.catalog.limiter[userKey("a1", "alice")]; !ok {
		t.Fatal("the limiter is not keyed by the login account")
	}
	// A full table drops the oldest tenth, not everyone.
	s.catalog.limiter = map[string]*tokenBucket{}
	for i := 0; i < catalogLimiterSize; i++ {
		s.catalog.limiter[fmt.Sprintf("k%05d", i)] = &tokenBucket{tokens: 1, last: int64(i + 1)}
	}
	s.catalogAllow("newcomer")
	if len(s.catalog.limiter) != catalogLimiterSize-catalogLimiterSize/10+1 {
		t.Fatalf("limiter has %d entries", len(s.catalog.limiter))
	}
	if _, ok := s.catalog.limiter["k00000"]; ok {
		t.Fatal("the oldest bucket survived")
	}
	if _, ok := s.catalog.limiter[fmt.Sprintf("k%05d", catalogLimiterSize-1)]; !ok {
		t.Fatal("the newest bucket was dropped")
	}
}

// --- 8: persistence fails closed ------------------------------------------------------------

func TestDirLoadUnreadableFile(t *testing.T) {
	s := newWebTestServer(t)
	dir := t.TempDir()
	s.config.DirChannelFile = filepath.Join(dir, "dir.json")
	os.WriteFile(s.config.DirChannelFile, []byte(`{"channels":[{"id":"a","number":25000,"name":"A"},{"id":"b","number":25007,`), 0o600)
	s.loadDirChannels()
	matches, _ := filepath.Glob(filepath.Join(dir, "dir.json.unreadable-*"))
	if len(matches) != 1 {
		t.Fatal("the unreadable file was not moved aside")
	}
	if len(s.dirChannels) != 0 || !containsRetired(s.dirRetired, 25000) || !containsRetired(s.dirRetired, 25007) {
		t.Fatalf("numbers in the unreadable file not reserved: %v", s.dirRetired)
	}
	s.mu.Lock()
	n := s.pickDirNumberLocked()
	s.mu.Unlock()
	if n == 25000 || n == 25007 {
		t.Fatalf("a reserved number (%d) was handed out", n)
	}
	// The reservation is on disk.
	s2 := newWebTestServer(t)
	s2.config.DirChannelFile = s.config.DirChannelFile
	s2.loadDirChannels()
	if !containsRetired(s2.dirRetired, 25000) {
		t.Fatal("the reservation was not saved")
	}
}

func TestDirLoadValidatesRecords(t *testing.T) {
	s := newWebTestServer(t)
	s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	os.WriteFile(s.config.DirChannelFile, []byte(`{"channels":[
	 {"id":"ok","number":25000,"name":"Fine","owner_agency_id":"fire","enabled":true,"agencies":["fire"]},
	 {"id":"ok","number":25001,"name":"Same id","owner_agency_id":"fire","enabled":true},
	 {"id":"dup","number":25000,"name":"Same number","owner_agency_id":"fire","enabled":true},
	 {"id":"bad","number":25002,"name":" bad name ","owner_agency_id":"fire","enabled":true},
	 {"id":"svc","number":25003,"name":"Svc","owner_agency_id":"fire","enabled":true,"service":"cooking"},
	 {"id":"orph","number":25004,"name":"Orphan","owner_agency_id":"gone","enabled":true,"agencies":["gone","ems"]},
	 {"id":"out","number":31000,"name":"Out","owner_agency_id":"fire","enabled":true}],
	 "retired":[{"number":25000,"deleted_at":"2026-01-01T00:00:00Z"},{"number":25009,"deleted_at":"2026-01-01T00:00:00Z"}]}`), 0o600)
	s.loadDirChannels()
	if len(s.dirChannels) != 4 || s.dirChannels["ok"].Name != "Fine" || s.dirChannels["dup"] != nil || s.dirChannels["out"] != nil {
		t.Fatalf("loaded %v", s.dirChannels)
	}
	if !s.dirChannels["ok"].Enabled || s.dirChannels["bad"].Enabled || s.dirChannels["svc"].Enabled || s.dirChannels["svc"].Service != "" {
		t.Fatal("invalid records were not disabled (or a good one was)")
	}
	o := s.dirChannels["orph"]
	if o.Enabled || o.OwnerAgencyID != "" || o.FormerOwner != "gone" {
		t.Fatalf("unknown owner: %+v", o)
	}
	if containsRetired(s.dirRetired, 25000) || !containsRetired(s.dirRetired, 25009) {
		t.Fatalf("retired list %v: a live number must not be retired", s.dirRetired)
	}
	// An agency created later as "gone" does not get the channel.
	s.agencies["gone"] = &Agency{ID: "gone"}
	addTestSession(s, "goneadmin", "x", "agency_admin", "gone")
	if r := doReq(s.webHandler(), "PUT", "/api/my-agency/dir-channels/orph", "goneadmin", `{"enabled":true}`); r.Code != http.StatusForbidden {
		t.Fatalf("a new agency with the old owner's id managed the channel: %d", r.Code)
	}
	// The server admin gives it an owner, then may enable it.
	h := s.webHandler()
	if r := doReq(h, "PUT", "/api/dir-channels/orph", "super", `{"enabled":true}`); r.Code != http.StatusBadRequest {
		t.Fatalf("enabling an ownerless channel: %d", r.Code)
	}
	if r := doReq(h, "PUT", "/api/dir-channels/orph", "super", `{"owner_agency_id":"ems","enabled":true}`); r.Code != http.StatusOK {
		t.Fatalf("reassign: %d %s", r.Code, r.Body.String())
	}
	if o.OwnerAgencyID != "ems" || !o.Enabled || o.FormerOwner != "" {
		t.Fatalf("after reassign: %+v", o)
	}
}

// Deleting an agency leaves nothing an agency created later under the same
// id could inherit on shared channels (LMR bridges and Zello mappings:
// TestAgencyDeleteForgetsEverything in bridge_fixes_test.go).
func TestAgencyDeleteForgetsSharedChannels(t *testing.T) {
	s := newWebTestServer(t)
	s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	h := s.webHandler()
	s.agencies["tmp"] = &Agency{ID: "tmp", Name: "TMP"}
	s.dirInitLocked()
	owned := &DirChannel{ID: "o", Number: 25000, Name: "Owned", OwnerAgencyID: "tmp", Agencies: []string{"tmp"}, Enabled: true, TxPolicy: txOwner}
	shared := &DirChannel{ID: "s", Number: 25001, Name: "Shared", OwnerAgencyID: "fire", Agencies: []string{"fire", "tmp"}, Enabled: true,
		TxPolicy: txSelected, TxAgencies: []string{"tmp"}, TxUsers: []string{"tmp:old"}}
	for _, d := range []*DirChannel{owned, shared} {
		s.dirChannels[d.ID], s.dirByNumber[d.Number] = d, d
	}
	if r := doReq(h, "DELETE", "/api/agencies/tmp", "super", ""); r.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", r.Code, r.Body.String())
	}
	doReq(h, "POST", "/api/agencies", "super", `{"id":"tmp","name":"New TMP"}`)
	if owned.Enabled || owned.OwnerAgencyID != "" || owned.FormerOwner != "tmp" {
		t.Fatalf("owned channel: %+v", owned)
	}
	if shared.servesAgency("tmp") || len(shared.TxAgencies)+len(shared.TxUsers) != 0 {
		t.Fatalf("shared channel kept the agency: %+v", shared)
	}
	data, err := os.ReadFile(s.config.DirChannelFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "tmp:old") {
		t.Fatalf("shared channels saved with the deleted agency: %s", data)
	}
}

// --- 9: plain links never amplify, and paging still progresses --------------------------

func TestCatalogPlainLinkNeverAmplifies(t *testing.T) {
	s, sink, addrs := catalogServer(t)
	long := strings.Repeat("é", 32) // 64 bytes of name
	area := strings.Repeat("é", 32)
	for i := 0; i < 30; i++ {
		addDir(t, s, dirCreateSpec{Name: long, Area: area, Owner: "a1", ShareAll: true, TxPolicy: txEveryone, Service: "emergency-management"})
	}
	// 400-byte padded requests (what the Android client sends) always progress.
	seen, offset := 0, uint32(0)
	for offset < 30 {
		s.catalog.limiter = nil
		s.catalogChanged()
		s.handleCatalogRequest(&CatalogRequest{Callsign: "bob", Offset: offset, WireLen: 400}, addrs["bob"])
		var r *CatalogResponse
		for _, p := range sink.take(addrs["bob"]) {
			if p[0] == PacketTypeCatalogResponse {
				if len(p) > 400 {
					t.Fatalf("reply of %d bytes to a 400-byte request", len(p))
				}
				r, _ = ParseCatalogResponse(p)
			}
		}
		if r == nil || len(r.Entries) == 0 {
			t.Fatalf("paging stalled at %d", offset)
		}
		seen += len(r.Entries)
		offset += uint32(len(r.Entries))
	}
	if seen != 30 {
		t.Fatalf("paged %d", seen)
	}
	// A short request: never a bigger reply; count 0 with the real total
	// when no entry fits.
	s.catalog.limiter = nil
	s.handleCatalogRequest(&CatalogRequest{Callsign: "bob", WireLen: 60}, addrs["bob"])
	for _, p := range sink.take(addrs["bob"]) {
		if p[0] == PacketTypeCatalogResponse {
			r, _ := ParseCatalogResponse(p)
			if len(p) > 60 || len(r.Entries) != 0 || r.Total != 30 {
				t.Fatalf("short request: %d bytes, %d entries, total %d", len(p), len(r.Entries), r.Total)
			}
		}
	}
	if catalogMaxEntry+catalogRespHeader != 395 {
		t.Fatalf("docs/SHARED_CHANNELS.md section 7 says 376 + 19 = 395; code has %d + %d", catalogMaxEntry, catalogRespHeader)
	}
}
