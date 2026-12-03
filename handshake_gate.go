// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// CPU budget for the encrypted sign-in.
//
// Every hello the server answers (0x40) and every auth it opens (0x42) costs
// a key agreement: two X25519 operations and a few hashes, about 0.1 ms on a
// laptop core and roughly 0.3-0.4 ms on a Raspberry Pi 5. A 0x42 needs no
// round trip to reach that work (its only check is a time-slot byte anyone
// can compute), so a few Mbit/s of junk used to keep every core busy, one
// goroutine per packet, with nothing in the log.
//
// Now:
//   - A 0x42 from an address that is locked out of the encrypted sign-in is
//     dropped first.
//   - Key agreements come out of token buckets: per source address (an IPv4
//     address or an IPv6 /64) and for the whole server. A 0x42 from an
//     address:port that was sent a hello reply in that time slot ("marked")
//     takes from those only, at most hsPerMark times; any other 0x42 also
//     takes from a small server-wide bucket of its own, so junk 0x42s cannot
//     use up the budget real phones need.
//   - A hello refused by the budget gets the 18-byte retry cookie (smaller
//     than the hello), so the phone tries again instead of giving up on the
//     encrypted sign-in.
//   - Handshake packets are handled by a fixed pool of workers (all cores
//     but one), never one goroutine per packet, with a bounded queue: past
//     it they are dropped (the phone repeats them).
//   - Drops are counted and summed up in one log line a minute.
//
// Sizing: a county-size reconnect storm (2,000 phones within 10 seconds,
// all of them behind one NAT address) is 2,000 hellos and 2,000 auths,
// 4,000 key agreements. The per-source bucket holds 2,500 and refills 250 a
// second (5,000 in 10 s); the server-wide one holds 4,000 and refills 1,000
// a second. A flood can make the server do at most about 1,000 key
// agreements a second (well under one Pi core), the rest are dropped after
// a hash and a counter.
//
// After a restart each phone's first encrypted sign-in also derives its
// password verifier (PBKDF2, 100,000 rounds: about 11 ms on a laptop core,
// some 35 ms on a Pi 5). That is what bounds a restart storm: 2,000 phones
// on a 4-core Pi 5 need about 70 core-seconds, some 25 s on the three
// workers. Phones that time out repeat the auth or the whole handshake.

