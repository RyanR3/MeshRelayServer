// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

// --- fixture -------------------------------------------------------------------

// radioFix: consoleServer (a1 owns shared channel "County 1", shared with a2;
// a3 not on it; phones alice (a1) and bob (a2) tuned to it, mon (a2) on 0
// always-listening to it, eve (a3) guessing it; consoles d1, d2, d3, super)
// plus LMR bridge "County VHF" on channel 100, owned by a1 and shared with a2,
// everyone it reaches may transmit, its gateway "gw" signed in on 100, and:
//
//	olive (a1) tuned to 100
//	dual  (a2) tuned to the shared channel, always-listening to 100
//	watch (a2) on 0, always-listening to both
//
// The shared channel lets everyone it reaches talk. The bridge is linked into
// it, transmit over the radio OFF (the default).
type radioFix struct {
	s    *Server
	sink *secSink
	d    *DirChannel
	b    *LMRBridge
	ph   map[string]*net.UDPAddr
	cons map[string]*testConsole
}

func newRadioFix(t *testing.T) *radioFix {
	t.Helper()
	s, sink, d, ph, cons := consoleServer(t)
	s.config.LMRBridgeFile = filepath.Join(t.TempDir(), "lmr.json")
	f := &radioFix{s: s, sink: sink, d: d, ph: map[string]*net.UDPAddr{}, cons: cons}
	for k, p := range ph {
		f.ph[k] = p.addr
	}
	f.b = &LMRBridge{ID: "b1", Name: "County VHF", ChannelName: "County VHF", Username: "gw", OwnerAgencyID: "a1",
		Agencies: []string{"a1", "a2"}, Channel: 100, Enabled: true}
	s.mu.Lock()
	s.lmrBridges["b1"] = f.b
	s.ensureLMRChannel("a1", 100, "County VHF")
	s.ensureLMRChannel("a2", 100, "County VHF")
	d.TxPolicy, d.TxAgencies = txEveryone, nil
	s.mu.Unlock()
	f.ph["gw"] = xPhoneOn(t, s, sink, "a1", "gw", 100, true)
	f.ph["olive"] = xPhoneOn(t, s, sink, "a1", "olive", 100, true)
	f.ph["dual"] = xPhoneOn(t, s, sink, "a2", "dual", d.Number, true)
	f.ph["watch"] = xPhoneOn(t, s, sink, "a2", "watch", 0, true)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{100}}, f.ph["dual"])
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{100, d.Number}}, f.ph["watch"])
	f.link(t, "b1", false)
	s.lmrTalk = lmrTalkInterlock{}
	sink.reset()
	return f
}

// link stores the link the way the API does (save = validate + index).
func (f *radioFix) link(t *testing.T, bridge string, tx bool) {
	t.Helper()
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	f.d.RadioBridge, f.d.RadioTx = bridge, tx
	if err := f.s.saveDirChannelsLocked(); err != nil {
		t.Fatal(err)
	}
}

func (f *radioFix) talk(who string, seq uint16) {
	f.s.handleAudioPacket(rtpOpus(who, seq), f.ph[who])
}

// heard: untagged and channel-tagged (0x14) audio frames who got, and the
// channels the tagged ones named. Clears.
func (f *radioFix) heard(who string) (untagged int, tagged []int) {
	for _, p := range f.sink.take(f.ph[who]) {
		switch p[0] {
		case PacketTypeAudioRtpChan:
			tagged = append(tagged, int(int32(binary.BigEndian.Uint32(p[1:5]))))
		case PacketTypeAudioRtp, PacketTypeAudioOpus, PacketTypeAudio:
			untagged++
		}
	}
	return
}

func (f *radioFix) radioFrames() int {
	u, tg := f.heard("gw")
	return u + len(tg)
}

func (f *radioFix) quiet() {
	f.s.lmrTalk = lmrTalkInterlock{}
	f.sink.reset()
	for _, c := range f.cons {
		drain(c.dc)
	}
}

// --- receive: radio -> shared channel ------------------------------------------------

func TestRadioLinkReceiveFanOutAndRights(t *testing.T) {
	f := newRadioFix(t)
	f.talk("gw", 1)            // the radio received something
	want := map[string][2]int{ // untagged, tagged
		"olive": {1, 0}, // tuned to the bridge's channel
		"alice": {1, 0}, // tuned to the shared channel (owner agency)
		"bob":   {1, 0}, // tuned to the shared channel (another agency)
		"mon":   {0, 1}, // always-listening to the shared channel
		"dual":  {1, 0}, // tuned to the shared channel AND listening to 100: once
		"watch": {0, 1}, // listening to both: once
		"eve":   {0, 0}, // an agency neither reaches
		"gw":    {0, 0}, // never back to the radio
	}
	tags := map[string][]int{}
	for who, w := range want {
		u, tg := f.heard(who)
		tags[who] = tg
		if u != w[0] || len(tg) != w[1] {
			t.Errorf("%s: %d untagged, %d tagged (%v); want %v", who, u, len(tg), tg, w)
		}
	}
	if len(tags["mon"]) == 1 && tags["mon"][0] != f.d.Number {
		t.Errorf("mon's copy tagged %d, want the shared channel", tags["mon"][0])
	}
	if len(tags["watch"]) == 1 && tags["watch"][0] != 100 {
		t.Errorf("watch hears both channels: its one copy should be the bridge's channel (100), got %d", tags["watch"][0])
	}

	// Who can listen is the shared channel's rule: an agency the bridge does
	// not reach hears the radio once the shared channel is shared with it.
	f.s.mu.Lock()
	f.d.Agencies = append(f.d.Agencies, "a3")
	f.s.saveDirChannelsLocked()
	f.s.mu.Unlock()
	join(f.s, f.ph["eve"], "eve", f.d.Number)
	f.quiet()
	f.talk("gw", 2)
	if u, _ := f.heard("eve"); u != 1 {
		t.Fatalf("a3 phone on the shared channel heard %d frames of the radio", u)
	}
	// ...and the bridge's own channel still does not reach a3.
	if f.s.channels[channelKey("a3", 100)] != nil {
		t.Fatal("a3 got the bridge's channel")
	}
}

func TestRadioLinkReceiveMakesOwnerRecord(t *testing.T) {
	f := newRadioFix(t)
	// No a1 phone on the shared channel: the owner's record does not exist,
	// and it carries the fan-out to the other agencies.
	join(f.s, f.ph["alice"], "alice", 0)
	f.s.mu.Lock()
	delete(f.s.channels, channelKey("a1", f.d.Number))
	delete(f.d.recAgencies, "a1")
	f.s.mu.Unlock()
	f.quiet()
	f.talk("gw", 1)
	if u, _ := f.heard("bob"); u != 1 {
		t.Fatalf("bob heard %d radio frames with no owner record before", u)
	}
}

