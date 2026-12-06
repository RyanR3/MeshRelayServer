// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// CPU budget for the encrypted sign-in.
//
// Every hello the server answers (0x40) and every auth it opens (0x42) costs
// a key agreement: three X25519 operations and a few hashes, about 0.1 ms on
// a laptop core and roughly 0.3-0.4 ms on a Raspberry Pi 5. A 0x42 needs no
// round trip to reach that work (its only check is a time-slot byte anyone
// can compute), so a few Mbit/s of junk used to keep every core busy, one
// goroutine per packet, with nothing in the log.
//
// Key agreements come out of token buckets, in two separate pools:
//
//   - PROVEN: a hello that carries a valid retry cookie (0x45) for its
//     address:port. The sender has shown it receives at that address, so a
//     forger cannot be one. Auths that follow a hello answered from this
//     pool take from it too.
//   - OPEN: every other hello, and the auths that follow those.
//
// Senders that have not proved their address can use up the open pool only.
// Once it is empty for an address (or for the whole server) a hello gets the
// 18-byte cookie, every released app comes back with it, and is served from
// the proven pool, which no forged or cookie-less sender can touch.
//
// Inside the proven pool:
//   - The server-wide rate is measured at start: a third of the handshake
//     workers' time (hsGlobalMin to hsGlobalMax key agreements a second).
//   - One address (an IPv4 address or an IPv6 /64) takes at most hsSrcRate
//     a second.
//   - Hellos whose sign-in did not complete: at most hsUnconfBurst at once,
//     then hsUnconfRate a second per address. Each proven hello (and each
//     repeated auth) takes one; each sign-in that completes from the address
//     gives one back. Real phones complete their sign-ins, so 2,000 phones
//     behind one NAT never feel it; one device with thousands of source
//     ports that never signs in (it cannot: it holds no credential) gets
//     that much and no more, whatever number of ports it uses, and the rest
//     of the address's budget stays for the phones behind it. Past it, a
//     port's hello is served once per hsFreeEvery out of a second
//     allowance (hsFreeRate). A port's FIRST hello may not take the last
//     hsFreeReserve of either; a hello within hsRetryWithin of the port's
//     first refusal may. Every app follows the cookie it gets back one
//     round trip later, so a phone's second try is served ahead of a
//     device that uses each of thousands of ports once and never retries.
//     The first auth after a served hello is served with it.
//   - One address:port takes at most hsPortRate proven hellos a second
//     (hsPortBurst at once; full again after a sign-in from it). The
//     table is keyed by the exact address:port: a slot shared by hash with
//     another sender is taken over, never refused.
//   - Addresses where a phone is signed in, or signed in within
//     hsKnownFor (unless a login account's sign-ins from there went past
//     its allowance, hsAcctBurst then hsAcctRate a second), come first: they may use the whole server-wide bucket and
//     are not held to a fair share. Any other address, while the bucket is
//     below half, gets at most its fair share (4 % of the server-wide rate),
//     and may not take the last eighth of the bucket; one that has used up
//     half its fair share recently may not take the last quarter. Addresses
//     sending flat out therefore cannot keep a returning fleet out, nor a
//     first-time phone that sends a few hellos.
//
// An auth from an address:port that was sent a hello reply in that time slot
// ("marked") takes from the pool its hello came from, at most hsPerMark
// times. Any other auth takes from the open pool and from a small
// server-wide bucket of its own, so junk 0x42s cannot use up the budget real
// phones need. Marks are kept by exact address:port in a set-associative
// table; a newcomer takes an expired entry, else one of its own address's,
// else (a proven hello) one made by a cookie-less hello. A hello whose mark
// cannot be kept is answered with the cookie instead, so its auth is never
// left unmarked.
//
// A hello refused by the budget gets the cookie (smaller than the hello), so
// the phone tries again instead of giving up. Handshake packets are handled
// by a fixed pool of workers (all cores but one), never one goroutine per
// packet, with a bounded queue: past it they are dropped (the phone repeats
// them). Drops and cookies are counted and summed up in one log line a
// minute.
//
// Sizing: a county-size reconnect storm (2,000 phones within 10 seconds,
// all of them behind one NAT address) is 2,000 hellos and 2,000 auths,
// 4,000 key agreements. The proven pool alone holds 2,500 per address and
// refills 250 a second (5,000 in 10 s), at least 4,000 server-wide refilled
// at 1,000 a second or more; the open pool adds 1,000 per address (100 a
// second) and 2,000 server-wide (500 a second). A flood can make the server
// spend at most about a third of its handshake workers' time (plus the open
// pool's 500 a second) on key agreements; the rest are dropped after a hash
// and a counter.
//
// Credentials are stored as verifiers (credentials.go), so a sign-in derives
// nothing slow; a restart storm runs at the pace of the limits above.

