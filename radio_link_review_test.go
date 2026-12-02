// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Review fixes for the radio link (lmr_shared_link.go) and cross-agency
// emergencies (emergency_cross.go).

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
)

// addBridge2: a second bridge "County UHF" on 101, owned by owner and shared
// with agencies, its gateway "gw2" signed in on it.
func (f *radioFix) addBridge2(t *testing.T, owner string, agencies ...string) *LMRBridge {
	t.Helper()
	b := &LMRBridge{ID: "b2", Name: "County UHF", ChannelName: "County UHF", Username: "gw2", OwnerAgencyID: owner,
		Agencies: append([]string{owner}, agencies...), Channel: 101, Enabled: true}
	f.s.mu.Lock()
	f.s.lmrBridges["b2"] = b
	for _, a := range b.Agencies {
		f.s.ensureLMRChannel(a, 101, "County UHF")
	}
	f.s.mu.Unlock()
	f.ph["gw2"] = xPhoneOn(t, f.s, f.sink, owner, "gw2", 101, true)
	f.quiet()
	return b
}

func (f *radioFix) framesAt(who string) int {
	u, tg := f.heard(who)
	return u + len(tg)
}

// Item 1: swapping the linked bridge never carries "transmit over the radio"
// (or the marker choice) over to the new radio.
func TestRadioLinkSwapBridgeStartsListenOnly(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	f.addBridge2(t, "a1")
	addTestSession(s, "a1admin", "a1admin", "admin", "a1")
	my := "/api/my-agency/dir-channels/" + f.d.ID + "/radio"
	f.link(t, "b1", true)
	s.mu.Lock()
	f.d.RadioKeepMarker = true
	s.mu.Unlock()

	// Swap to b2 with nothing else said: listen only, marker default.
	if code, body := radioPut(t, s, "a1admin", my, f.d.ID, `{"bridge_id":"b2"}`); code != http.StatusOK {
		t.Fatalf("swap: %d %s", code, body)
	}
	if f.d.RadioBridge != "b2" || f.d.RadioTx || f.d.RadioKeepMarker {
		t.Fatalf("swap kept the old radio's switches: bridge %q tx %v keep %v", f.d.RadioBridge, f.d.RadioTx, f.d.RadioKeepMarker)
	}
	if !activityHas(s, "dir_channel_radio", "radio changed") || !activityHas(s, "dir_channel_radio", "transmit over the radio: off") {
		t.Fatal("the swap and transmit going off are not both in the activity log")
	}
	f.quiet()
	f.talk("alice", 1)
	if n := f.framesAt("gw2"); n != 0 {
		t.Fatalf("the new radio was keyed %d times right after the swap", n)
	}
	if n := f.radioFrames(); n != 0 {
		t.Fatal("the old radio is still keyed after the swap")
	}

	// Swap back with transmit asked for in the same request: it lets people
	// key the new radio, so it needs confirm_radio (not a share-all channel,
	// so not the every-agency one); the new radio is then keyed.
	if code, body := radioPut(t, s, "a1admin", my, f.d.ID, `{"bridge_id":"b1","transmit":true}`); code != http.StatusConflict ||
		!strings.Contains(body, `"confirm":"confirm_radio"`) || f.d.RadioBridge != "b2" {
		t.Fatalf("swap + transmit without confirming: %d %s", code, body)
	}
	if code, body := radioPut(t, s, "a1admin", my, f.d.ID, `{"bridge_id":"b1","transmit":true,"confirm_radio":true}`); code != http.StatusOK || !f.d.RadioTx || f.d.RadioBridge != "b1" {
		t.Fatalf("swap + transmit: %d %s", code, body)
	}
	f.quiet()
	f.talk("alice", 2)
	if n := f.radioFrames(); n != 1 {
		t.Fatalf("swap + transmit: radio got %d frames", n)
	}
	// The same bridge again keeps transmit as it is.
	if code, _ := radioPut(t, s, "a1admin", my, f.d.ID, `{"bridge_id":"b1"}`); code != http.StatusOK || !f.d.RadioTx {
		t.Fatal("re-sending the same bridge turned transmit off")
	}

	// Share-all channel: a plain swap is not refused (transmit simply goes
	// off) ...
	s.mu.Lock()
	f.d.ShareAll = true
	s.saveDirChannelsLocked()
	s.mu.Unlock()
	if code, body := radioPut(t, s, "a1admin", my, f.d.ID, `{"bridge_id":"b2"}`); code != http.StatusOK || f.d.RadioTx || f.d.RadioBridge != "b2" {
		t.Fatalf("swap on a share-all channel: %d %s (tx %v)", code, body, f.d.RadioTx)
	}
	// ... and a swap that keeps transmit on needs the every-agency
	// confirmation, as turning it on does.
	radioPut(t, s, "a1admin", my, f.d.ID, `{"transmit":true,"confirm_every_agency":true}`)
	if !f.d.RadioTx {
		t.Fatal("setup: transmit on")
	}
	if code, body := radioPut(t, s, "a1admin", my, f.d.ID, `{"bridge_id":"b1","transmit":true,"confirm_radio":true}`); code != http.StatusConflict ||
		!strings.Contains(body, `"confirm":"confirm_every_agency"`) || f.d.RadioBridge != "b2" {
		t.Fatalf("swap + transmit on a share-all channel without the every-agency confirmation: %d %s, bridge %q", code, body, f.d.RadioBridge)
	}
	if code, _ := radioPut(t, s, "a1admin", my, f.d.ID, `{"bridge_id":"b1","transmit":true,"confirm_every_agency":true}`); code != http.StatusOK ||
		f.d.RadioBridge != "b1" || !f.d.RadioTx {
		t.Fatalf("swap + transmit confirmed: %d", code)
	}
}