func TestRadioLinkReceiveConsolesOnce(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	d1 := f.cons["d1"]
	s.consoleKeepShared(d1.key, []string{f.d.ID})
	// Tuned to the shared channel, monitoring 100: the shared channel's copy.
	tune(s, d1, f.d.Number)
	s.mu.Lock()
	setConsoleMonitorLocked(s.clients[d1.key], map[string]bool{channelKey("a1", 100): true})
	s.mu.Unlock()
	f.quiet()
	f.talk("gw", 1)
	if fr := consoleAudio(d1); len(fr) != 1 || fr[0].channel != f.d.Number {
		t.Fatalf("console tuned to the shared channel: %+v", fr)
	}
	// Tuned to 100, monitoring the shared channel: the bridge channel's copy.
	tune(s, d1, 100)
	s.mu.Lock()
	setConsoleMonitorLocked(s.clients[d1.key], map[string]bool{channelKey("a1", f.d.Number): true})
	s.mu.Unlock()
	f.quiet()
	f.talk("gw", 2)
	if fr := consoleAudio(d1); len(fr) != 1 || fr[0].channel != 100 {
		t.Fatalf("console tuned to the bridge's channel: %+v", fr)
	}
	// A console of another agency keeping the shared channel hears the radio
	// there.
	d2 := f.cons["d2"]
	s.consoleKeepShared(d2.key, []string{f.d.ID})
	tune(s, d2, f.d.Number)
	f.quiet()
	f.talk("gw", 3)
	if fr := consoleAudio(d2); len(fr) != 1 || fr[0].channel != f.d.Number || fr[0].sender != "gw (Agency a1)" {
		t.Fatalf("a2 console: %+v", fr)
	}
}

func TestRadioLinkReceiveHoldsSharedChannel(t *testing.T) {
	f := newRadioFix(t)
	f.talk("gw", 1)
	f.sink.reset()
	// bob may talk on the shared channel, but the radio is on it now.
	f.talk("bob", 2)
	if u, _ := f.heard("alice"); u != 0 {
		t.Fatal("a phone was mixed onto the shared channel over the radio")
	}
	if r, holder, ok := floorDenied(f.sink.take(f.ph["bob"])); !ok || r != FloorDenyBusy || holder != "County VHF" {
		t.Fatalf("bob's refusal: %d %q %v", r, holder, ok)
	}
	// The radio is never held off: a phone holding the shared channel when
	// traffic starts loses it.
	f.quiet()
	f.talk("bob", 3)
	f.talk("gw", 4)
	if u, _ := f.heard("alice"); u != 2 {
		t.Fatalf("alice heard %d frames (bob then the radio)", u)
	}
	f.talk("bob", 5)
	if u, _ := f.heard("alice"); u != 0 {
		t.Fatal("bob kept talking over the radio")
	}
}

// --- transmit: shared channel -> radio -------------------------------------------------

func TestRadioLinkTransmitOffByDefault(t *testing.T) {
	f := newRadioFix(t)
	f.talk("alice", 1)
	if n := f.radioFrames(); n != 0 {
		t.Fatalf("the radio got %d frames from a listen-only link", n)
	}
	if u, _ := f.heard("bob"); u != 1 {
		t.Fatal("the shared channel itself stopped working")
	}
	// And the 100-channel interlock is not touched by a listen-only link.
	f.talk("olive", 2)
	if n := f.radioFrames(); n != 1 {
		t.Fatalf("olive on the bridge's channel reached the radio %d times", n)
	}
}

// The shared channel's own settings decide who keys the linked radio; the
// bridge's sharing list, transmit policy and guest setting govern only the
// bridge's own channel.
func TestRadioLinkTransmitFollowsSharedChannel(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	s := f.s
	keys := func(who string, seq uint16) bool {
		t.Helper()
		f.quiet()
		f.talk(who, seq)
		return f.radioFrames() == 1
	}
	if !keys("alice", 1) {
		t.Fatal("a1 talker did not key the radio")
	}
	if u, _ := f.heard("alice"); u != 0 {
		t.Fatal("the talker heard itself")
	}
	if !keys("bob", 2) {
		t.Fatal("a2 talker did not key the radio")
	}

	// The bridge narrows its own channel to its owner: bob still keys the
	// radio from the shared channel, but an a2 phone on the bridge's own
	// channel 100 cannot.
	s.mu.Lock()
	f.b.TxPolicy = LMRTxOwner
	f.b.AllowGuests = false
	s.mu.Unlock()
	if !keys("bob", 3) {
		t.Fatal("the bridge's own policy narrowed the shared channel's talkers")
	}
	f.ph["bob100"] = xPhoneOn(t, s, f.sink, "a2", "bob100", 100, true)
	if keys("bob100", 4) {
		t.Fatal("an a2 phone keyed the radio on channel 100 against the bridge's owner-only policy")
	}

	// An agency the bridge is NOT shared with but that may talk on the shared
	// channel keys the radio; it still gets no bridge channel.
	s.mu.Lock()
	f.d.Agencies = append(f.d.Agencies, "a3")
	s.saveDirChannelsLocked()
	s.mu.Unlock()
	join(s, f.ph["eve"], "eve", f.d.Number)
	if !keys("eve", 5) {
		t.Fatal("a3 (not on the bridge, may talk on the shared channel) did not key the radio")
	}
	if u, _ := f.heard("alice"); u != 1 {
		t.Fatal("eve should be heard on the shared channel too")
	}
	if s.channels[channelKey("a3", 100)] != nil {
		t.Fatal("a3 got the bridge's own channel pushed")
	}
	// ...and cannot key it through channel 100.
	join(s, f.ph["eve"], "eve", 100)
	if keys("eve", 6) {
		t.Fatal("a3 keyed the radio through the bridge's own channel")
	}
	join(s, f.ph["eve"], "eve", f.d.Number)

	set := func(policy string, agencies, users []string) {
		s.mu.Lock()
		f.d.TxPolicy, f.d.TxAgencies, f.d.TxUsers = policy, agencies, users
		s.mu.Unlock()
	}
	// Talk = owner only: only the owner keys it.
	set(txOwner, nil, nil)
	if !keys("alice", 7) || keys("bob", 8) || keys("eve", 9) {
		t.Fatal("talk = owner only: only a1 may key the radio")
	}
	// Talk = chosen agencies: exactly those; an agency that may only listen
	// (a1 and a2 here) hears the radio but does not key it.
	set(txSelected, []string{"a3"}, nil)
	if !keys("eve", 10) || keys("alice", 11) || keys("bob", 12) {
		t.Fatal("talk = chosen agency a3: only a3 may key the radio")
	}
	f.quiet()
	f.talk("gw", 13)
	if u, _ := f.heard("bob"); u != 1 {
		t.Fatal("a listen-only agency should still hear the radio")
	}
	// Chosen accounts: exactly that account.
	set(txSelected, nil, []string{userKey("a2", "bob")})
	if !keys("bob", 14) || keys("alice", 15) || keys("eve", 16) {
		t.Fatal("talk = chosen account a2:bob: only bob may key the radio")
	}
	// Talk = nobody: nobody, with transmit on.
	set(txNone, nil, nil)
	if keys("alice", 17) || keys("bob", 18) {
		t.Fatal("talk = nobody: the radio was keyed")
	}
	// Transmit off: nobody, whatever the channel lets.
	set(txEveryone, nil, nil)
	f.link(t, "b1", false)
	if keys("alice", 19) || keys("bob", 20) || keys("eve", 21) {
		t.Fatal("transmit off: the radio was keyed")
	}
}

