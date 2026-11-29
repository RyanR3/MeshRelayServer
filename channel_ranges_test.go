// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/binary"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChannelClassifiersAtBoundaries(t *testing.T) {
	type kinds struct{ tg, shared, lmr, zello bool }
	cases := map[int]kinds{
		-1: {}, 0: {tg: true}, 49: {tg: true}, 50: {shared: true}, 98: {shared: true}, 99: {},
		100: {lmr: true}, 149: {lmr: true}, 150: {zello: true}, 199: {zello: true}, 200: {}, 9999: {},
		10000: {shared: true}, 14999: {shared: true}, 15000: {lmr: true}, 19999: {lmr: true},
		20000: {zello: true}, 24999: {zello: true}, 25000: {}, 32767: {},
	}
	for ch, want := range cases {
		got := kinds{isTalkgroupChannel(ch), isSharedChannel(ch), isLMRChannel(ch), isZelloChannel(ch)}
		if got != want {
			t.Errorf("channel %d: got %+v, want %+v", ch, got, want)
		}
	}
	if ZelloExtChannelMax >= 32768 {
		t.Fatal("extension channels must stay below 32768 (signed 16-bit on the phones' local mesh)")
	}
}

// --- allocators -----------------------------------------------------------------

func TestLMRAllocatorExtension(t *testing.T) {
	s := newLMRTestServer()
	s.config = &Config{}
	for ch := LMRChannelMin; ch <= LMRChannelMax; ch++ {
		s.lmrBridges[itoa(ch)] = &LMRBridge{ID: itoa(ch), Channel: ch}
	}
	if ch := s.pickLMRChannel(); ch != 0 {
		t.Fatalf("switch off, block full: picked %d", ch)
	}
	if msg := s.lmrNoChannelError(); msg != "no free LMR channel (block 100-149 is full)" {
		t.Fatalf("switch off message changed: %q", msg)
	}
	s.config.ExtendedChannels = true
	if ch := s.pickLMRChannel(); ch != LMRExtChannelMin {
		t.Fatalf("switch on: picked %d, want %d", ch, LMRExtChannelMin)
	}
	// The original block is always used first.
	delete(s.lmrBridges, "120")
	if ch := s.pickLMRChannel(); ch != 120 {
		t.Fatalf("a free original channel was skipped: picked %d", ch)
	}
	s.lmrBridges["120"] = &LMRBridge{ID: "120", Channel: 120}
	for ch := LMRExtChannelMin; ch <= LMRExtChannelMax; ch++ {
		s.lmrBridges[itoa(ch)] = &LMRBridge{ID: itoa(ch), Channel: ch}
	}
	if ch := s.pickLMRChannel(); ch != 0 {
		t.Fatalf("both blocks full: picked %d", ch)
	}
	if msg := s.lmrNoChannelError(); !strings.Contains(msg, "100-149") || !strings.Contains(msg, "15000-19999") {
		t.Fatalf("both-full message does not name both ranges: %q", msg)
	}
}

func TestSharedAllocatorsExtension(t *testing.T) {
	s := newLMRTestServer()
	s.config = &Config{}
	s.agencies = map[string]*Agency{"a": {ID: "a"}, "b": {ID: "b"}}
	for ch := SharedChannelMin; ch <= SharedChannelMax; ch++ {
		s.mutualAidLinks[itoa(ch)] = &MutualAidLink{ID: itoa(ch), Channel: ch, Active: true, Agencies: []string{"a", "b"}}
	}
	if ch := s.pickMutualAidChannel(); ch != 0 {
		t.Fatalf("switch off: mutual aid picked %d", ch)
	}
	if ch := s.pickAdhocChannel("a"); ch != -1 {
		t.Fatalf("switch off: ad-hoc picked %d", ch)
	}
	if got := s.sharedFullError(); got != "no free mutual-aid channel — the shared block is full" {
		t.Fatalf("switch off message changed: %q", got)
	}
	s.config.ExtendedChannels = true
	if ch := s.pickMutualAidChannel(); ch != SharedExtChannelMax {
		t.Fatalf("switch on: mutual aid picked %d, want %d (highest first, as in 50-98)", ch, SharedExtChannelMax)
	}
	if ch := s.pickAdhocChannel("a"); ch != SharedExtChannelMin {
		t.Fatalf("switch on: ad-hoc picked %d, want %d", ch, SharedExtChannelMin)
	}
	if s.channels[channelKey("a", SharedExtChannelMin)] == nil {
		t.Fatal("an ad-hoc group on an extension number has no channel record")
	}
	link := s.createMutualAidLinkLocked([]string{"a", "b"}, "Ext", "test")
	if link == nil || link.Channel != SharedExtChannelMax || s.channels[channelKey("b", link.Channel)] == nil {
		t.Fatalf("mutual aid on the extension: %+v", link)
	}
	if got := s.sharedFullError(); !strings.Contains(got, "50-98") || !strings.Contains(got, "10000-14999") {
		t.Fatalf("switch-on message does not name both ranges: %q", got)
	}
}

