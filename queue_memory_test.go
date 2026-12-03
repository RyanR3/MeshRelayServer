// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/binary"
	"testing"
)

// queuedBytes is the memory the floor controller's queued recordings hold:
// every stored frame, and the parsed packet's audio when it is a copy of its
// own.
func queuedBytes(fc *FloorController) int {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	n := 0
	for _, c := range fc.channels {
		for _, d := range c.deferred {
			for _, f := range d.frames {
				n += len(f.audioData)
				if pa := f.packet.AudioData; len(pa) > 0 && len(f.audioData) >= len(pa) &&
					&pa[0] != &f.audioData[len(f.audioData)-len(pa)] {
					n += len(pa)
				}
			}
		}
	}
	return n
}

// One phone queued on the EMERGENCY channel cannot make the server hold more
// than the per-talker byte limit, however many large frames it sends.
func TestEmergencyQueueIsCappedInBytes(t *testing.T) {
	s, _ := emergencyTestServer(t)
	s.testRelaySink = func(string, int, string, []byte) {}
	medic := s.clients[userKey("ag", "medic")]
	alice := s.clients[userKey("ag", "alice")]
	s.handleEmergencyAlert(&EmergencyAlert{Channel: 0, User: "medic", Active: true}, medic.Addr)
	s.handleEmergencyAlert(&EmergencyAlert{Channel: 0, User: "alice", Active: true}, alice.Addr)
	if !s.floor.IsRecording("ag:99", "alice") {
		t.Fatal("second caller should be queued")
	}
	big := make([]byte, 3900)
	for i := 0; i < 6000; i++ {
		p := &AudioPacket{Username: "alice", AudioData: big, Codec: CodecOpus,
			RTP: &RTPHeader{PayloadType: 111, SequenceNumber: uint16(i), SSRC: 9}}
		s.handleAudioPacket(p, alice.Addr)
	}
	if got := queuedBytes(s.floor); got > 8<<20+64*1024 {
		t.Fatalf("one talker's queue holds %d MB", got>>20)
	}
}

// Frames larger than any real codec frame are refused when parsed.
func TestOversizedAudioFramesAreRefused(t *testing.T) {
	body := func(n int) []byte {
		b := secPutStr(nil, "unit1")
		b = binary.BigEndian.AppendUint32(b, uint32(n))
		return append(b, make([]byte, n)...)
	}
	for _, typ := range []byte{PacketTypeAudio, PacketTypeAudioOpus} {
		if _, _, err := ParsePacket(append([]byte{typ}, body(640)...)); err != nil {
			t.Fatalf("type %#x: a 640-byte PCM frame refused: %v", typ, err)
		}
		if _, _, err := ParsePacket(append([]byte{typ}, body(9000)...)); err == nil {
			t.Fatalf("type %#x: a 9000-byte frame accepted", typ)
		}
	}
	rtp := append(make([]byte, 12), body(9000)...)
	rtp[0] = 0x80
	if _, _, err := ParsePacket(append([]byte{PacketTypeAudioRtp}, rtp...)); err == nil {
		t.Fatal("a 9000-byte RTP frame accepted")
	}
	direct := secPutStr(secPutStr(nil, "unit1"), "unit2")
	direct = binary.BigEndian.AppendUint32(direct, 1000)
	direct = append(direct, make([]byte, 1000)...)
	if _, _, err := ParsePacket(append([]byte{PacketTypeDirectAudio}, direct...)); err != nil {
		t.Fatalf("a 1000-byte call piece refused: %v", err)
	}
}