// Guests follow the shared channel's guest rule only, not the bridge's.
func TestRadioLinkTransmitGuests(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	s := f.s
	exp := time.Now().Add(time.Hour)
	addUser(s, "a1", "visitor", "visitor-password-123")
	s.users[userKey("a1", "visitor")].GuestExpiresAt = &exp
	v := xPhoneOn(t, s, f.sink, "a1", "visitor", f.d.Number, true)
	f.ph["visitor"] = v
	// The channel keeps guests listen only, the bridge allows guests: the
	// guest keys nothing (and is not heard on the channel).
	s.mu.Lock()
	f.d.AllowGuests, f.b.AllowGuests = false, true
	s.mu.Unlock()
	f.quiet()
	f.talk("visitor", 1)
	if n := f.radioFrames(); n != 0 {
		t.Fatal("a guest keyed the radio through a channel that keeps guests listen only")
	}
	// The channel lets guests talk, the bridge does not: the guest keys it.
	s.mu.Lock()
	f.d.AllowGuests, f.b.AllowGuests = true, false
	s.mu.Unlock()
	f.quiet()
	f.talk("visitor", 2)
	if n := f.radioFrames(); n != 1 {
		t.Fatalf("guest allowed by the shared channel: radio got %d frames", n)
	}
	// The Radio tab says guests are among those who can key it.
	s.mu.RLock()
	v1 := s.dirViewLocked(f.d, "a1", false, nil)
	s.mu.RUnlock()
	if v1.Radio == nil || !strings.Contains(v1.Radio.CanKey, "guests included") {
		t.Fatalf("can_key does not mention guests: %+v", v1.Radio)
	}
}

func TestRadioLinkInterlockAcrossChannels(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	// olive keys the radio on the bridge's own channel...
	f.talk("olive", 1)
	if n := f.radioFrames(); n != 1 {
		t.Fatal("olive did not reach the radio")
	}
	f.sink.reset()
	// ...so alice, who would key it from the shared channel, is refused
	// entirely: not on the radio, not on the shared channel.
	f.talk("alice", 2)
	if n := f.radioFrames(); n != 0 {
		t.Fatal("two talkers on two channels were mixed onto the radio")
	}
	if u, _ := f.heard("bob"); u != 0 {
		t.Fatal("a refused talker was heard on the shared channel")
	}
	if r, holder, ok := floorDenied(f.sink.take(f.ph["alice"])); !ok || r != FloorDenyBusy || holder != "olive" {
		t.Fatalf("alice's refusal: %d %q %v", r, holder, ok)
	}
	// A talker who would NOT key the radio (transmit over it off) is not
	// held off by it.
	f.link(t, "b1", false)
	f.talk("olive", 3)
	f.sink.reset()
	f.talk("bob", 4)
	if u, _ := f.heard("alice"); u != 1 {
		t.Fatal("a talker the radio does not take was held off by the radio")
	}
	f.link(t, "b1", true)

	// The other way: alice holds the radio from the shared channel; olive
	// on the bridge's channel is refused.
	f.quiet()
	f.talk("alice", 5)
	f.sink.reset()
	f.talk("olive", 6)
	if n := f.radioFrames(); n != 0 {
		t.Fatal("olive was mixed onto the radio over the shared-channel talker")
	}
	if r, holder, ok := floorDenied(f.sink.take(f.ph["olive"])); !ok || r != FloorDenyBusy || holder != "alice" {
		t.Fatalf("olive's refusal: %d %q %v", r, holder, ok)
	}
}

func TestRadioLinkEchoSuppression(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	// The radio's traffic goes to the shared channel, never back to the radio
	// (with transmit on, the gateway is a recipient of shared-channel audio).
	f.talk("gw", 1)
	if n := f.radioFrames(); n != 0 {
		t.Fatalf("the radio got its own traffic back %d times", n)
	}
	// A talker keying the radio does not hear itself back.
	f.quiet()
	f.talk("alice", 2)
	if u, tg := f.heard("alice"); u+len(tg) != 0 {
		t.Fatal("alice heard herself")
	}
	// The gateway on any channel other than its own is a plain phone: its
	// audio there never re-enters the link.
	if b, d := f.s.radioRXLinkLocked(&Client{Username: "gw", AgencyID: "a1", Channel: f.d.Number, Account: userKey("a1", "gw")}); b != nil || d != nil {
		t.Fatal("the gateway off its own channel counted as the radio")
	}
}

