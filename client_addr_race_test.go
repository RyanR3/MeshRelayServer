// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"net"
	"sync"
	"testing"
)

// R-B10: two sessions of one account sending heartbeats for the same
// callsign move its record between their addresses (adoptSenderAddr) while
// someone talks on its channel; the relay read the record's address under
// the channel's lock only. Run with -race.
func TestRB10ClientAddressChangeWhileRelayingNoRace(t *testing.T) {
	s, sink := newSecServer(t)
	addUser(s, "a1", "unit1", "unit1-password-1")
	addUser(s, "a1", "unit2", "unit2-password-1")
	a := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 90), Port: 41090}}
	b := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 91), Port: 41091}}
	talker := &secPhone{t: t, s: s, sink: sink, addr: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 92), Port: 41092}}
	for _, p := range []*secPhone{a, b} {
		if p.signIn("unit1", "a1", "unit1-password-1") != 1 {
			t.Fatal("sign-in failed")
		}
	}
	if talker.signIn("unit2", "a1", "unit2-password-1") != 1 {
		t.Fatal("sign-in failed")
	}
	a.sendInner(joinPacket("unit1", 1))
	talker.sendInner(joinPacket("unit2", 1))
	frame := append([]byte{PacketTypeAudioOpus}, SerializeAudioPacket(&AudioPacket{Username: "unit2", AudioData: make([]byte, 40), Codec: CodecOpus})...)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 300; i++ {
			talker.sendInner(frame)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 150; i++ {
			a.sendInner(heartbeatPacket("unit1"))
			b.sendInner(heartbeatPacket("unit1"))
		}
	}()
	wg.Wait()
}
