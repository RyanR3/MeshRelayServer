// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// --- helpers -------------------------------------------------------------------

// addDir creates a shared channel directly (as the API does) and returns it.
func addDir(t *testing.T, s *Server, sp dirCreateSpec) *DirChannel {
	t.Helper()
	if s.config.DirChannelFile == "" {
		s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, _, msg := s.createDirLocked(sp, true, "test")
	if d == nil {
		t.Fatalf("create %q: %s", sp.Name, msg)
	}
	return d
}

type dirPhone struct {
	addr   *net.UDPAddr
	name   string
	agency string
}

// dirSetup: agencies a1, a2, a3. Shared channel "County 1" (25000) owned by
// a1, shared with a2 (a3 is not on it), talk: only a1. Phones signed in
// through the real path: a1 alice and a2 bob tuned to it, a2 mon on channel
// 0 always-listening to it, a3 eve trying both.
func dirSetup(t *testing.T) (*Server, *secSink, *DirChannel, map[string]dirPhone) {
	t.Helper()
	s, sink := newSecTestServer(t)
	s.monIndex = map[int]map[string]struct{}{} // the production path
	s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	s.agencies["a3"] = &Agency{ID: "a3", Name: "Agency a3"}
	s.ensureAgencyChannels("a3")
	d := addDir(t, s, dirCreateSpec{Name: "County 1", Area: "Example County", Owner: "a1", TxPolicy: txOwner})
	s.mu.Lock()
	d.Agencies = append(d.Agencies, "a2")
	d.TxPolicy, d.TxAgencies = txSelected, []string{"a1"}
	s.mu.Unlock()
	phones := map[string]dirPhone{}
	port := 7200
	for _, p := range []dirPhone{{name: "alice", agency: "a1"}, {name: "bob", agency: "a2"}, {name: "mon", agency: "a2"}, {name: "eve", agency: "a3"}} {
		addUser(s, p.agency, p.name, p.name+"-password-123")
		p.addr = &net.UDPAddr{IP: net.IPv4(10, 0, 1, byte(port-7200)), Port: port}
		port++
		loginWith(t, s, sink, p.addr, p.name, p.agency, p.name+"-password-123", 0)
		ch := d.Number
		if p.name == "mon" {
			ch = 0
		}
		join(s, p.addr, p.name, ch)
		s.handleHeartbeat(&HeartbeatPacket{Username: p.name, Flags: HeartbeatFlagCatalog}, p.addr)
		phones[p.name] = p
	}
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{d.Number}}, phones["mon"].addr)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{d.Number}}, phones["eve"].addr)
	sink.reset()
	return s, sink, d, phones
}

func audioCount(pk [][]byte) (untagged, tagged int) {
	for _, p := range pk {
		switch p[0] {
		case PacketTypeAudioRtpChan:
			tagged++
		case PacketTypeAudioRtp, PacketTypeAudioOpus, PacketTypeAudio:
			untagged++
		}
	}
	return
}

func lastDenied(pk [][]byte) (byte, string, bool) { return floorDenied(pk) }

// --- the channel ----------------------------------------------------------------

func TestDirChannelAudioEndToEnd(t *testing.T) {
	s, sink, d, ph := dirSetup(t)
	if s.channels[channelKey("a3", d.Number)] != nil {
		t.Fatal("an agency the channel does not reach got a record")
	}
	s.handleAudioPacket(rtpOpus("alice", 1), ph["alice"].addr)
	if u, _ := audioCount(sink.take(ph["bob"].addr)); u != 1 {
		t.Fatalf("tuned phone of the other agency heard %d frames", u)
	}
	if _, tg := audioCount(sink.take(ph["mon"].addr)); tg != 1 {
		t.Fatalf("always-listen phone of the other agency got %d tagged frames", tg)
	}
	if u, tg := audioCount(sink.take(ph["eve"].addr)); u+tg != 0 {
		t.Fatal("an agency the channel does not reach heard it")
	}

	// bob (a2) may listen but not talk.
	s.handleAudioPacket(rtpOpus("bob", 2), ph["bob"].addr)
	if u, _ := audioCount(sink.take(ph["alice"].addr)); u != 0 {
		t.Fatal("a listen-only agency's phone was relayed")
	}
	if r, text, ok := lastDenied(sink.take(ph["bob"].addr)); !ok || r != FloorDenyNoPermission || text != "You can't transmit on this channel" {
		t.Fatalf("listen-only refusal: %d %q", r, text)
	}
	s.handleFloorRequest(&FloorRequest{Channel: d.Number, User: "bob", Priority: PriorityResponder}, ph["bob"].addr)
	if r, _, ok := lastDenied(sink.take(ph["bob"].addr)); !ok || r != FloorDenyNoPermission {
		t.Fatal("PTT not refused up front")
	}

	// eve (a3): nothing, and PTT refused.
	s.handleFloorRequest(&FloorRequest{Channel: d.Number, User: "eve", Priority: PriorityResponder}, ph["eve"].addr)
	if r, text, ok := lastDenied(sink.take(ph["eve"].addr)); !ok || r != FloorDenyNoPermission || text != dirNotReachedText {
		t.Fatalf("unreached agency PTT: %d %q", r, text)
	}
	s.handleAudioPacket(rtpOpus("eve", 3), ph["eve"].addr)
	for _, who := range []string{"alice", "bob", "mon"} {
		if u, tg := audioCount(sink.take(ph[who].addr)); u+tg != 0 {
			t.Fatalf("%s heard a phone of an agency the channel does not reach", who)
		}
	}
}

