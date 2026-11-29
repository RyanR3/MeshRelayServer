// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ztxFixture: Zello bridge "z1" owned by agency "own", channel "Ops" on mesh
// 150, shared with "shr". "oth" exists but is not on the mapping. Phones:
// own:o1, own:o2, shr:s1, shr:s2, shr:visitor (guest), oth:x1, all tuned to
// 150, and own:mon on channel 0 always-listening to 150. Everything sent to
// Zello lands in zsent; everything sent to phones in sent.
type ztxFixture struct {
	s     *Server
	sent  map[string][][]byte
	zsent []string // "agency:callsign" of each frame that would go to Zello
	b     *ZelloBridge
}

func newZTXFixture(t *testing.T, ch int) *ztxFixture {
	t.Helper()
	dir := t.TempDir()
	s := &Server{
		clients:            map[string]*Client{},
		channels:           map[string]*Channel{},
		authenticatedAddrs: map[string]string{},
		authAccounts:       map[string]string{},
		users:              map[string]*UserAccount{},
		agencies:           map[string]*Agency{},
		lmrBridges:         map[string]*LMRBridge{},
		zelloBridges:       map[string]*ZelloBridge{},
		mutualAidLinks:     map[string]*MutualAidLink{},
		ssrcToUser:         map[uint32]string{},
		config:             &Config{ZelloBridgesFile: filepath.Join(dir, "zello.json")},
	}
	s.activityLog = NewActivityLog(filepath.Join(dir, "activity.json"), 100)
	for _, a := range []string{"own", "shr", "oth"} {
		s.agencies[a] = &Agency{ID: a, Name: strings.ToUpper(a)}
		s.ensureAgencyChannels(a)
	}
	f := &ztxFixture{s: s, sent: map[string][][]byte{}}
	f.b = &ZelloBridge{ID: "z1", Name: "Z", AgencyID: "own", OwnerAgencyID: "own", Enabled: true,
		Mappings:  []ZelloMapping{{ZelloChannel: "Ops", MeshChannel: ch, AgencyID: "own", ExtraAgencies: []string{"shr"}}},
		inStreams: map[int64]string{42: "Ops"}}
	s.zelloBridges["z1"] = f.b
	s.syncZelloChannelsLocked()
	byAddr := map[string]string{}
	exp := time.Now().Add(time.Hour)
	port := 42000
	for _, who := range []string{"own:o1", "own:o2", "shr:s1", "shr:s2", "shr:visitor", "oth:x1", "own:mon"} {
		agency, name, _ := strings.Cut(who, ":")
		acct := &UserAccount{Username: name, AgencyID: agency, Role: "user"}
		if name == "visitor" {
			acct.GuestExpiresAt = &exp
		}
		s.users[who] = acct
		addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
		port++
		c := &Client{Username: name, AgencyID: agency, Account: who, Addr: addr, Channel: ch}
		if name == "mon" {
			c.Channel, c.MonitoredChannels = 0, []int{ch}
		}
		s.clients[who] = c
		s.recordAuthLocked(addr.String(), agency, who, credPassword)
		byAddr[addr.String()] = who
		if rec := s.channels[channelKey(agency, c.Channel)]; rec != nil {
			rec.Clients[who] = c
		}
	}
	s.testFloorSink = func(a *net.UDPAddr, data []byte) {
		if w := byAddr[a.String()]; w != "" {
			f.sent[w] = append(f.sent[w], data)
			return
		}
		deliverToDispatch(data, a)
	}
	s.testZelloSendSink = func(b *ZelloBridge, idx int, src *Client, opus []byte) {
		f.zsent = append(f.zsent, src.AgencyID+":"+src.Username)
	}
	s.floor = NewFloorController(s)
	return f
}

func (f *ztxFixture) talk(who string, seq uint16) {
	f.s.lmrTalk = lmrTalkInterlock{}
	c := f.s.clients[who]
	f.s.handleAudioPacket(rtpOpus(c.Username, seq), c.Addr)
}

func (f *ztxFixture) heard(who string) int {
	n := 0
	for _, p := range f.sent[who] {
		switch p[0] {
		case PacketTypeAudioRtp, PacketTypeAudioOpus, PacketTypeAudio, PacketTypeAudioRtpChan:
			n++
		}
	}
	return n
}