func TestRadioLinkPauseAndDisable(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	s := f.s
	check := func(what string, rx, tx int) {
		t.Helper()
		f.quiet()
		f.talk("gw", 1)
		if u, _ := f.heard("bob"); u != rx {
			t.Errorf("%s: bob heard %d radio frames, want %d", what, u, rx)
		}
		f.quiet()
		f.talk("alice", 2)
		if n := f.radioFrames(); n != tx {
			t.Errorf("%s: radio got %d frames, want %d", what, n, tx)
		}
	}
	check("linked", 1, 1)

	s.mu.Lock()
	f.b.Enabled = false
	s.refreshPausedGateways()
	s.mu.Unlock()
	check("bridge paused", 0, 0)
	s.mu.Lock()
	f.b.Enabled = true
	s.refreshPausedGateways()
	s.mu.Unlock()

	s.mu.Lock()
	f.d.Enabled = false
	s.mu.Unlock()
	check("shared channel disabled", 0, 0)
	f.quiet()
	f.talk("gw", 3)
	if u, _ := f.heard("olive"); u != 1 {
		t.Fatal("the bridge's own channel stopped with the shared channel")
	}
	s.mu.Lock()
	f.d.Enabled = true
	s.mu.Unlock()

	// The gateway login disabled: never keyed.
	s.mu.Lock()
	s.users[userKey("a1", "gw")].Disabled = &AccountDisabled{At: "2026-01-01T00:00:00Z", By: "test"}
	s.mu.Unlock()
	f.quiet()
	f.talk("alice", 4)
	if n := f.radioFrames(); n != 0 {
		t.Fatal("a disabled gateway login was keyed")
	}
	s.mu.Lock()
	s.users[userKey("a1", "gw")].Disabled = nil
	// Gateway offline: nothing to key, no error.
	gw := s.clients[userKey("a1", "gw")]
	delete(s.clients, userKey("a1", "gw"))
	s.mu.Unlock()
	f.quiet()
	f.talk("alice", 5)
	if u, _ := f.heard("bob"); u != 1 {
		t.Fatal("the shared channel stopped while the gateway is offline")
	}
	s.mu.Lock()
	s.clients[userKey("a1", "gw")] = gw
	s.mu.Unlock()

	// Unlinked: back to a plain shared channel.
	f.link(t, "", false)
	check("unlinked", 0, 0)
}

func TestRadioLinkTextNeverReachesRadio(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	f.s.handleTextPacket(&TextMessagePacket{Sender: "alice", Content: "hello", Timestamp: 1}, f.ph["alice"])
	if n := f.sink.countType(f.ph["gw"], PacketTypeText); n != 0 {
		t.Fatal("channel text reached the radio gateway")
	}
	if n := f.sink.countType(f.ph["bob"], PacketTypeText); n != 1 {
		t.Fatalf("bob got %d texts", n)
	}
}

// --- console -----------------------------------------------------------------------------

func TestRadioLinkConsole(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	s := f.s
	c1 := f.cons["d1"]
	s.consoleKeepShared(c1.key, []string{f.d.ID})
	tune(s, c1, f.d.Number)
	rows := s.consoleSharedRows(c1.key)
	if len(rows) != 1 || !rows[0].Radio || !rows[0].RadioTx {
		t.Fatalf("console row: %+v", rows)
	}
	s.dispatchPTT(c1.key, &c1.dc.tx, true)
	drain(c1.dc)
	f.quiet()
	s.dispatchAudioIn(c1.key, &c1.dc.tx, []byte{0xF8, 1})
	if n := f.radioFrames(); n != 1 {
		t.Fatalf("console on the shared channel: radio got %d frames", n)
	}
	// While the console holds the radio, olive on 100 is held off.
	f.sink.reset()
	f.talk("olive", 2)
	if n := f.radioFrames(); n != 0 {
		t.Fatal("olive mixed onto the radio over the console")
	}
	// The bridge owner-only does not change a2's console: it may talk on
	// the shared channel, so its talk keys the radio (radio_tx true).
	s.mu.Lock()
	f.b.TxPolicy = LMRTxOwner
	s.mu.Unlock()
	c2 := f.cons["d2"]
	s.consoleKeepShared(c2.key, []string{f.d.ID})
	if rows := s.consoleSharedRows(c2.key); len(rows) != 1 || !rows[0].Radio || !rows[0].RadioTx {
		t.Fatalf("a2 console row under an owner-only bridge: %+v", rows)
	}
	s.dispatchPTT(c1.key, &c1.dc.tx, false)
	tune(s, c2, f.d.Number)
	s.dispatchPTT(c2.key, &c2.dc.tx, true)
	drain(c2.dc)
	f.quiet()
	s.dispatchAudioIn(c2.key, &c2.dc.tx, []byte{0xF8, 3})
	if n := f.radioFrames(); n != 1 {
		t.Fatalf("a2 console on the shared channel: radio got %d frames", n)
	}
	s.dispatchPTT(c2.key, &c2.dc.tx, false)
	// The shared channel narrows to its owner: a2's console no longer keys
	// it (nor talks there).
	s.mu.Lock()
	f.d.TxPolicy = txOwner
	s.mu.Unlock()
	if rows := s.consoleSharedRows(c2.key); len(rows) != 1 || !rows[0].Radio || rows[0].RadioTx {
		t.Fatalf("a2 console row under an owner-only channel: %+v", rows)
	}
	f.quiet()
	s.dispatchPTT(c2.key, &c2.dc.tx, true)
	s.dispatchAudioIn(c2.key, &c2.dc.tx, []byte{0xF8, 4})
	if n := f.radioFrames(); n != 0 {
		t.Fatal("a console the shared channel does not let talk keyed the radio")
	}
}

// --- emergencies -------------------------------------------------------------------------