import (
	"crypto/ecdh"
	"crypto/rand"
	"hash/maphash"
	"log"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// Proven pool. The server-wide rate is measured (hsMeasuredRate).
	hsGlobalMin   = 1000.0 // key agreements per second, whole server
	hsGlobalMax   = 8000.0
	hsGlobalShare = 3 // a third of the handshake workers' time
	hsSrcBurst    = 2500
	hsSrcRate     = 250.0 // per source address
	hsPortBurst   = 4
	hsPortRate    = 1.0 // proven hellos per address:port a second: a phone sends 1 to 4 from a port
	hsPortIdle    = 2 * time.Minute
	hsUnconfBurst = 1000 // proven hellos and repeated auths not followed by a sign-in, per address
	hsUnconfRate  = 40.0
	hsFreeBurst   = 200
	hsFreeRate    = 50.0 // per address: hellos served as a port's first past the allowance above
	// A port's first hello may not take either allowance above below
	// hsFreeReserve; a hello from a port within hsRetryWithin of its first
	// refusal (the apps follow the cookie up to 3 times, one round trip
	// apart) may. A port has one such window per hsPortIdle.
	hsFreeReserve = hsFreeBurst / 2
	hsRetryWithin = 2 * time.Second
	hsFreeEvery   = 10 * time.Second // a port is served that way at most once in this time
	// A port's retry window opens at most once in this time: as long as a
	// NAT keeps a UDP mapping (2 minutes at least, RFC 4787), so a phone
	// is never handed a port another device used within it.
	hsRetryReopen = 2 * time.Minute
	hsDemandBurst = 40
	hsDemandRate  = 10.0             // proven requests a second above which an address counts as busy
	hsKnownFor    = 10 * time.Minute // an address that signed in this recently comes first
	hsKnownKept   = 65536

	// Open pool.
	hsOpenGlobalBurst = 2000
	hsOpenGlobalRate  = 500.0
	hsOpenSrcBurst    = 1000
	hsOpenSrcRate     = 100.0
	hsUnmarkedBurst   = 200
	hsUnmarkedRate    = 50.0 // 0x42 with no hello reply sent to that address:port

	hsSrcBuckets = 4096
	hsPortSlots  = 131072
	hsPortWays   = 8
	hsMarkSlots  = 131072
	hsMarkWays   = 16
	hsMarkHold   = 8 * time.Second // a phone repeats its auth for 6 s; older marks may be taken
	hsPerMark    = 4               // 0x42 per answered hello (the phone repeats a lost auth)
	hsQueueDepth = 4096
)

type hsMark struct {
	key    uint64 // the exact address:port (addrKey); 0 = empty
	src    uint64 // its address (srcHash)
	slot   int64
	at     int64 // monoNanos when it was made
	used   uint8
	proven bool // the hello came with a valid cookie
}

type hsPort struct {
	key       uint64 // the exact address:port that owns the allowance; 0 = empty
	used      int64  // monoNanos of its last proven hello
	b         tokenBucket
	free      bool  // its last hello was served: so is its first auth
	freeAt    int64 // monoNanos when the port last had a hello served as its first; 0 = never
	retryFrom int64 // monoNanos when its current retry window opened; 0 = never
}

