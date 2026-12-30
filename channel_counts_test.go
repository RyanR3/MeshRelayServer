// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// --- helpers -------------------------------------------------------------------

// ccPkt is one decoded CHANNEL_COUNTS packet.
type ccPkt struct {
	full bool
	vals map[int]countVal
	ord  []int
}

// ccDecode decodes a 0x46 packet the way a client must: unknown flag bits and
// trailing bytes are ignored.
func ccDecode(t *testing.T, p []byte) ccPkt {
	t.Helper()
	if len(p) < countsHeaderLen || p[0] != PacketTypeChannelCounts || p[1] != 1 {
		t.Fatalf("not a version-1 CHANNEL_COUNTS packet: % x", p)
	}
	n := int(binary.BigEndian.Uint16(p[3:5]))
	if len(p) < countsHeaderLen+countsEntryLen*n {
		t.Fatalf("short packet: %d entries in %d bytes", n, len(p))
	}
	out := ccPkt{full: p[2]&countsFlagFull != 0, vals: map[int]countVal{}}
	for i := 0; i < n; i++ {
		o := countsHeaderLen + i*countsEntryLen
		ch := int(int32(binary.BigEndian.Uint32(p[o:])))
		out.vals[ch] = countVal{n: binary.BigEndian.Uint16(p[o+4:]), f: p[o+6]}
		out.ord = append(out.ord, ch)
	}
	return out
}

// ccTake: the CHANNEL_COUNTS packets addr was sent (clears what it was sent).
func ccTake(t *testing.T, sink *secSink, addr *net.UDPAddr) []ccPkt {
	t.Helper()
	var out []ccPkt
	for _, p := range sink.take(addr) {
		if len(p) > 0 && p[0] == PacketTypeChannelCounts {
			out = append(out, ccDecode(t, p))
		}
	}
	return out
}

func ccOne(t *testing.T, sink *secSink, addr *net.UDPAddr, what string) ccPkt {
	t.Helper()
	pk := ccTake(t, sink, addr)
	if len(pk) != 1 {
		t.Fatalf("%s: got %d CHANNEL_COUNTS packets, want 1", what, len(pk))
	}
	return pk[0]
}

func ccNone(t *testing.T, sink *secSink, addr *net.UDPAddr, what string) {
	t.Helper()
	if pk := ccTake(t, sink, addr); len(pk) != 0 {
		t.Fatalf("%s: got %d CHANNEL_COUNTS packets (%+v), want none", what, len(pk), pk)
	}
}

// ccServer: newSecTestServer (agencies a1, a2) with a3 and a4 and the
// production always-listen index.
func ccServer(t *testing.T) (*Server, *secSink) {
	t.Helper()
	s, sink := newSecTestServer(t)
	s.monIndex = map[int]map[string]struct{}{}
	s.config.DirChannelFile = filepath.Join(t.TempDir(), "dir.json")
	for _, a := range []string{"a3", "a4"} {
		s.agencies[a] = &Agency{ID: a, Name: "Agency " + a, MaxUsers: 100}
		s.ensureAgencyChannels(a)
	}
	return s, sink
}

var ccPortN int

// ccPhone signs a phone in through the real path, JOINs ch and sends one
// heartbeat with flags.
func ccPhone(t *testing.T, s *Server, sink *secSink, agency, name string, ch int, flags byte) *net.UDPAddr {
	t.Helper()
	ccPortN++
	addr := &net.UDPAddr{IP: net.IPv4(198, 51, 100, byte(ccPortN%250+1)), Port: 30000 + ccPortN}
	if s.users[userKey(agency, name)] == nil {
		addUser(s, agency, name, name+"-password-123")
	}
	if ok, msg := loginWith(t, s, sink, addr, name, agency, name+"-password-123"); !ok {
		t.Fatalf("login %s/%s: %s", agency, name, msg)
	}
	join(s, addr, name, ch)
	s.handleHeartbeat(&HeartbeatPacket{Username: name, Flags: flags}, addr)
	return addr
}

const ccFlags = HeartbeatFlagCatalog | HeartbeatFlagCounts

// ccValue: what phone (agency, name) would be told for ch now.
func ccValue(s *Server, agency, name string, ch int) countVal {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := s.clients[userKey(agency, name)]
	if c == nil {
		return countVal{n: 9999}
	}
	return s.newCountsPassLocked(time.Now()).value(c, ch)
}

// ccList: the channels phone (agency, name) is given counts for.
func ccList(s *Server, agency, name string) []int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := s.clients[userKey(agency, name)]
	return s.countsChannelsLocked(c, s.newCountsPassLocked(time.Now()))
}

func ccWant(t *testing.T, what string, got countVal, n uint16, f byte) {
	t.Helper()
	if got.n != n || got.f != f {
		t.Errorf("%s: count %d flags %#02x, want %d %#02x", what, got.n, got.f, n, f)
	}
}

// --- the packet -------------------------------------------------------------------