func TestDirChannelRostersNotMerged(t *testing.T) {
	s, sink, _, ph := dirSetup(t)
	if vis := s.mutualAidAgencies("a1"); len(vis) != 1 {
		t.Fatalf("shared channel merged rosters: %v", vis)
	}
	s.sendRoster("a1", true)
	for _, p := range sink.take(ph["alice"].addr) {
		if p[0] == PacketTypeRoster && (bytes.Contains(p, []byte("bob")) || bytes.Contains(p, []byte("mon"))) {
			t.Fatal("another agency's users in the roster")
		}
	}
}

func TestDirChannelOneTalker(t *testing.T) {
	s, sink, d, ph := dirSetup(t)
	s.mu.Lock()
	d.TxPolicy, d.TxAgencies = txEveryone, nil
	s.mu.Unlock()
	s.handleAudioPacket(rtpOpus("alice", 1), ph["alice"].addr)
	sink.take(ph["bob"].addr)
	s.handleAudioPacket(rtpOpus("bob", 2), ph["bob"].addr)
	if u, _ := audioCount(sink.take(ph["alice"].addr)); u != 0 {
		t.Fatal("two agencies talked on one shared channel at once")
	}
	if r, holder, _ := lastDenied(sink.take(ph["bob"].addr)); r != FloorDenyBusy || !strings.HasPrefix(holder, "alice") {
		t.Fatalf("second talker told %d %q", r, holder)
	}
}

func TestDirChannelWithdrawals(t *testing.T) {
	removes := func(pk [][]byte, n int) int {
		c := 0
		for _, p := range pk {
			if p[0] == PacketTypeChannelSwitch && p[1] == 0 && int(int32(uint32(p[2])<<24|uint32(p[3])<<16|uint32(p[4])<<8|uint32(p[5]))) == n {
				c++
			}
		}
		return c
	}
	h := func(s *Server) http.Handler { return s.webHandler() }
	_ = h

	// Unshare: a2's phones (tuned and always-listening) are told.
	s, sink, d, ph := dirSetup(t)
	s.mu.Lock()
	d.Agencies = []string{"a1"}
	ws := s.withdrawDirLocked(d, false)
	s.mu.Unlock()
	s.sendDirWithdrawals(ws)
	if removes(sink.take(ph["bob"].addr), d.Number) != 1 || removes(sink.take(ph["mon"].addr), d.Number) != 1 {
		t.Fatal("unshare did not tell the phones of the agency that lost it")
	}
	if removes(sink.take(ph["alice"].addr), d.Number) != 0 || s.channels[channelKey("a2", d.Number)] != nil {
		t.Fatal("unshare withdrew from the owner, or left the record")
	}
	s.handleAudioPacket(rtpOpus("alice", 5), ph["alice"].addr)
	if u, tg := audioCount(sink.take(ph["bob"].addr)); u+tg != 0 {
		t.Fatal("audio reached an agency after unshare")
	}

	// Disable: everyone is told and nobody hears; it leaves the catalog.
	s, sink, d, ph = dirSetup(t)
	s.mu.Lock()
	d.Enabled = false
	ws = s.withdrawDirLocked(d, false)
	s.mu.Unlock()
	s.sendDirWithdrawals(ws)
	s.catalogChanged() // the API saves the change, which does this
	if removes(sink.take(ph["alice"].addr), d.Number) != 1 || removes(sink.take(ph["bob"].addr), d.Number) != 1 {
		t.Fatal("disable did not tell the phones")
	}
	s.handleAudioPacket(rtpOpus("alice", 6), ph["alice"].addr)
	if u, tg := audioCount(sink.take(ph["bob"].addr)); u+tg != 0 {
		t.Fatal("a disabled channel carried audio")
	}
	s.mu.RLock()
	for _, e := range s.catalogEntriesLocked(s.clients[userKey("a1", "alice")]) {
		if e.Kind == catalogKindDir {
			t.Fatal("a disabled channel is still in the catalog")
		}
	}
	s.mu.RUnlock()

	// An older phone is never told (it never learned the number).
	s, sink, d, ph = dirSetup(t)
	s.handleHeartbeat(&HeartbeatPacket{Username: "bob", Flags: 0}, ph["bob"].addr)
	sink.take(ph["bob"].addr)
	s.mu.Lock()
	d.Enabled = false
	ws = s.withdrawDirLocked(d, false)
	s.mu.Unlock()
	s.sendDirWithdrawals(ws)
	if removes(sink.take(ph["bob"].addr), d.Number) != 0 {
		t.Fatal("an older phone was sent a shared-channel removal")
	}
}

