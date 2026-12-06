// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import "testing"

// S-B1: audio packets with a new RTP SSRC each do not grow the server's
// SSRC table: one entry per client record, gone when the record goes.
func TestSB1SsrcTableBounded(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "unit1", "pw-unit1-123")
	a := udp(8101)
	mustLogin(t, s, sink, a, "unit1", "a1", "pw-unit1-123")
	join(s, a, "unit1", 3)
	for i := 0; i < 20000; i++ {
		p := rtpOpus("unit1", uint16(i))
		p.RTP.SSRC = uint32(i) + 1000
		s.handleAudioPacket(p, a)
	}
	s.ssrcMu.RLock()
	n, m := len(s.ssrcToUser), len(s.ssrcOf)
	s.ssrcMu.RUnlock()
	if n > 1 || m > 1 {
		t.Fatalf("the SSRC table holds %d (%d) entries for one phone", n, m)
	}
	s.handleLeave(a)
	s.ssrcMu.RLock()
	n, m = len(s.ssrcToUser), len(s.ssrcOf)
	s.ssrcMu.RUnlock()
	if n != 0 || m != 0 {
		t.Fatalf("%d (%d) SSRC entries kept after the phone left", n, m)
	}
}
