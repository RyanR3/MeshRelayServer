// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Who has signed in to the dashboard before, kept across restarts.
//
// The dashboard's wrong-password limits (ratelimit.go) and its few password
// check slots (web_login_gate.go) are shared by everyone who can reach the
// login page. From many addresses (a botnet, or one host with a routed IPv6
// prefix) a stranger could keep every slot busy, so nobody could sign in, or
// put a named account under guard so its owner was refused from any address
// not used before.
//
// A browser that has signed in to an account before is KNOWN FOR THAT
// ACCOUNT, and only for it:
//   - its ADDRESS is remembered in the account's own short list (the sign-in
//     guard's, goodAddrsKept addresses, the account's oldest dropped first),
//     in web_login_known.json next to web_admins.json (0600, bounded). One
//     account signing in from thousands of addresses only pushes out its own
//     (retest S-C6);
//   - the BROWSER gets a "known device" cookie at a successful sign-in: a
//     random id, the date, and a keyed hash of the account and of its current
//     credential generation (password hash, role, agency, and a value changed
//     whenever every session of the account is ended: disable, delete, reset
//     by an admin, sign-out everywhere). A password change or reset, disable,
//     delete, re-create or role change therefore ends every such cookie
//     (retest S-C2). It lasts knownDeviceMaxAge and is renewed at each
//     sign-in; signing out clears it and revokes its id.
//     It is not a session and grants nothing by itself: the password is
//     still checked.
//
// Known for the account being signed in to (and that account existing and
// not disabled, all checked before any password-check slot is taken), the
// request may use that account's reserved password-check share, passes the
// account guard and the IPv6 /48 lock, and with the cookie also the lock of
// its (perhaps shared) address (retest S-C9). A known cookie or known address
// whose password then turns out WRONG loses its known status for
// knownDemoteFor (one wrong guess per cookie or address per period, stricter
// than an address's ten), so neither ever gives a guesser more tries; its
// failure is still counted against the address and the account as well.
//
// A brand-new browser of the real owner (new address, no cookie) is refused
// while the account is under guard (wrong passwords from many addresses):
// it waits out the lock time (15 minutes), signs in from a browser or
// address it has used before, or a super admin clears the guard
// (README, "Dashboard sign-in limits").
//
// IPv6 wrong passwords are also counted per /48 (a host with a routed /48
// has 65,536 /64s, each of which the per-address limit counts separately).

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	webKnownFileName = "web_login_known.json"
	// knownDeviceCookie: the "signed in here before" cookie.
	knownDeviceCookie = "known_device"
	// knownDeviceMaxAge: a cookie not renewed by a sign-in for this long is
	// no longer accepted.
	knownDeviceMaxAge = 90 * 24 * time.Hour
	// knownDemoteFor: a known cookie or known address whose password was
	// wrong is treated as a stranger's for this long.
	knownDemoteFor = 15 * time.Minute
	// revokedDevicesMax: ids of signed-out cookies kept (until they would
	// have expired anyway).
	revokedDevicesMax = 10000
	// knownEpochsMax: accounts whose credential generation was changed.
	knownEpochsMax = 20000
	// net48FailMax wrong passwords from one IPv6 /48 within the dashboard
	// window lock that /48 (for browsers not known) for the lock time.
	net48FailMax = 50
)

type webLoginKnown struct {
	once    sync.Once
	mu      sync.Mutex
	path    string
	key     []byte            // device-cookie key
	epochs  map[string]string // folded account key -> credential generation
	revoked map[string]int64  // signed-out cookie id -> unix time it expires
	nets    *failLimiter      // "net:<ipv6 /48>" wrong passwords
	// demoted: "dev:<cookie id>" and "addr:<account>|<address>" that tried a
	// wrong password lose their known status for knownDemoteFor.
	demoted *failLimiter
}

type webKnownFile struct {
	Version   int                 `json:"version"`
	DeviceKey string              `json:"device_key"`
	Accounts  map[string][]string `json:"accounts"` // account key (folded) -> addresses, newest last
	// Addresses: the version 1 list of addresses that signed in to ANY
	// account. Read and ignored: an address is now known only for the
	// account it signed in to (Accounts).
	Addresses map[string]int64  `json:"addresses,omitempty"`
	Epochs    map[string]string `json:"epochs,omitempty"`
	Revoked   map[string]int64  `json:"revoked_devices,omitempty"`
}