func (f *ztxFixture) reset() {
	for k := range f.sent {
		delete(f.sent, k)
	}
	f.zsent = nil
}

func (f *ztxFixture) mapping() *ZelloMapping { return &f.b.Mappings[0] }

func (f *ztxFixture) console(t *testing.T, agency string) (string, *DispatchConn) {
	t.Helper()
	if f.s.dispatchConns == nil {
		f.s.dispatchConns = map[string]*DispatchConn{}
	}
	dc := &DispatchConn{Send: make(chan []byte, 64)}
	addr := newDispatchAddr()
	dispatchByAddr.Store(addr.String(), dc)
	t.Cleanup(func() { dispatchByAddr.Delete(addr.String()) })
	key := userKey(agency, "desk")
	f.s.clients[key] = &Client{Username: "desk", AgencyID: agency, Channel: f.mapping().MeshChannel, Addr: addr, LastHeartbeat: time.Now()}
	f.s.dispatchConns[key] = dc
	return key, dc
}

// --- upgrade safety ------------------------------------------------------------------

// A zello bridges file in the format servers have on disk today (no transmit
// fields), loaded, then every way in: nothing may reach Zello.
func TestZelloUpgradeNothingReachesZello(t *testing.T) {
	f := newZTXFixture(t, 150)
	s := f.s
	path := s.config.ZelloBridgesFile
	today := `[
	 {"id":"z1","name":"Police","network":"net","username":"bot","password":"pw","auth_token":"tok",
	  "agency_id":"own","owner_agency_id":"own","enabled":true,"allow_guests":true,
	  "mappings":[{"zello_channel":"Ops","mesh_channel":150,"agency_id":"own","extra_agencies":["shr"]}],
	  "created_at":"2026-01-01T00:00:00Z","created_by":"root"},
	 {"id":"z2","name":"Legacy","network":"net","username":"bot2","agency_id":"own","enabled":true,
	  "zello_channel":"Old","mesh_channel":151},
	 {"id":"z3","name":"Stale","network":"net","username":"bot3","agency_id":"own","owner_agency_id":"own","enabled":true,
	  "mappings":[{"zello_channel":"TG","mesh_channel":3,"agency_id":"own"}]}
	]`
	if err := os.WriteFile(path, []byte(today), 0o600); err != nil {
		t.Fatal(err)
	}
	s.zelloBridges = map[string]*ZelloBridge{}
	s.loadZelloBridges()
	for _, b := range s.zelloBridges {
		b.inStreams = map[int64]string{}
		for _, m := range b.effectiveMappings() {
			if zelloPolicy(&m) != txNone {
				t.Fatalf("bridge %s mapping %q loaded as %q, want none", b.ID, m.ZelloChannel, zelloPolicy(&m))
			}
		}
	}
	f.b = s.zelloBridges["z1"]
	// Phones go back into the (rebuilt) records.
	for who, c := range s.clients {
		if rec := s.channels[channelKey(c.AgencyID, c.Channel)]; rec != nil {
			rec.Clients[who] = c
		}
	}

	// Phones: owner user, shared user, guest (the bridge allows guests).
	for i, who := range []string{"own:o1", "shr:s1", "shr:visitor"} {
		f.talk(who, uint16(i+1))
		if !hasType(f.sent[who], PacketTypeFloorDenied) {
			t.Errorf("%s was not told it is listen only", who)
		}
		c := s.clients[who]
		s.handleFloorRequest(&FloorRequest{Channel: 150, User: c.Username, Priority: PriorityResponder}, c.Addr)
	}
	// The legacy single-mapping bridge and a phone on its channel.
	s.clients["own:o2"].Channel = 151
	s.ensureZelloChannelsForAgencyLocked("own")
	f.talk("own:o2", 9)
	// A stale mapping on talkgroup 3: the talkgroup works, Zello gets nothing.
	s.clients["own:o2"].Channel = 3
	f.talk("own:o2", 10)
	// A console in each agency, normal and all-call.
	for _, a := range []string{"own", "shr"} {
		key, _ := f.console(t, a)
		tx := &dispatchTX{}
		s.dispatchPTT(key, tx, true)
		s.dispatchAudioIn(key, tx, []byte{0xF8, 1})
		s.clients[key].DispatchAllCall = true
		s.dispatchAudioIn(key, tx, []byte{0xF8, 2})
	}
	// An emergency raised on the Zello channel.
	s.raiseEmergency("own", "o1", 150)
	f.talk("own:o1", 20)
	// A queued replay, and the send function called directly.
	s.relayDeferred(channelKey("own", 150), 150, "o1", rtpOpus("o1", 30), append([]byte{PacketTypeAudioRtp}, SerializeAudioRtpPacket(rtpOpus("o1", 30))...))
	for _, who := range []string{"own:o1", "shr:s1", "shr:visitor"} {
		c := *s.clients[who]
		c.Channel = 150
		s.forwardMeshAudioToZello(&c, c.Username, CodecOpus, []byte{1, 2})
	}
	if len(f.zsent) != 0 {
		t.Fatalf("audio reached Zello after an upgrade with no admin action: %v", f.zsent)
	}
}

