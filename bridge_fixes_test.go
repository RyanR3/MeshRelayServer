// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// --- a gateway login is exempt only on its own bridge's channel -----------------

func TestGatewayExemptOnlyOnItsOwnChannel(t *testing.T) {
	setup := func(t *testing.T, pol string, agencies []string) (*ltxFixture, *int) {
		f := newLTXFixture(t)
		s := f.s
		b2 := &LMRBridge{ID: "b2", Username: "gw2", OwnerAgencyID: "own", Agencies: []string{"own", "shr"}, Channel: 101,
			Enabled: true, TxPolicy: pol, TxAgencies: agencies}
		s.lmrBridges["b2"] = b2
		s.users["own:gw2"] = &UserAccount{Username: "gw2", AgencyID: "own"}
		s.ensureLMRChannel("own", 101, "B2")
		s.ensureLMRChannel("shr", 101, "B2")
		gw2addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 9), Port: 999}
		gw2 := &Client{Username: "gw2", AgencyID: "own", Account: "own:gw2", Addr: gw2addr, Channel: 101}
		s.clients["own:gw2"] = gw2
		s.channels["own:101"].Clients["own:gw2"] = gw2
		got := new(int)
		inner := s.testFloorSink
		s.testFloorSink = func(a *net.UDPAddr, d []byte) {
			if a.String() == gw2addr.String() {
				if d[0] == PacketTypeAudioRtp {
					*got++
				}
				return
			}
			inner(a, d)
		}
		gw := s.clients["own:gw"]
		delete(s.channels["own:100"].Clients, "own:gw")
		gw.Channel = 101
		s.channels["own:101"].Clients["own:gw"] = gw
		s1 := s.clients["shr:s1"]
		delete(s.channels["shr:100"].Clients, "shr:s1")
		s1.Channel = 101
		s.channels["shr:101"].Clients["shr:s1"] = s1
		return f, got
	}
	// Another bridge whose policy does not allow the gateway's agency: refused
	// (on v4.11.0 phones on that channel heard it, though the other radio did
	// not: its own gateway was held back by the policy).
	f, gw2got := setup(t, txSelected, []string{"shr"})
	f.talk("own:gw", 1)
	if *gw2got != 0 || f.heard("shr:s1") != 0 || !hasType(f.sent["own:gw"], PacketTypeFloorDenied) {
		t.Fatalf("gateway login on another bridge's channel: radio %d, phone %d", *gw2got, f.heard("shr:s1"))
	}
	f.reset()
	f.s.handleFloorRequest(&FloorRequest{Channel: 101, User: "gw", Priority: PriorityResponder}, f.s.clients["own:gw"].Addr)
	if r, _, ok := floorDenied(f.sent["own:gw"]); !ok || r != FloorDenyNoPermission {
		t.Fatal("its PTT there was not refused up front")
	}
	// The interlock now applies to it there.
	f, _ = setup(t, "", nil)
	f.s.lmrTalk = lmrTalkInterlock{}
	f.s.handleAudioPacket(rtpOpus("s1", 1), f.s.clients["shr:s1"].Addr)
	f.reset()
	f.s.handleAudioPacket(rtpOpus("gw", 2), f.s.clients["own:gw"].Addr)
	if f.heard("shr:s1") != 0 {
		t.Fatal("a gateway login skipped the one-talker interlock on another bridge's channel")
	}
	// No automatic floor there.
	f, _ = setup(t, "", nil)
	f.s.floorOn.Store("own", floorModeBusy)
	if f.s.autoFloorForGateway(f.s.clients["own:gw"], channelKey("own", 101)) {
		t.Fatal("a gateway login got the floor automatically on another bridge's channel")
	}

	// Its own channel: still exempt, whatever the policy.
	g := newLTXFixture(t)
	g.bridge.TxPolicy = txNone
	g.talk("own:gw", 3)
	if g.heard("own:o1") != 1 || hasType(g.sent["own:gw"], PacketTypeFloorDenied) {
		t.Fatal("the gateway's own radio audio was gated")
	}

	// A Zello channel (policy none): refused, and nothing reaches Zello.
	z := newZTXFixture(t, 150)
	z.s.lmrBridges["b1"] = &LMRBridge{ID: "b1", Username: "o2", OwnerAgencyID: "own", Agencies: []string{"own"}, Channel: 100, Enabled: true}
	z.talk("own:o2", 1)
	if len(z.zsent) != 0 || z.heard("own:o1") != 0 || !hasType(z.sent["own:o2"], PacketTypeFloorDenied) {
		t.Fatalf("gateway login on a listen-only Zello channel: zello %d, phones %d", len(z.zsent), z.heard("own:o1"))
	}
}