func TestRadioLinkEmergencies(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	s := f.s

	// (b) bob (a2) raises an emergency on the linked shared channel. a2 has
	// no emergency bridge: its emergency audio never reaches the radio
	// through the link, though bob may key the radio when not in emergency.
	xEmergency(s, f.ph["bob"], "bob", f.d.Number, true)
	f.quiet()
	f.talk("bob", 1)
	if n := f.radioFrames(); n != 0 {
		t.Fatalf("an emergency keyed the radio through the shared channel (%d frames)", n)
	}
	// The shared channel still counts as a common channel: alice (a1) is
	// alerted; the gateway login never is.
	f.s.crossEmergencyTick()
	if n := f.sink.countType(f.ph["gw"], PacketTypeEmergencyAlert); n != 0 {
		t.Fatal("the gateway login got an emergency alert")
	}
	xEmergency(s, f.ph["bob"], "bob", f.d.Number, false)

	// a2 picks the bridge as its emergency bridge (it is shared with a2),
	// but the bridge lets only its owner transmit: still nothing.
	s.mu.Lock()
	s.agencies["a2"].EmergencyLMRBridge = "b1"
	f.b.TxPolicy = LMRTxOwner
	s.mu.Unlock()
	xEmergency(s, f.ph["bob"], "bob", f.d.Number, true)
	f.quiet()
	f.talk("bob", 2)
	if n := f.radioFrames(); n != 0 {
		t.Fatal("an emergency got past the bridge's transmit policy")
	}
	xEmergency(s, f.ph["bob"], "bob", f.d.Number, false)

	// (a) a1's own emergency bridge setting: alice's emergency goes to the
	// radio once per frame (the emergency path), never a second time through
	// the link.
	s.mu.Lock()
	s.agencies["a1"].EmergencyLMRBridge = "b1"
	f.b.TxPolicy = LMRTxEveryone
	s.mu.Unlock()
	xEmergency(s, f.ph["alice"], "alice", f.d.Number, true)
	f.quiet()
	f.talk("alice", 3)
	if n := f.radioFrames(); n != 1 {
		t.Fatalf("a1 emergency with its emergency bridge: radio got %d frames, want 1", n)
	}
	// (c) While the emergency holds the radio, bob (who may key it from the
	// shared channel) is held off there.
	f.sink.reset()
	f.talk("bob", 30)
	if n := f.radioFrames(); n != 0 {
		t.Fatal("a shared-channel talker was mixed onto the radio over an emergency")
	}
	if r, _, ok := floorDenied(f.sink.take(f.ph["bob"])); !ok || r != FloorDenyBusy {
		t.Fatal("bob not told the radio is busy")
	}
	// A listen-only link changes nothing for that setting (it is the
	// agency's own, separate choice) ...
	f.link(t, "b1", false)
	f.quiet()
	f.talk("alice", 4)
	if n := f.radioFrames(); n != 1 {
		t.Fatalf("listen-only link: the agency's emergency bridge got %d frames", n)
	}
	// (c) ... and the radio's own traffic still reaches the shared channel
	// while the emergency is active.
	f.quiet()
	f.talk("gw", 5)
	if u, _ := f.heard("bob"); u != 1 {
		t.Fatal("radio traffic stopped during an emergency")
	}
	xEmergency(s, f.ph["alice"], "alice", f.d.Number, false)

	// Without an emergency bridge, a1's emergency never keys the radio, even
	// with transmit over the radio on.
	f.link(t, "b1", true)
	s.mu.Lock()
	s.agencies["a1"].EmergencyLMRBridge = ""
	s.mu.Unlock()
	xEmergency(s, f.ph["alice"], "alice", f.d.Number, true)
	f.quiet()
	f.talk("alice", 6)
	if n := f.radioFrames(); n != 0 {
		t.Fatal("an emergency keyed the radio through the link")
	}
}

// --- link API: who may link ----------------------------------------------------------------

func radioPut(t *testing.T, s *Server, token, path, id, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("PUT", path, bytes.NewBufferString(body))
	req = mux.SetURLVars(req, map[string]string{"id": id})
	req.AddCookie(&http.Cookie{Name: "session", Value: token})
	rec := httptest.NewRecorder()
	if strings.HasSuffix(path, "/transmit") {
		s.handleDirChannelTransmit(rec, req)
	} else {
		s.handleDirChannelRadio(rec, req)
	}
	return rec.Code, rec.Body.String()
}

func TestRadioLinkPermissions(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	f.link(t, "", false)
	addTestSession(s, "a1admin", "a1admin", "admin", "a1")
	addTestSession(s, "a2admin", "a2admin", "admin", "a2")
	addTestSession(s, "root", "root", "super_admin", "")
	my := "/api/my-agency/dir-channels/" + f.d.ID + "/radio"

	// A bridge of a2, shared with a1: a1 may use it but never link it.
	s.mu.Lock()
	s.lmrBridges["b2"] = &LMRBridge{ID: "b2", Name: "Other VHF", Username: "gw2", OwnerAgencyID: "a2",
		Agencies: []string{"a2", "a1"}, Channel: 101, Enabled: true}
	s.mu.Unlock()
	if code, _ := radioPut(t, s, "a1admin", my, f.d.ID, `{"bridge_id":"b2"}`); code != http.StatusNotFound {
		t.Fatalf("a1 linked a bridge only shared with it: %d", code)
	}
	// The server admin cannot either: the channel and the bridge belong to
	// different agencies.
	if code, _ := radioPut(t, s, "root", "/api/dir-channels/x/radio", f.d.ID, `{"bridge_id":"b2"}`); code != http.StatusForbidden {
		t.Fatalf("server admin linked across owners: %d", code)
	}
	// a2 does not own the shared channel (it is only shared with it).
	if code, _ := radioPut(t, s, "a2admin", my, f.d.ID, `{"bridge_id":"b2"}`); code != http.StatusForbidden {
		t.Fatalf("a2 linked into a channel it does not own: %d", code)
	}
	// Unknown bridge.
	if code, _ := radioPut(t, s, "a1admin", my, f.d.ID, `{"bridge_id":"nope"}`); code != http.StatusNotFound {
		t.Fatalf("unknown bridge: %d", code)
	}
	// The owner links its own bridge: transmit stays off.
	code, body := radioPut(t, s, "a1admin", my, f.d.ID, `{"bridge_id":"b1"}`)
	if code != http.StatusOK || f.d.RadioBridge != "b1" || f.d.RadioTx {
		t.Fatalf("owner link: %d %s", code, body)
	}
	var resp struct {
		Channel dirView `json:"channel"`
	}
	json.Unmarshal([]byte(body), &resp)
	if resp.Channel.Radio == nil || resp.Channel.Radio.BridgeID != "b1" || resp.Channel.Radio.State != "online" || !resp.Channel.RadioLinked {
		t.Fatalf("view after linking: %+v", resp.Channel.Radio)
	}
	if !activityHas(s, "dir_channel_radio", "radio linked") {
		t.Fatal("no activity entry for the link")
	}
	// A second channel of a1 cannot take the same bridge.
	d2 := addDir(t, s, dirCreateSpec{Name: "County 2", Owner: "a1", TxPolicy: txEveryone})
	if code, _ := radioPut(t, s, "a1admin", "/api/my-agency/dir-channels/"+d2.ID+"/radio", d2.ID, `{"bridge_id":"b1"}`); code != http.StatusConflict {
		t.Fatalf("one bridge into two channels: %d", code)
	}
	// Transmit on: who may then key the radio is confirmed first.
	if code, body := radioPut(t, s, "a1admin", my, f.d.ID, `{"transmit":true}`); code != http.StatusConflict || f.d.RadioTx ||
		!strings.Contains(body, `"confirm":"confirm_radio"`) || !strings.Contains(body, `"radio_keyers":"Agency a1 and Agency a2"`) {
		t.Fatalf("transmit on without confirming: %d %s", code, body)
	}
	if code, _ := radioPut(t, s, "a1admin", my, f.d.ID, `{"transmit":true,"confirm_radio":true}`); code != http.StatusOK || !f.d.RadioTx {
		t.Fatalf("transmit on: %d", code)
	}
	if !activityHas(s, "dir_channel_radio", "can key it: Agency a1 and Agency a2") {
		t.Fatal("turning transmit on did not log who can key the radio")
	}
	// Share with every agency while people there may key the radio: only
	// with the explicit confirmation.
	if code, body := radioPut(t, s, "root", "/api/dir-channels/x/transmit", f.d.ID, `{"share_all":true,"confirm_radio":true}`); code != http.StatusConflict ||
		!strings.Contains(body, `"confirm":"confirm_every_agency"`) {
		t.Fatalf("share-all without confirming: %d %s", code, body)
	}
	if code, _ := radioPut(t, s, "root", "/api/dir-channels/x/transmit", f.d.ID, `{"share_all":true,"confirm_every_agency":true}`); code != http.StatusOK || !f.d.ShareAll {
		t.Fatalf("share-all confirmed: %d", code)
	}
	// Transmit off, then on again on a share-all channel: confirmation.
	radioPut(t, s, "a1admin", my, f.d.ID, `{"transmit":false}`)
	if code, _ := radioPut(t, s, "a1admin", my, f.d.ID, `{"transmit":true,"confirm_radio":true}`); code != http.StatusConflict {
		t.Fatalf("transmit on a share-all channel without the every-agency confirmation: %d", code)
	}
	if code, _ := radioPut(t, s, "a1admin", my, f.d.ID, `{"transmit":true,"confirm_every_agency":true}`); code != http.StatusOK {
		t.Fatalf("transmit on, confirmed: %d", code)
	}
	// Unlink clears transmit and the marker choice.
	if code, _ := radioPut(t, s, "a1admin", my, f.d.ID, `{"bridge_id":"","keep_bridge_marker":true}`); code != http.StatusOK ||
		f.d.RadioBridge != "" || f.d.RadioTx || f.d.RadioKeepMarker {
		t.Fatalf("unlink: %d %+v", code, f.d)
	}
	if !activityHas(s, "dir_channel_radio", "radio unlinked") {
		t.Fatal("no activity entry for the unlink")
	}
}