// The golden bytes are also in docs/CHANNEL_COUNTS.md (the Android client
// decodes the same examples).
func TestCountsPacketGolden(t *testing.T) {
	cases := []struct {
		full bool
		es   []countEntry
		hex  string
	}{
		{true, []countEntry{{0, countVal{3, 0}}, {25000, countVal{1, countsChRadio | countsChConsole}}},
			"46 01 01 00 02 00 00 00 00 00 03 00 00 00 61 a8 00 01 03"},
		{false, []countEntry{{100, countVal{0, countsChRadio}}}, "46 01 00 00 01 00 00 00 64 00 00 01"},
		{true, nil, "46 01 01 00 00"},
		{false, []countEntry{{51, countVal{65535, countsChConsole}}}, "46 01 00 00 01 00 00 00 33 ff ff 02"},
	}
	doc, err := os.ReadFile("docs/CHANNEL_COUNTS.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		got := buildChannelCounts(c.full, c.es)
		want, _ := hex.DecodeString(strings.ReplaceAll(c.hex, " ", ""))
		if hex.EncodeToString(got) != hex.EncodeToString(want) {
			t.Errorf("built % x, want %s", got, c.hex)
		}
		if !strings.Contains(string(doc), c.hex) {
			t.Errorf("docs/CHANNEL_COUNTS.md lacks the example %q", c.hex)
		}
		// A client ignores trailing bytes and unknown flag bits.
		p := ccDecode(t, append(append([]byte(nil), got...), 0xEE, 0xEE))
		if p.full != c.full || len(p.vals) != len(c.es) {
			t.Errorf("decode of % x: %+v", got, p)
		}
	}
	if PacketTypeChannelCounts != 0x46 || HeartbeatFlagCounts != 0x10 || countsHeaderLen+countsEntryLen*countsMaxEntries > 1100 {
		t.Fatal("wire constants moved")
	}
	// 0x10 is a new heartbeat bit; 0x46 a new packet type.
	for _, f := range []byte{HeartbeatFlagLowPower, HeartbeatFlagEmergencyChannel, HeartbeatFlagCatalog, HeartbeatFlagImages} {
		if f == HeartbeatFlagCounts {
			t.Fatal("heartbeat flag 0x10 already taken")
		}
	}
	if PacketTypeSecRetry >= PacketTypeChannelCounts {
		t.Fatal("packet type 0x46 overlaps the secure range")
	}
}

// --- who counts -------------------------------------------------------------------

func TestCountsTalkgroupTunedAndAlwaysListen(t *testing.T) {
	s, sink := ccServer(t)
	r := ccPhone(t, s, sink, "a1", "r", 0, ccFlags)
	full := ccOne(t, sink, r, "subscription")
	if !full.full || full.ord[0] != 0 || len(full.vals) != DefaultAgencyChannels {
		t.Fatalf("first FULL: full=%v order %v (%d entries)", full.full, full.ord, len(full.vals))
	}
	ccPhone(t, s, sink, "a1", "x", 1, 0)                                   // tuned to 1
	y := ccPhone(t, s, sink, "a1", "y", 2, 0)                              // always-listening to 1
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{1}}, y) //
	ccPhone(t, s, sink, "a2", "w", 1, 0)                                   // another agency's 1
	ccPhone(t, s, sink, "a1", "z", 0, 0)                                   // on r's own channel
	ccWant(t, "talkgroup 1 (one tuned, one always-listening)", ccValue(s, "a1", "r", 1), 2, 0)
	ccWant(t, "talkgroup 0 (r itself left out)", ccValue(s, "a1", "r", 0), 1, 0)
	ccWant(t, "talkgroup 2", ccValue(s, "a1", "r", 2), 1, 0)
	ccWant(t, "talkgroup 3 (empty)", ccValue(s, "a1", "r", 3), 0, 0)
	ccWant(t, "w's talkgroup 1 (only itself)", ccValue(s, "a2", "w", 1), 0, 0)
}

func TestCountsMutualAidTwoAgencies(t *testing.T) {
	s, sink := ccServer(t)
	s.mutualAidLinks["l1"] = &MutualAidLink{ID: "l1", Agencies: []string{"a1", "a2"}, Channel: 50, ChannelName: "MA", Active: true}
	ccPhone(t, s, sink, "a1", "r", 0, ccFlags)
	ccPhone(t, s, sink, "a1", "p", 50, 0)
	ccPhone(t, s, sink, "a2", "q", 50, 0)
	m := ccPhone(t, s, sink, "a2", "m", 0, 0)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{50}}, m)
	ccPhone(t, s, sink, "a3", "out", 0, 0) // not on the link
	ccWant(t, "r on the link channel", ccValue(s, "a1", "r", 50), 3, 0)
	ccWant(t, "q (other side)", ccValue(s, "a2", "q", 50), 2, 0)
	if !containsInt(ccList(s, "a1", "r"), 50) {
		t.Error("the mutual-aid channel is not in r's list")
	}
	if containsInt(ccList(s, "a3", "out"), 50) {
		t.Error("an agency off the link is given the link's channel")
	}
}

func TestCountsSharedChannelThreeAgencies(t *testing.T) {
	s, sink := ccServer(t)
	d := addDir(t, s, dirCreateSpec{Name: "County 1", Owner: "a1", TxPolicy: txOwner})
	s.mu.Lock()
	d.Agencies = append(d.Agencies, "a2", "a3")
	s.mu.Unlock()
	r := ccPhone(t, s, sink, "a1", "r", d.Number, ccFlags)
	ccPhone(t, s, sink, "a2", "b", d.Number, 0)
	c := ccPhone(t, s, sink, "a3", "c", 0, ccFlags)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{d.Number}}, c)
	e := ccPhone(t, s, sink, "a4", "e", d.Number, ccFlags) // no rights
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{d.Number}}, e)
	ccWant(t, "owner's phone", ccValue(s, "a1", "r", d.Number), 2, 0)
	// c may only listen: the count is still who would hear a talker of a3.
	ccWant(t, "listen-only agency's phone", ccValue(s, "a3", "c", d.Number), 2, 0)
	if !containsInt(ccList(s, "a1", "r"), d.Number) || !containsInt(ccList(s, "a3", "c"), d.Number) {
		t.Error("the shared channel is missing from a list")
	}
	if containsInt(ccList(s, "a4", "e"), d.Number) {
		t.Error("an agency the channel does not reach is given a count for it")
	}
	s.countsRun(time.Now(), "")
	for _, p := range ccTake(t, sink, e) {
		if _, ok := p.vals[d.Number]; ok {
			t.Fatal("the no-rights phone was sent a count for the shared channel")
		}
	}
	_ = r
}