// --- presence does not cross agencies through share-all ---------------------------

func TestPresenceNotRelayedAcrossShareAll(t *testing.T) {
	f := newLTXFixture(t)
	s := f.s
	f.bridge.ShareAll, f.bridge.TxPolicy = true, LMRTxOwner
	s.ensureLMRChannel("oth", 100, "B")
	s.channels["oth:100"].Clients["oth:x1"] = s.clients["oth:x1"]
	f.reset()
	s.handleHeartbeat(&HeartbeatPacket{Username: "x1"}, s.clients["oth:x1"].Addr)
	for _, who := range []string{"own:o1", "shr:s1", "own:gw"} {
		if hasType(f.sent[who], PacketTypeHeartbeat) {
			t.Fatalf("%s got the presence of a phone of an agency reached only by share-all", who)
		}
	}
	f.reset()
	s.handleHeartbeat(&HeartbeatPacket{Username: "s1"}, s.clients["shr:s1"].Addr)
	if !hasType(f.sent["own:o1"], PacketTypeHeartbeat) {
		t.Fatal("presence between agencies on the bridge's list stopped")
	}
	if hasType(f.sent["oth:x1"], PacketTypeHeartbeat) {
		t.Fatal("a share-all-only agency got a listed agency's presence")
	}
	// Audio still reaches the share-all agency.
	f.talk("own:o1", 1)
	if f.heard("oth:x1") != 1 {
		t.Fatal("audio stopped reaching the share-all agency")
	}
}

// Presence on a mutual-aid link is unchanged.
func TestPresenceOnMutualAidUnchanged(t *testing.T) {
	f := newLTXFixture(t)
	s := f.s
	ch := SharedChannelMin
	s.mutualAidLinks["m"] = &MutualAidLink{ID: "m", Agencies: []string{"own", "oth"}, Channel: ch, Active: true}
	for _, who := range []string{"own:o1", "oth:x1"} {
		c := s.clients[who]
		delete(s.channels[channelKey(c.AgencyID, 100)].Clients, who)
		c.Channel = ch
		key := channelKey(c.AgencyID, ch)
		if s.channels[key] == nil {
			s.channels[key] = &Channel{ID: ch, Clients: map[string]*Client{}}
		}
		s.channels[key].Clients[who] = c
	}
	s.handleHeartbeat(&HeartbeatPacket{Username: "x1"}, s.clients["oth:x1"].Addr)
	if !hasType(f.sent["own:o1"], PacketTypeHeartbeat) {
		t.Fatal("presence stopped crossing a mutual-aid link")
	}
}

// --- deleting an agency forgets it on bridges -----------------------------------------

func TestAgencyDeleteForgetsEverything(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	s.agencies["tmp"] = &Agency{ID: "tmp", Name: "TMP"}
	s.lmrBridges["b"] = &LMRBridge{ID: "b", Username: "gw", OwnerAgencyID: "fire", Agencies: []string{"fire", "tmp"}, Channel: 100, Enabled: true,
		TxPolicy: txSelected, TxAgencies: []string{"tmp"}, TxUsers: []string{"tmp:old"}}
	// A bridge the deleted agency owned: the owner entry stays (the gateway
	// account lives there); its grants go.
	s.lmrBridges["ob"] = &LMRBridge{ID: "ob", Username: "gw2", OwnerAgencyID: "tmp", Agencies: []string{"tmp", "fire"}, Channel: 101, Enabled: true,
		TxPolicy: txSelected, TxAgencies: []string{"tmp", "fire"}, TxUsers: []string{"tmp:old", "fire:keep"}}
	s.zelloBridges["z"] = &ZelloBridge{ID: "z", Name: "Z", AgencyID: "tmp", OwnerAgencyID: "tmp",
		Mappings: []ZelloMapping{{ZelloChannel: "Ops", MeshChannel: 150, AgencyID: "tmp"},
			{ZelloChannel: "Shared", MeshChannel: 151, AgencyID: "fire", ExtraAgencies: []string{"tmp"}, TxAgencies: []string{"tmp"}, TxUsers: []string{"tmp:old"}},
			{ZelloChannel: "Default", MeshChannel: 152}}} // agency from the bridge default
	s.mu.Lock()
	s.syncZelloChannelsLocked()
	s.mu.Unlock()
	if r := doReq(h, "DELETE", "/api/agencies/tmp", "super", ""); r.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", r.Code, r.Body.String())
	}
	doReq(h, "POST", "/api/agencies", "super", `{"id":"tmp","name":"New TMP"}`)
	b := s.lmrBridges["b"]
	if b.servesAgency("tmp") || len(b.TxAgencies)+len(b.TxUsers) != 0 {
		t.Fatalf("LMR bridge kept the agency: %v %v %v", b.Agencies, b.TxAgencies, b.TxUsers)
	}
	ob := s.lmrBridges["ob"]
	if ob.ownerAgency() != "tmp" || strings.Join(ob.TxAgencies, ",") != "fire" || strings.Join(ob.TxUsers, ",") != "fire:keep" {
		t.Fatalf("owned LMR bridge: %v %v %v", ob.Agencies, ob.TxAgencies, ob.TxUsers)
	}
	z := s.zelloBridges["z"]
	if z.OwnerAgencyID != "" || z.ownedBy("tmp") || len(z.Mappings) != 1 || z.Mappings[0].servesAgency("tmp") ||
		len(z.Mappings[0].TxAgencies)+len(z.Mappings[0].TxUsers) != 0 {
		t.Fatalf("Zello bridge kept the agency: owner %q mappings %+v", z.OwnerAgencyID, z.Mappings)
	}
	for _, ch := range []int{150, 151, 152} {
		if s.channels[channelKey("tmp", ch)] != nil {
			t.Fatalf("the new agency got the old one's Zello channel record %d", ch)
		}
	}
	// Both files were saved without the old agency's grants.
	for _, p := range []string{s.config.LMRBridgeFile, s.config.ZelloBridgesFile} {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "tmp:old") || strings.Contains(string(data), `"extra_agencies"`) {
			t.Fatalf("%s still has the deleted agency: %s", p, data)
		}
	}
}