// --- part 1: channel records -------------------------------------------------------

func TestZelloTunedPhoneHearsWithoutMonitoring(t *testing.T) {
	f := newZTXFixture(t, 150)
	f.s.handleZelloBinaryAudio(f.b, append([]byte{0x01, 0, 0, 0, 42, 0, 0, 0, 7}, 0x78, 0x9A))
	for _, who := range []string{"own:o1", "shr:s1"} {
		if f.heard(who) != 1 {
			t.Fatalf("%s tuned to the Zello channel heard %d frames, want 1", who, f.heard(who))
		}
	}
	if f.heard("own:mon") != 1 {
		t.Fatalf("always-listen phone got %d copies, want exactly 1", f.heard("own:mon"))
	}
	if f.heard("oth:x1") != 0 {
		t.Fatal("an agency not on the mapping heard it")
	}
}

func TestZelloRecordLifecycle(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	s.agencies["fire"].Discoverable, s.agencies["ems"].Discoverable = true, true
	s.zelloBridges["z1"] = &ZelloBridge{ID: "z1", Name: "Z", AgencyID: "fire", OwnerAgencyID: "fire"}
	rec := func(a string, ch int) bool { return s.channels[channelKey(a, ch)] != nil }

	if r := doReq(h, "POST", "/api/zello-bridges/z1/map", "super", `{"mappings":[{"zello_channel":"Ops","mesh_channel":150,"agency_id":"fire"}]}`); r.Code != http.StatusOK {
		t.Fatalf("map: %d %s", r.Code, r.Body.String())
	}
	if !rec("fire", 150) || rec("ems", 150) {
		t.Fatal("map did not create exactly the owner's record")
	}
	if r := doReq(h, "POST", "/api/my-agency/zello-bridges/z1/share", "fireadmin", `{"agency_id":"ems"}`); r.Code != http.StatusOK {
		t.Fatalf("share: %d %s", r.Code, r.Body.String())
	}
	if !rec("ems", 150) {
		t.Fatal("share did not create the record")
	}
	if r := doReq(h, "POST", "/api/my-agency/zello-bridges/z1/unshare", "fireadmin", `{"agency_id":"ems"}`); r.Code != http.StatusOK {
		t.Fatalf("unshare: %d %s", r.Code, r.Body.String())
	}
	if rec("ems", 150) || !rec("fire", 150) {
		t.Fatal("unshare did not remove (only) the recipient's record")
	}
	// A second bridge needing ems:151; deleting the first keeps it.
	s.zelloBridges["z2"] = &ZelloBridge{ID: "z2", Name: "Y", AgencyID: "ems", OwnerAgencyID: "ems",
		Mappings: []ZelloMapping{{ZelloChannel: "B", MeshChannel: 151, AgencyID: "ems"}}}
	s.mu.Lock()
	s.syncZelloChannelsLocked()
	s.mu.Unlock()
	if r := doReq(h, "DELETE", "/api/zello-bridges/z1", "super", ""); r.Code != http.StatusOK {
		t.Fatalf("delete: %d", r.Code)
	}
	if rec("fire", 150) || !rec("ems", 151) {
		t.Fatal("delete removed the wrong records")
	}
	// A record two mappings need survives losing one of them.
	s.zelloBridges["z3"] = &ZelloBridge{ID: "z3", Name: "X", AgencyID: "fire", OwnerAgencyID: "fire",
		Mappings: []ZelloMapping{{ZelloChannel: "C", MeshChannel: 151, AgencyID: "fire", ExtraAgencies: []string{"ems"}}}}
	s.mu.Lock()
	s.syncZelloChannelsLocked()
	s.mu.Unlock()
	doReq(h, "DELETE", "/api/zello-bridges/z3", "super", "")
	if !rec("ems", 151) || rec("fire", 151) {
		t.Fatal("a record another mapping still needs was removed")
	}
}