func activityHas(s *Server, typ, text string) bool {
	for _, e := range s.activityLog.GetRecent(1000) {
		if e.Type == typ && strings.Contains(e.Details, text) {
			return true
		}
	}
	return false
}

// --- lifecycle -----------------------------------------------------------------------------

func TestRadioLinkLifecycle(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	s := f.s
	addTestSession(s, "a1admin", "a1admin", "admin", "a1")
	addTestSession(s, "root", "root", "super_admin", "")

	// The bridge's card names the channel it feeds.
	s.mu.RLock()
	feeds := s.radioFeedsLocked(f.b, "")
	s.mu.RUnlock()
	if feeds == nil || feeds.ID != f.d.ID || !feeds.Transmit {
		t.Fatalf("bridge card: %+v", feeds)
	}

	// The server admin gives the shared channel to a2: the bridge stays a1's,
	// so the link goes (logged).
	req := httptest.NewRequest("PUT", "/api/dir-channels/x", bytes.NewBufferString(`{"owner_agency_id":"a2"}`))
	req = mux.SetURLVars(req, map[string]string{"id": f.d.ID})
	req.AddCookie(&http.Cookie{Name: "session", Value: "root"})
	rec := httptest.NewRecorder()
	s.handleUpdateDirChannel(rec, req)
	if rec.Code != http.StatusOK || f.d.RadioBridge != "" || f.d.RadioTx {
		t.Fatalf("owner change kept the link: %d %+v", rec.Code, f.d)
	}
	if !activityHas(s, "dir_channel_radio", "no longer belong to the same agency") {
		t.Fatal("dropped link not logged")
	}

	// Back to a1, link again, then delete the bridge.
	s.mu.Lock()
	f.d.OwnerAgencyID = "a1"
	s.mu.Unlock()
	f.link(t, "b1", true)
	req = httptest.NewRequest("DELETE", "/api/my-agency/lmr-bridges/b1", nil)
	req = mux.SetURLVars(req, map[string]string{"id": "b1"})
	req.AddCookie(&http.Cookie{Name: "session", Value: "a1admin"})
	rec = httptest.NewRecorder()
	s.handleDeleteMyLMRBridge(rec, req)
	if rec.Code != http.StatusOK || f.d.RadioBridge != "" || len(s.dirByBridge) != 0 {
		t.Fatalf("bridge delete kept the link: %d %+v", rec.Code, f.d)
	}
	if !activityHas(s, "dir_channel_radio", "no longer exists") {
		t.Fatal("link dropped with the bridge not logged")
	}
	// The saved file agrees.
	data, _ := os.ReadFile(s.dirChannelsFile())
	if strings.Contains(string(data), "radio_bridge") {
		t.Fatal("the deleted bridge's link is still in the file")
	}
}

func TestRadioLinkAgencyDeletedAndChannelDeleted(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	s := f.s
	s.mu.Lock()
	changed, _, _, _ := s.forgetAgencyLocked("a1")
	if changed {
		s.saveDirChannelsLocked()
	}
	s.mu.Unlock()
	if f.d.RadioBridge != "" || f.d.OwnerAgencyID != "" {
		t.Fatalf("an ownerless channel kept its radio: %+v", f.d)
	}

	g := newRadioFix(t)
	g.link(t, "b1", true)
	addTestSession(g.s, "a1admin", "a1admin", "admin", "a1")
	req := httptest.NewRequest("DELETE", "/x", nil)
	req = mux.SetURLVars(req, map[string]string{"id": g.d.ID})
	req.AddCookie(&http.Cookie{Name: "session", Value: "a1admin"})
	rec := httptest.NewRecorder()
	g.s.handleDeleteDirChannel(rec, req)
	if rec.Code != http.StatusOK || g.s.dirByBridge["b1"] != nil {
		t.Fatalf("deleted channel still indexed: %d", rec.Code)
	}
	g.s.mu.RLock()
	feeds := g.s.radioFeedsLocked(g.b, "")
	g.s.mu.RUnlock()
	if feeds != nil {
		t.Fatal("bridge card still names a deleted channel")
	}
	// The radio's traffic still works on its own channel.
	g.quiet()
	g.talk("gw", 1)
	if u, _ := g.heard("olive"); u != 1 {
		t.Fatal("bridge channel broken after the shared channel was deleted")
	}
}