// --- channel text on a bridge channel follows who may transmit --------------------------

func bridgeTexts(pk [][]byte, content string) int {
	n := 0
	for _, p := range pk {
		if p[0] == PacketTypeText && strings.Contains(string(p), content) {
			n++
		}
	}
	return n
}

func sendChannelText(s *Server, who, content string) {
	c := s.clients[who]
	s.handleTextPacket(&TextMessagePacket{Sender: c.Username, Content: content}, c.Addr)
}

func TestBridgeChannelTextFollowsTransmitRule(t *testing.T) {
	// Default bridge (policy ""): everyone it reaches, as before.
	f := newLTXFixture(t)
	sendChannelText(f.s, "shr:s1", "default ok")
	if bridgeTexts(f.sent["own:o1"], "default ok") != 1 {
		t.Fatal("text on a default LMR bridge was not relayed")
	}
	if bridgeTexts(f.sent["shr:s1"], "Server") != 0 {
		t.Fatal("a sender on a default LMR bridge was told off")
	}

	// Owner only: the owner's phone is relayed, the shared agency's is not.
	f = newLTXFixture(t)
	f.bridge.TxPolicy = LMRTxOwner
	sendChannelText(f.s, "own:o1", "owner says")
	if bridgeTexts(f.sent["shr:s1"], "owner says") != 1 {
		t.Fatal("an allowed sender's text was not relayed")
	}
	sendChannelText(f.s, "shr:s1", "refused one")
	sendChannelText(f.s, "shr:s1", "refused two")
	if bridgeTexts(f.sent["own:o1"], "refused") != 0 || bridgeTexts(f.sent["shr:s2"], "refused") != 0 {
		t.Fatal("a refused sender's text was relayed")
	}
	if n := bridgeTexts(f.sent["shr:s1"], "Your message was not sent"); n != 1 {
		t.Fatalf("the refused sender was told %d times, want once", n)
	}
	// Private messages are not channel text: untouched.
	f.s.handleTextPacket(&TextMessagePacket{Sender: "s1", Recipient: "s2", Content: "private"}, f.s.clients["shr:s1"].Addr)
	if bridgeTexts(f.sent["shr:s2"], "private") != 1 {
		t.Fatal("a private message was refused")
	}
	// A unit in emergency still gets through.
	f.s.emergCalls = map[string]map[string]*emergencyCall{"shr": {"s1": {User: "s1", WorkingChannel: 100, Since: time.Now()}}}
	sendChannelText(f.s, "shr:s1", "need help")
	if bridgeTexts(f.sent["own:o1"], "need help") != 1 {
		t.Fatal("text from a unit in emergency was refused")
	}
	f.s.emergCalls = nil

	// Listen only: even the owner; the gateway on its own channel is exempt.
	f = newLTXFixture(t)
	f.bridge.TxPolicy = LMRTxNone
	sendChannelText(f.s, "own:o1", "nobody")
	if bridgeTexts(f.sent["own:gw"], "nobody") != 0 {
		t.Fatal("text was relayed on a listen-only bridge")
	}
	sendChannelText(f.s, "own:gw", "from radio")
	if bridgeTexts(f.sent["own:o1"], "from radio") != 1 {
		t.Fatal("the bridge's own gateway was refused on its own channel")
	}

	// Share-all: an agency reached only by share-all is held to the rule.
	f = newLTXFixture(t)
	f.bridge.ShareAll, f.bridge.TxPolicy = true, LMRTxOwner
	f.s.ensureLMRChannel("oth", 100, "B")
	f.s.channels["oth:100"].Clients["oth:x1"] = f.s.clients["oth:x1"]
	sendChannelText(f.s, "oth:x1", "outsider")
	if bridgeTexts(f.sent["own:o1"], "outsider") != 0 || bridgeTexts(f.sent["shr:s1"], "outsider") != 0 {
		t.Fatal("a share-all agency's text was relayed against the rule")
	}

	// The one-talker interlock does not apply to text.
	f = newLTXFixture(t)
	f.s.lmrTalk = lmrTalkInterlock{}
	f.talkKeep("shr:s1", 1)
	sendChannelText(f.s, "own:o1", "while busy")
	if bridgeTexts(f.sent["shr:s1"], "while busy") != 1 {
		t.Fatal("text was held off by the one-talker interlock")
	}
}