// --- part 2: who may transmit ---------------------------------------------------------

func TestZelloTxPolicyMatrix(t *testing.T) {
	cases := []struct {
		name              string
		policy            string
		agencies, users   []string
		allowGuests       bool
		o1, s1, s2, guest bool
		consOwn, consShr  bool
	}{
		{name: "nothing set", policy: ""},
		{name: "unknown", policy: "all"},
		{name: "none", policy: "none"},
		{name: "everyone", policy: "everyone", o1: true, s1: true, s2: true, consOwn: true, consShr: true},
		{name: "everyone, guests allowed", policy: "everyone", allowGuests: true, o1: true, s1: true, s2: true, guest: true, consOwn: true, consShr: true},
		{name: "owner", policy: "owner", o1: true, consOwn: true},
		{name: "chosen user", policy: "selected", users: []string{"shr:s2"}, s2: true},
		{name: "chosen agency", policy: "selected", agencies: []string{"shr"}, s1: true, s2: true, consShr: true},
		{name: "chosen guest, guests not allowed", policy: "selected", users: []string{"shr:visitor"}},
		{name: "chosen guest, guests allowed", policy: "selected", users: []string{"shr:visitor"}, allowGuests: true, guest: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newZTXFixture(t, 150)
			m := f.mapping()
			m.TxPolicy, m.TxAgencies, m.TxUsers = c.policy, c.agencies, c.users
			f.b.AllowGuests = c.allowGuests
			for i, w := range []struct {
				id   string
				want bool
			}{{"own:o1", c.o1}, {"shr:s1", c.s1}, {"shr:s2", c.s2}, {"shr:visitor", c.guest}} {
				f.reset()
				f.talk(w.id, uint16(i+1))
				if got := len(f.zsent) == 1; got != w.want {
					t.Errorf("%s reached Zello = %v, want %v", w.id, got, w.want)
				}
				if !w.want && !hasType(f.sent[w.id], PacketTypeFloorDenied) {
					t.Errorf("%s was not told", w.id)
				}
			}
			for _, cw := range []struct {
				agency string
				want   bool
			}{{"own", c.consOwn}, {"shr", c.consShr}} {
				f.reset()
				key, _ := f.console(t, cw.agency)
				tx := &dispatchTX{}
				f.s.lmrTalk = lmrTalkInterlock{}
				f.s.dispatchPTT(key, tx, true)
				f.s.dispatchAudioIn(key, tx, []byte{0xF8, 1})
				if got := len(f.zsent) == 1; got != cw.want {
					t.Errorf("console of %s reached Zello = %v, want %v", cw.agency, got, cw.want)
				}
				delete(f.s.clients, key)
			}
			// Listening is never affected.
			f.reset()
			f.s.handleZelloBinaryAudio(f.b, append([]byte{0x01, 0, 0, 0, 42, 0, 0, 0, 7}, 0x78))
			if f.heard("own:o1") != 1 || f.heard("shr:s1") != 1 {
				t.Error("the policy affected listening")
			}
		})
	}
}