func TestCountsExcludedAccounts(t *testing.T) {
	s, sink := ccServer(t)
	ccPhone(t, s, sink, "a1", "r", 0, ccFlags)
	ccPhone(t, s, sink, "a1", "dis", 1, 0)
	ccPhone(t, s, sink, "a1", "boss", 2, 0)
	ccPhone(t, s, sink, "a1", "g1", 1, 0)
	ccPhone(t, s, sink, "a1", "g2", 1, 0)
	ccPhone(t, s, sink, "a1", "ok", 1, 0)
	ccWant(t, "before", ccValue(s, "a1", "r", 1), 4, 0)
	s.mu.Lock()
	s.users[userKey("a1", "dis")].Disabled = &AccountDisabled{}
	past := time.Now().Add(-time.Minute)
	future := time.Now().Add(time.Hour)
	g1 := s.users[userKey("a1", "g1")]
	g1.InvitedBy, g1.GuestExpiresAt = "boss", &future
	s.users[userKey("a1", "boss")].Disabled = &AccountDisabled{} // g1's inviter
	g2 := s.users[userKey("a1", "g2")]
	g2.InvitedBy, g2.GuestExpiresAt = "ok", &past // expired
	s.mu.Unlock()
	ccWant(t, "disabled, guest of a disabled inviter and an expired guest left out", ccValue(s, "a1", "r", 1), 1, 0)
}

func TestCountsEmergencyChannelNeverReported(t *testing.T) {
	s, sink := ccServer(t)
	r := ccPhone(t, s, sink, "a1", "r", EmergencyChannel, ccFlags)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{EmergencyChannel, 1}}, r)
	ccPhone(t, s, sink, "a1", "x", EmergencyChannel, 0)
	if containsInt(ccList(s, "a1", "r"), EmergencyChannel) {
		t.Fatal("EMERGENCY is in the list")
	}
	s.countsMarkAll()
	s.countsRun(time.Now().Add(time.Minute), "")
	for _, p := range ccTake(t, sink, r) {
		if _, ok := p.vals[EmergencyChannel]; ok {
			t.Fatal("EMERGENCY was sent")
		}
	}
}

// --- radios and consoles ---------------------------------------------------------

func TestCountsGatewayIsRadioNotPerson(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	// olive (a1) on the bridge's channel 100 with the gateway; dual and
	// watch (a2) always-listen to 100.
	ccWant(t, "bridge channel, olive", ccValue(s, "a1", "olive", 100), 2, countsChRadio)
	ccWant(t, "bridge channel, dual (a2)", ccValue(s, "a2", "dual", 100), 2, countsChRadio)
	// Only the owner agency may key the radio now: a2's phones get no radio.
	s.mu.Lock()
	f.b.TxPolicy = LMRTxOwner
	s.mu.Unlock()
	ccWant(t, "bridge channel, a2 may not key", ccValue(s, "a2", "dual", 100), 2, 0)
	ccWant(t, "bridge channel, owner may key", ccValue(s, "a1", "olive", 100), 2, countsChRadio)
	s.mu.Lock()
	f.b.TxPolicy = LMRTxEveryone
	s.mu.Unlock()

	// The linked shared channel: alice, bob, dual tuned; mon and watch
	// always-listen. Radio only while alice's talk would key it.
	ccWant(t, "linked, transmit off", ccValue(s, "a1", "alice", f.d.Number), 4, 0)
	f.link(t, "b1", true)
	ccWant(t, "linked, transmit on", ccValue(s, "a1", "alice", f.d.Number), 4, countsChRadio)
	s.mu.Lock()
	f.d.TxPolicy, f.d.TxAgencies = txSelected, []string{"a1"}
	s.mu.Unlock()
	ccWant(t, "linked, bob may not talk", ccValue(s, "a2", "bob", f.d.Number), 4, 0)
	ccWant(t, "linked, alice may", ccValue(s, "a1", "alice", f.d.Number), 4, countsChRadio)

	// Paused bridge: no radio anywhere.
	s.mu.Lock()
	f.b.Enabled = false
	s.refreshPausedGateways()
	s.mu.Unlock()
	ccWant(t, "paused, linked", ccValue(s, "a1", "alice", f.d.Number), 4, 0)
	// A paused bridge no longer joins a2 to channel 100 either (the relay's
	// partner list), so only a1's own phones there would count.
	ccWant(t, "paused, bridge channel", ccValue(s, "a1", "olive", 100), 0, 0)
}

func TestCountsZelloIsRadio(t *testing.T) {
	s, sink := ccServer(t)
	zb := &ZelloBridge{ID: "z1", Name: "Z", Enabled: true, AgencyID: "a1",
		Mappings: []ZelloMapping{{ZelloChannel: "Dispatch", MeshChannel: ZelloChannelMin, AgencyID: "a1", TxPolicy: txEveryone}}}
	s.zelloBridges["z1"] = zb
	s.mu.Lock()
	s.channels[channelKey("a1", ZelloChannelMin)] = &Channel{ID: ZelloChannelMin, Clients: map[string]*Client{}}
	s.mu.Unlock()
	ccPhone(t, s, sink, "a1", "r", 0, ccFlags)
	ccWant(t, "Zello session down", ccValue(s, "a1", "r", ZelloChannelMin), 0, 0)
	zb.running = 1
	ccWant(t, "Zello session up", ccValue(s, "a1", "r", ZelloChannelMin), 0, countsChRadio)
	s.mu.Lock()
	zb.Mappings[0].TxPolicy = txNone
	s.mu.Unlock()
	ccWant(t, "Zello listen only", ccValue(s, "a1", "r", ZelloChannelMin), 0, 0)
}