// known loads the file on first use (a missing or unreadable file starts an
// empty list with a new key: an upgrade needs no step).
func (s *Server) known() *webLoginKnown {
	k := &s.webKnown
	k.once.Do(func() {
		k.epochs = map[string]string{}
		k.revoked = map[string]int64{}
		k.nets = newFailLimiter(net48FailMax, net48FailMax, 15*time.Minute, 15*time.Minute)
		k.demoted = newFailLimiter(1, 1, knownDemoteFor, knownDemoteFor)
		if s.config != nil && s.config.WebAdminsFile != "" {
			k.path = filepath.Join(filepath.Dir(s.config.WebAdminsFile), webKnownFileName)
		}
		var f webKnownFile
		if k.path != "" {
			if data, err := os.ReadFile(k.path); err == nil {
				if err := json.Unmarshal(data, &f); err != nil {
					log.Printf("%s unreadable (%v): starting with no known sign-in addresses", webKnownFileName, err)
					f = webKnownFile{}
				}
			}
		}
		if b, err := hex.DecodeString(f.DeviceKey); err == nil && len(b) == 32 {
			k.key = b
		} else {
			k.key = make([]byte, 32)
			if _, err := rand.Read(k.key); err != nil {
				panic("no randomness for the known-device key: " + err.Error())
			}
		}
		for a, e := range f.Epochs {
			if len(k.epochs) >= knownEpochsMax {
				break
			}
			k.epochs[a] = e
		}
		now := time.Now().Unix()
		for id, exp := range f.Revoked {
			if exp > now && len(k.revoked) < revokedDevicesMax {
				k.revoked[id] = exp
			}
		}
		if s.loginLimit != nil && len(f.Accounts) > 0 {
			g := s.loginLimit
			g.mu.Lock()
			for acct, list := range f.Accounts {
				if len(g.good) >= goodAccountCap {
					break
				}
				if len(list) > goodAddrsKept {
					list = list[len(list)-goodAddrsKept:]
				}
				g.good[acct] = append([]string(nil), list...)
			}
			g.mu.Unlock()
		}
	})
	return k
}

// noteKnownSignIn saves the file after a successful sign-in (the sign-in
// guard's per-account address list was updated by its own succeeded()).
func (s *Server) noteKnownSignIn() {
	if err := s.saveKnown(); err != nil {
		log.Printf("Saving %s: %v", webKnownFileName, err)
	}
}

func (s *Server) saveKnown() error {
	k := s.known()
	if k.path == "" {
		return nil
	}
	f := webKnownFile{Version: 2, Accounts: map[string][]string{}, Epochs: map[string]string{}, Revoked: map[string]int64{}}
	k.mu.Lock()
	f.DeviceKey = hex.EncodeToString(k.key)
	for a, e := range k.epochs {
		f.Epochs[a] = e
	}
	for id, exp := range k.revoked {
		f.Revoked[id] = exp
	}
	k.mu.Unlock()
	if g := s.loginLimit; g != nil {
		g.mu.Lock()
		for acct, list := range g.good {
			f.Accounts[acct] = append([]string(nil), list...)
		}
		g.mu.Unlock()
	}
	// One save at a time, so an older snapshot never lands last.
	k.mu.Lock()
	defer k.mu.Unlock()
	return writeJSONFileAtomic(k.path, f)
}

// forgetKnownLocked is called whenever every session of a dashboard account
// is ended (disable, delete, rename, reset by an admin, sign-out everywhere):
// the account's known-device cookies stop matching (a new credential
// generation), and when the login no longer exists its known addresses are
// forgotten. Caller holds s.mu (the file is small and this is rare).
func (s *Server) forgetKnownLocked(adminKey string) {
	acct := foldKey(adminKey)
	k := s.known()
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic("no randomness for the known-device generation: " + err.Error())
	}
	k.mu.Lock()
	if _, ok := k.epochs[acct]; !ok && len(k.epochs) >= knownEpochsMax {
		// Drop the generation of an account that no longer exists (its
		// cookies cannot match: the account is gone).
		for a := range k.epochs {
			if findKeyFold(s.webAdmins, a) == "" {
				delete(k.epochs, a)
				break
			}
		}
	}
	if _, ok := k.epochs[acct]; ok || len(k.epochs) < knownEpochsMax {
		k.epochs[acct] = base64.RawURLEncoding.EncodeToString(b)
	}
	k.mu.Unlock()
	if g := s.loginLimit; g != nil && findKeyFold(s.webAdmins, adminKey) == "" {
		// The login is gone (deleted, renamed): its addresses must not
		// count for a new account later made under this name. A password
		// reset or a disable keeps them, so the owner's usual address still
		// passes a sign-in guard with the new password.
		g.mu.Lock()
		delete(g.good, acct)
		g.mu.Unlock()
	}
	if err := s.saveKnown(); err != nil {
		log.Printf("Saving %s: %v", webKnownFileName, err)
	}
}