func TestZelloTxRefusalTextsAndFloor(t *testing.T) {
	for _, floorOn := range []bool{false, true} {
		f := newZTXFixture(t, 150)
		if floorOn {
			f.s.floorOn.Store("own", floorModeBusy)
			f.s.floorOn.Store("shr", floorModeBusy)
		}
		s1 := f.s.clients["shr:s1"]
		f.s.handleFloorRequest(&FloorRequest{Channel: 150, User: "s1", Priority: PriorityResponder}, s1.Addr)
		if r, text, ok := floorDenied(f.sent["shr:s1"]); !ok || r != FloorDenyNoPermission || text != "Listen only" {
			t.Fatalf("floor on=%v: %d %q", floorOn, r, text)
		}
		f.reset()
		f.mapping().TxPolicy = txOwner
		f.s.handleFloorRequest(&FloorRequest{Channel: 150, User: "s1", Priority: PriorityResponder}, s1.Addr)
		if _, text, _ := floorDenied(f.sent["shr:s1"]); text != "You can't transmit on this channel" {
			t.Fatalf("floor on=%v: refusal %q", floorOn, text)
		}
		f.reset()
		f.s.handleFloorRequest(&FloorRequest{Channel: 150, User: "s1", Priority: 0}, s1.Addr)
		if hasType(f.sent["shr:s1"], PacketTypeFloorDenied) {
			t.Fatal("a release was refused")
		}
	}
}

func TestZelloReplayAndLastGate(t *testing.T) {
	f := newZTXFixture(t, 150)
	frame := rtpOpus("o1", 1)
	data := append([]byte{PacketTypeAudioRtp}, SerializeAudioRtpPacket(frame)...)
	f.s.relayDeferred(channelKey("own", 150), 150, "o1", frame, data)
	if len(f.zsent) != 0 {
		t.Fatal("a queued frame was replayed into a listen-only channel")
	}
	f.mapping().TxPolicy = txEveryone
	f.s.relayDeferred(channelKey("own", 150), 150, "o1", frame, data)
	if len(f.zsent) != 1 {
		t.Fatal("a permitted replay did not reach Zello")
	}
	// The send function itself refuses a sender the policy does not allow,
	// whatever called it.
	f.reset()
	f.mapping().TxPolicy = txOwner
	s1 := *f.s.clients["shr:s1"]
	f.s.forwardMeshAudioToZello(&s1, "s1", CodecOpus, []byte{1})
	guest := *f.s.clients["shr:visitor"]
	f.mapping().TxPolicy = txEveryone
	f.s.forwardMeshAudioToZello(&guest, "visitor", CodecOpus, []byte{1})
	if len(f.zsent) != 0 {
		t.Fatalf("the last gate let a non-permitted sender through: %v", f.zsent)
	}
	o1 := *f.s.clients["own:o1"]
	f.s.forwardMeshAudioToZello(&o1, "o1", CodecOpus, []byte{1})
	if len(f.zsent) != 1 {
		t.Fatal("the last gate refused a permitted sender")
	}
}

func TestZelloTalkInterlock(t *testing.T) {
	f := newZTXFixture(t, 150)
	f.mapping().TxPolicy = txEveryone
	o1, s1 := f.s.clients["own:o1"], f.s.clients["shr:s1"]
	f.s.handleAudioPacket(rtpOpus("o1", 1), o1.Addr)
	f.s.handleAudioPacket(rtpOpus("s1", 2), s1.Addr)
	if len(f.zsent) != 1 || f.zsent[0] != "own:o1" {
		t.Fatalf("two agencies streamed into one Zello channel: %v", f.zsent)
	}
	if r, holder, _ := floorDenied(f.sent["shr:s1"]); r != FloorDenyBusy || holder != "o1 (OWN)" {
		t.Fatalf("second talker told %d %q", r, holder)
	}
	// Inbound Zello audio never takes the slot.
	f.s.lmrTalk = lmrTalkInterlock{}
	f.s.handleZelloBinaryAudio(f.b, append([]byte{0x01, 0, 0, 0, 42, 0, 0, 0, 7}, 0x78))
	f.s.handleAudioPacket(rtpOpus("s1", 3), s1.Addr)
	if len(f.zsent) != 2 {
		t.Fatal("inbound Zello audio held the channel")
	}
}