// Item 2: a gateway login never listens to a shared channel; a shared
// channel keys a radio only through its link.
func TestRadioLinkGatewayNeverListensToSharedChannel(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	// The gateway asks to always-listen to the shared channel: dropped.
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{f.d.Number, 0}}, f.ph["gw"])
	s.mu.RLock()
	mon := append([]int(nil), s.clients[userKey("a1", "gw")].MonitoredChannels...)
	s.mu.RUnlock()
	if containsInt(mon, f.d.Number) || !containsInt(mon, 0) {
		t.Fatalf("gateway's always-listen list: %v", mon)
	}
	check := func(what string) {
		t.Helper()
		// Transmit off: talk on the shared channel never keys the radio.
		f.link(t, "b1", false)
		f.quiet()
		f.talk("alice", 1)
		if n := f.radioFrames(); n != 0 {
			t.Errorf("%s, transmit off: radio keyed %d times", what, n)
		}
		// Radio busy (olive on 100): alice, not held off on a listen-only
		// link, is not mixed in.
		f.quiet()
		f.talk("olive", 2)
		f.sink.reset()
		f.talk("alice", 3)
		if n := f.radioFrames(); n != 0 {
			t.Errorf("%s: a second talker was mixed onto a busy radio", what)
		}
		if u, _ := f.heard("bob"); u != 1 {
			t.Errorf("%s: alice should still be heard on the shared channel", what)
		}
		// Transmit on: once per frame.
		f.link(t, "b1", true)
		f.quiet()
		f.talk("alice", 4)
		if n := f.radioFrames(); n != 1 {
			t.Errorf("%s, transmit on: radio got %d frames, want 1", what, n)
		}
		// Only talkers the shared channel lets talk.
		s.mu.Lock()
		f.d.TxPolicy = txOwner
		s.mu.Unlock()
		f.quiet()
		f.talk("bob", 5)
		if n := f.radioFrames(); n != 0 {
			t.Errorf("%s: a talker the shared channel refuses keyed it", what)
		}
		s.mu.Lock()
		f.d.TxPolicy = txEveryone
		s.mu.Unlock()
		// Radio busy with transmit on: bob, who would key it, is held off.
		f.quiet()
		f.talk("olive", 6)
		f.sink.reset()
		f.talk("bob", 7)
		if n := f.radioFrames(); n != 0 {
			t.Errorf("%s, transmit on: a second talker was mixed onto a busy radio", what)
		}
	}
	check("always-listen refused")

	// Even a gateway that got onto the shared channel's listeners some other
	// way (its record, the always-listen index) gets nothing through the
	// generic fan-out.
	s.mu.Lock()
	gwc := s.clients[userKey("a1", "gw")]
	s.setMonitoredLocked(userKey("a1", "gw"), gwc, []int{f.d.Number})
	rec := s.channels[channelKey("a1", f.d.Number)]
	s.mu.Unlock()
	rec.mu.Lock()
	rec.Clients[userKey("a1", "gw")] = gwc
	rec.mu.Unlock()
	check("listener by other means")
}