func TestZelloAllocatorExtension(t *testing.T) {
	s := newLMRTestServer()
	s.config = &Config{}
	var maps []ZelloMapping
	for ch := ZelloChannelMin; ch <= ZelloChannelMax; ch++ {
		maps = append(maps, ZelloMapping{ZelloChannel: "z" + itoa(ch), MeshChannel: ch, AgencyID: "a"})
	}
	s.zelloBridges = map[string]*ZelloBridge{"z": {ID: "z", AgencyID: "a", Mappings: maps}}
	if ch := s.pickZelloBridgeChannel(); ch != 0 {
		t.Fatalf("switch off: picked %d", ch)
	}
	s.config.ExtendedChannels = true
	if ch := s.pickZelloBridgeChannel(); ch != ZelloExtChannelMin {
		t.Fatalf("switch on: picked %d", ch)
	}
}

// An explicit extension choice is refused with the switch off, a stored one
// is kept either way.
func TestZelloMappingExtensionChoice(t *testing.T) {
	s := newWebTestServer(t)
	s.zelloBridges["z1"] = &ZelloBridge{ID: "z1", Name: "T", AgencyID: "fire"}
	h := s.webHandler()
	body := `{"mappings":[{"zello_channel":"Ops","mesh_channel":20005,"agency_id":"fire"}]}`
	if rec := doReq(h, "POST", "/api/zello-bridges/z1/map", "super", body); rec.Code != http.StatusOK {
		t.Fatalf("map: %d %s", rec.Code, rec.Body.String())
	}
	if ch := s.zelloBridges["z1"].Mappings[0].MeshChannel; ch != ZelloChannelMin {
		t.Fatalf("switch off: an extension choice was accepted (%d)", ch)
	}
	s.config.ExtendedChannels = true
	doReq(h, "POST", "/api/zello-bridges/z1/map", "super", body)
	if ch := s.zelloBridges["z1"].Mappings[0].MeshChannel; ch != 20005 {
		t.Fatalf("switch on: extension choice not taken (%d)", ch)
	}
	// Switch off again: the stored mapping keeps its number on the next apply.
	s.config.ExtendedChannels = false
	doReq(h, "POST", "/api/zello-bridges/z1/map", "super", body)
	if ch := s.zelloBridges["z1"].Mappings[0].MeshChannel; ch != 20005 {
		t.Fatalf("turning the switch off moved a stored mapping to %d", ch)
	}
}

// --- stored extension channels load with the switch off -----------------------

func TestStoredExtensionChannelsLoadWithSwitchOff(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "lmr.json")
	os.WriteFile(path, []byte(`[{"id":"x","username":"gw","owner_agency_id":"a","agencies":["a","b"],"channel":15000,"enabled":true}]`), 0o600)
	s := newLMRTestServer()
	s.config = &Config{LMRBridgeFile: path}
	s.agencies = map[string]*Agency{"a": {ID: "a"}, "b": {ID: "b"}}
	s.loadLMRBridges()
	if s.lmrBridges["x"] == nil || s.lmrBridgeForChannel(15000) == nil || s.channels[channelKey("b", 15000)] == nil {
		t.Fatal("a bridge stored on 15000 did not load with extended_channels off")
	}
	// A mutual-aid link stored on an extension number gets its records at
	// start-up (ensureAgencyChannels runs for every agency after loading).
	s.mutualAidLinks["m"] = &MutualAidLink{ID: "m", Channel: 10050, Active: true, Agencies: []string{"a", "b"}}
	for _, a := range []string{"a", "b"} {
		s.ensureAgencyChannels(a)
	}
	if s.channels[channelKey("a", 10050)] == nil || s.channels[channelKey("b", 10050)] == nil {
		t.Fatal("a stored extension-block link has no channel records")
	}
}