// A mapping on an extension number behaves the same.
func TestZelloExtensionMappingSameRules(t *testing.T) {
	f := newZTXFixture(t, ZelloExtChannelMin)
	f.talk("own:o1", 1)
	if len(f.zsent) != 0 || !hasType(f.sent["own:o1"], PacketTypeFloorDenied) {
		t.Fatal("listen-only mapping on 20000 let a phone through")
	}
	f.mapping().TxPolicy = txOwner
	f.reset()
	f.talk("own:o1", 2)
	f.talk("shr:s1", 3)
	if len(f.zsent) != 1 || f.zsent[0] != "own:o1" {
		t.Fatalf("owner policy on 20000: %v", f.zsent)
	}
	f.reset()
	f.s.handleZelloBinaryAudio(f.b, append([]byte{0x01, 0, 0, 0, 42, 0, 0, 0, 7}, 0x78))
	if f.heard("shr:s1") != 1 {
		t.Fatal("tuned phone on 20000 did not hear Zello")
	}
}

// --- share with every agency ---------------------------------------------------------

func TestZelloShareAll(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	addTestSession(s, "emsadmin", "medic", "agency_admin", "ems")
	s.agencies["event-abc"] = &Agency{ID: "event-abc"}
	s.zelloBridges["z1"] = &ZelloBridge{ID: "z1", Name: "Z", AgencyID: "fire", OwnerAgencyID: "fire",
		Mappings: []ZelloMapping{{ZelloChannel: "Ops", MeshChannel: 150, AgencyID: "fire"}}}
	s.mu.Lock()
	s.syncZelloChannelsLocked()
	s.mu.Unlock()
	mine, super := "/api/my-agency/zello-bridges/z1/transmit", "/api/zello-bridges/z1/transmit"
	m := func() *ZelloMapping { return &s.zelloBridges["z1"].Mappings[0] }

	if r := doReq(h, "PUT", mine, "fireadmin", `{"zello_channel":"Ops","share_all":true,"tx_policy":"owner"}`); r.Code != http.StatusForbidden {
		t.Fatalf("owner turned share-all on: %d", r.Code)
	}
	if r := doReq(h, "PUT", super, "super", `{"zello_channel":"Ops","share_all":true}`); r.Code != http.StatusOK {
		// "none" is a choice: share-all is allowed with it.
		t.Fatalf("share-all with listen only: %d %s", r.Code, r.Body.String())
	}
	if r := doReq(h, "PUT", super, "super", `{"zello_channel":"Ops","tx_policy":"everyone"}`); r.Code != http.StatusBadRequest {
		t.Fatalf("everyone while shared with all: %d", r.Code)
	}
	if s.channels[channelKey("ems", 150)] == nil || s.channels[channelKey("default", 150)] == nil || s.channels[channelKey("event-abc", 150)] != nil {
		t.Fatal("share-all records wrong")
	}
	if r := doReq(h, "POST", "/api/agencies", "super", `{"id":"late","name":"Late"}`); r.Code != http.StatusOK || s.channels[channelKey("late", 150)] == nil {
		t.Fatal("an agency created later did not get the share-all channel")
	}
	if vis := s.mutualAidAgencies("fire"); len(vis) != 1 {
		t.Fatalf("share-all merged rosters: %v", vis)
	}
	if r := doReq(h, "POST", "/api/my-agency/zello-bridges/z1/unshare", "emsadmin", `{}`); r.Code != http.StatusConflict {
		t.Fatalf("leaving a share-all channel: %d %s", r.Code, r.Body.String())
	}
	r := doReq(h, "GET", "/api/my-agency/zello-bridges", "emsadmin", "")
	if !strings.Contains(r.Body.String(), `"share_all":true`) || !strings.Contains(r.Body.String(), `"tx_summary":"Listen only: nobody can transmit on this channel"`) {
		t.Fatalf("recipient view: %s", r.Body.String())
	}
	if r := doReq(h, "PUT", mine, "fireadmin", `{"zello_channel":"Ops","share_all":false}`); r.Code != http.StatusOK {
		t.Fatalf("owner turning share-all off: %d %s", r.Code, r.Body.String())
	}
	if m().ShareAll || s.channels[channelKey("ems", 150)] != nil {
		t.Fatal("share-all off did not withdraw")
	}
}

// --- API -------------------------------------------------------------------------------