func TestCountsConsoleIsFlagNotPerson(t *testing.T) {
	s, sink, d, _, cons := consoleServer(t)
	_ = sink
	// Consoles start on channel 0: the super admin console hears every
	// agency's 0, and a1's console a1's.
	ccWant(t, "talkgroup 0 with consoles", ccValue(s, "a1", "alice", 0), 0, countsChConsole)
	ccWant(t, "talkgroup 3, no console", ccValue(s, "a1", "alice", 3), 0, 0)
	for _, c := range cons {
		tune(s, c, 7)
	}
	ccWant(t, "talkgroup 0, consoles gone", ccValue(s, "a1", "alice", 0), 0, 0)
	ccWant(t, "talkgroup 7", ccValue(s, "a1", "alice", 7), 0, countsChConsole)
	// A shared channel: a console that keeps and monitors it.
	if kept := s.consoleKeepShared(cons["d2"].key, []string{d.ID}); len(kept) != 1 {
		t.Fatal("keep refused")
	}
	ccWant(t, "shared, kept but not listening", ccValue(s, "a1", "alice", d.Number), 2, 0)
	tune(s, cons["d2"], d.Number)
	ccWant(t, "shared, console tuned", ccValue(s, "a1", "alice", d.Number), 2, countsChConsole)
}

// The count is what the relay does: every phone (not gateway, not console)
// that receives the frame, and the flags are whether the radio and a console
// got it. Checked for each phone and channel of the radio fixture by really
// talking.
func TestCountsMatchRelay(t *testing.T) {
	sawPhones, sawRadio, sawConsole := false, false, false
	defer func() {
		if !sawPhones || !sawRadio || !sawConsole {
			t.Errorf("the check never saw phones=%v radio=%v console=%v", sawPhones, sawRadio, sawConsole)
		}
	}()
	for _, tx := range []bool{false, true} {
		f := newRadioFix(t)
		s := f.s
		f.link(t, "b1", tx)
		ag := map[string]string{"alice": "a1", "olive": "a1", "bob": "a2", "mon": "a2", "dual": "a2", "watch": "a2"}
		names := make([]string, 0, len(ag))
		for n := range ag {
			names = append(names, n)
		}
		sort.Strings(names)
		seq := uint16(1)
		for _, who := range names {
			agency := ag[who]
			s.mu.RLock()
			home := s.clients[userKey(agency, who)].Channel
			s.mu.RUnlock()
			for _, ch := range []int{0, 2, 100, f.d.Number} {
				before := ccValue(s, agency, who, ch)
				join(s, f.ph[who], who, ch)
				if now := ccValue(s, agency, who, ch); now != before {
					t.Errorf("%s ch %d: count depends on where the talker sits: %+v vs %+v", who, ch, before, now)
				}
				f.quiet()
				seq++
				f.talk(who, seq)
				phones, radio := 0, false
				f.sink.mu.Lock()
				for a, pk := range f.sink.sent {
					got := false
					for _, p := range pk {
						switch p[0] {
						case PacketTypeAudio, PacketTypeAudioOpus, PacketTypeAudioRtp, PacketTypeAudioRtpChan:
							got = true
						}
					}
					if !got {
						continue
					}
					if a == f.ph["gw"].String() {
						radio = true
					} else {
						phones++
					}
				}
				f.sink.mu.Unlock()
				console := false
				for _, c := range f.cons {
					for _, fr := range drain(c.dc) {
						if len(fr) > 0 && fr[0] == dispatchFrameAudioOut {
							console = true
						}
					}
				}
				want := countVal{n: uint16(phones)}
				if radio {
					want.f |= countsChRadio
				}
				if console {
					want.f |= countsChConsole
				}
				if phones > 0 {
					sawPhones = true
				}
				sawRadio = sawRadio || radio
				sawConsole = sawConsole || console
				if before != want {
					t.Errorf("tx=%v %s (%s) ch %d: told %d/%#02x, the relay reached %d phones radio=%v console=%v",
						tx, who, agency, ch, before.n, before.f, phones, radio, console)
				}
				join(s, f.ph[who], who, home)
			}
		}
	}
}

// An ad-hoc group across a mutual-aid link: the members on it or always
// listening to it count, others and non-members do not.
func TestCountsAdhocGroup(t *testing.T) {
	s, sink := ccServer(t)
	s.mutualAidLinks["l1"] = &MutualAidLink{ID: "l1", Agencies: []string{"a1", "a2"}, Channel: 50, ChannelName: "MA", Active: true}
	r := ccPhone(t, s, sink, "a1", "r", 0, ccFlags)
	m := ccPhone(t, s, sink, "a2", "m", 0, 0)
	o := ccPhone(t, s, sink, "a2", "o", 0, 0)
	s.groupMgr.CreateAdhoc(channelKey("a1", 60), 60, "Group", GroupTypeAdhoc, "r", 0)
	s.groupMgr.addMember(channelKey("a1", 60), "a2", "m")
	if !containsInt(ccList(s, "a1", "r"), 60) || !containsInt(ccList(s, "a2", "m"), 60) {
		t.Fatal("the group is missing from a member's list")
	}
	if containsInt(ccList(s, "a2", "o"), 60) {
		t.Fatal("a non-member is given the group")
	}
	ccWant(t, "member on another channel", ccValue(s, "a1", "r", 60), 0, 0)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{60}}, m)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{60}}, o)
	ccWant(t, "non-member", ccValue(s, "a2", "o", 60), 0, 0)
	v := ccValue(s, "a1", "r", 60)
	join(s, r, "r", 60)
	sink.reset()
	s.handleAudioPacket(rtpOpus("r", 5), r)
	got := 0
	for _, a := range []*net.UDPAddr{m, o} {
		for _, p := range sink.take(a) {
			if p[0] == PacketTypeAudioRtp || p[0] == PacketTypeAudioRtpChan {
				got++
				break
			}
		}
	}
	if got != 1 || v != (countVal{1, 0}) {
		t.Fatalf("group: told %+v, relay reached %d", v, got)
	}
}