import (
	"hash/maphash"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

const (
	hsGlobalBurst   = 4000
	hsGlobalRate    = 1000.0 // key agreements per second, whole server
	hsSrcBurst      = 2500
	hsSrcRate       = 250.0 // per source address
	hsUnmarkedBurst = 200
	hsUnmarkedRate  = 50.0 // 0x42 with no hello reply sent to that address:port
	hsSrcBuckets    = 4096
	hsMarkSlots     = 16384
	hsPerMark       = 4 // 0x42 per answered hello (the phone repeats a lost auth)
	hsQueueDepth    = 4096
)

type hsMark struct {
	key  uint64
	slot int64
	used uint8
}

type handshakeGate struct {
	once     sync.Once
	seed     maphash.Seed
	mu       sync.Mutex
	src      [hsSrcBuckets]tokenBucket
	global   tokenBucket
	unmarked tokenBucket
	marks    [hsMarkSlots]hsMark

	dropped    [hsDropKinds]atomic.Int64
	agreements atomic.Int64 // key agreements done (all time)
	lastReport atomic.Int64
	now        func() time.Time // tests
}

const (
	hsDropLocked = iota
	hsDropBudget
	hsDropQueue
	hsDropStale // an auth older than the session it would replace (secure.go)
	hsDropKinds
)

func (g *handshakeGate) init() { g.once.Do(func() { g.seed = maphash.MakeSeed() }) }

func (g *handshakeGate) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

func (g *handshakeGate) srcIndex(ip net.IP) int {
	var h maphash.Hash
	h.SetSeed(g.seed)
	if v4 := ip.To4(); v4 != nil {
		h.Write(v4)
	} else if len(ip) == net.IPv6len {
		h.Write(ip[:8])
	} else {
		h.Write(ip)
	}
	return int(h.Sum64() % hsSrcBuckets)
}

func (g *handshakeGate) addrKey(addr *net.UDPAddr) uint64 {
	var h maphash.Hash
	h.SetSeed(g.seed)
	h.Write(addr.IP)
	h.WriteByte(byte(addr.Port >> 8))
	h.WriteByte(byte(addr.Port))
	return h.Sum64() | 1 // never 0 (an empty slot)
}

// allowHello: may the server do a hello's key agreement for addr now?
func (g *handshakeGate) allowHello(addr *net.UDPAddr) bool {
	g.init()
	ns := monoNanos(g.clock())
	i := g.srcIndex(addr.IP)
	g.mu.Lock()
	ok := g.takeLocked(i, ns, false)
	g.mu.Unlock()
	if !ok {
		g.drop(hsDropBudget)
	}
	return ok
}

// markHello remembers that addr was sent a hello reply in slot.
func (g *handshakeGate) markHello(addr *net.UDPAddr, slot int64) {
	g.init()
	k := g.addrKey(addr)
	g.mu.Lock()
	g.marks[k%hsMarkSlots] = hsMark{key: k, slot: slot}
	g.mu.Unlock()
}

// allowAuth: may the server open a 0x42 from addr for slot now?
func (g *handshakeGate) allowAuth(addr *net.UDPAddr, slot int64) bool {
	g.init()
	ns := monoNanos(g.clock())
	i := g.srcIndex(addr.IP)
	k := g.addrKey(addr)
	g.mu.Lock()
	m := &g.marks[k%hsMarkSlots]
	marked := m.key == k && m.slot == slot && m.used < hsPerMark
	if marked {
		m.used++
	}
	ok := g.takeLocked(i, ns, !marked)
	g.mu.Unlock()
	if !ok {
		g.drop(hsDropBudget)
	}
	return ok
}

// takeLocked spends one key agreement: from the source's bucket, the
// server's, and (for an unmarked auth) the unmarked bucket. Nothing is spent
// when any of them is empty. Caller holds g.mu.
func (g *handshakeGate) takeLocked(i int, ns int64, unmarked bool) bool {
	if !g.src[i].take(ns, hsSrcRate, hsSrcBurst) {
		return false
	}
	if unmarked && !g.unmarked.take(ns, hsUnmarkedRate, hsUnmarkedBurst) {
		g.src[i].tokens++
		return false
	}
	if !g.global.take(ns, hsGlobalRate, hsGlobalBurst) {
		g.src[i].tokens++
		if unmarked {
			g.unmarked.tokens++
		}
		return false
	}
	return true
}

func (g *handshakeGate) drop(kind int) { g.dropped[kind].Add(1) }

// report returns the once-a-minute summary of dropped handshake packets, or
// "" when none is due.
func (g *handshakeGate) report(now time.Time) string {
	last := g.lastReport.Load()
	if last == 0 {
		g.lastReport.CompareAndSwap(0, monoNanos(now))
		return ""
	}
	if monoNanos(now)-last < int64(time.Minute) || !g.lastReport.CompareAndSwap(last, monoNanos(now)) {
		return ""
	}
	locked := g.dropped[hsDropLocked].Swap(0)
	budget := g.dropped[hsDropBudget].Swap(0)
	queue := g.dropped[hsDropQueue].Swap(0)
	stale := g.dropped[hsDropStale].Swap(0)
	if locked+budget+queue+stale == 0 {
		return ""
	}
	return "Encrypted sign-in packets dropped in the last minute: " +
		itoa(int(budget)) + " over the key-agreement budget, " +
		itoa(int(queue)) + " with the handshake queue full, " +
		itoa(int(locked)) + " from addresses locked out (possible flood), " +
		itoa(int(stale)) + " older than the session already signed in from there"
}

// --- worker pool ----------------------------------------------------------------

type hsJob struct {
	pkt  []byte
	addr *net.UDPAddr
	seq  uint64 // arrival order (Server.rxSeq): a session is replaced only by a later sign-in
}

type handshakePool struct {
	once  sync.Once
	auths chan hsJob // 0x42: finishing a sign-in comes first
	other chan hsJob // 0x40 and the rest
}

func handshakeWorkers() int {
	n := runtime.NumCPU() - 1
	if n < 2 {
		n = 2
	}
	return n
}

// submit queues one handshake packet; false when the queue is full.
func (p *handshakePool) submit(pkt []byte, addr *net.UDPAddr, seq uint64, handle func([]byte, *net.UDPAddr, uint64)) bool {
	p.once.Do(func() {
		p.auths = make(chan hsJob, hsQueueDepth)
		p.other = make(chan hsJob, hsQueueDepth)
		for i := 0; i < handshakeWorkers(); i++ {
			go p.work(handle)
		}
	})
	q := p.other
	if pkt[0] == PacketTypeSecAuth {
		q = p.auths
	}
	select {
	case q <- hsJob{pkt, addr, seq}:
		return true
	default:
		return false
	}
}

func (p *handshakePool) work(handle func([]byte, *net.UDPAddr, uint64)) {
	for {
		select {
		case j := <-p.auths:
			handle(j.pkt, j.addr, j.seq)
			continue
		default:
		}
		select {
		case j := <-p.auths:
			handle(j.pkt, j.addr, j.seq)
		case j := <-p.other:
			handle(j.pkt, j.addr, j.seq)
		}
	}
}
