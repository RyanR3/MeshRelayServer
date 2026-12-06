// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Dashboard password checks: one at a time per address, a few at a time in
// all, and a short, bounded queue.
//
// The wrong-password limit (ratelimit.go) is checked before the password and
// counted after it. When many sign-ins from one address arrived together,
// every one of them passed the check while the count was still zero, so an
// address could try far more passwords than the limit allows. All of them
// then queued for the few bcrypt slots, and a real admin signing in from
// somewhere else waited behind the whole burst.
//
// Now an address holds at most one password check at a time: a second
// sign-in from it while the first is still being checked is refused at once
// (HTTP 429), and the first one's failure is counted before the address can
// try again, so the limit is exact. The bcrypt slots are shared fairly: one
// address can hold only one of them, the queue for them is short, and a
// request that cannot get a slot in time is refused (HTTP 503) instead of
// waiting without end.
//
// That still let strangers from MANY addresses keep every slot and the whole
// queue busy, so nobody could sign in (retest R-C4). A request from a browser
// known FOR THE ACCOUNT IT SIGNS IN TO (web_login_known.go) or that holds a
// session of that account (Change Password) may also use a reserved slot of
// that account: each account has its own small share, so one account's known
// browsers (a dispatcher's own, say) cannot take another account's (retest
// S-C1). When the account's share and its short queue are full, the request
// waits in the normal queue like anyone else. A browser with a valid
// known-device cookie holds one check at a time per cookie instead of per
// address, so somebody else at a shared address cannot make it wait. An IPv6
// /48 holds at most net48InFlight checks at once from browsers not known,
// whatever the number of /64s it sends from.

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

type loginGate struct {
	mu       sync.Mutex
	inflight map[string]struct{} // guardAddr (or "dev:" cookie id) -> a password check is in progress
	nets     map[string]int      // IPv6 /48 -> checks in progress
	slots    chan struct{}
	waiting  int
	maxWait  int
	wait     time.Duration
	// Reserved for browsers known for the account they sign in to, and for
	// sessions: per account (accountShare), within knownAll in all.
	shares   map[string]*accountShare
	knownAll chan struct{}
}

// accountShare: one account's reserved password checks.
type accountShare struct {
	ch      chan struct{} // knownPerAccount checks in progress
	waiting int
	users   int // requests holding or waiting on this entry
}

const (
	// net48InFlight: password checks in progress at once from one IPv6 /48.
	net48InFlight = 4
	// knownPerAccount reserved checks in progress at once per account, and
	// knownWaitPerAccount more waiting for them; beyond that a request waits
	// in the normal queue.
	knownPerAccount     = 1
	knownWaitPerAccount = 2
	// knownTotal: reserved checks in progress at once over all accounts (a
	// bound on bcrypt work; beyond it a request waits in the normal queue).
	knownTotal = 32
)

func newLoginGate(slots, maxWait int, wait time.Duration) *loginGate {
	return &loginGate{inflight: map[string]struct{}{}, nets: map[string]int{}, slots: make(chan struct{}, slots),
		maxWait: maxWait, wait: wait, shares: map[string]*accountShare{}, knownAll: make(chan struct{}, knownTotal)}
}

// webPasswordGate guards every dashboard password check (sign-in and the
// change-password page).
var webPasswordGate = newLoginGate(4, 64, 5*time.Second)

// checkDashboardPassword is the password comparison the gate protects; a
// variable so tests can make it slow on purpose.
var checkDashboardPassword = checkPassword

// reserve claims the address's single password check. ok is false when one
// from the same address is still in progress.
// known: a browser known for the account it signs in to (see slot) is not
// held to the /48 share.
func (g *loginGate) reserve(ip string, known ...bool) (release func(), ok bool) {
	return g.reserveFor(ip, "", len(known) > 0 && known[0])
}