// --- when it is sent -----------------------------------------------------------

func TestCountsFullOnSubscribeSignInAndListChange(t *testing.T) {
	s, sink := ccServer(t)
	d := addDir(t, s, dirCreateSpec{Name: "County 1", Owner: "a1", TxPolicy: txEveryone})
	r := ccPhone(t, s, sink, "a1", "r", 0, ccFlags)
	if p := ccOne(t, sink, r, "subscribe"); !p.full {
		t.Fatal("first packet is not FULL")
	}
	// Another heartbeat: nothing new.
	s.handleHeartbeat(&HeartbeatPacket{Username: "r", Flags: ccFlags}, r)
	ccNone(t, sink, r, "second heartbeat")

	// Always-listen to the shared channel (the phone kept it): a FULL with
	// it, once the gap allows.
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{d.Number}}, r)
	now := time.Now()
	s.countsRun(now, "")
	ccNone(t, sink, r, "inside the gap")
	s.countsRun(now.Add(countsMinGap+time.Millisecond), "")
	p := ccOne(t, sink, r, "after the list changed")
	if !p.full || p.ord[0] != 0 || p.ord[1] != d.Number {
		t.Fatalf("list change: full=%v order %v", p.full, p.ord)
	}

	// A new sign-in from another address: a FULL at the JOIN.
	r2 := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 222), Port: 39999}
	if ok, msg := loginWith(t, s, sink, r2, "r", "a1", "r-password-123"); !ok {
		t.Fatal(msg)
	}
	join(s, r2, "r", 0)
	if p := ccOne(t, sink, r2, "new sign-in"); !p.full {
		t.Fatal("sign-in packet is not FULL")
	}
}

func TestCountsDeltaCoalescing(t *testing.T) {
	s, sink := ccServer(t)
	r := ccPhone(t, s, sink, "a1", "r", 0, ccFlags)
	ccOne(t, sink, r, "subscribe")
	t0 := time.Now()
	ccPhone(t, s, sink, "a1", "x1", 1, 0)
	s.countsRun(t0, "")
	ccNone(t, sink, r, "within 3 s of the FULL")
	s.countsRun(t0.Add(countsMinGap+10*time.Millisecond), "")
	p := ccOne(t, sink, r, "first delta")
	if p.full || len(p.vals) != 1 || p.vals[1] != (countVal{1, 0}) {
		t.Fatalf("first delta: %+v", p)
	}
	ccPhone(t, s, sink, "a1", "x2", 1, 0)
	ccPhone(t, s, sink, "a1", "x3", 2, 0)
	s.countsRun(t0.Add(4*time.Second), "")
	ccNone(t, sink, r, "1 s after a delta")
	s.countsRun(t0.Add(5*time.Second), "")
	ccNone(t, sink, r, "2 s after a delta")
	s.countsRun(t0.Add(6*time.Second+20*time.Millisecond), "")
	p = ccOne(t, sink, r, "second delta (both changes in one)")
	if len(p.vals) != 2 || p.vals[1].n != 2 || p.vals[2].n != 1 {
		t.Fatalf("second delta: %+v", p)
	}
	// Nothing changed: nothing sent, however often the tick runs.
	for i := 0; i < 10; i++ {
		s.countsRun(t0.Add(time.Duration(10+i)*time.Second), "")
	}
	ccNone(t, sink, r, "idle")
}

func TestCountsLeaveDebounce(t *testing.T) {
	s, sink := ccServer(t)
	r := ccPhone(t, s, sink, "a1", "r", 0, ccFlags)
	x := ccPhone(t, s, sink, "a1", "x", 1, 0)
	s.countsMarkAll()
	s.countsRun(time.Now().Add(countsMinGap+time.Millisecond), "")
	sink.take(r)
	t0 := time.Now().Add(10 * time.Second)
	if v := ccValue(s, "a1", "r", 1); v.n != 1 {
		t.Fatalf("setup: %+v", v)
	}
	// x switches 1 -> 2: 2 goes up at once, 1 waits.
	join(s, x, "x", 2)
	s.countsRun(t0, "")
	p := ccOne(t, sink, r, "switch")
	if len(p.vals) != 1 || p.vals[2].n != 1 {
		t.Fatalf("switch: only the rise is sent at once: %+v", p)
	}
	// x comes back to 1 before the debounce: 1 never changed for r, and
	// 2's drop is held.
	join(s, x, "x", 1)
	s.countsRun(t0.Add(countsMinGap+time.Second), "")
	ccNone(t, sink, r, "back within the debounce")
	s.countsRun(t0.Add(countsMinGap+countsLeaveDebounce+2*time.Second), "")
	p = ccOne(t, sink, r, "drop after the debounce")
	if len(p.vals) != 1 || p.vals[2].n != 0 {
		t.Fatalf("held drop: %+v", p)
	}
	// A disconnect: held, then sent.
	s.handleLeave(x)
	t1 := t0.Add(30 * time.Second)
	s.countsRun(t1, "")
	ccNone(t, sink, r, "just left")
	s.countsRun(t1.Add(countsLeaveDebounce-time.Second), "")
	ccNone(t, sink, r, "left, inside the debounce")
	s.countsRun(t1.Add(countsLeaveDebounce+time.Millisecond), "")
	if p = ccOne(t, sink, r, "left"); p.vals[1].n != 0 {
		t.Fatalf("leave: %+v", p)
	}
}