func TestDirNumberNeverReusedAndPersistence(t *testing.T) {
	s := newWebTestServer(t)
	s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	h := s.webHandler()
	rec := doReq(h, "POST", "/api/dir-channels", "super", `{"name":"One","owner_agency_id":"fire","tx_policy":"everyone","share_all":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Channels []dirView `json:"channels"`
	}
	json.Unmarshal(rec.Body.Bytes(), &resp)
	first := resp.Channels[0]
	if first.Number != DirChannelMin {
		t.Fatalf("first number %d", first.Number)
	}
	if r := doReq(h, "DELETE", "/api/dir-channels/"+first.ID, "super", ""); r.Code != http.StatusOK {
		t.Fatalf("delete: %d", r.Code)
	}
	rec = doReq(h, "POST", "/api/dir-channels", "super", `{"name":"Two","owner_agency_id":"fire"}`)
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Channels[0].Number == first.Number {
		t.Fatal("a deleted channel's number was handed out again")
	}
	// Round trip, including the retired number.
	s2 := newWebTestServer(t)
	s2.config.DirChannelFile = s.config.DirChannelFile
	s2.loadDirChannels()
	if len(s2.dirChannels) != 1 || len(s2.dirRetired) != 1 || s2.dirRetired[0].Number != first.Number {
		t.Fatalf("round trip: %d channels, retired %v", len(s2.dirChannels), s2.dirRetired)
	}
	for _, d := range s2.dirChannels {
		if d.Name != "Two" || d.Number != resp.Channels[0].Number || dirPolicy(d) != txNone || !d.Enabled {
			t.Fatalf("loaded %+v", d)
		}
	}
	s2.mu.Lock()
	n := s2.pickDirNumberLocked()
	s2.mu.Unlock()
	if n == first.Number || n == resp.Channels[0].Number {
		t.Fatalf("after reload the next number is %d", n)
	}
	// An unknown policy on disk loads as listen only.
	os.WriteFile(s.config.DirChannelFile, []byte(`{"channels":[{"id":"x","number":25010,"name":"X","owner_agency_id":"fire","enabled":true,"agencies":["fire"],"tx_policy":"open"}],"retired":[]}`), 0o600)
	s3 := newWebTestServer(t)
	s3.config.DirChannelFile = s.config.DirChannelFile
	s3.loadDirChannels()
	if d := s3.dirChannels["x"]; d == nil || dirPolicy(d) != txNone {
		t.Fatal("unknown policy did not load as listen only")
	}
}

func TestDirChannelAPI(t *testing.T) {
	s := newWebTestServer(t)
	s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	addTestSession(s, "emsadmin", "medic", "agency_admin", "ems")
	s.agencies["ems"].Discoverable, s.agencies["fire"].Discoverable = true, true
	h := s.webHandler()

	// Agency admin: its own channels, never share-all.
	if r := doReq(h, "POST", "/api/my-agency/dir-channels", "fireadmin", `{"name":"Fire Ground","share_all":true}`); r.Code != http.StatusForbidden {
		t.Fatalf("agency admin share-all: %d", r.Code)
	}
	r := doReq(h, "POST", "/api/my-agency/dir-channels/bulk", "fireadmin",
		`{"lines":"Fire Ground 1, Example County\nFire Ground 2, Example County\n\nFire Ground 1, Example County","service":"fire","tx_policy":"owner"}`)
	if r.Code != http.StatusOK {
		t.Fatalf("bulk: %d %s", r.Code, r.Body.String())
	}
	var bulk struct {
		Channels   []dirView `json:"channels"`
		Duplicates int       `json:"duplicates"`
	}
	json.Unmarshal(r.Body.Bytes(), &bulk)
	if len(bulk.Channels) != 3 || bulk.Duplicates != 2 || bulk.Channels[0].OwnerID != "fire" || bulk.Channels[1].Area != "Example County" {
		t.Fatalf("bulk result: %s", r.Body.String())
	}
	if r := doReq(h, "POST", "/api/my-agency/dir-channels/bulk", "fireadmin", `{"lines":"Good\n`+strings.Repeat("x", 40)+`"}`); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "line 2") {
		t.Fatalf("bulk with a bad line: %d %s", r.Code, r.Body.String())
	}
	if len(s.dirChannels) != 3 {
		t.Fatal("a refused bulk create left channels behind")
	}
	id := bulk.Channels[0].ID
	for _, c := range []struct{ tok, method, path, body string }{
		{"emsadmin", "PUT", "/api/my-agency/dir-channels/" + id, `{"name":"Mine now"}`},
		{"emsadmin", "DELETE", "/api/my-agency/dir-channels/" + id, ""},
		{"emsadmin", "PUT", "/api/my-agency/dir-channels/" + id + "/transmit", `{"tx_policy":"everyone"}`},
		{"fireadmin", "PUT", "/api/dir-channels/" + id, `{"name":"X"}`},
		{"firedispatch", "GET", "/api/my-agency/dir-channels", ""},
	} {
		if rr := doReq(h, c.method, c.path, c.tok, c.body); rr.Code != http.StatusForbidden {
			t.Errorf("%s %s %s: %d, want 403", c.tok, c.method, c.path, rr.Code)
		}
	}
	if r := doReq(h, "PUT", "/api/my-agency/dir-channels/"+id+"/transmit", "fireadmin", `{"share_all":true}`); r.Code != http.StatusForbidden {
		t.Fatalf("owner turned share-all on: %d", r.Code)
	}
	if r := doReq(h, "POST", "/api/my-agency/dir-channels/"+id+"/share", "fireadmin", `{"agency_id":"ems"}`); r.Code != http.StatusOK {
		t.Fatalf("share: %d %s", r.Code, r.Body.String())
	}
	// ems sees it read only, with what it may do.
	r = doReq(h, "GET", "/api/my-agency/dir-channels", "emsadmin", "")
	var views []dirView
	json.Unmarshal(r.Body.Bytes(), &views)
	if len(views) != 1 || views[0].Access != "shared" || views[0].TxSummary != "Listen only: only the owning agency can transmit" || views[0].TxUsers != nil {
		t.Fatalf("recipient view: %s", r.Body.String())
	}
	// Server admin: share-all with everyone talking is allowed here.
	if r := doReq(h, "PUT", "/api/dir-channels/"+id+"/transmit", "super", `{"share_all":true,"tx_policy":"everyone"}`); r.Code != http.StatusOK {
		t.Fatalf("share-all + everyone: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(h, "POST", "/api/my-agency/dir-channels/"+id+"/unshare", "emsadmin", `{"agency_id":"default"}`); r.Code != http.StatusForbidden {
		t.Fatalf("ems removed another agency: %d", r.Code)
	}
	if r := doReq(h, "PUT", "/api/my-agency/dir-channels/"+id, "fireadmin", `{"name":"Fire Ground A","area":"North","service":"ems","enabled":false}`); r.Code != http.StatusOK {
		t.Fatalf("edit: %d %s", r.Code, r.Body.String())
	}
	if d := s.dirChannels[id]; d.Name != "Fire Ground A" || d.Area != "North" || d.Service != "ems" || d.Enabled {
		t.Fatalf("edit not stored: %+v", d)
	}
	if r := doReq(h, "PUT", "/api/my-agency/dir-channels/"+id, "fireadmin", `{"service":"cooking"}`); r.Code != http.StatusBadRequest {
		t.Fatalf("unknown service: %d", r.Code)
	}
	n := 0
	for _, e := range s.activityLog.GetRecent(50) {
		if strings.HasPrefix(e.Type, "dir_channel_") {
			n++
		}
	}
	if n < 4 {
		t.Fatalf("only %d activity entries", n)
	}
}

// --- the old client ---------------------------------------------------------------

// Everything an app without the catalog is sent, through sign-in, JOINs, a
// monitor list and heartbeats, is the same as on v4.11.0 while shared
// channels are created, reach its agency, a catalog-capable phone signs in
// elsewhere, and the channel is disabled and deleted.
func TestOldClientTranscriptUnchanged(t *testing.T) {
	want, err := os.ReadFile("testdata/oldclient_v4.11.0.txt")
	if err != nil {
		t.Fatal(err)
	}
	got := oldClientScenario(t, func(s *Server, step int) {
		switch step {
		case 0:
			s.monIndex = map[int]map[string]struct{}{}
			addDir(t, s, dirCreateSpec{Name: "Open County", Owner: "a2", ShareAll: true, TxPolicy: txEveryone})
			addDir(t, s, dirCreateSpec{Name: "Second", Owner: "a1", TxPolicy: txEveryone})
		case 1:
			addUser(s, "a2", "new", "new-password-123")
			sink := s.testFloorSink
			_ = sink
			p := &net.UDPAddr{IP: net.IPv4(10, 0, 9, 9), Port: 7999}
			s.recordAuthLocked(p.String(), "a2", userKey("a2", "new"), credPassword)
			join(s, p, "new", DirChannelMin)
			s.handleHeartbeat(&HeartbeatPacket{Username: "new", Flags: HeartbeatFlagCatalog}, p)
			s.handleCatalogRequest(&CatalogRequest{RequestID: 1, Callsign: "new", WireLen: 400}, p)
			s.catalogTouch()
			s.catalogTick()
		case 2:
			s.mu.Lock()
			for _, d := range s.dirChannels {
				d.Enabled = false
				ws := s.withdrawDirLocked(d, true)
				s.mu.Unlock()
				s.sendDirWithdrawals(ws)
				s.mu.Lock()
			}
			s.mu.Unlock()
			s.catalog.lastNotice = s.catalog.lastNotice.AddDate(0, 0, -1)
			s.catalogTouch()
			s.catalogTick()
		}
	})
	if got != string(want) {
		t.Fatalf("an older app was sent something different from v4.11.0:\n got:\n%s\nwant:\n%s", got, want)
	}
}

// --- the always-listen index -------------------------------------------------------

// referenceRecipients is the v4.11.0 relayAudioData recipient logic, kept
// here as the reference: for a frame from sender, who gets it and in which
// form ("u" untagged, "t" channel-tagged). Ad-hoc groups and the EMERGENCY
// channel are left out (their code did not change).
func referenceRecipients(s *Server, sender *Client) map[string]string {
	out := map[string]string{}
	ch := sender.Channel
	channel := s.channels[channelKey(sender.AgencyID, ch)]
	if channel == nil {
		return out
	}
	for _, c := range channel.Clients {
		if c.Username != sender.Username && !s.gatewayPaused(c) {
			out[c.Addr.String()] = "u"
		}
	}
	for _, mc := range s.clients {
		if mc.AgencyID != sender.AgencyID || mc.Username == sender.Username || s.gatewayPaused(mc) {
			continue
		}
		if _, done := out[mc.Addr.String()]; done {
			continue
		}
		for _, m := range mc.MonitoredChannels {
			if m == ch {
				out[mc.Addr.String()] = "t"
				break
			}
		}
	}
	for _, p := range s.getMutualAidPartners(sender.AgencyID, ch) {
		if pc := s.channels[channelKey(p, ch)]; pc != nil {
			for _, c := range pc.Clients {
				if _, done := out[c.Addr.String()]; done || s.gatewayPaused(c) {
					continue
				}
				out[c.Addr.String()] = "u"
			}
		}
		for _, mc := range s.clients {
			if _, done := out[mc.Addr.String()]; mc.AgencyID != p || done {
				continue
			}
			for _, m := range mc.MonitoredChannels {
				if m == ch {
					out[mc.Addr.String()] = "t"
					break
				}
			}
		}
	}
	return out
}

func TestMonitorIndexMatchesReference(t *testing.T) {
	for seed := int64(1); seed <= 60; seed++ {
		rng := rand.New(rand.NewSource(seed))
		s := &Server{clients: map[string]*Client{}, channels: map[string]*Channel{}, agencies: map[string]*Agency{},
			users: map[string]*UserAccount{}, lmrBridges: map[string]*LMRBridge{}, zelloBridges: map[string]*ZelloBridge{},
			mutualAidLinks: map[string]*MutualAidLink{}, config: &Config{}, monIndex: map[int]map[string]struct{}{}}
		nAg := 2 + rng.Intn(5)
		var ags []string
		for a := 0; a < nAg; a++ {
			id := fmt.Sprintf("g%d", a)
			ags = append(ags, id)
			s.agencies[id] = &Agency{ID: id}
			s.ensureAgencyChannels(id)
			s.ensureLMRChannel(id, 100, "B")
		}
		// A mutual-aid link on 50 between a random subset, a share-all
		// LMR bridge (no gateway) on 100, and a shared channel on 25000.
		s.mutualAidLinks["l"] = &MutualAidLink{ID: "l", Channel: 50, Active: true, Agencies: ags[:1+rng.Intn(nAg)]}
		s.lmrBridges["b"] = &LMRBridge{ID: "b", Username: "gw", OwnerAgencyID: ags[0], Agencies: []string{ags[0]}, Channel: 100, Enabled: true, ShareAll: true}
		s.dirInitLocked()
		d := &DirChannel{ID: "d", Number: DirChannelMin, Name: "D", OwnerAgencyID: ags[0], Agencies: ags[:1+rng.Intn(nAg)], Enabled: true, TxPolicy: txEveryone}
		s.dirChannels["d"], s.dirByNumber[d.Number] = d, d
		chans := []int{0, 1, 50, 100, DirChannelMin}
		var all []*Client
		for i := 0; i < 40; i++ {
			agency := ags[rng.Intn(nAg)]
			c := &Client{Username: fmt.Sprintf("u%d", i), AgencyID: agency, Addr: &net.UDPAddr{IP: net.IPv4(10, 3, 0, byte(i)), Port: 9000 + i},
				Channel: chans[rng.Intn(len(chans))]}
			key := userKey(agency, c.Username)
			s.clients[key] = c
			if c.Channel == DirChannelMin {
				s.ensureDirRecordLocked(agency, c.Channel)
			}
			if rec := s.channels[channelKey(agency, c.Channel)]; rec != nil {
				rec.Clients[key] = c
			}
			var mon []int
			for _, ch := range chans {
				if rng.Intn(3) == 0 {
					mon = append(mon, ch)
				}
			}
			s.handleMonitorChannelsLocked(key, c, mon)
			all = append(all, c)
		}
		// Some clients leave without telling the index; one changes its list.
		for i := 0; i < 5; i++ {
			c := all[rng.Intn(len(all))]
			delete(s.clients, userKey(c.AgencyID, c.Username))
		}
		for _, c := range all {
			if s.clients[userKey(c.AgencyID, c.Username)] == nil {
				for _, rec := range s.channels {
					delete(rec.Clients, userKey(c.AgencyID, c.Username))
				}
			}
		}
		changed := all[rng.Intn(len(all))]
		s.setMonitoredLocked(userKey(changed.AgencyID, changed.Username), changed, []int{chans[rng.Intn(len(chans))]})

		for _, sender := range all {
			if s.clients[userKey(sender.AgencyID, sender.Username)] == nil {
				continue
			}
			want := referenceRecipients(s, sender)
			got := map[string]string{}
			s.testFloorSink = func(a *net.UDPAddr, data []byte) {
				f := "u"
				if data[0] == PacketTypeAudioRtpChan {
					f = "t"
				}
				if prev, dup := got[a.String()]; dup {
					got[a.String()] = prev + "+" + f
					return
				}
				got[a.String()] = f
			}
			pkt := rtpOpus(sender.Username, 1)
			s.relayAudioData(sender, pkt, append([]byte{PacketTypeAudioRtp}, SerializeAudioRtpPacket(pkt)...))
			if !sameRecipients(want, got) {
				t.Fatalf("seed %d sender %s ch %d:\nwant %v\n got %v", seed, sender.Username, sender.Channel, want, got)
			}
		}
	}
}

func sameRecipients(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	ka := make([]string, 0, len(a))
	for k, v := range a {
		ka = append(ka, k+"="+v)
	}
	kb := make([]string, 0, len(b))
	for k, v := range b {
		kb = append(kb, k+"="+v)
	}
	sort.Strings(ka)
	sort.Strings(kb)
	return strings.Join(ka, ",") == strings.Join(kb, ",")
}