// --- a bridge on 15000 behaves exactly like one on 100-149 -----------------------

func newLTXFixtureOn(t *testing.T, ch int) *ltxFixture {
	t.Helper()
	f := newLTXFixture(t)
	s := f.s
	f.bridge.Channel = ch
	for key, c := range s.channels {
		if channelNumFromKey(key) == 100 {
			delete(s.channels, key)
			c.ID = ch
			s.channels[channelKey(agencyFromKey(key), ch)] = c
		}
	}
	for _, c := range s.clients {
		c.Channel = ch
	}
	return f
}

func TestLMRExtensionChannelRules(t *testing.T) {
	const ch = LMRExtChannelMin

	// Transmit policy.
	f := newLTXFixtureOn(t, ch)
	f.bridge.TxPolicy = LMRTxOwner
	f.talk("shr:s1", 1)
	if f.heard("own:gw") != 0 || !hasType(f.sent["shr:s1"], PacketTypeFloorDenied) {
		t.Fatal("owner-only policy not enforced on 15000")
	}
	f.reset()
	f.talk("own:o1", 2)
	if f.heard("own:gw") != 1 || f.heard("shr:s1") != 1 {
		t.Fatal("owner's user did not reach the radio / listeners on 15000")
	}
	// Floor request refused up front.
	f.reset()
	s1 := f.s.clients["shr:s1"]
	f.s.handleFloorRequest(&FloorRequest{Channel: ch, User: "s1", Priority: PriorityResponder}, s1.Addr)
	if r, _, ok := floorDenied(f.sent["shr:s1"]); !ok || r != FloorDenyNoPermission {
		t.Fatal("PTT not refused up front on 15000")
	}

	// One talker per radio across agencies.
	g := newLTXFixtureOn(t, ch)
	g.talkKeep("own:o1", 1)
	g.talkKeep("shr:s1", 2)
	if g.heard("own:gw") != 1 {
		t.Fatal("two agencies keyed the radio at once on 15000")
	}
	if r, holder, _ := floorDenied(g.sent["shr:s1"]); r != FloorDenyBusy || holder != "o1 (Owner Co)" {
		t.Fatalf("interlock refusal on 15000: %d %q", r, holder)
	}

	// Share with every agency.
	h := newLTXFixtureOn(t, ch)
	h.bridge.ShareAll, h.bridge.TxPolicy = true, LMRTxOwner
	h.talk("own:o1", 1)
	if h.heard("oth:x1") != 1 {
		t.Fatal("share-all bridge on 15000 did not reach an unlisted agency")
	}

	// Listen only also holds back an emergency.
	e := newLTXFixtureOn(t, ch)
	e.bridge.TxPolicy = LMRTxNone
	e.s.agencies["shr"].EmergencyLMRBridge = "b1"
	e.s.forwardEmergencyToLMR("shr", "s1", []byte{PacketTypeAudioOpus, 1})
	if len(e.sent["own:gw"]) != 0 {
		t.Fatal("emergency keyed a listen-only bridge on 15000")
	}
}

// --- relays on extension numbers ---------------------------------------------------

func TestMutualAidOnExtensionRelays(t *testing.T) {
	f := newLTXFixture(t)
	s := f.s
	s.lmrBridges = map[string]*LMRBridge{} // no bridge here: plain mutual aid
	const ch = 10050
	s.mutualAidLinks["m"] = &MutualAidLink{ID: "m", Channel: ch, Active: true, Agencies: []string{"own", "oth"}}
	for _, a := range []string{"own", "oth"} {
		s.ensureAgencyChannels(a)
	}
	for _, who := range []string{"own:o1", "oth:x1"} {
		c := s.clients[who]
		delete(s.channels[channelKey(c.AgencyID, 100)].Clients, who)
		c.Channel = ch
		s.channels[channelKey(c.AgencyID, ch)].Clients[who] = c
	}
	f.talk("own:o1", 1)
	if f.heard("oth:x1") != 1 {
		t.Fatal("mutual aid on 10050 did not relay to the partner agency")
	}
}