func TestZelloTxAPI(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	addTestSession(s, "emsadmin", "medic", "agency_admin", "ems")
	s.users[userKey("fire", "bob")] = &UserAccount{Username: "bob", AgencyID: "fire", Role: "user"}
	s.users[userKey("ems", "medic1")] = &UserAccount{Username: "medic1", AgencyID: "ems", Role: "user"}
	s.zelloBridges["z1"] = &ZelloBridge{ID: "z1", Name: "Z", AgencyID: "fire", OwnerAgencyID: "fire",
		Mappings: []ZelloMapping{{ZelloChannel: "Ops", MeshChannel: 150, AgencyID: "fire", ExtraAgencies: []string{"ems"}}}}
	s.zelloBridges["z9"] = &ZelloBridge{ID: "z9", Name: "NoOwner",
		Mappings: []ZelloMapping{{ZelloChannel: "X", MeshChannel: 160, AgencyID: "ems"}}}
	mine := "/api/my-agency/zello-bridges/z1/transmit"
	for _, c := range []struct {
		tok, path, body string
		code            int
	}{
		{"emsadmin", mine, `{"zello_channel":"Ops","tx_policy":"everyone"}`, http.StatusForbidden},
		{"firedispatch", mine, `{"zello_channel":"Ops","tx_policy":"everyone"}`, http.StatusForbidden},
		{"fireadmin", "/api/zello-bridges/z1/transmit", `{"zello_channel":"Ops","tx_policy":"everyone"}`, http.StatusForbidden},
		{"fireadmin", mine, `{"zello_channel":"Nope","tx_policy":"everyone"}`, http.StatusNotFound},
		{"fireadmin", mine, `{"tx_policy":"everyone"}`, http.StatusBadRequest},
		{"fireadmin", mine, `{"zello_channel":"Ops","tx_policy":""}`, http.StatusBadRequest},
		{"fireadmin", mine, `{"zello_channel":"Ops","tx_policy":"selected"}`, http.StatusBadRequest},
		{"fireadmin", mine, `{"zello_channel":"Ops","tx_policy":"selected","tx_users":["ems:medic1"]}`, http.StatusBadRequest},
		{"super", "/api/zello-bridges/z9/transmit", `{"zello_channel":"X","tx_policy":"owner"}`, http.StatusBadRequest},
	} {
		if r := doReq(h, "PUT", c.path, c.tok, c.body); r.Code != c.code {
			t.Errorf("%s %s %s: %d %s, want %d", c.tok, c.path, c.body, r.Code, r.Body.String(), c.code)
		}
	}
	if s.zelloBridges["z1"].Mappings[0].TxPolicy != "" {
		t.Fatal("a refused request changed the policy")
	}
	r := doReq(h, "PUT", mine, "fireadmin", `{"zello_channel":"Ops","tx_policy":"selected","tx_agencies":["ems"],"tx_users":["fire:bob"]}`)
	if r.Code != http.StatusOK {
		t.Fatalf("owner: %d %s", r.Code, r.Body.String())
	}
	m := s.zelloBridges["z1"].Mappings[0]
	if m.TxPolicy != txSelected || !containsString(m.TxAgencies, "ems") || !containsString(m.TxUsers, "fire:bob") {
		t.Fatalf("not stored: %+v", m)
	}
	data, _ := os.ReadFile(s.config.ZelloBridgesFile)
	if !strings.Contains(string(data), `"tx_policy": "selected"`) {
		t.Fatalf("not saved: %s", data)
	}
	logged := false
	for _, e := range s.activityLog.GetRecent(20) {
		logged = logged || (e.Type == "zello_tx_policy" && e.Username == "chief")
	}
	if !logged {
		t.Fatal("no activity entry")
	}
	// A remap keeps the transmit settings; the editor cannot set them.
	doReq(h, "POST", "/api/zello-bridges/z1/map", "super",
		`{"mappings":[{"zello_channel":"Ops","mesh_channel":150,"agency_id":"fire","extra_agencies":["ems"],"tx_policy":"everyone"},{"zello_channel":"New","mesh_channel":152,"agency_id":"fire","tx_policy":"everyone"}]}`)
	maps := s.zelloBridges["z1"].Mappings
	if len(maps) != 2 || maps[0].TxPolicy != txSelected || zelloPolicy(&maps[1]) != txNone {
		t.Fatalf("remap changed transmit settings: %+v", maps)
	}
	// What the shared agency sees.
	r = doReq(h, "GET", "/api/my-agency/zello-bridges", "emsadmin", "")
	var views []map[string]interface{}
	json.Unmarshal(r.Body.Bytes(), &views)
	if len(views) < 1 || !strings.Contains(r.Body.String(), `"tx_summary":"You can transmit"`) || strings.Contains(r.Body.String(), "fire:bob") {
		t.Fatalf("shared agency view: %s", r.Body.String())
	}
	// Renamed and deleted accounts.
	if err := s.RemoveUser("fire", "bob"); err != nil {
		t.Fatal(err)
	}
	if containsString(s.zelloBridges["z1"].Mappings[0].TxUsers, "fire:bob") {
		t.Fatal("grant survived the account")
	}
}