// --- the known-device cookie ---------------------------------------------------
//
// Value: "2.<id>.<issued unix>.<tag>.<mac>". The tag is a keyed hash of the
// account and its credential generation, so the cookie does not show which
// account signed in there, and stops matching when the generation changes.

func (k *webLoginKnown) sign(payload string) string {
	m := hmac.New(sha256.New, k.key)
	m.Write([]byte("known-device\x00" + payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// knownDeviceTag: what the cookie carries for account (its folded key) in
// the state a (a snapshot of the stored login).
func (s *Server) knownDeviceTag(account string, a *WebAdmin) string {
	k := s.known()
	k.mu.Lock()
	epoch := k.epochs[account]
	k.mu.Unlock()
	m := hmac.New(sha256.New, k.key)
	m.Write([]byte("known-device-account-v2\x00" + account + "\x00" + a.PasswordHash + "\x00" +
		a.Role + "\x00" + a.AgencyID + "\x00" + epoch))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil)[:16])
}

// setKnownDevice gives the browser a new cookie for account (its folded key)
// in the state a.
func (s *Server) setKnownDevice(w http.ResponseWriter, r *http.Request, account string, a *WebAdmin) {
	k := s.known()
	id := make([]byte, 12)
	if _, err := rand.Read(id); err != nil {
		return // no cookie: the browser is simply not known
	}
	payload := "2." + base64.RawURLEncoding.EncodeToString(id) + "." + strconv.FormatInt(time.Now().Unix(), 10) +
		"." + s.knownDeviceTag(account, a)
	http.SetCookie(w, &http.Cookie{
		Name:     knownDeviceCookie,
		Value:    payload + "." + k.sign(payload),
		Path:     "/api/",
		HttpOnly: true,
		MaxAge:   int(knownDeviceMaxAge / time.Second),
		Secure:   s.config.TLSCertFile != "" || s.requestIsHTTPS(r),
		SameSite: http.SameSiteStrictMode,
	})
}

// knownDeviceCookieParts: the id, issue time and tag of the request's
// cookie, when its signature is right, it has not expired and it was not
// signed out. Cheap (one HMAC); says nothing yet about which account.
func (s *Server) knownDeviceCookieParts(r *http.Request) (id string, issued int64, tag string, ok bool) {
	c, err := r.Cookie(knownDeviceCookie)
	if err != nil || len(c.Value) > 512 {
		return "", 0, "", false
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 5 || parts[0] != "2" || parts[1] == "" {
		return "", 0, "", false // also every cookie of before version 2
	}
	k := s.known()
	if !hmac.Equal([]byte(k.sign(strings.Join(parts[:4], "."))), []byte(parts[4])) {
		return "", 0, "", false
	}
	at, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || time.Since(time.Unix(at, 0)) > knownDeviceMaxAge {
		return "", 0, "", false
	}
	k.mu.Lock()
	_, gone := k.revoked[parts[1]]
	k.mu.Unlock()
	if gone {
		return "", 0, "", false
	}
	return parts[1], at, parts[3], true
}

// knownBrowser: how a sign-in request is known for the account it names.
type knownBrowser struct {
	account string // folded key of that account ("" when not known)
	device  string // id of a valid known-device cookie for it
	addr    bool   // the address signed in to it before
}

func (kb knownBrowser) known() bool { return kb.device != "" || kb.addr }

// knownFor: is the request's browser known for the dashboard login at
// adminKey (a: a snapshot of it)? Pass a == nil for a name that matches no
// login, or one that is disabled or signs in by SSO only: nobody is known
// for those. A cookie or address that tried a wrong password recently is
// not known (knownDemoteFor).
func (s *Server) knownFor(r *http.Request, ip, adminKey string, a *WebAdmin) knownBrowser {
	if a == nil {
		return knownBrowser{}
	}
	acct := foldKey(adminKey)
	kb := knownBrowser{account: acct}
	k := s.known()
	if id, _, tag, ok := s.knownDeviceCookieParts(r); ok && hmac.Equal([]byte(tag), []byte(s.knownDeviceTag(acct, a))) {
		if d, _ := k.demoted.blocked("dev:" + id); !d {
			kb.device = id
		}
	}
	addr := guardAddr(ip)
	if s.loginLimit != nil && s.loginLimit.knownGood(acct, addr) {
		if d, _ := k.demoted.blocked("addr:" + acct + "|" + addr); !d {
			kb.addr = true
		}
	}
	if !kb.known() {
		kb.account = ""
	}
	return kb
}

// knownFailed: the password of a known request was wrong; the cookie and the
// address lose their known status for knownDemoteFor.
func (s *Server) knownFailed(kb knownBrowser, ip string) {
	k := s.known()
	if kb.device != "" {
		k.demoted.fail("dev:" + kb.device)
	}
	if kb.addr {
		k.demoted.fail("addr:" + kb.account + "|" + guardAddr(ip))
	}
}

// signOutKnownDevice revokes the request's cookie (its id, until it would
// have expired) and clears it in the browser.
func (s *Server) signOutKnownDevice(w http.ResponseWriter, r *http.Request) {
	if id, at, _, ok := s.knownDeviceCookieParts(r); ok {
		k := s.known()
		k.mu.Lock()
		if len(k.revoked) >= revokedDevicesMax {
			now := time.Now().Unix()
			for x, exp := range k.revoked {
				if exp <= now {
					delete(k.revoked, x)
				}
			}
			for x := range k.revoked { // still full: drop any one
				if len(k.revoked) < revokedDevicesMax {
					break
				}
				delete(k.revoked, x)
			}
		}
		k.revoked[id] = time.Unix(at, 0).Add(knownDeviceMaxAge).Unix()
		k.mu.Unlock()
		if err := s.saveKnown(); err != nil {
			log.Printf("Saving %s: %v", webKnownFileName, err)
		}
	}
	if _, err := r.Cookie(knownDeviceCookie); err == nil {
		http.SetCookie(w, &http.Cookie{
			Name:     knownDeviceCookie,
			Value:    "",
			Path:     "/api/",
			HttpOnly: true,
			MaxAge:   -1,
			Secure:   s.config.TLSCertFile != "" || s.requestIsHTTPS(r),
			SameSite: http.SameSiteStrictMode,
		})
	}
}

// addrLocked: is the address locked after too many wrong passwords? (The
// dashboard weighs it with the browser's known status itself.)
func (g *signInGuard) addrLocked(ip string) (bool, time.Duration) {
	if g == nil {
		return false, 0
	}
	return g.ips.blocked("ip:" + guardAddr(ip))
}

// accountLocked: is the account under guard?
func (g *signInGuard) accountLocked(acct string) (bool, time.Duration) {
	if g == nil {
		return false, 0
	}
	return g.acct.blocked("acct:" + acct)
}

// --- IPv6 /48 -------------------------------------------------------------------

// net48 is the "net:" key of an IPv6 address's /48, or "" for IPv4.
func net48(ip string) string {
	p := net.ParseIP(strings.TrimSpace(ip))
	if p == nil || p.To4() != nil {
		return ""
	}
	return "net:" + p.Mask(net.CIDRMask(48, 128)).String() + "/48"
}

// Refused sign-ins of a locked address or account are logged at most 5 a
// second; the next line written says how many were left out.
var lockedLoginLog struct {
	mu      sync.Mutex
	second  int64
	written int
	skipped int
}

func lockedLoginLogAllowed(now time.Time) (note string, ok bool) {
	l := &lockedLoginLog
	l.mu.Lock()
	defer l.mu.Unlock()
	if sec := now.Unix(); sec != l.second {
		l.second, l.written = sec, 0
	}
	if l.written >= 5 {
		l.skipped++
		return "", false
	}
	l.written++
	if l.skipped > 0 {
		note = " (" + strconv.Itoa(l.skipped) + " more such refusals not logged)"
		l.skipped = 0
	}
	return note, true
}