func TestZelloOnExtensionRelays(t *testing.T) {
	s, sent := monitorTestServer(t)
	const ch = ZelloExtChannelMin
	b := &ZelloBridge{ID: "z1", AgencyID: "ag",
		Mappings:  []ZelloMapping{{ZelloChannel: "Ops", MeshChannel: ch, AgencyID: "ag"}},
		inStreams: map[int64]string{42: "Ops"}}
	// A phone tuned to the Zello channel, and one always-listening to it.
	for _, c := range s.clients {
		if c.Username == "mon" {
			c.MonitoredChannels = []int{ch}
		}
	}
	s.channels[channelKey("ag", ch)] = &Channel{ID: ch, Clients: map[string]*Client{}}
	tuned := s.clients[userKey("ag", "tuned")]
	s.channels[channelKey("ag", ch)].Clients[userKey("ag", "tuned")] = tuned
	for k := range sent {
		delete(sent, k)
	}
	s.handleZelloBinaryAudio(b, append([]byte{0x01, 0, 0, 0, 42, 0, 0, 0, 7}, 0x78, 0x9A))
	if len(sent["tuned"]) != 1 {
		t.Fatal("Zello audio on 20000 did not reach a tuned phone")
	}
	if v := readTagged(t, onlyPacket(t, sent, "mon")); v.channel != ch {
		t.Fatalf("monitor copy tagged %d, want %d", v.channel, ch)
	}
}

// --- agency talkgroups still stop at 49 ---------------------------------------------

