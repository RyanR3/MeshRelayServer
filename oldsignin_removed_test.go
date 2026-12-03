// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/binary"
	"encoding/hex"
	"net"
	"testing"
	"time"
)

// What an app of the removed old sign-in sends: 0x0D | str name | [str
// agency], then (with a challenge) 0x08 | str name | str HMAC | str agency,
// or (apps from before November 2026, after 3 s without a challenge) the
// same 0x08 with the password's SHA-256 itself.
func oldChallengeReq(name, agency string) []byte {
	b := []byte{PacketTypeAuthChallengeReq}
	b = putStrBytes(b, name)
	if agency != "" {
		b = putStrBytes(b, agency)
	}
	return b
}

func oldAuthReq(name, proof, agency string) []byte {
	b := []byte{PacketTypeAuthRequest}
	b = putStrBytes(b, name)
	b = putStrBytes(b, proof)
	return putStrBytes(b, agency)
}

// parseAuthReply reads a 0x09 reply as the apps do: status, then str message.
func parseAuthReply(t *testing.T, p []byte) (byte, string) {
	t.Helper()
	if len(p) < 4 || p[0] != PacketTypeAuthResponse {
		t.Fatalf("not an auth reply: % x", p)
	}
	n := int(binary.BigEndian.Uint16(p[2:4]))
	if 4+n != len(p) {
		t.Fatalf("auth reply length %d, message %d", len(p), n)
	}
	return p[1], string(p[4:])
}

// An app that only knows the old sign-in cannot sign in or join; it gets at
// most the update notice, in the reply format it shows the user
// ("Authentication failed: <message>"), never larger than what it sent.
func TestOldProtocolClientIsToldToUpdateAndCannotJoin(t *testing.T) {
	s, sink := newSecTestServer(t)
	s.pttAuthLimit = newSignInGuard(10, 50, 5*time.Minute, 5*time.Minute)
	addUser(s, "a1", "bob", "bob-password-123")
	phone := udp(7700)

	// The challenge request of a real app (3 + name + agency bytes) is
	// smaller than the notice: no answer at all.
	s.handlePacket(oldChallengeReq("bob", "a1"), phone)
	if got := sink.takeRaw(phone); len(got) != 0 {
		t.Fatalf("a short challenge request got %d packet(s)", len(got))
	}

	// The auth request with the right password: the notice, nothing else.
	for _, proof := range []string{
		hashPassword("bob-password-123"), // the static hash of the oldest apps
		hex.EncodeToString(computeHmacSha256([]byte(hashPassword("bob-password-123")), make([]byte, 32))),
	} {
		req := oldAuthReq("bob", proof, "a1")
		s.handlePacket(req, phone)
		got := sink.takeRaw(phone)
		if len(got) != 1 {
			t.Fatalf("auth request got %d packets, want the notice", len(got))
		}
		st, msg := parseAuthReply(t, got[0])
		if st != 0 || msg != "This server needs a newer MeshRelay app. Update MeshRelay." {
			t.Fatalf("reply status %d %q", st, msg)
		}
		if len(got[0]) > len(req) {
			t.Fatalf("a %d-byte notice to a %d-byte request", len(got[0]), len(req))
		}
	}
	// A challenge request long enough to carry it (long names) gets it too.
	long := oldChallengeReq("a-rather-long-login-name-for-a-unit", "a-long-agency-identifier-xyz")
	s.handlePacket(long, phone)
	if got := sink.takeRaw(phone); len(got) != 1 || len(got[0]) > len(long) {
		t.Fatalf("long challenge request: %d packet(s)", len(got))
	}

	// Nothing it sends after that does anything.
	for _, pkt := range [][]byte{
		joinPacket("bob", 1),
		heartbeatPacket("bob"),
		append([]byte{PacketTypeAudioOpus}, SerializeAudioPacket(opus("bob"))...),
		{PacketTypeLeave},
	} {
		s.handlePacket(pkt, phone)
	}
	if s.isAuthenticated(phone) || len(s.clients) != 0 || len(sink.takeRaw(phone)) != 0 {
		t.Fatal("an old-protocol app got a session or a client record")
	}
	if n := s.pttAuthLimit.ips.size() + s.pttAuthLimit.acct.size(); n != 0 {
		t.Fatalf("old-protocol packets were counted as %d failure(s)", n)
	}
}