// reserveFor is reserve for a request that may carry a valid known-device
// cookie (device: its id). Such a request holds one check at a time per
// cookie, not per address: another sign-in at the same (shared) address does
// not make it wait, and the cookie's own failure is counted before the same
// cookie can try again.
func (g *loginGate) reserveFor(ip, device string, known bool) (release func(), ok bool) {
	addr, n48 := guardAddr(ip), net48(ip)
	if device != "" {
		addr = "dev:" + device
	}
	if known {
		n48 = ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, busy := g.inflight[addr]; busy {
		return nil, false
	}
	if n48 != "" && g.nets[n48] >= net48InFlight {
		return nil, false
	}
	g.inflight[addr] = struct{}{}
	if n48 != "" {
		g.nets[n48]++
	}
	return func() {
		g.mu.Lock()
		delete(g.inflight, addr)
		if n48 != "" {
			if g.nets[n48]--; g.nets[n48] <= 0 {
				delete(g.nets, n48)
			}
		}
		g.mu.Unlock()
	}, true
}

// share returns the account's reserved share, counted as in use until
// unshare.
func (g *loginGate) share(account string) *accountShare {
	g.mu.Lock()
	defer g.mu.Unlock()
	sh := g.shares[account]
	if sh == nil {
		sh = &accountShare{ch: make(chan struct{}, knownPerAccount)}
		g.shares[account] = sh
	}
	sh.users++
	return sh
}

func (g *loginGate) unshare(account string, sh *accountShare) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sh.users--; sh.users <= 0 && g.shares[account] == sh {
		delete(g.shares, account)
	}
}

// takeReserved takes the account's reserved check, if both it and the
// overall bound are free.
func (g *loginGate) takeReserved(sh *accountShare) bool {
	select {
	case sh.ch <- struct{}{}:
	default:
		return false
	}
	select {
	case g.knownAll <- struct{}{}:
		return true
	default:
		<-sh.ch
		return false
	}
}

// slot waits (briefly) for one of the bcrypt slots. ok is false when the
// queue is full or no slot came free in time. account: the folded key of the
// account the request is known for (web_login_known.go), or that its session
// belongs to; it may also take that account's reserved check, and waits in
// that account's short queue. "" (a stranger) gets the shared slots only.
func (g *loginGate) slot(account ...string) (release func(), ok bool) {
	acct := ""
	if len(account) > 0 {
		acct = account[0]
	}
	select {
	case g.slots <- struct{}{}:
		return func() { <-g.slots }, true
	default:
	}
	var sh *accountShare
	unshared := false
	unshare := func() {
		if sh != nil && !unshared {
			unshared = true
			g.unshare(acct, sh)
		}
	}
	// The share stays in the table while its reserved check is held.
	reservedRelease := func() func() {
		unshared = true // handed to the release below
		return func() { <-g.knownAll; <-sh.ch; g.unshare(acct, sh) }
	}
	defer unshare()
	if acct != "" {
		sh = g.share(acct)
		if g.takeReserved(sh) {
			return reservedRelease(), true
		}
	}
	g.mu.Lock()
	reserved := sh != nil && sh.waiting < knownWaitPerAccount
	waiting, max := &g.waiting, g.maxWait
	if reserved {
		// The account's own short queue (strangers never wait in it). When
		// it is full the request waits in the normal queue instead.
		waiting, max = &sh.waiting, knownWaitPerAccount
	}
	if *waiting >= max {
		g.mu.Unlock()
		return nil, false
	}
	*waiting++
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		*waiting--
		g.mu.Unlock()
	}()
	t := time.NewTimer(g.wait)
	defer t.Stop()
	var shCh chan struct{}
	if reserved {
		shCh = sh.ch // a nil channel never receives: strangers never get these
	}
	for {
		select {
		case g.slots <- struct{}{}:
			return func() { <-g.slots }, true
		case shCh <- struct{}{}:
			select {
			case g.knownAll <- struct{}{}:
				return reservedRelease(), true
			default:
				// Every reserved check of every account is in use: give
				// this one back and keep waiting for a shared slot.
				<-sh.ch
				shCh = nil
			}
		case <-t.C:
			return nil, false
		}
	}
}

// refuseAddrBusy answers a second sign-in from an address whose first is
// still being checked.
func refuseAddrBusy(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", "1")
	writeJSONError(w, http.StatusTooManyRequests, "a sign-in from this address is already being checked, try again in a moment")
}

// refuseGateBusy answers when every password-check slot stayed taken.
func refuseGateBusy(w http.ResponseWriter, wait time.Duration) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
	writeJSONError(w, http.StatusServiceUnavailable, "the server is busy checking other sign-ins, try again in a few seconds")
}

// foldKey is the account-guard key for typed text: every rune replaced by the
// smallest rune of its case-folding orbit, so two strings that EqualFold
// gives the same key ("ſ" and "s", "K" and the Kelvin sign).
func foldKey(v string) string {
	return strings.Map(func(r rune) rune {
		m := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < m {
				m = f
			}
		}
		return m
	}, v)
}

func isBcryptHash(h string) bool {
	return strings.HasPrefix(h, "$2a$") || strings.HasPrefix(h, "$2b$")
}