// Item 2: a gateway that JOINs a shared channel is not put on its listeners.
func TestRadioLinkGatewayJoinSharedChannel(t *testing.T) {
	f := newRadioFix(t)
	s := f.s
	f.addBridge2(t, "a2") // a2's bridge; the shared channel reaches a2
	join(s, f.ph["gw2"], "gw2", f.d.Number)
	s.mu.RLock()
	rec := s.channels[channelKey("a2", f.d.Number)]
	s.mu.RUnlock()
	if rec != nil {
		rec.mu.RLock()
		_, in := rec.Clients[userKey("a2", "gw2")]
		rec.mu.RUnlock()
		if in {
			t.Fatal("the gateway was put on the shared channel's listeners")
		}
	}
	f.quiet()
	f.talk("alice", 1)
	if n := f.framesAt("gw2"); n != 0 {
		t.Fatalf("a gateway tuned to a shared channel got %d frames (keys its radio)", n)
	}
	if u, _ := f.heard("bob"); u != 1 {
		t.Fatal("the shared channel stopped working")
	}
	// Back on its own channel it hears its channel as before.
	join(s, f.ph["gw2"], "gw2", 101)
	bob2 := xPhoneOn(t, s, f.sink, "a2", "bob2", 101, true)
	f.quiet()
	s.handleAudioPacket(rtpOpus("bob2", 2), bob2)
	if n := f.framesAt("gw2"); n != 1 {
		t.Fatalf("gateway on its own channel got %d frames", n)
	}
}

// Item 7: a console keying a radio has the phones' transmit time limit, on
// the bridge's own channel and through a linked shared channel.
func TestRadioLinkConsoleTransmitLimit(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	s := f.s
	c1 := f.cons["d1"]
	s.consoleKeepShared(c1.key, []string{f.d.ID})
	// expire makes the console's current transmission on ch older than the
	// limit.
	expire := func(ch int) {
		now := time.Now()
		s.bridgeTx.mu.Lock()
		if s.bridgeTx.m == nil {
			s.bridgeTx.m = map[string]*bridgeTxState{}
		}
		s.bridgeTx.m["console#"+userKey("a1", "d1")+"#"+itoa(ch)] = &bridgeTxState{start: now.Add(-bridgeMaxTx - time.Second), last: now}
		s.bridgeTx.mu.Unlock()
	}
	for _, ch := range []int{f.d.Number, 100} {
		tune(s, c1, ch)
		s.dispatchPTT(c1.key, &c1.dc.tx, true)
		drain(c1.dc)
		f.quiet()
		s.dispatchAudioIn(c1.key, &c1.dc.tx, []byte{0xF8, 1})
		if n := f.radioFrames(); n != 1 {
			t.Fatalf("ch %d: console within the limit: radio got %d frames", ch, n)
		}
		expire(ch)
		f.quiet()
		s.dispatchAudioIn(c1.key, &c1.dc.tx, []byte{0xF8, 2})
		if n := f.radioFrames(); n != 0 {
			t.Fatalf("ch %d: console past the %s limit still keyed the radio", ch, bridgeMaxTx)
		}
		preempted := 0
		for _, fr := range drain(c1.dc) {
			if fr[0] == PacketTypeFloorPreempted {
				preempted++
			}
		}
		if preempted != 1 {
			t.Fatalf("ch %d: console told %d times", ch, preempted)
		}
		s.dispatchPTT(c1.key, &c1.dc.tx, false)
		s.bridgeTx = bridgeTxGate{}
	}
	// A console talking where no radio is keyed is not limited by this.
	f.link(t, "b1", false)
	tune(s, c1, f.d.Number)
	s.dispatchPTT(c1.key, &c1.dc.tx, true)
	expire(f.d.Number)
	f.quiet()
	s.dispatchAudioIn(c1.key, &c1.dc.tx, []byte{0xF8, 3})
	if u, _ := f.heard("bob"); u != 1 {
		t.Fatal("a console on a listen-only shared channel was cut by the radio limit")
	}
}

