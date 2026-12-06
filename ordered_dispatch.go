// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Packets from one source are handled in the order they arrived.
//
// The read loop used to start one goroutine per datagram. When a phone's
// audio reached the server in a bunch (Wi-Fi power save delivers 20 ms frames
// several at a time), those goroutines ran in no particular order and the
// frames were relayed shuffled. Receiving apps drop any frame older than the
// newest one they have played, so most of a bunched transmission was thrown
// away: steady stutter with missing audio.
//
// Each signed-in source address now has its own queue and one worker, so a
// source's packets keep their order while different sources still run side
// by side (a slow request from one unit never delays another unit's audio).
// A worker ends after a short idle time. Addresses that are not signed in
// share a few workers (strangerPool), so port spraying holds no memory. Secure sign-in packets are answered
// statelessly by a fixed pool of workers (handshake_gate.go), so a flood of
// hellos from made-up addresses creates no queues and no goroutines.

import (
	"hash/maphash"
	"net"
	"runtime"
	"sync"
	"time"
)

const (
	srcQueueDepth = 512             // ~10 s of audio from one source
	srcQueueIdle  = 5 * time.Second // worker ends after this long with nothing to do
	// srcQueueMax: sources with a queue of their own. A queue costs a few
	// hundred bytes while it is short (it grows with what waits in it), so
	// this is far above any fleet; past it, packets go to the overflow
	// shards, still in order per source.
	srcQueueMax = 1 << 17
)

// srcQueue is one source's packets waiting, in order. It grows with what
// waits (to srcQueueDepth): an idle phone's queue costs almost nothing, where
// a fixed 512-slot channel was 12 KB per phone, half the heap at 10,000 units.
type srcQueue struct {
	pkts [][]byte // under packetDispatcher.mu
	wake chan struct{}
}

type packetDispatcher struct {
	mu sync.Mutex
	q  map[string]*srcQueue
	// handle processes one packet (Server.handlePacket; replaced in tests).
	handle func([]byte, *net.UDPAddr)
	// overflow: workers for sources past srcQueueMax, by address hash.
	overflow overflowShards
}

