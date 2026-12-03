// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"testing"
	"time"
)

// A person-to-person packet (0x07) to a radio gateway's login never reaches
// it: it would key the radio past the 60 s limit, floor control, the
// one-talker rule and the guest rule. Not for a user allowed to transmit on
// the bridge, nor for a guest.
func TestDirectAudioToRadioGatewayIsRefused(t *testing.T) {
	f := newLTXFixture(t)
	f.bridge.TxPolicy = LMRTxOwner
	f.bridge.AllowGuests = false
	for _, who := range []string{"own:o1", "shr:visitor"} {
		c := f.s.clients[who]
		f.reset()
		for i := 0; i < 5; i++ {
			f.s.handleDirectAudioPacket(&DirectAudioPacket{Sender: c.Username, Recipient: "gw", AudioData: []byte("KEY")}, c.Addr)
		}
		if n := len(f.sent["own:gw"]); n != 0 {
			t.Fatalf("%s: %d direct packets reached the radio gateway", who, n)
		}
	}
	// Person-to-person between phones still works.
	f.reset()
	o1 := f.s.clients["own:o1"]
	f.s.handleDirectAudioPacket(&DirectAudioPacket{Sender: "o1", Recipient: "o1", AudioData: []byte("hi")}, f.s.clients["own:o1"].Addr)
	if len(f.sent["own:o1"]) != 1 {
		t.Fatalf("a direct packet between phones was not delivered (%v)", o1.Addr)
	}
}

// The 60 s transmit limit on a radio channel is counted per login account
// and per address: JOINing a fresh callsign mid-transmission does not give
// a fresh 60 seconds.
func TestRadioTimeLimitSurvivesCallsignChange(t *testing.T) {
	f := newLTXFixture(t)
	f.bridge.TxPolicy = LMRTxOwner
	o1 := f.s.clients["own:o1"]
	t0 := time.Now()
	for d := time.Duration(0); d < 50*time.Second; d += 500 * time.Millisecond {
		f.s.bridgeTxAllowed(o1, t0.Add(d))
	}
	// Same login, same phone, a new callsign.
	rot := &Client{Username: "o1-rotated", AgencyID: "own", Account: "own:o1", Addr: o1.Addr, Channel: 100}
	passed := 0
	for d := 50 * time.Second; d < 75*time.Second; d += 500 * time.Millisecond {
		if f.s.bridgeTxAllowed(rot, t0.Add(d)) {
			passed++
		}
	}
	if max := int(10*time.Second/(500*time.Millisecond)) + 1; passed > max {
		t.Fatalf("a new callsign kept the radio keyed %d more frames (allowed up to 60 s: %d)", passed, max)
	}
}