// --- part 3 ----------------------------------------------------------------------------

func TestZelloEdgeCasesFixed(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	var maps []ZelloMapping
	for ch := ZelloChannelMin; ch <= ZelloChannelMax; ch++ {
		maps = append(maps, ZelloMapping{ZelloChannel: "z" + itoa(ch), MeshChannel: ch, AgencyID: "fire"})
	}
	s.zelloBridges["full"] = &ZelloBridge{ID: "full", Name: "Full", AgencyID: "fire", OwnerAgencyID: "fire", Mappings: maps}

	// Create with the block full: refused, never channel 0.
	r := doReq(h, "POST", "/api/zello-bridges", "super", `{"name":"N","network":"n","agency_id":"fire"}`)
	if r.Code != http.StatusConflict || !strings.Contains(r.Body.String(), "block 150-199 is full") {
		t.Fatalf("create with the block full: %d %s", r.Code, r.Body.String())
	}
	// A mapping with nowhere to go: refused, not double-booked.
	s.zelloBridges["z2"] = &ZelloBridge{ID: "z2", Name: "Two", AgencyID: "fire", OwnerAgencyID: "fire"}
	r = doReq(h, "POST", "/api/zello-bridges/z2/map", "super", `{"mappings":[{"zello_channel":"Ops","mesh_channel":150,"agency_id":"fire"}]}`)
	if r.Code != http.StatusConflict || len(s.zelloBridges["z2"].Mappings) != 0 {
		t.Fatalf("full map: %d %s, mappings %v", r.Code, r.Body.String(), s.zelloBridges["z2"].Mappings)
	}

	// PUT update validates mesh_channel like create.
	delete(s.zelloBridges, "full")
	s.zelloBridges["z3"] = &ZelloBridge{ID: "z3", Name: "Three", AgencyID: "fire", OwnerAgencyID: "fire",
		Mappings: []ZelloMapping{{ZelloChannel: "A", MeshChannel: 170, AgencyID: "fire"}}}
	s.zelloBridges["z4"] = &ZelloBridge{ID: "z4", Name: "Four", AgencyID: "fire", OwnerAgencyID: "fire",
		Mappings: []ZelloMapping{{ZelloChannel: "B", MeshChannel: 171, AgencyID: "fire"}}}
	put := func(ch int) int {
		return doReq(h, "PUT", "/api/zello-bridges/z3", "super",
			`{"name":"Three","network":"n","agency_id":"fire","mesh_channel":`+itoa(ch)+`}`).Code
	}
	if c := put(12); c != http.StatusBadRequest {
		t.Errorf("talkgroup number accepted: %d", c)
	}
	if c := put(171); c != http.StatusBadRequest {
		t.Errorf("another mapping's number accepted: %d", c)
	}
	if c := put(20000); c != http.StatusBadRequest {
		t.Errorf("extension number accepted with the switch off: %d", c)
	}
	if c := put(170); c != http.StatusOK {
		t.Errorf("its own number refused: %d", c)
	}
	if c := put(0); c != http.StatusOK {
		t.Errorf("0 (keep) refused: %d", c)
	}
	if c := put(180); c != http.StatusOK {
		t.Errorf("a free number refused: %d", c)
	}
}