func TestRadioLinkLoadValidates(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	d2 := addDir(t, s, dirCreateSpec{Name: "County 2", Owner: "a1", TxPolicy: txEveryone})
	d3 := addDir(t, s, dirCreateSpec{Name: "County 3", Owner: "a1", TxPolicy: txEveryone})
	d4 := addDir(t, s, dirCreateSpec{Name: "County 4", Owner: "a1", TxPolicy: txEveryone})
	s.mu.Lock()
	s.lmrBridges["b3"] = &LMRBridge{ID: "b3", Username: "gw3", OwnerAgencyID: "a2", Agencies: []string{"a2"}, Channel: 102, Enabled: true}
	f.d.RadioBridge, f.d.RadioTx, f.d.RadioKeepMarker = "b1", true, true // valid
	d2.RadioBridge, d2.RadioTx = "b1", true                              // the same bridge twice: the lower number wins
	d3.RadioBridge = "gone"                                              // no such bridge
	d4.RadioBridge = "b3"                                                // another agency's bridge
	// Written as is (bypassing the save-time check), as a hand edit would.
	file := dirChannelFile{Retired: []dirRetired{}}
	for _, d := range []*DirChannel{f.d, d2, d3, d4} {
		file.Channels = append(file.Channels, d)
	}
	writeJSONFileAtomic(s.dirChannelsFile(), file)
	s.mu.Unlock()

	s2, _ := newSecTestServer(t)
	s2.config.DirChannelFile = s.dirChannelsFile()
	s2.agencies["a3"] = &Agency{ID: "a3", Name: "Agency a3"}
	s2.lmrBridges = s.lmrBridges
	s2.loadDirChannels()
	byName := map[string]*DirChannel{}
	for _, d := range s2.dirChannels {
		byName[d.Name] = d
	}
	if d := byName["County 1"]; d.RadioBridge != "b1" || !d.RadioTx || !d.RadioKeepMarker || s2.dirByBridge["b1"] != d {
		t.Fatalf("valid link not kept: %+v", d)
	}
	for _, n := range []string{"County 2", "County 3", "County 4"} {
		if d := byName[n]; d.RadioBridge != "" || d.RadioTx {
			t.Fatalf("%s kept a bad link: %+v", n, d)
		}
	}
	// And the cleaned file was saved.
	data, _ := os.ReadFile(s.dirChannelsFile())
	if strings.Count(string(data), `"radio_bridge"`) != 1 {
		t.Fatalf("file after load: %d links", strings.Count(string(data), `"radio_bridge"`))
	}
}

// The user export (migration.go) moves agencies and accounts only: shared
// channels and LMR bridges are never in it, so neither is a link, and an
// import cannot bring one in. Checked so the docs' statement stays true.
func TestRadioLinkNotInUserExport(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	p, err := f.s.buildExport("", false, "test")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(p)
	for _, k := range []string{"radio_bridge", "radio_tx", f.d.ID} {
		if bytes.Contains(raw, []byte(k)) {
			t.Fatalf("the user export carries %q", k)
		}
	}
	if bytes.Contains(raw, []byte(`"emergency_lmr_bridge":"b1"`)) {
		t.Fatal("the export carries an LMR bridge reference")
	}
}

// --- catalog ------------------------------------------------------------------------------

func TestRadioLinkCatalogFlags(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	entry := func(who, agency string) CatalogEntry {
		t.Helper()
		s.mu.RLock()
		defer s.mu.RUnlock()
		for _, e := range s.catalogEntriesLocked(s.clients[userKey(agency, who)]) {
			if e.ID == f.d.ID {
				return e
			}
		}
		t.Fatalf("%s: shared channel not in the catalog", who)
		return CatalogEntry{}
	}
	ver := func() uint32 { return s.catalogVersionFor("a2") }
	v0 := ver()
	if e := entry("alice", "a1"); e.Flags&catalogFlagRadio == 0 || e.Flags&catalogFlagRadioTalk != 0 {
		t.Fatalf("listen-only link: flags %02x", e.Flags)
	}
	f.link(t, "b1", true)
	if ver() == v0 {
		t.Fatal("the catalog version did not move with the transmit switch")
	}
	if e := entry("alice", "a1"); e.Flags&(catalogFlagRadio|catalogFlagRadioTalk|catalogFlagCanTalk) != catalogFlagRadio|catalogFlagRadioTalk|catalogFlagCanTalk {
		t.Fatalf("alice: flags %02x", e.Flags)
	}
	// a3 is on the shared channel, not on the bridge.
	s.mu.Lock()
	f.d.Agencies = append(f.d.Agencies, "a3")
	s.saveDirChannelsLocked()
	s.mu.Unlock()
	s.catalogTouch()
	if e := entry("eve", "a3"); e.Flags&(catalogFlagRadio|catalogFlagRadioTalk|catalogFlagCanTalk) != catalogFlagRadio|catalogFlagRadioTalk|catalogFlagCanTalk {
		t.Fatalf("eve (a3, not on the bridge): flags %02x", e.Flags)
	}
	// The bridge's own policy is not part of the flag, nor of the version of
	// an agency that sees only the shared channel.
	v3 := s.catalogVersionFor("a3")
	s.mu.Lock()
	f.b.TxPolicy = LMRTxOwner
	s.saveLMRBridgesLocked()
	s.mu.Unlock()
	s.catalogTouch()
	if e := entry("bob", "a2"); e.Flags&catalogFlagRadioTalk == 0 || e.Flags&catalogFlagCanTalk == 0 {
		t.Fatalf("bob under an owner-only bridge: flags %02x", e.Flags)
	}
	if s.catalogVersionFor("a3") != v3 {
		t.Fatal("a bridge policy edit moved the catalog of an agency that does not see the bridge")
	}
	// The shared channel's talk rule does: owner only.
	s.mu.Lock()
	f.d.TxPolicy = txOwner
	s.saveDirChannelsLocked()
	s.mu.Unlock()
	s.catalogTouch()
	if s.catalogVersionFor("a3") == v3 {
		t.Fatal("the shared channel's talk rule did not move the catalog version")
	}
	if e := entry("bob", "a2"); e.Flags&(catalogFlagRadioTalk|catalogFlagCanTalk) != 0 || e.Flags&catalogFlagRadio == 0 {
		t.Fatalf("bob under an owner-only channel: flags %02x", e.Flags)
	}
	if e := entry("alice", "a1"); e.Flags&catalogFlagRadioTalk == 0 {
		t.Fatalf("alice under an owner-only channel: flags %02x", e.Flags)
	}
	// Bridge paused: no radio behind the channel for now.
	s.mu.Lock()
	f.b.Enabled = false
	s.saveLMRBridgesLocked()
	s.mu.Unlock()
	if e := entry("alice", "a1"); e.Flags&(catalogFlagRadio|catalogFlagRadioTalk) != 0 {
		t.Fatalf("paused bridge: flags %02x", e.Flags)
	}
}