// dispatchPacket hands one received datagram to its source's worker.
func (s *Server) dispatchPacket(pkt []byte, addr *net.UDPAddr) {
	d := &s.dispatch
	handle := d.handle
	if handle == nil {
		handle = s.handlePacket
	}
	if len(pkt) == 0 || addr == nil {
		return
	}
	if t := pkt[0]; t >= PacketTypeSecHello && t <= PacketTypeSecRetry && t != PacketTypeSecData {
		// A fixed pool, never a goroutine per packet (handshake_gate.go).
		// Stamped with its arrival order: the workers may finish sign-ins
		// out of order, and an older one must never replace a newer
		// session (secure.go).
		hh := s.handleHandshakeAt
		if d.handle != nil {
			hh = func(p []byte, a *net.UDPAddr, _ uint64) { handle(p, a) }
		}
		if !s.hsPool.submit(pkt, addr, s.rxSeq.Add(1), hh) {
			s.hsGate.drop(hsDropQueue)
		}
		return
	}
	key := addr.String()
	d.mu.Lock()
	if d.q == nil {
		d.q = map[string]*srcQueue{}
	}
	q := d.q[key]
	if q == nil {
		// Only a signed-in address (a secure session's) gets a queue and a
		// worker of its own. Anyone else - sign-in requests, a phone's first
		// packet from a new address, and every packet of a flood from
		// made-up addresses - goes to a small shared pool: spraying source
		// ports used to make a 512-slot queue and a goroutine per port.
		d.mu.Unlock()
		if !s.mayHaveQueue(pkt, key) {
			if !s.strangers.submit(pkt, addr, handle) {
				s.preauthLog.count(preauthBusy)
			}
			return
		}
		d.mu.Lock()
		if d.q == nil {
			d.q = map[string]*srcQueue{}
		}
		q = d.q[key]
	}
	if q == nil {
		if len(d.q) >= srcQueueMax {
			d.mu.Unlock()
			if !d.overflow.submit(pkt, addr, handle) {
				s.preauthLog.count(preauthBusy)
			}
			return
		}
		q = &srcQueue{wake: make(chan struct{}, 1)}
		d.q[key] = q
		go d.run(key, q, addr, handle)
	}
	// Added under the lock so the worker's "empty, so end" check cannot miss it.
	if len(q.pkts) < srcQueueDepth {
		q.pkts = append(q.pkts, pkt)
	} // else this source is far behind: drop rather than block the read loop
	d.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (d *packetDispatcher) run(key string, q *srcQueue, addr *net.UDPAddr, handle func([]byte, *net.UDPAddr)) {
	idle := time.NewTimer(srcQueueIdle)
	defer idle.Stop()
	var batch [][]byte
	for {
		d.mu.Lock()
		batch, q.pkts = q.pkts, batch[:0]
		if len(batch) == 0 && cap(batch) > 64 {
			batch = nil // let a burst's backing array go
		}
		d.mu.Unlock()
		if len(batch) > 0 {
			for i, pkt := range batch {
				handle(pkt, addr)
				batch[i] = nil
			}
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(srcQueueIdle)
			continue
		}
		select {
		case <-q.wake:
		case <-idle.C:
			d.mu.Lock()
			if len(q.pkts) == 0 {
				delete(d.q, key)
				d.mu.Unlock()
				return
			}
			d.mu.Unlock()
			idle.Reset(srcQueueIdle)
		}
	}
}

// overflowShards: past srcQueueMax sources, packets are handled by a fixed
// set of workers, each source always on the same one (its order is kept).
type overflowShards struct {
	once   sync.Once
	seed   maphash.Seed
	shards []chan hsJob
}

const overflowShardDepth = 2048

func (o *overflowShards) submit(pkt []byte, addr *net.UDPAddr, handle func([]byte, *net.UDPAddr)) bool {
	o.once.Do(func() {
		o.seed = maphash.MakeSeed()
		n := runtime.NumCPU() * 2
		o.shards = make([]chan hsJob, n)
		for i := range o.shards {
			ch := make(chan hsJob, overflowShardDepth)
			o.shards[i] = ch
			go func() {
				for j := range ch {
					handle(j.pkt, j.addr)
				}
			}()
		}
	})
	var h maphash.Hash
	h.SetSeed(o.seed)
	h.Write(addr.IP)
	var pb [2]byte
	pb[0], pb[1] = byte(addr.Port>>8), byte(addr.Port)
	h.Write(pb[:])
	select {
	case o.shards[h.Sum64()%uint64(len(o.shards))] <- hsJob{pkt: pkt, addr: addr}:
		return true
	default:
		return false
	}
}

// mayHaveQueue: is key signed in, or the address of a secure session?
// A 0x44 that merely names a live session from another address does NOT
// get a queue: the session number is sent in clear, so anyone who saw one
// packet could spray it from thousands of ports and hold a queue and a
// worker for each before any packet was authenticated. Such a packet goes
// to the shared stranger pool; once it has decrypted and moved the session
// (secure.go), the new address is the session's and gets its queue.
func (s *Server) mayHaveQueue(pkt []byte, key string) bool {
	// Signed-in addresses, without the main lock (the read loop must not
	// wait for whoever holds it): authMirror (account_security.go).
	if _, ok := s.authMirror.Load(key); ok {
		return true
	}
	s.mu.RLock()
	_, ok := s.authenticatedAddrs[key]
	s.mu.RUnlock()
	if ok {
		return true
	}
	if !s.sec.live() {
		return false
	}
	s.sec.mu.RLock()
	defer s.sec.mu.RUnlock()
	return s.sec.byAddr[key] != nil
}

// Packets from addresses that are not signed in: a few shared workers and a
// bounded queue. Past it they are dropped (and counted): a sign-in request
// that is dropped is repeated by the phone.
const (
	strangerWorkers    = 4
	strangerQueueDepth = 1024
)

type strangerPool struct {
	once sync.Once
	ch   chan hsJob
}

func (p *strangerPool) submit(pkt []byte, addr *net.UDPAddr, handle func([]byte, *net.UDPAddr)) bool {
	p.once.Do(func() {
		p.ch = make(chan hsJob, strangerQueueDepth)
		for i := 0; i < strangerWorkers; i++ {
			go func() {
				for j := range p.ch {
					handle(j.pkt, j.addr)
				}
			}()
		}
	})
	select {
	case p.ch <- hsJob{pkt: pkt, addr: addr}:
		return true
	default:
		return false
	}
}