// Item 6: a bridge's owner never changes after creation; the shared
// channel's owner changing drops the link at once (TestRadioLinkLifecycle).
// Editing a bridge's agencies as the server admin keeps its owner, so the
// link stays valid.
func TestRadioLinkBridgeEditKeepsOwner(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	s := f.s
	addTestSession(s, "root", "root", "super_admin", "")
	req := httptest.NewRequest("PUT", "/api/lmr-bridges/b1", bytes.NewBufferString(`{"agencies":["a2","a1"]}`))
	req = mux.SetURLVars(req, map[string]string{"id": "b1"})
	req.AddCookie(&http.Cookie{Name: "session", Value: "root"})
	rec := httptest.NewRecorder()
	s.handleUpdateLMRBridge(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("update: %d %s", rec.Code, rec.Body.String())
	}
	s.mu.RLock()
	owner, why := f.b.ownerAgency(), s.radioLinkProblemLocked(f.d, map[string]*DirChannel{})
	s.mu.RUnlock()
	if owner != "a1" || why != "" || s.dirByBridge["b1"] != f.d {
		t.Fatalf("owner %q, link problem %q", owner, why)
	}
}

// Item 3: a console in all-call mode is a recipient on a mutual-aid channel
// it monitors, never on one it is only tuned to (as on shared channels).
func TestCrossEmergencyAllCallConsoleMonitoring(t *testing.T) {
	s, sink := xServer(t)
	d := xShared(t, s, "a2")
	if err := s.saveDirChannels(); err != nil {
		t.Fatal(err)
	}
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{d.Number}}, medic)
	xPhoneOn(t, s, sink, "a2", "bob", d.Number, true)
	mon := addConsole(t, s, "a2", "d2m")   // all-call, monitoring the mutual-aid channel
	tuned := addConsole(t, s, "a2", "d2t") // all-call, tuned to it
	s.mu.Lock()
	cm, ct := s.clients[mon.key], s.clients[tuned.key]
	cm.DispatchAllCall, ct.DispatchAllCall = true, true
	setConsoleMonitorLocked(cm, map[string]bool{channelKey("a2", xMA): true})
	ct.Channel = xMA
	s.mu.Unlock()

	xEmergency(s, medic, "medic", xMA, true)
	got := map[string]bool{}
	for _, r := range s.crossEmergencyFor("a1", "medic") {
		got[r.key] = true
	}
	if !got[mon.key] {
		t.Fatal("an all-call console monitoring the mutual-aid channel is not a recipient")
	}
	if got[tuned.key] {
		t.Fatal("an all-call console only tuned to the mutual-aid channel became a recipient")
	}
	if !got[userKey("a2", "bob")] {
		t.Fatal("setup: bob (on the enabled shared channel) should be a recipient")
	}
	xEmergency(s, medic, "medic", xMA, false)
}

// Item 5: a disabled shared channel is no common channel. Already so before
// the review (dirChannelForNumberLocked returns nil for a disabled channel);
// kept as a regression test.
func TestCrossEmergencyDisabledSharedChannel(t *testing.T) {
	s, sink := xServer(t)
	d := xShared(t, s, "a2")
	if err := s.saveDirChannels(); err != nil {
		t.Fatal(err)
	}
	medic := xPhoneOn(t, s, sink, "a1", "medic", xMA, true)
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{d.Number}}, medic)
	bob := xPhoneOn(t, s, sink, "a2", "bob", d.Number, true)
	xEmergency(s, medic, "medic", xMA, true)
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || !al[0].active {
		t.Fatalf("setup: bob %+v", al)
	}

	// The shared channel is disabled mid-emergency: bob gets the clear.
	sink.reset()
	s.mu.Lock()
	d.Enabled = false
	s.mu.Unlock()
	s.emergencyMembersChanged()
	s.reconcileCrossEmergencies()
	if al := parseAlerts(sink.take(bob)); len(al) != 1 || al[0].active {
		t.Fatalf("bob on a disabled shared channel: %+v, want the clear", al)
	}
	xEmergency(s, medic, "medic", xMA, false)
	sink.reset()
	// Raised while the channel is disabled: bob is not alerted.
	s.handleMonitorChannels(&MonitorChannelsPacket{}, medic)
	join(s, medic, "medic", d.Number)
	xEmergency(s, medic, "medic", d.Number, true)
	if al := parseAlerts(sink.take(bob)); len(al) != 0 {
		t.Fatalf("emergency on a disabled shared channel alerted another agency: %+v", al)
	}
	s.mu.RLock()
	ok := s.crossChannelOK("a1", d.Number) || len(s.crossPartnersLocked("a1", d.Number)) != 0
	s.mu.RUnlock()
	if ok {
		t.Fatal("a disabled shared channel counts as a cross-agency channel")
	}
}