func TestCountsLowPowerPiggybackOnly(t *testing.T) {
	s, sink := ccServer(t)
	lpFlags := ccFlags | HeartbeatFlagLowPower
	r := ccPhone(t, s, sink, "a1", "r", 0, lpFlags)
	if p := ccOne(t, sink, r, "subscribe (the phone just sent a heartbeat)"); !p.full {
		t.Fatal("not FULL")
	}
	ccPhone(t, s, sink, "a1", "x", 1, 0)
	sink.take(r) // the roster for x's arrival is not counts
	t0 := time.Now()
	for i := 0; i < 20; i++ {
		s.countsRun(t0.Add(time.Duration(i)*time.Second), "")
	}
	ccNone(t, sink, r, "idle low-power phone")

	// Its next keepalive ping carries them, right behind it.
	s.mu.Lock()
	c := s.clients[userKey("a1", "r")]
	c.LastHeartbeat, c.lastPing = time.Now().Add(-20*time.Second), time.Time{}
	s.mu.Unlock()
	s.checkHeartbeats()
	pk := sink.take(r)
	if len(pk) != 2 || pk[0][0] != PacketTypeHeartbeat || pk[1][0] != PacketTypeChannelCounts {
		types := []string{}
		for _, p := range pk {
			types = append(types, fmt.Sprintf("%#02x", p[0]))
		}
		t.Fatalf("ping then counts expected, got %v", types)
	}
	if p := ccDecode(t, pk[1]); p.full || p.vals[1].n != 1 {
		t.Fatalf("piggybacked delta: %+v", p)
	}
	// Nothing waiting: the next packet goes alone.
	s.sendPacket(CreateHeartbeatPacketFlags("r", HeartbeatFlagLowPower), r)
	ccNone(t, sink, r, "nothing pending")

	// Audio counts as traffic too.
	ccPhone(t, s, sink, "a1", "y", 1, 0)
	s.countsRun(time.Now(), "")
	ccNone(t, sink, r, "change while idle")
	z := ccPhone(t, s, sink, "a1", "z", 0, 0)
	sink.take(r)
	s.countsRun(time.Now(), "")
	sink.take(r)
	s.handleAudioPacket(rtpOpus("z", 9), z)
	pk = sink.take(r)
	if len(pk) < 2 || pk[len(pk)-1][0] != PacketTypeChannelCounts {
		t.Fatalf("counts did not follow audio: %d packets", len(pk))
	}
}

// The owner's case: tuned to a shared channel with nobody else on it, a
// switch to another shared channel and straight back. Each JOIN is answered
// with the phone's own counts at once, not after the 3 s gap.
func TestCountsJoinSendsOwnCountsAtOnce(t *testing.T) {
	s, sink := ccServer(t)
	d1 := addDir(t, s, dirCreateSpec{Name: "County 1", Owner: "a1", TxPolicy: txEveryone})
	d2 := addDir(t, s, dirCreateSpec{Name: "County 2", Owner: "a1", TxPolicy: txEveryone})
	r := ccPhone(t, s, sink, "a1", "r", d1.Number, ccFlags)
	if p := ccOne(t, sink, r, "subscribe"); !p.full || p.vals[d1.Number] != (countVal{}) {
		t.Fatalf("subscribe: %+v", p)
	}
	ccPhone(t, s, sink, "a1", "x", d2.Number, 0)
	sink.take(r)

	// Switch away, well inside the gap: a FULL without d1, with d2 (1 other).
	join(s, r, "r", d2.Number)
	p := ccOne(t, sink, r, "switch away")
	if !p.full || p.ord[0] != d2.Number || p.vals[d2.Number].n != 1 {
		t.Fatalf("switch away: %+v", p)
	}
	if _, ok := p.vals[d1.Number]; ok {
		t.Fatal("the channel left is still listed")
	}
	// Straight back: d1 again, at once, still 0.
	join(s, r, "r", d1.Number)
	p = ccOne(t, sink, r, "switch back")
	if !p.full || p.ord[0] != d1.Number || p.vals[d1.Number] != (countVal{}) {
		t.Fatalf("switch back: %+v", p)
	}
	// The same channel again (a duplicate JOIN): nothing is owed, nothing sent.
	join(s, r, "r", d1.Number)
	ccNone(t, sink, r, "duplicate JOIN")
	// The tick has nothing left for it.
	s.countsRun(time.Now().Add(countsMinGap+time.Second), "")
	ccNone(t, sink, r, "tick after the JOINs")
}

// A talkgroup switch reorders the list (the tuned channel comes first), so
// it is a FULL at once; a JOIN that keeps the list sends what changed (a
// delta) at once, and nothing when nothing changed.
func TestCountsJoinSendsPendingDeltaAtOnce(t *testing.T) {
	s, sink := ccServer(t)
	r := ccPhone(t, s, sink, "a1", "r", 0, ccFlags)
	ccOne(t, sink, r, "subscribe")
	ccPhone(t, s, sink, "a1", "x", 1, 0) // channel 1 now 1 for r, held by the gap
	s.countsRun(time.Now(), "")
	ccNone(t, sink, r, "inside the gap")
	join(s, r, "r", 1)
	p := ccOne(t, sink, r, "JOIN of channel 1")
	if !p.full || p.ord[0] != 1 || p.vals[1].n != 1 {
		t.Fatalf("join FULL: %+v", p)
	}
	ccPhone(t, s, sink, "a1", "y", 1, 0) // 2 now, held by the gap
	sink.take(r)
	s.countsRun(time.Now(), "")
	ccNone(t, sink, r, "inside the gap again")
	join(s, r, "r", 1) // the same channel again (the app re-sends JOIN on reconnects)
	p = ccOne(t, sink, r, "JOIN, same list")
	if p.full || len(p.vals) != 1 || p.vals[1].n != 2 {
		t.Fatalf("join delta: %+v", p)
	}
	join(s, r, "r", 1)
	ccNone(t, sink, r, "JOIN with nothing owed")
}