// The update notice is no larger than any old auth request (64-character
// proof) of any app: it is answered whatever the name length.
func TestUpdateNoticeFitsTheSmallestAuthRequest(t *testing.T) {
	smallest := len(oldAuthReq("", hashPassword("x"), ""))
	if len(updateNotice) > smallest {
		t.Fatalf("notice %d bytes, smallest old auth request %d", len(updateNotice), smallest)
	}
}

// Plaintext JOIN, audio, heartbeat and LEAVE, from a stranger and from the
// address of a signed-in phone, change nothing and get nothing back.
func TestPlaintextPacketsAreDropped(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "bob", "bob-password-123")
	addUser(s, "a1", "alice", "alice-password-1")
	bob, alice := udp(7801), udp(7802)
	mustLogin(t, s, sink, bob, "bob", "a1", "bob-password-123")
	mustLogin(t, s, sink, alice, "alice", "a1", "alice-password-1")
	deliver(s, sink, bob, joinPacket("bob", 1))
	deliver(s, sink, alice, joinPacket("alice", 1))
	sink.reset()
	before := len(s.clients)
	stranger := &net.UDPAddr{IP: net.IPv4(203, 0, 113, 5), Port: 4444}
	for _, from := range []*net.UDPAddr{stranger, bob} {
		for _, pkt := range [][]byte{
			joinPacket("bob", 7),
			joinPacket("mallory", 7),
			heartbeatPacket("bob"),
			append([]byte{PacketTypeAudioOpus}, SerializeAudioPacket(opus("bob"))...),
			append([]byte{PacketTypeEmergencyAlert}, make([]byte, 16)...),
			{PacketTypeLeave},
		} {
			s.handlePacket(pkt, from)
		}
	}
	if c := s.clients[userKey("a1", "bob")]; c == nil || c.Channel != 1 || c.Addr.String() != bob.String() {
		t.Fatal("a plaintext packet moved or removed bob")
	}
	if len(s.clients) != before || s.clients[userKey("a1", "mallory")] != nil {
		t.Fatal("a plaintext JOIN made a client record")
	}
	if !s.isAuthenticated(bob) || s.isAuthenticated(stranger) {
		t.Fatal("sign-ins changed")
	}
	for _, a := range []*net.UDPAddr{bob, alice, stranger} {
		if n := len(sink.takeRaw(a)); n != 0 {
			t.Fatalf("%d packet(s) sent to %v", n, a)
		}
	}
	// The same JOIN inside bob's session works.
	deliver(s, sink, bob, joinPacket("bob", 7))
	if s.clients[userKey("a1", "bob")].Channel != 7 {
		t.Fatal("the session itself stopped working")
	}
}

// A datagram from a dispatch console's address (127.0.0.2) is never a
// console: it can neither sign in nor act for a console.
func TestConsoleAddressFromTheNetworkIsDropped(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "bob", "bob-password-123")
	console := newDispatchAddr()
	s.clients[userKey("a1", "dispatch")] = &Client{Username: "dispatch", AgencyID: "a1", Addr: console, Channel: 1, LastHeartbeat: time.Now()}
	for _, pkt := range [][]byte{shortHello(), joinPacket("dispatch", 3), {PacketTypeLeave}, oldAuthReq("bob", hashPassword("bob-password-123"), "a1")} {
		s.handlePacket(pkt, console)
	}
	if len(sink.takeRaw(console)) != 0 {
		t.Fatal("a packet from a console address was answered")
	}
	if c := s.clients[userKey("a1", "dispatch")]; c == nil || c.Channel != 1 {
		t.Fatal("a packet from a console address acted on the console")
	}
	// And no secure session can start there.
	for _, ip := range []net.IP{net.IPv4(127, 0, 0, 2), net.ParseIP("::ffff:127.0.0.2")} {
		a := &net.UDPAddr{IP: ip, Port: 40000}
		s.handlePacket(shortHello(), a)
		if len(sink.takeRaw(a)) != 0 {
			t.Fatalf("hello from %v answered", a)
		}
	}
}

// Without a secure session at an address nothing is sent there in
// plaintext (a client record whose session ended, for instance).
func TestNothingGoesOutInPlaintext(t *testing.T) {
	s, _ := newSecTestServer(t)
	s.testFloorSink = nil // the real send path
	stale := udp(7900)
	s.clients[userKey("a1", "old")] = &Client{Username: "old", AgencyID: "a1", Addr: stale, Channel: 1}
	before := s.plainSendsDropped.Load()
	s.sendPacket(heartbeatPacket("x"), stale)
	if s.plainSendsDropped.Load() != before+1 {
		t.Fatal("a packet for an address without a secure session was not dropped")
	}
}
