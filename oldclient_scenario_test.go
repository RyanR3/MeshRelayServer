// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/hex"
	"net"
	"strings"
	"testing"
)

// oldClientScenario is a phone of an app that does not know the catalog:
// sign-in, JOIN on channel 0, a heartbeat (it knows the EMERGENCY channel,
// flag 0x02, but not the catalog), a JOIN on channel 1, a monitor list, and
// a second heartbeat. extra runs between the steps on the newer server
// (shared channels being created, changed and removed). The transcript is
// every packet the phone was sent, hex, one per line, without the sign-in
// challenge (its nonce is random).
//
// testdata/oldclient_v4.11.0.txt is this transcript taken on the v4.11.0
// server; the shared-channels server must produce exactly the same.
func oldClientScenario(t *testing.T, extra func(s *Server, step int)) string {
	t.Helper()
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "bob", "bob-password-123")
	phone := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 7100}
	var lines []string
	record := func() {
		for _, p := range sink.take(phone) {
			if len(p) > 0 && p[0] == PacketTypeAuthChallenge {
				continue
			}
			lines = append(lines, hex.EncodeToString(p))
		}
	}
	if extra == nil {
		extra = func(*Server, int) {}
	}
	extra(s, 0)
	loginWith(t, s, sink, phone, "bob", "a1", "bob-password-123", 0)
	record()
	join(s, phone, "bob", 0)
	record()
	extra(s, 1)
	record()
	s.handleHeartbeat(&HeartbeatPacket{Username: "bob", Flags: HeartbeatFlagEmergencyChannel}, phone)
	record()
	join(s, phone, "bob", 1)
	record()
	s.handleMonitorChannels(&MonitorChannelsPacket{Channels: []int{1, 25000}}, phone)
	record()
	extra(s, 2)
	record()
	s.handleHeartbeat(&HeartbeatPacket{Username: "bob", Flags: HeartbeatFlagEmergencyChannel}, phone)
	record()
	return strings.Join(lines, "\n") + "\n"
}