type handshakeGate struct {
	once sync.Once
	seed maphash.Seed
	mu   sync.Mutex
	// proven pool
	src    [hsSrcBuckets]tokenBucket
	fair   [hsSrcBuckets]tokenBucket
	unconf [hsSrcBuckets]tokenBucket
	demand [hsSrcBuckets]tokenBucket // every proven request, served or not
	free   [hsSrcBuckets]tokenBucket // hellos served as a port's first
	ports  [hsPortSlots]hsPort
	global tokenBucket
	known  map[uint64]int64 // srcHash -> monoNanos of the last sign-in or live session there
	// Completed sign-ins per login account (signedInAs), and addresses whose
	// sign-ins went past an account's allowance: they do not come first
	// until the time stored (srcHash -> monoNanos).
	accts map[string]*hsAcct
	over  map[uint64]int64
	// The server-wide rate and what follows from it (set by init).
	globalRate, globalBurst, fairRate, fairBurst float64
	// open pool
	openSrc    [hsSrcBuckets]tokenBucket
	openGlobal tokenBucket
	unmarked   tokenBucket
	marks      [hsMarkSlots]hsMark

	dropped    [hsDropKinds]atomic.Int64
	cookies    [hsCookieKinds]atomic.Int64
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

// Why a hello was answered with the cookie (secure.go handleSecHello).
const (
	hsCookieRate   = iota // more than secHelloBurst hellos in that second
	hsCookieReply         // the budget for replies larger than the hello (amplification.go)
	hsCookieBudget        // the open key-agreement pool
	hsCookieProven        // it HAD a valid cookie, and the proven pool refused it
	hsCookieKinds
)

// hsMeasuredRate: the server-wide rate of proven key agreements, measured
// once: a third of the handshake workers' time, within hsGlobalMin and
// hsGlobalMax.
var hsMeasuredRate = sync.OnceValue(hsMeasureRate)

// hsMeasureRate measures the rate: the cost of a key agreement is the best
// of hsMeasureRounds short runs spread over some 100 ms, so that other
// work on a loaded machine at start-up (which made single runs 2 or 3
// times slower) does not set the rate too low.
func hsMeasureRate() float64 {
	a, _ := ecdh.X25519().GenerateKey(rand.Reader)
	b, _ := ecdh.X25519().GenerateKey(rand.Reader)
	var seed [32]byte
	return hsRateFrom(func() time.Duration {
		t0 := time.Now()
		for i := 0; i < hsMeasureBatch; i++ {
			seed[0] = byte(i)
			k, _ := ecdh.X25519().NewPrivateKey(seed[:])
			k.ECDH(a.PublicKey())
			b.ECDH(a.PublicKey())
		}
		return time.Since(t0)
	}, hsMeasureRounds, hsMeasureGap)
}

const (
	hsMeasureBatch  = 16
	hsMeasureRounds = 12
	hsMeasureGap    = 8 * time.Millisecond
	hsRemeasureAt   = time.Minute // measured once more after start-up; the higher rate is kept
)

// hsRateFrom: the rate from the best of rounds timings of hsMeasureBatch key
// agreements each (run, one round), gap apart.
func hsRateFrom(run func() time.Duration, rounds int, gap time.Duration) float64 {
	best := time.Duration(1 << 62)
	for round := 0; round < rounds; round++ {
		if round > 0 && gap > 0 {
			time.Sleep(gap)
		}
		if d := run(); d < best {
			best = d
		}
	}
	cost := best.Seconds() / hsMeasureBatch // one key agreement: three X25519 operations
	rate := hsGlobalMin
	if cost > 0 {
		rate = float64(handshakeWorkers()) / hsGlobalShare / cost
	}
	if rate < hsGlobalMin {
		rate = hsGlobalMin
	}
	if rate > hsGlobalMax {
		rate = hsGlobalMax
	}
	return float64(int(rate))
}

// raise sets a higher server-wide rate (a second measurement after
// start-up); a lower one is ignored. True when it changed.
func (g *handshakeGate) raise(rate float64) bool {
	g.init()
	g.mu.Lock()
	defer g.mu.Unlock()
	if rate <= g.globalRate {
		return false
	}
	g.globalRate = rate
	g.globalBurst = 4 * rate
	g.fairRate = rate / 25
	g.fairBurst = 2 * g.fairRate
	return true
}

func (g *handshakeGate) init() {
	g.once.Do(func() {
		g.seed = maphash.MakeSeed()
		if g.globalRate == 0 {
			g.globalRate = hsMeasuredRate()
		}
		g.globalBurst = 4 * g.globalRate
		g.fairRate = g.globalRate / 25
		g.fairBurst = 2 * g.fairRate
		g.known = map[uint64]int64{}
		g.accts = map[string]*hsAcct{}
		g.over = map[uint64]int64{}
	})
}

func (g *handshakeGate) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// srcHash identifies a source address: an IPv4 address or an IPv6 /64.
func (g *handshakeGate) srcHash(ip net.IP) uint64 {
	var h maphash.Hash
	h.SetSeed(g.seed)
	if v4 := ip.To4(); v4 != nil {
		h.Write(v4)
	} else if len(ip) == net.IPv6len {
		h.Write(ip[:8])
	} else {
		h.Write(ip)
	}
	return h.Sum64()
}

func (g *handshakeGate) srcIndex(ip net.IP) int { return int(g.srcHash(ip) % hsSrcBuckets) }

// markSet / portSlot: where address:port k is kept (k's lowest bit is
// always 1, so it is not used).
func (g *handshakeGate) markSet(k uint64) []hsMark {
	return g.marks[((k>>1)%(hsMarkSlots/hsMarkWays))*hsMarkWays:][:hsMarkWays]
}

// portLocked: the hello allowance of address:port k. An entry not used for
// hsPortIdle, or else the least recently used of its set, is taken over
// with a full allowance: a slot shared with another sender is never a
// refusal. Caller holds g.mu.
func (g *handshakeGate) portLocked(k uint64, ns int64) *hsPort {
	set := g.ports[((k>>1)%(hsPortSlots/hsPortWays))*hsPortWays:][:hsPortWays]
	var old *hsPort
	for i := range set {
		p := &set[i]
		if p.key == k {
			return p
		}
		switch {
		case old == nil, old.key != 0 && (p.key == 0 || p.used < old.used):
			old = p
		}
	}
	*old = hsPort{key: k, used: ns}
	return old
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
// proven: the hello carries a valid cookie for addr. False also when the
// hello's mark could not be kept (markHello): it then gets the cookie.
func (g *handshakeGate) allowHello(addr *net.UDPAddr, proven bool) bool {
	g.init()
	now := g.clock()
	ns := monoNanos(now)
	h := g.srcHash(addr.IP)
	k := g.addrKey(addr)
	g.mu.Lock()
	ok := g.markEntryLocked(k, h, secSlot(now), ns, proven) != nil
	if ok && proven {
		ok = g.takeProvenLocked(h, k, ns, hsTakeHello)
	} else if ok {
		ok = g.takeOpenLocked(int(h%hsSrcBuckets), ns, hsOpenHello)
	}
	g.mu.Unlock()
	if !ok {
		g.drop(hsDropBudget)
	}
	return ok
}

// markEntryLocked finds the mark entry a hello from k (address h) would
// use in slot, or nil when there is none it may take: its own entry, an
// empty or expired one, the oldest of its own address's, one older than
// hsMarkHold (its phone has stopped repeating its auth), or (a proven
// hello) the oldest made by a cookie-less hello. A cookie-less hello never
// pushes out another sender's recent mark, so forged hellos cannot push a
// phone's auth out of the proven pool. Caller holds g.mu.
func (g *handshakeGate) markEntryLocked(k, h uint64, slot, ns int64, proven bool) *hsMark {
	set := g.markSet(k)
	var own, free, mine, stale, open *hsMark
	for i := range set {
		m := &set[i]
		switch {
		case m.key == k:
			own = m
		case m.key == 0 || m.slot < slot-1:
			if free == nil {
				free = m
			}
		case m.src == h:
			if mine == nil || m.at < mine.at {
				mine = m
			}
		case ns-m.at > int64(hsMarkHold):
			if stale == nil || m.at < stale.at {
				stale = m
			}
		case !m.proven:
			if open == nil || m.at < open.at {
				open = m
			}
		}
	}
	switch {
	case own != nil:
		return own
	case free != nil:
		return free
	case mine != nil:
		return mine
	case stale != nil:
		return stale
	case proven && open != nil:
		return open
	}
	return nil
}

// markHello remembers that addr was sent a hello reply in slot, and from
// which pool; false when there was no entry it could take (allowHello
// checked a moment before, so only a race with another worker).
func (g *handshakeGate) markHello(addr *net.UDPAddr, slot int64, proven bool) bool {
	g.init()
	k := g.addrKey(addr)
	h := g.srcHash(addr.IP)
	ns := monoNanos(g.clock())
	g.mu.Lock()
	defer g.mu.Unlock()
	m := g.markEntryLocked(k, h, slot, ns, proven)
	if m == nil {
		return false
	}
	*m = hsMark{key: k, src: h, slot: slot, at: ns, proven: proven}
	return true
}

// findMarkLocked: addr's mark for slot, if it has one. Caller holds g.mu.
func (g *handshakeGate) findMarkLocked(k uint64, slot int64) *hsMark {
	set := g.markSet(k)
	for i := range set {
		if set[i].key == k && set[i].slot == slot {
			return &set[i]
		}
	}
	return nil
}

// marked: was addr sent a hello reply in slot (and has auths left on it)?
func (g *handshakeGate) marked(addr *net.UDPAddr, slot int64) bool {
	g.init()
	k := g.addrKey(addr)
	g.mu.Lock()
	m := g.findMarkLocked(k, slot)
	ok := m != nil && m.used < hsPerMark
	g.mu.Unlock()
	return ok
}

// allowAuth: may the server open a 0x42 from addr for slot now?
func (g *handshakeGate) allowAuth(addr *net.UDPAddr, slot int64) bool {
	g.init()
	ns := monoNanos(g.clock())
	h := g.srcHash(addr.IP)
	k := g.addrKey(addr)
	g.mu.Lock()
	m := g.findMarkLocked(k, slot)
	marked := m != nil && m.used < hsPerMark
	var ok bool
	if marked && m.proven {
		kind := hsTakeAuth
		if m.used > 0 {
			kind = hsTakeRepeat
		}
		ok = g.takeProvenLocked(h, k, ns, kind)
	} else if marked {
		ok = g.takeOpenLocked(int(h%hsSrcBuckets), ns, hsOpenMarked)
	} else {
		ok = g.takeOpenLocked(int(h%hsSrcBuckets), ns, hsOpenUnmarked)
	}
	if marked {
		m.used++
	}
	g.mu.Unlock()
	if !ok {
		g.drop(hsDropBudget)
	}
	return ok
}

// signedIn: a sign-in from addr completed (for tests and callers that do
// not know the account: no per-account allowance).
func (g *handshakeGate) signedIn(addr *net.UDPAddr) { g.signedInAs(addr, "") }

// hsAcct: one login account's completed sign-ins.
type hsAcct struct {
	b      tokenBucket
	used   int64 // monoNanos of the last sign-in
	over   int   // sign-ins past the allowance since the last log line
	noted  int64 // monoNanos of the last log line; 0 = never
	logged bool
}

const (
	// Completed sign-ins of one login account that give the budget back and
	// make their address come first: hsAcctBurst at once (a guest event's
	// whole login, 500 phones by default, coming back after a restart, with
	// room), then hsAcctRate a second. Past that, the sign-ins still
	// complete, but give nothing back, and their addresses lose priority for
	// hsOverFor: one valid login signing in again and again from a few
	// addresses could otherwise keep every address that had not signed in
	// recently out of the server-wide budget.
	hsAcctBurst = 1000
	hsAcctRate  = 10.0
	hsOverFor   = time.Minute
	hsAcctKept  = 20000
)

// signedInAs: a sign-in of account from addr completed. Within the
// account's allowance, the hello and auth it took from the address's "not
// followed by a sign-in" allowance are given back, and the address comes
// first for a while; past it, neither, and the address does not come first
// for hsOverFor.
func (g *handshakeGate) signedInAs(addr *net.UDPAddr, account string) {
	g.init()
	ns := monoNanos(g.clock())
	h := g.srcHash(addr.IP)
	g.mu.Lock()
	if account != "" && !g.acctTakeLocked(account, ns) {
		if len(g.over) >= hsKnownKept {
			for k, t := range g.over {
				if t <= ns {
					delete(g.over, k)
				}
			}
		}
		if len(g.over) < hsKnownKept {
			g.over[h] = ns + int64(hsOverFor)
		}
		g.mu.Unlock()
		return
	}
	// Its hello and its auth; and room for the first hello of one more
	// phone's new port (a busy device behind the address cannot use that:
	// its ports have had theirs).
	b := &g.unconf[h%hsSrcBuckets]
	b.level(ns, hsUnconfRate, hsUnconfBurst)
	if b.tokens += 2; b.tokens > hsUnconfBurst {
		b.tokens = hsUnconfBurst
	}
	f := &g.free[h%hsSrcBuckets]
	f.level(ns, hsFreeRate, hsFreeBurst)
	if f.tokens += 2; f.tokens > hsFreeBurst {
		f.tokens = hsFreeBurst
	}
	// The port that signed in may try again at once (a client that keeps
	// its socket and reconnects).
	if p := g.findPortLocked(g.addrKey(addr)); p != nil {
		p.b, p.freeAt, p.retryFrom = tokenBucket{}, 0, 0
	}
	g.noteKnownLocked(h, ns)
	g.mu.Unlock()
}

// acctTakeLocked spends one of account's sign-ins; false past its
// allowance (logged once a minute per account). Caller holds g.mu.
func (g *handshakeGate) acctTakeLocked(account string, ns int64) bool {
	a := g.accts[account]
	if a == nil {
		if len(g.accts) >= hsAcctKept {
			for k, x := range g.accts {
				if ns-x.used > int64(10*time.Minute) {
					delete(g.accts, k)
				}
			}
			if len(g.accts) >= hsAcctKept {
				return true // full of active accounts: not counted
			}
		}
		a = &hsAcct{}
		g.accts[account] = a
	}
	a.used = ns
	if a.b.take(ns, hsAcctRate, hsAcctBurst) {
		return true
	}
	a.over++
	if !a.logged || ns-a.noted >= int64(time.Minute) {
		log.Printf("Account %q: %d sign-in(s) over %d a second (%d at once); they complete, but their addresses lose sign-in priority for a minute (a login signing in again and again; check who uses it)",
			account, a.over, int(hsAcctRate), hsAcctBurst)
		a.over, a.noted, a.logged = 0, ns, true
	}
	return false
}

// live: phones are signed in at these addresses now (secure.go secReap).
func (g *handshakeGate) live(ips []net.IP) {
	g.init()
	ns := monoNanos(g.clock())
	hs := make([]uint64, len(ips))
	for i, ip := range ips {
		hs[i] = g.srcHash(ip)
	}
	g.mu.Lock()
	for _, h := range hs {
		g.noteKnownLocked(h, ns)
	}
	g.mu.Unlock()
}

func (g *handshakeGate) noteKnownLocked(h uint64, ns int64) {
	if _, ok := g.known[h]; !ok && len(g.known) >= hsKnownKept {
		for k, t := range g.known {
			if ns-t > int64(hsKnownFor) {
				delete(g.known, k)
			}
		}
		if len(g.known) >= hsKnownKept {
			return // full of live addresses: this one is treated as new
		}
	}
	g.known[h] = ns
}

// level refills b and returns what it holds.
func (b *tokenBucket) level(now int64, rate, burst float64) float64 {
	b.takeN(now, rate, burst, 0)
	return b.tokens
}

// What takes from the proven pool.
const (
	hsTakeHello  = iota // a hello with a valid cookie
	hsTakeAuth          // the first auth after such a hello
	hsTakeRepeat        // a repeated auth
)

// takeProvenLocked spends one key agreement from the proven pool for
// address h (address:port k): the address:port's hello allowance (hellos),
// the address's allowance for hellos not followed by a sign-in (hellos and
// repeated auths), the address's bucket, and the server-wide bucket with
// the rules for addresses that did not sign in recently (see the top of
// this file). Nothing is spent when any of them refuses. Caller holds g.mu.
func (g *handshakeGate) takeProvenLocked(h, k uint64, ns int64, kind int) bool {
	i := h % hsSrcBuckets
	var undo []*tokenBucket
	refund := func() {
		for _, b := range undo {
			b.tokens++
		}
	}
	take := func(b *tokenBucket, rate, burst float64) bool {
		if !b.take(ns, rate, burst) {
			refund()
			return false
		}
		undo = append(undo, b)
		return true
	}
	// Key agreements not followed by a sign-in (hellos and auths): past the
	// address's allowance, only a port's first hello (every attempt of a
	// real phone starts from a new port) and the first auth after it are
	// still served. One device behind the address must then use a new port
	// for every sign-in attempt, and wait hsPortIdle before using it again.
	g.demand[i].take(ns, hsDemandRate, hsDemandBurst)
	busy := g.demand[i].tokens < hsDemandBurst/2
	var p *hsPort
	free, retry := false, false
	switch kind {
	case hsTakeHello:
		p = g.portLocked(k, ns)
		if ns-p.used > int64(hsPortIdle) {
			p.b = tokenBucket{} // idle: full again
		}
		free = p.freeAt == 0 || ns-p.freeAt > int64(hsFreeEvery)
		retry = p.retryFrom != 0 && ns-p.retryFrom < int64(hsRetryWithin)
		if !take(&p.b, hsPortRate, hsPortBurst) {
			return false
		}
		p.used = ns
	case hsTakeAuth:
		if p = g.findPortLocked(k); p != nil {
			free = p.free
		}
	}
	// A port's first hello may not take the last hsFreeReserve of either
	// allowance; a hello that comes again right after a refusal may (see
	// below).
	floor := 0.0
	if kind == hsTakeHello && !retry {
		floor = hsFreeReserve
	}
	switch {
	case g.unconf[i].level(ns, hsUnconfRate, hsUnconfBurst) >= floor+1 && g.unconf[i].take(ns, hsUnconfRate, hsUnconfBurst):
		undo = append(undo, &g.unconf[i])
		if kind == hsTakeHello {
			free = false
		}
	case !free:
		if kind == hsTakeHello {
			p.refusedLocked(ns)
		}
		refund()
		return false
	case kind == hsTakeHello:
		// A port is served this way once per hsFreeEvery. Its first hello
		// may not take the last hsFreeReserve; a hello that comes again
		// right after a refusal may: every app follows the cookie it gets
		// back, one round trip later, so a phone's second try is served
		// ahead of a device that uses each of thousands of ports once (it
		// would have to send every port twice to compete, and still gets
		// only what is left after the phones' retries).
		if g.free[i].level(ns, hsFreeRate, hsFreeBurst) < floor+1 {
			p.refusedLocked(ns)
			refund()
			return false
		}
		if !take(&g.free[i], hsFreeRate, hsFreeBurst) {
			p.refusedLocked(ns)
			return false
		}
	}
	if !take(&g.src[i], hsSrcRate, hsSrcBurst) {
		return false
	}
	t, seen := g.known[h]
	known := seen && ns-t < int64(hsKnownFor) && g.over[h] <= ns
	if !known {
		level := g.global.level(ns, g.globalRate, g.globalBurst)
		if level < g.globalBurst/8 || (busy && level < g.globalBurst/4) {
			refund()
			return false
		}
		if level < g.globalBurst/2 && !take(&g.fair[i], g.fairRate, g.fairBurst) {
			return false
		}
	}
	if !take(&g.global, g.globalRate, g.globalBurst) {
		return false
	}
	if p != nil {
		// A served hello's first auth is part of the same sign-in: it is
		// served whether the hello came out of the allowance above or as
		// the port's first (else a device draining the allowance between
		// the two left phones with a hello reply and no way to finish).
		p.free = kind == hsTakeHello
		if p.free && free {
			p.freeAt = ns
		}
	}
	return true
}

// refusedLocked: a hello from the port was refused by the allowances for
// hellos not followed by a sign-in: its retry window opens, unless it had
// one within hsPortIdle (a port reused again and again is not a phone
// following its cookie). Caller holds g.mu.
func (p *hsPort) refusedLocked(ns int64) {
	if p.retryFrom == 0 || ns-p.retryFrom > int64(hsRetryReopen) {
		p.retryFrom = ns
	}
}

// findPortLocked: address:port k's hello allowance, if it has one. Caller
// holds g.mu.
func (g *handshakeGate) findPortLocked(k uint64) *hsPort {
	set := g.ports[((k>>1)%(hsPortSlots/hsPortWays))*hsPortWays:][:hsPortWays]
	for i := range set {
		if set[i].key == k {
			return &set[i]
		}
	}
	return nil
}

// takeOpenLocked spends one key agreement from the open pool: the source's
// bucket, the server's, and (for an unmarked auth) the unmarked bucket. A
// hello leaves the last quarter of the source's and the server's buckets to
// the auths of hellos already answered, so a phone that was sent a hello
// reply can finish its sign-in. Caller holds g.mu.
func (g *handshakeGate) takeOpenLocked(i int, ns int64, kind int) bool {
	if kind == hsOpenHello && (g.openSrc[i].level(ns, hsOpenSrcRate, hsOpenSrcBurst) < hsOpenSrcBurst/4+1 ||
		g.openGlobal.level(ns, hsOpenGlobalRate, hsOpenGlobalBurst) < hsOpenGlobalBurst/4+1) {
		return false
	}
	if !g.openSrc[i].take(ns, hsOpenSrcRate, hsOpenSrcBurst) {
		return false
	}
	unmarked := kind == hsOpenUnmarked
	if unmarked && !g.unmarked.take(ns, hsUnmarkedRate, hsUnmarkedBurst) {
		g.openSrc[i].tokens++
		return false
	}
	if !g.openGlobal.take(ns, hsOpenGlobalRate, hsOpenGlobalBurst) {
		g.openSrc[i].tokens++
		if unmarked {
			g.unmarked.tokens++
		}
		return false
	}
	return true
}

// What takes from the open pool.
const (
	hsOpenHello    = iota
	hsOpenMarked   // an auth after a hello answered from the open pool
	hsOpenUnmarked // an auth after no hello reply to that address:port
)

func (g *handshakeGate) drop(kind int) { g.dropped[kind].Add(1) }

// cookie counts a hello answered with the cookie, by reason.
func (g *handshakeGate) cookie(kind int) { g.cookies[kind].Add(1) }

// report returns the once-a-minute summary of dropped handshake packets and
// of hellos turned away with a cookie, or "" when none is due.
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
	cRate := g.cookies[hsCookieRate].Swap(0)
	cReply := g.cookies[hsCookieReply].Swap(0)
	cBudget := g.cookies[hsCookieBudget].Swap(0)
	cProven := g.cookies[hsCookieProven].Swap(0)
	var line string
	if locked+budget+queue+stale != 0 {
		line = "Encrypted sign-in packets dropped in the last minute: " +
			itoa(int(budget)) + " over the key-agreement budget, " +
			itoa(int(queue)) + " with the handshake queue full, " +
			itoa(int(locked)) + " from addresses locked out (possible flood), " +
			itoa(int(stale)) + " older than the session already signed in from there"
	}
	if cRate+cReply+cBudget+cProven != 0 {
		if line != "" {
			line += ". "
		}
		line += "Hellos answered with a retry cookie in the last minute: " +
			itoa(int(cRate)) + " over " + itoa(secHelloBurst) + " hellos a second, " +
			itoa(int(cReply)) + " over the reply-size budget, " +
			itoa(int(cBudget)) + " over the key-agreement budget for senders without a cookie, " +
			itoa(int(cProven)) + " that had returned a valid cookie and were still over the budget (possible flood from many addresses)"
	}
	return line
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