// oldAppEntry is one catalog entry as the published Android app's
// CatalogCodec.decodeResponse reads it: the three flags it knows, the
// location and image read by their flags, every other bit ignored.
type oldAppEntry struct {
	kind                      byte
	id, name, owner           string
	number                    int32
	canTalk, online, location bool
	lat, lon                  float64
	image                     []byte
}

func oldAppParse(data []byte) ([]oldAppEntry, error) {
	r := bytes.NewReader(data[1:])
	var hdr [4]uint32
	for i := range hdr {
		if err := binary.Read(r, binary.BigEndian, &hdr[i]); err != nil {
			return nil, err
		}
	}
	var count uint16
	binary.Read(r, binary.BigEndian, &count)
	var out []oldAppEntry
	for i := 0; i < int(count); i++ {
		var e oldAppEntry
		var err error
		if e.kind, err = r.ReadByte(); err != nil {
			return nil, err
		}
		e.id, _ = getStr(r)
		binary.Read(r, binary.BigEndian, &e.number)
		e.name, _ = getStr(r)
		e.owner, _ = getStr(r)
		getStr(r) // area
		if _, err := getStr(r); err != nil {
			return nil, err
		}
		fl, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		e.canTalk, e.online, e.location = fl&0x01 != 0, fl&0x02 != 0, fl&0x04 != 0
		if e.location {
			binary.Read(r, binary.BigEndian, &e.lat)
			binary.Read(r, binary.BigEndian, &e.lon)
		}
		if fl&0x08 != 0 {
			e.image = make([]byte, 16)
			if _, err := r.Read(e.image); err != nil {
				return nil, err
			}
		}
		if e.kind >= 1 && e.kind <= 4 {
			out = append(out, e)
		}
	}
	if r.Len() != 0 {
		return nil, errors.New("trailing bytes")
	}
	return out, nil
}

func TestRadioLinkCatalogOldParserIgnoresFlags(t *testing.T) {
	lat, lon := 39.8283, -98.5795
	mk := func(extra byte) []byte {
		e := CatalogEntry{Kind: catalogKindDir, ID: "a1b2c3d4e5f60718", Number: 25000, Name: "County 1", Owner: "Example Fire",
			Area: "North", Service: "fire", Flags: catalogFlagCanTalk | catalogFlagOnline | catalogFlagLocation | extra, Lat: lat, Lon: lon,
			withImage: true}
		e.Image[0] = 0xAB
		e2 := CatalogEntry{Kind: catalogKindLMR, ID: "0f1e2d3c4b5a6978", Number: 100, Name: "North VHF", Owner: "Example Fire",
			Flags: catalogFlagOnline}
		return SerializeCatalogResponse(&CatalogResponse{RequestID: 7, Version: 3, Total: 2, Entries: []CatalogEntry{e, e2}})
	}
	plain, err := oldAppParse(mk(0))
	if err != nil {
		t.Fatal(err)
	}
	withRadio, err := oldAppParse(mk(catalogFlagRadio | catalogFlagRadioTalk))
	if err != nil {
		t.Fatalf("an old-style parser failed on the radio bits: %v", err)
	}
	if len(plain) != 2 || len(withRadio) != 2 {
		t.Fatalf("entries: %d %d", len(plain), len(withRadio))
	}
	for i := range plain {
		a, b := plain[i], withRadio[i]
		if a.id != b.id || a.number != b.number || a.name != b.name || a.canTalk != b.canTalk || a.online != b.online ||
			a.location != b.location || a.lat != b.lat || a.lon != b.lon || !bytes.Equal(a.image, b.image) {
			t.Fatalf("entry %d differs for an old parser:\n%+v\n%+v", i, a, b)
		}
	}
	// The server's own parser (the protocol document's) keeps the bits.
	resp, err := ParseCatalogResponse(mk(catalogFlagRadio | catalogFlagRadioTalk))
	if err != nil || resp.Entries[0].Flags&(catalogFlagRadio|catalogFlagRadioTalk) != catalogFlagRadio|catalogFlagRadioTalk {
		t.Fatalf("server parser: %v %+v", err, resp)
	}
}

// --- map markers ---------------------------------------------------------------------------

func TestRadioLinkMapMarkers(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	lat, lon := 39.8283, -98.5795
	near := lon + 0.0005 // about 40 m east
	s.mu.Lock()
	f.b.ShowInATAK, f.b.Lat, f.b.Lon = true, &lat, &lon
	f.d.MapOn, f.d.Lat, f.d.Lon = true, &lat, &near
	s.saveDirChannelsLocked()
	s.mu.Unlock()
	has := func(agency string) bool { _, ok := s.lmrDesiredMarkers()[agency]["b1"]; return ok }
	// Linked, both markers at the same place: the shared channel's marker
	// stands for the radio wherever it is published.
	if has("a1") || has("a2") {
		t.Fatal("both markers published for the same radio at the same place")
	}
	// The owner keeps both on purpose.
	s.mu.Lock()
	f.d.RadioKeepMarker = true
	s.saveDirChannelsLocked()
	s.mu.Unlock()
	if !has("a1") || !has("a2") {
		t.Fatal("keep_bridge_marker did not keep the bridge's marker")
	}
	s.mu.Lock()
	f.d.RadioKeepMarker = false
	far := lon + 0.5
	f.d.Lon = &far // a different place: both are meant
	s.saveDirChannelsLocked()
	s.mu.Unlock()
	if !has("a1") {
		t.Fatal("a marker elsewhere hid the bridge's marker")
	}
	// Same place, but the shared channel's marker is not published (areas
	// only): the bridge's marker stays.
	s.mu.Lock()
	f.d.Lon = &near
	s.dirMarkerMode = dirModeAreas
	s.saveDirChannelsLocked()
	s.mu.Unlock()
	if !has("a1") {
		t.Fatal("the bridge's marker was hidden though the channel marker is not shown")
	}
	// Unlinked: unchanged behaviour.
	s.mu.Lock()
	s.dirMarkerMode = ""
	s.mu.Unlock()
	f.link(t, "", false)
	if !has("a1") || !has("a2") {
		t.Fatal("an unlinked bridge lost its marker")
	}
}

// The relay with no link at all is the old relay: no extra work, nothing
// sent differently (TestOldClientTranscriptUnchanged covers the wire).
func TestRadioLinkNoLinkNoChange(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "", false)
	f.talk("gw", 1)
	if u, _ := f.heard("bob"); u != 0 {
		t.Fatal("an unlinked bridge reached the shared channel")
	}
	if u, tg := f.heard("watch"); u != 0 || len(tg) != 1 || tg[0] != 100 {
		t.Fatalf("watch: %d %v", u, tg)
	}
}