func TestAgencyTalkgroupsStillStopAt49(t *testing.T) {
	s := newWebTestServer(t)
	s.config.ExtendedChannels = true
	h := s.webHandler()
	if rec := doReq(h, "PUT", "/api/my-agency/channels", "fireadmin", `{"count":51,"names":[]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("51 talkgroups accepted: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(h, "POST", "/api/agencies", "super", `{"id":"big","name":"Big","max_channels":15000}`); rec.Code != http.StatusOK {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}
	if a := s.agencies["big"]; a.MaxChannels != MaxAgencyTalkgroups || a.talkgroupCount() > MaxAgencyTalkgroups {
		t.Fatalf("agency talkgroups not clamped to 50: %+v", a)
	}
	if s.channels[channelKey("big", 10000)] != nil {
		t.Fatal("an agency got a record for an unused extension channel")
	}
}

// --- wire format: every channel field carries 24999 ---------------------------------

func TestWireChannelFieldsCarry24999(t *testing.T) {
	const ch = 24999
	i32 := func(v int) []byte { return binary.BigEndian.AppendUint32(nil, uint32(int32(v))) }
	str := func(v string) []byte { return append([]byte{byte(len(v) >> 8), byte(len(v))}, v...) }
	at := func(p []byte, off int) int { return int(int32(binary.BigEndian.Uint32(p[off : off+4]))) }

	// Client -> server.
	join := append(str("u"), i32(ch)...)
	if p, err := ParseJoinPacket(join); err != nil || p.Channel != ch {
		t.Errorf("JOIN: %v %+v", err, p)
	}
	mon := append([]byte{0, 2}, append(i32(ch), i32(15000)...)...)
	if p, err := ParseMonitorChannelsPacket(mon); err != nil || len(p.Channels) != 2 || p.Channels[0] != ch {
		t.Errorf("monitor list: %v %+v", err, p)
	}
	if p, err := ParseFloorRequest(append(append(i32(ch), str("u")...), 3)); err != nil || p.Channel != ch {
		t.Errorf("floor request: %v %+v", err, p)
	}
	if p, err := ParseEmergencyAlert(append(append(i32(ch), str("u")...), 1)); err != nil || p.Channel != ch {
		t.Errorf("emergency alert: %v %+v", err, p)
	}
	if p, err := ParseGroupInviteResponse(append(append(i32(ch), str("u")...), 1)); err != nil || p.Channel != ch {
		t.Errorf("group invite response: %v %+v", err, p)
	}
	if p, err := ParseGroupDisband(append(i32(ch), str("u")...)); err != nil || p.Channel != ch {
		t.Errorf("group disband: %v %+v", err, p)
	}
	if p, err := ParseTranscriptRequest(append(i32(ch), 1, 0, 5)); err != nil || int(p.Channel) != ch {
		t.Errorf("transcript request: %v %+v", err, p)
	}

	// Server -> client: [type][i32 channel] unless noted.
	for name, p := range map[string][]byte{
		"floor granted":   buildFloorGranted(ch, "u", 0, 0),
		"floor denied":    buildFloorDenied(ch, FloorDenyBusy, 0, "u"),
		"floor preempted": buildFloorPreempted(ch, "u", 1),
		"floor idle":      buildFloorIdle(ch),
		"floor taken":     buildFloorTaken(ch, "u", 1),
		"emergency alert": buildEmergencyAlert(ch, "u", true),
		"group info":      buildGroupInfo(ch, GroupTypePreconfigured, ""),
		"group invite":    buildGroupInvite(ch, "g", GroupTypePreconfigured, "u"),
		"tagged audio":    tagRTPAudio(ch, append([]byte{PacketTypeAudioRtp}, SerializeAudioRtpPacket(rtpOpus("u", 1))...)),
		"transcripts":     buildTranscriptPackets(int32(ch), 0, nil, true)[0],
		"console audio":   dispatchAudioFrame(ch, "u", "a", []byte{1}),
	} {
		if got := at(p, 1); got != ch {
			t.Errorf("%s: channel %d", name, got)
		}
	}
	// ChannelSwitch: [type][active][i32 channel][i16 len][name].
	if p := SerializeChannelSwitch(&ChannelSwitchPacket{Channel: ch, ChannelName: "n", Active: true}); at(p, 2) != ch {
		t.Errorf("channel announce: channel %d", at(p, 2))
	}
	// Monitor-tagged Opus (no RTP header from the sender).
	s := &Server{}
	opus := append([]byte{PacketTypeAudioOpus}, SerializeAudioPacket(&AudioPacket{Username: "u", AudioData: []byte{1}, Codec: CodecOpus})...)
	if p := s.monitorAudio("k", ch, opus); p[0] != PacketTypeAudioRtpChan || at(p, 1) != ch {
		t.Errorf("monitor-tagged opus: % x", p[:5])
	}
}

// The super admin's mutual-aid create: the real range in the message with
// the switch off (it used to say "10-19"), the extension with it on.
func TestMutualAidAPIExtension(t *testing.T) {
	s := newWebTestServer(t)
	for ch := SharedChannelMin; ch <= SharedChannelMax; ch++ {
		s.mutualAidLinks[itoa(ch)] = &MutualAidLink{ID: itoa(ch), Channel: ch, Active: true, Agencies: []string{"fire", "ems"}}
	}
	h := s.webHandler()
	body := `{"agencies":["fire","ems"],"channel_name":"Ext"}`
	rec := doReq(h, "POST", "/api/mutual-aid", "super", body)
	if rec.Code != http.StatusConflict || rec.Body.String() != `{"error":"no free channel — the shared block 50-98 is full (remove a patch or ad-hoc group)"}` {
		t.Fatalf("switch off: %d %s", rec.Code, rec.Body.String())
	}
	s.config.ExtendedChannels = true
	if rec := doReq(h, "POST", "/api/mutual-aid", "super", body); rec.Code != http.StatusOK {
		t.Fatalf("switch on: %d %s", rec.Code, rec.Body.String())
	}
	found := false
	for _, l := range s.mutualAidLinks {
		if l.Channel == SharedExtChannelMax && s.channels[channelKey("ems", l.Channel)] != nil {
			found = true
		}
	}
	if !found {
		t.Fatal("switch on: link not created on 14999 with channel records")
	}
}
