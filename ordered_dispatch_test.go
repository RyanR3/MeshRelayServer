// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"crypto/rand"
	"encoding/binary"
	"net"
	"sync"
	"testing"
	"time"
)

// A burst of packets from each source must be handled in arrival order, and
// sources must not wait for one another.
func TestDispatchKeepsOrderPerSource(t *testing.T) {
	s := &Server{}
	const sources, perSource = 8, 2000
	var mu sync.Mutex
	got := map[string][]uint32{}
	var wg sync.WaitGroup
	wg.Add(sources * perSource)
	s.dispatch.handle = func(p []byte, a *net.UDPAddr) {
		mu.Lock()
		got[a.String()] = append(got[a.String()], binary.BigEndian.Uint32(p[1:]))
		mu.Unlock()
		wg.Done()
	}
	addrs := make([]*net.UDPAddr, sources)
	s.authenticatedAddrs = map[string]string{}
	for i := range addrs {
		addrs[i] = &net.UDPAddr{IP: net.IPv4(10, 0, 0, byte(i+1)), Port: 5000 + i}
		s.authenticatedAddrs[addrs[i].String()] = "a1" // only signed-in sources get a queue
	}
	// Types: plain audio (0x13) on even sources, secure data (0x44) on odd.
	for n := 0; n < perSource; n++ {
		for i, a := range addrs {
			p := make([]byte, 5)
			p[0] = PacketTypeAudioRtp
			if i%2 == 1 {
				p[0] = PacketTypeSecData
			}
			binary.BigEndian.PutUint32(p[1:], uint32(n))
			s.dispatchPacket(p, a)
			if n%srcQueueDepth == srcQueueDepth-1 {
				time.Sleep(time.Millisecond) // let the workers drain; never overflow
			}
		}
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("packets were not all handled")
	}
	for a, seq := range got {
		if len(seq) != perSource {
			t.Fatalf("%s: handled %d of %d", a, len(seq), perSource)
		}
		for i, v := range seq {
			if v != uint32(i) {
				t.Fatalf("%s: packet %d handled at position %d", a, v, i)
			}
		}
	}
}

// A blocked source must not hold up another source.
func TestDispatchSourcesIndependent(t *testing.T) {
	s := &Server{}
	slow := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 1), Port: 1}
	fast := &net.UDPAddr{IP: net.IPv4(10, 0, 0, 2), Port: 2}
	s.authenticatedAddrs = map[string]string{slow.String(): "a1", fast.String(): "a1"}
	release := make(chan struct{})
	fastDone := make(chan struct{})
	s.dispatch.handle = func(p []byte, a *net.UDPAddr) {
		if a.Port == 1 {
			<-release
			return
		}
		close(fastDone)
	}
	s.dispatchPacket([]byte{PacketTypeAudioRtp}, slow)
	s.dispatchPacket([]byte{PacketTypeAudioRtp}, fast)
	select {
	case <-fastDone:
	case <-time.After(2 * time.Second):
		t.Fatal("a blocked source delayed another source")
	}
	close(release)
}

// Packets from addresses that are not signed in get no queue and no
// goroutine of their own: spraying source ports holds no memory.
func TestDispatchStrangersGetNoQueues(t *testing.T) {
	s := &Server{authenticatedAddrs: map[string]string{}}
	s.dispatch.handle = func(p []byte, a *net.UDPAddr) {}
	for port := 1; port <= 20000; port++ {
		s.dispatchPacket([]byte{0xEE, 1, 2, 3}, &net.UDPAddr{IP: net.IPv4(203, 0, 113, 1), Port: port})
	}
	s.dispatch.mu.Lock()
	queues := len(s.dispatch.q)
	s.dispatch.mu.Unlock()
	if queues != 0 {
		t.Fatalf("%d per-source queues for 20000 stranger ports", queues)
	}
	// A signed-in address still gets its ordered queue.
	me := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 2), Port: 5000}
	s.mu.Lock()
	s.authenticatedAddrs[me.String()] = "a1"
	s.mu.Unlock()
	s.dispatchPacket([]byte{PacketTypeHeartbeat}, me)
	s.dispatch.mu.Lock()
	queues = len(s.dispatch.q)
	s.dispatch.mu.Unlock()
	if queues != 1 {
		t.Fatalf("%d queues for one signed-in address", queues)
	}
}

// R-A3: 0x44 packets that name a live session number (sent in clear in every
// packet) from thousands of ports used to get a queue and a worker each
// before any of them was authenticated: about 6 kB per port, not given
// back. They now go to the shared pool; the phone's real move still works.
func TestRA3SprayNamingALiveSessionGetsNoQueues(t *testing.T) {
	s, sink := newSecServer(t)
	home := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 80), Port: 41080}
	p := signedInPhone(t, s, sink, home)
	junk := make([]byte, 60)
	for port := 1; port <= 20000; port++ {
		rand.Read(junk[9:])
		pkt := append([]byte(nil), junk...)
		pkt[0] = PacketTypeSecData
		binary.BigEndian.PutUint32(pkt[1:5], p.sid)
		binary.BigEndian.PutUint32(pkt[5:9], uint32(port))
		s.dispatchPacket(pkt, &net.UDPAddr{IP: net.IPv4(203, 0, 113, 2), Port: port})
	}
	s.dispatch.mu.Lock()
	queues := len(s.dispatch.q)
	s.dispatch.mu.Unlock()
	if queues > 1 {
		t.Fatalf("%d per-source queues for 20000 ports naming a live session", queues)
	}
	// The phone's genuine packet from a new address still moves the session
	// (through the shared pool), and that address then gets its queue.
	lte := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 80), Port: 43080}
	p.send++
	s.dispatchPacket(p.sealAt(p.send, heartbeatPacket("unit1")), lte)
	deadline := time.Now().Add(5 * time.Second)
	for !s.isAuthenticated(lte) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !s.isAuthenticated(lte) {
		t.Fatal("the phone's move through the dispatcher did not happen")
	}
	p.send++
	s.dispatchPacket(p.sealAt(p.send, heartbeatPacket("unit1")), lte)
	s.dispatch.mu.Lock()
	_, own := s.dispatch.q[lte.String()]
	s.dispatch.mu.Unlock()
	if !own {
		t.Fatal("the session's new address got no queue of its own")
	}
}