func TestZelloChannelTextFollowsTransmitRule(t *testing.T) {
	// No policy: nobody may transmit, so nobody may post.
	z := newZTXFixture(t, 150)
	sendChannelText(z.s, "own:o1", "zello none")
	if bridgeTexts(z.sent["own:o2"], "zello none") != 0 {
		t.Fatal("text was relayed on a Zello channel nobody may transmit on")
	}
	if bridgeTexts(z.sent["own:o1"], "Your message was not sent") != 1 {
		t.Fatal("the refused sender was not told")
	}
	// Everyone: relayed.
	z = newZTXFixture(t, 150)
	z.mapping().TxPolicy = txEveryone
	sendChannelText(z.s, "own:o1", "zello ok")
	if bridgeTexts(z.sent["own:o2"], "zello ok") != 1 {
		t.Fatal("an allowed sender's text on a Zello channel was not relayed")
	}
	// Owner only: the shared agency is refused.
	z = newZTXFixture(t, 150)
	z.mapping().TxPolicy = txOwner
	sendChannelText(z.s, "shr:s1", "zello shr")
	if bridgeTexts(z.sent["shr:s2"], "zello shr") != 0 {
		t.Fatal("a refused sender's text on a Zello channel was relayed")
	}
}

func TestOrdinaryChannelTextUnchanged(t *testing.T) {
	// A Zello mapping nobody may transmit on elsewhere does not touch an
	// ordinary talkgroup of the same agency.
	z := newZTXFixture(t, 150)
	s := z.s
	o1 := s.clients["own:o1"]
	delete(s.channels[channelKey("own", 150)].Clients, "own:o1")
	o1.Channel = 0
	s.channels[channelKey("own", 0)].Clients["own:o1"] = o1
	sendChannelText(s, "own:o1", "talkgroup")
	if bridgeTexts(z.sent["own:mon"], "talkgroup") != 1 {
		t.Fatal("own-agency text on an ordinary talkgroup was not relayed")
	}
	if bridgeTexts(z.sent["own:o1"], "Your message was not sent") != 0 {
		t.Fatal("a sender on an ordinary talkgroup was told off")
	}

	// A mutual-aid channel: text crosses the link as before.
	f := newLTXFixture(t)
	f.bridge.TxPolicy = LMRTxNone
	ls := f.s
	ch := SharedChannelMin
	ls.mutualAidLinks["m"] = &MutualAidLink{ID: "m", Agencies: []string{"own", "oth"}, Channel: ch, Active: true}
	for _, who := range []string{"own:o1", "oth:x1"} {
		c := ls.clients[who]
		delete(ls.channels[channelKey(c.AgencyID, 100)].Clients, who)
		c.Channel = ch
		key := channelKey(c.AgencyID, ch)
		if ls.channels[key] == nil {
			ls.channels[key] = &Channel{ID: ch, Clients: map[string]*Client{}}
		}
		ls.channels[key].Clients[who] = c
	}
	sendChannelText(ls, "oth:x1", "mutual aid")
	if bridgeTexts(f.sent["own:o1"], "mutual aid") != 1 {
		t.Fatal("text stopped crossing a mutual-aid link")
	}
}