// A low-power phone is never woken for counts, but its own JOIN is answered
// at once: it has just sent the JOIN.
func TestCountsLowPowerJoinGetsCountsAtOnce(t *testing.T) {
	s, sink := ccServer(t)
	d1 := addDir(t, s, dirCreateSpec{Name: "County 1", Owner: "a1", TxPolicy: txEveryone})
	d2 := addDir(t, s, dirCreateSpec{Name: "County 2", Owner: "a1", TxPolicy: txEveryone})
	lpFlags := ccFlags | HeartbeatFlagLowPower
	r := ccPhone(t, s, sink, "a1", "r", d1.Number, lpFlags)
	ccOne(t, sink, r, "subscribe")
	ccPhone(t, s, sink, "a1", "x", d2.Number, 0)
	sink.take(r)
	s.countsRun(time.Now(), "")
	ccNone(t, sink, r, "idle low-power phone")
	join(s, r, "r", d2.Number)
	p := ccOne(t, sink, r, "low-power JOIN")
	if !p.full || p.ord[0] != d2.Number || p.vals[d2.Number].n != 1 {
		t.Fatalf("low-power join: %+v", p)
	}
	join(s, r, "r", d1.Number)
	p = ccOne(t, sink, r, "low-power JOIN back")
	if !p.full || p.ord[0] != d1.Number || p.vals[d1.Number] != (countVal{}) {
		t.Fatalf("low-power join back: %+v", p)
	}
	// Nothing is left waiting for a piggyback either.
	s.sendPacket(CreateHeartbeatPacketFlags("r", HeartbeatFlagLowPower), r)
	ccNone(t, sink, r, "after the JOIN")
}

// Another phone's JOIN changes this phone's numbers: those still follow
// the gap (and the debounce for a drop), never the joiner's fast path.
func TestCountsJoinOthersStillRateLimited(t *testing.T) {
	s, sink := ccServer(t)
	w := ccPhone(t, s, sink, "a1", "w", 1, ccFlags)
	ccOne(t, sink, w, "subscribe")
	lp := ccPhone(t, s, sink, "a1", "lp", 1, ccFlags|HeartbeatFlagLowPower)
	ccOne(t, sink, lp, "subscribe")
	r := ccPhone(t, s, sink, "a1", "r", 0, ccFlags)
	ccOne(t, sink, r, "subscribe")
	sink.take(w)
	sink.take(lp)
	t0 := time.Now()
	s.countsRun(t0.Add(countsMinGap+time.Millisecond), "") // r's arrival on 0, sent
	sink.take(w)
	sink.take(lp)

	join(s, r, "r", 1) // r answered at once (its own delta for 1 if any)
	sink.take(r)
	ccNone(t, sink, w, "other phone, right at the JOIN")
	s.countsRun(t0.Add(countsMinGap+time.Second), "")
	ccNone(t, sink, w, "other phone, inside the gap")
	s.countsRun(t0.Add(2*countsMinGap+10*time.Millisecond), "")
	if p := ccOne(t, sink, w, "other phone after the gap"); p.vals[1].n != 2 {
		t.Fatalf("other phone: %+v", p)
	}
	// The low-power one waits for a packet the server sends it anyway.
	ccNone(t, sink, lp, "low-power other phone")
	s.sendPacket(CreateHeartbeatPacketFlags("lp", HeartbeatFlagLowPower), lp)
	pk := ccTake(t, sink, lp)
	if len(pk) != 1 || pk[0].vals[1].n != 2 {
		t.Fatalf("low-power other phone piggyback: %+v", pk)
	}
}

func TestCountsOldClientGetsNothing(t *testing.T) {
	s, sink := ccServer(t)
	old := ccPhone(t, s, sink, "a1", "old", 0, HeartbeatFlagCatalog|HeartbeatFlagEmergencyChannel)
	ccPhone(t, s, sink, "a1", "new", 0, ccFlags)
	ccPhone(t, s, sink, "a1", "x", 0, 0)
	s.countsMarkAll()
	for i := 0; i < 5; i++ {
		s.countsRun(time.Now().Add(time.Duration(i)*10*time.Second), "")
	}
	s.handleHeartbeat(&HeartbeatPacket{Username: "old", Flags: HeartbeatFlagCatalog}, old)
	ccNone(t, sink, old, "client without the flag")
	// Dropping the flag unsubscribes.
	nw := &net.UDPAddr{}
	s.mu.RLock()
	nw = s.clients[userKey("a1", "new")].Addr
	s.mu.RUnlock()
	s.handleHeartbeat(&HeartbeatPacket{Username: "new", Flags: HeartbeatFlagCatalog}, nw)
	sink.take(nw)
	ccPhone(t, s, sink, "a1", "y", 0, 0)
	s.countsRun(time.Now().Add(time.Minute), "")
	ccNone(t, sink, nw, "unsubscribed")
	if s.counts.n.Load() != 0 {
		t.Fatalf("%d subscriptions left", s.counts.n.Load())
	}
}

// --- scale ------------------------------------------------------------------------

// ccScaleServer: 200 agencies, 2,000 shared channels each shared with 10
// agencies, 10 phones per agency (2,000), every one subscribed, tuned to a
// shared channel its agency reaches and always-listening to two more.
func ccScaleServer(tb testing.TB) (*Server, []string) {
	s := &Server{
		clients: map[string]*Client{}, channels: map[string]*Channel{}, agencies: map[string]*Agency{},
		users: map[string]*UserAccount{}, lmrBridges: map[string]*LMRBridge{}, zelloBridges: map[string]*ZelloBridge{},
		mutualAidLinks: map[string]*MutualAidLink{}, config: &Config{}, monIndex: map[int]map[string]struct{}{},
		dispatchConns: map[string]*DispatchConn{},
	}
	s.testFloorSink = func(*net.UDPAddr, []byte) {}
	s.dirInitLocked()
	reach := map[string][]int{}
	for a := 0; a < 200; a++ {
		id := fmt.Sprintf("ag%03d", a)
		s.agencies[id] = &Agency{ID: id, Name: id}
		s.ensureAgencyChannels(id)
	}
	for i := 0; i < 2000; i++ {
		var list []string
		for k := 0; k < 10; k++ {
			list = append(list, fmt.Sprintf("ag%03d", (i+k*17)%200))
		}
		d := &DirChannel{ID: fmt.Sprintf("d%04d", i), Number: DirChannelMin + i, Name: "C", OwnerAgencyID: list[0],
			Agencies: list, Enabled: true, TxPolicy: txEveryone}
		s.dirChannels[d.ID], s.dirByNumber[d.Number] = d, d
		for _, a := range list {
			reach[a] = append(reach[a], d.Number)
		}
	}
	var keys []string
	port := 1
	for a := 0; a < 200; a++ {
		id := fmt.Sprintf("ag%03d", a)
		r := reach[id]
		for i := 0; i < 10; i++ {
			name := fmt.Sprintf("u%02d", i)
			key := userKey(id, name)
			c := &Client{Username: name, AgencyID: id, Account: key, CountsAware: true,
				Addr: &net.UDPAddr{IP: net.IPv4(198, 18, byte(a), byte(i)), Port: port}, Channel: r[i%len(r)]}
			port++
			s.ensureDirRecordLocked(id, c.Channel)
			s.clients[key] = c
			s.channels[channelKey(id, c.Channel)].Clients[key] = c
			mon := []int{r[(i+1)%len(r)], r[(i+2)%len(r)]}
			for _, ch := range mon {
				s.ensureDirRecordLocked(id, ch)
			}
			s.setMonitoredLocked(key, c, mon)
			keys = append(keys, key)
		}
	}
	st := &s.counts
	st.subs = map[string]*countsSub{}
	for _, k := range keys {
		st.subs[k] = &countsSub{setDirty: true, addr: s.clients[k].Addr, fullNow: true}
		st.n.Add(1)
	}
	return s, keys
}

func TestCountsScale(t *testing.T) {
	s, keys := ccScaleServer(t)
	start := time.Now()
	s.countsRun(start, "") // every phone's first FULL
	full := time.Since(start)
	s.mu.RLock()
	k0 := keys[0]
	ch := s.clients[k0].Channel
	s.mu.RUnlock()
	// One phone joining one shared channel: only phones that have that
	// channel are worked out again.
	s.mu.Lock()
	jc := s.clients[keys[1]]
	s.mu.Unlock()
	start = time.Now()
	s.countsMark(ch, jc.Channel)
	s.countsRun(start.Add(time.Second), "")
	one := time.Since(start)
	start = time.Now()
	s.countsMarkAll()
	s.countsRun(start.Add(2*time.Second), "")
	all := time.Since(start)
	t.Logf("2,000 subscribed phones, 200 agencies, 2,000 shared channels: first FULLs %v, one channel %v, everything %v", full, one, all)
	if one > all {
		t.Errorf("a one-channel change (%v) cost more than a full recompute (%v)", one, all)
	}
	if all > 20*time.Second {
		t.Errorf("a full recompute took %v", all)
	}
	s.counts.mu.Lock()
	sub := s.counts.subs[k0]
	n := len(sub.chans)
	s.counts.mu.Unlock()
	if n < 3 || n > countsMaxEntries {
		t.Errorf("list of %d channels", n)
	}
}

func BenchmarkCountsOneChannelChange(b *testing.B) {
	s, keys := ccScaleServer(b)
	s.countsRun(time.Now(), "")
	s.mu.RLock()
	ch := s.clients[keys[0]].Channel
	s.mu.RUnlock()
	now := time.Now()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.countsMark(ch)
		s.countsRun(now.Add(time.Duration(i+1)*time.Second), "")
	}
}

func BenchmarkCountsFullRecompute(b *testing.B) {
	s, _ := ccScaleServer(b)
	s.countsRun(time.Now(), "")
	now := time.Now()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.countsMarkAll()
		s.countsRun(now.Add(time.Duration(i+1)*time.Second), "")
	}
}

// The safety net still corrects a count nobody marked, within one sweep
// cycle, working out only a slice of the phones per step.
func TestCountsSweepIsSpreadAndStillCorrects(t *testing.T) {
	s, sink := ccServer(t)
	watcher := ccPhone(t, s, sink, "a1", "watch", 3, ccFlags)
	other := ccPhone(t, s, sink, "a1", "other", 4, 0)
	ccTake(t, sink, watcher)
	// "other" moves onto channel 3 behind the counts' back (no countsMark).
	s.mu.Lock()
	c := s.clients[userKey("a1", "other")]
	s.channels[channelKey("a1", 4)].mu.Lock()
	delete(s.channels[channelKey("a1", 4)].Clients, userKey("a1", "other"))
	s.channels[channelKey("a1", 4)].mu.Unlock()
	c.Channel = 3
	s.channels[channelKey("a1", 3)].mu.Lock()
	s.channels[channelKey("a1", 3)].Clients[userKey("a1", "other")] = c
	s.channels[channelKey("a1", 3)].mu.Unlock()
	s.mu.Unlock()
	_ = other
	now := time.Now().Add(time.Minute)
	got := false
	for i := 0; i < countsSweepSlots+1 && !got; i++ {
		now = now.Add(countsSweepEvery / countsSweepSlots)
		s.countsRun(now, "")
		for _, p := range ccTake(t, sink, watcher) {
			if v, ok := p.vals[3]; ok && v.n == 1 { // "other" (the phone itself is not counted)
				got = true
			}
		}
	}
	if !got {
		t.Fatal("the sweep never corrected the count")
	}
}
