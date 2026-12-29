// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// MeshRelay secure protocol, version 1 ("MRS1"). The wire format is specified
// in docs/SECURE_PROTOCOL.md; every client implements the same thing and is
// checked against the vectors in testdata/mrs1_vectors.json.
//
// What it gives, that the old challenge-response sign-in did not:
//   - The phone checks it is talking to THIS server (a permanent identity key,
//     carried in the enrollment QR or remembered on first connect) before it
//     proves anything about itself.
//   - Nothing useful is visible on the wire: the handshake is under a fresh
//     key agreement, and every packet after it is encrypted and authenticated
//     with a per-session key and a counter. A forged or replayed packet fails.
//   - A session is its key and number, not an ip:port: a phone that changes
//     network keeps its session, and nobody else can speak for its address.
//   - The proof of the password uses a salted, slow-to-guess verifier, so what
//     the server holds for the sign-in is not itself a login.
//
// It is the only sign-in: the old challenge-response protocol (0x0D / 0x08)
// and plaintext sessions were removed. An app that still tries it is told to
// update (server.go, sendUpdateNotice).

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/hkdf"
	"golang.org/x/crypto/pbkdf2"
)

const (
	PacketTypeSecHello      byte = 0x40 // phone -> server
	PacketTypeSecHelloReply byte = 0x41 // server -> phone
	PacketTypeSecAuth       byte = 0x42 // phone -> server
	PacketTypeSecAuthReply  byte = 0x43 // server -> phone
	PacketTypeSecData       byte = 0x44 // both ways: an encrypted packet
	PacketTypeSecRetry      byte = 0x45 // server -> phone: come back with this cookie

	secVersion      byte = 1
	scramIterations      = 100000
	secHelloSlot         = 10 * time.Second // lifetime of the server's stateless hello
	secReplayWindow      = 64
	secClosingLife       = 5 * time.Second
	// More hellos per second than this and newcomers must return a cookie
	// first, so forged-source floods cannot make the server do key agreement.
	secHelloBurst = 300

	identityKeyFile = "server_identity.key"
)

// --- identity ----------------------------------------------------------------

// loadOrCreateIdentity reads the server's permanent X25519 key, creating it on
// first run. The public half goes in enrollment QR codes; phones remember it.
func (s *Server) loadOrCreateIdentity() error {
	path := s.identityFile()
	if b, err := os.ReadFile(path); err == nil {
		raw, derr := hex.DecodeString(strings.TrimSpace(string(b)))
		if derr == nil && len(raw) == 32 {
			k, kerr := ecdh.X25519().NewPrivateKey(raw)
			if kerr == nil {
				s.setIdentity(k)
				return nil
			}
		}
		return errors.New("server identity key file is damaged: " + path)
	} else if !os.IsNotExist(err) {
		return err
	}
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(path, []byte(hex.EncodeToString(k.Bytes())+"\n")); err != nil { // 0600
		return err
	}
	s.setIdentity(k)
	log.Printf("Created the server identity key (%s). Fingerprint %s", path, s.identityFingerprint())
	return nil
}

// identityFile is where the identity key is kept (tests use a temp dir).
func (s *Server) identityFile() string {
	if s.identityPath != "" {
		return s.identityPath
	}
	return identityKeyFile
}

// identityKey is the server's identity key (nil when the secure protocol is
// off). It can be replaced at run time by a user import (migration.go).
func (s *Server) identityKey() *ecdh.PrivateKey {
	s.identityMu.RLock()
	defer s.identityMu.RUnlock()
	return s.identity
}

// setIdentity installs a new identity key. Verifiers are salted with the
// server's public key, so the remembered ones are dropped. Sessions already
// running keep their own keys and are not affected.
func (s *Server) setIdentity(k *ecdh.PrivateKey) {
	s.identityMu.Lock()
	s.identity = k
	s.identityMu.Unlock()
	s.verifierMu.Lock()
	s.verifiers = nil
	s.verifierMu.Unlock()
}

func (s *Server) identityPublic() []byte {
	k := s.identityKey()
	if k == nil {
		return nil
	}
	return k.PublicKey().Bytes()
}

// identityFingerprint is what the dashboard shows: SHA-256 of the public key.
func (s *Server) identityFingerprint() string {
	pub := s.identityPublic()
	if pub == nil {
		return ""
	}
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])
}

// --- verifier (SCRAM-style) ----------------------------------------------------
//
// The credential a phone holds is a password, a device key or a QR token.
// Both sides start from P = lowercase hex SHA-256 of it, then:
//
//	salt           = SHA-256("MRS1-salt" | server public key | username)
//	SaltedPassword = PBKDF2-HMAC-SHA256(P, salt, 100000, 32)
//	ClientKey      = HMAC(SaltedPassword, "Client Key")
//	StoredKey      = SHA-256(ClientKey)
//	ServerKey      = HMAC(SaltedPassword, "Server Key")
//
// The phone proves it holds ClientKey; the server proves it holds ServerKey.
// The server needs only StoredKey and ServerKey, and stores only those
// (credentials.go).

type scramVerifier struct {
	storedKey [32]byte
	serverKey [32]byte
}

func scramSalt(serverPub []byte, username string) []byte {
	h := sha256.New()
	h.Write([]byte("MRS1-salt"))
	h.Write(serverPub)
	h.Write([]byte(username))
	return h.Sum(nil)
}

func scramDerive(hashHex string, serverPub []byte, username string) (clientKey [32]byte, v scramVerifier) {
	salted := pbkdf2.Key([]byte(hashHex), scramSalt(serverPub, username), scramIterations, 32, sha256.New)
	copy(clientKey[:], computeHmacSha256(salted, []byte("Client Key")))
	v.storedKey = sha256.Sum256(clientKey[:])
	copy(v.serverKey[:], computeHmacSha256(salted, []byte("Server Key")))
	return
}

// tokenVerifier returns the verifier of a QR token (its hash) for a login
// name, deriving it once (deliberately slow) and remembering it. QR tokens
// live in memory only (a one-time token for 15 minutes, a guest event's for
// the event), so their verifiers are made on demand; warmTokenVerifier makes
// one as soon as the token exists, so that a sign-in does not wait for it.
// Never call it with s.mu held.
func (s *Server) tokenVerifier(hashHex, username string) scramVerifier {
	key := hashHex + "|" + username
	s.verifierMu.Lock()
	if v, ok := s.verifiers[key]; ok {
		s.verifierMu.Unlock()
		return v
	}
	s.verifierMu.Unlock()
	_, v := scramDerive(hashHex, s.identityPublic(), username)
	s.verifierMu.Lock()
	if s.verifiers == nil {
		s.verifiers = map[string]scramVerifier{}
	}
	if len(s.verifiers) > 100000 {
		s.verifiers = map[string]scramVerifier{} // bounded; rebuilt on demand
	}
	s.verifiers[key] = v
	s.verifierMu.Unlock()
	return v
}

// warmTokenVerifier derives a new QR token's verifier in the background.
func (s *Server) warmTokenVerifier(token, username string) {
	if s.identityKey() == nil {
		return
	}
	go s.tokenVerifier(hashPassword(token), username)
}

// dummyScram stands in for a credential when a name is no account, so that
// the reply to an unknown name costs what a known one does (one proof
// check; no credential needs a slow derivation at sign-in any more).
var dummyScram = func() scramVerifier {
	var v scramVerifier
	rand.Read(v.storedKey[:])
	rand.Read(v.serverKey[:])
	return v
}()

// scramCheck: does proof show knowledge of the ClientKey behind v, for this
// handshake (authMessage)?  proof = ClientKey XOR HMAC(StoredKey, authMessage).
func scramCheck(v scramVerifier, authMessage, proof []byte) bool {
	if len(proof) != 32 {
		return false
	}
	sig := computeHmacSha256(v.storedKey[:], authMessage)
	var ck [32]byte
	for i := range ck {
		ck[i] = proof[i] ^ sig[i]
	}
	got := sha256.Sum256(ck[:])
	return subtle.ConstantTimeCompare(got[:], v.storedKey[:]) == 1
}

// --- handshake keys -----------------------------------------------------------

func secHash(parts ...[]byte) [32]byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func secExpand(prk []byte, label string, th []byte) []byte {
	out := make([]byte, 32)
	r := hkdf.Expand(sha256.New, prk, append([]byte(label), th...))
	if _, err := io.ReadFull(r, out); err != nil {
		panic(err)
	}
	return out
}

func secAEAD(key []byte) cipher.AEAD {
	b, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	g, err := cipher.NewGCM(b)
	if err != nil {
		panic(err)
	}
	return g
}

// secHelloKeys is the server's side of a hello. It keeps NO state: the
// ephemeral key and nonce are derived from a server secret, the phone's hello,
// its address and a time slot, and derived again when the phone's auth
// arrives. A flood of hellos therefore stores nothing.
type secHelloKeys struct {
	slot   byte
	eS     *ecdh.PrivateKey
	sNonce [16]byte
	th1    [32]byte
	prk    []byte
	hsC2S  []byte
	hsS2C  []byte
	tagKey []byte
}

func (s *Server) secDeriveHello(eC, cNonce []byte, addr string, slot int64) (*secHelloKeys, error) {
	s.hsGate.agreements.Add(1)
	mac := hmac.New(sha256.New, serverSecretKey())
	mac.Write([]byte("MRS1-hello"))
	mac.Write(eC)
	mac.Write(cNonce)
	mac.Write([]byte(addr))
	var sb [8]byte
	binary.BigEndian.PutUint64(sb[:], uint64(slot))
	mac.Write(sb[:])
	seed := mac.Sum(nil)

	eS, err := ecdh.X25519().NewPrivateKey(seed)
	if err != nil {
		return nil, err
	}
	clientEph, err := ecdh.X25519().NewPublicKey(eC)
	if err != nil {
		return nil, err
	}
	dhEE, err := eS.ECDH(clientEph)
	if err != nil {
		return nil, err
	}
	id := s.identityKey()
	if id == nil {
		return nil, errors.New("no identity key")
	}
	dhSE, err := id.ECDH(clientEph)
	if err != nil {
		return nil, err
	}
	k := &secHelloKeys{slot: byte(slot), eS: eS}
	copy(k.sNonce[:], computeHmacSha256(serverSecretKey(), append([]byte("MRS1-snonce"), seed...)))
	k.th1 = secHash([]byte("MRS1-th1"), eC, cNonce, eS.PublicKey().Bytes(), s.identityPublic(), k.sNonce[:])
	k.prk = hkdf.Extract(sha256.New, append(dhEE, dhSE...), []byte("MRS1"))
	k.hsC2S = secExpand(k.prk, "MRS1 hs c2s", k.th1[:])
	k.hsS2C = secExpand(k.prk, "MRS1 hs s2c", k.th1[:])
	k.tagKey = secExpand(k.prk, "MRS1 hs tag", k.th1[:])
	return k, nil
}

// secSlotBase anchors the hello time slots. A slot is counted on the
// monotonic clock from the wall-clock time at start-up, so it never goes
// back within a run: a wall clock set back (an NTP step, a board without a
// real-time clock) used to bring an earlier slot back, and a recorded step 3
// of that slot could then verify again after its memory entry was gone
// (forgetHsLocked keeps it for secHsLife of monotonic time). Across a
// restart the hello keys change anyway (serverSecretKey is made at start).
var secSlotBase = time.Now()

// secSlot is the hello time slot at now.
func secSlot(now time.Time) int64 {
	return (secSlotBase.UnixNano() + now.Sub(secSlotBase).Nanoseconds()) / int64(secHelloSlot)
}

func secCookie(addr string, slot int64) []byte {
	mac := hmac.New(sha256.New, serverSecretKey())
	mac.Write([]byte("MRS1-cookie"))
	mac.Write([]byte(addr))
	var sb [8]byte
	binary.BigEndian.PutUint64(sb[:], uint64(slot))
	mac.Write(sb[:])
	return mac.Sum(nil)[:16]
}

// --- sessions -----------------------------------------------------------------

type secSession struct {
	id   uint32
	c2s  cipher.AEAD
	s2c  cipher.AEAD
	send uint32 // counter of the last packet sent (atomic)

	mu       sync.Mutex
	addr     *net.UDPAddr
	recvHigh uint32
	recvMask uint64
	closing  time.Time // set when the session was ended; kept briefly to deliver the goodbye
	hsHash   [32]byte
	reply    []byte // the auth reply, re-sent if the phone repeats its auth
	created  time.Time
	authSeq  uint64 // arrival order of the auth that made it (handleSecAuth)
	// Moves to a new address (secMoveAddr): a budget, and when a refused
	// one was last logged. Under mu.
	moves     tokenBucket
	refunds   tokenBucket // moves given back by moves back (secMoveSessionLocked)
	moveNoted time.Time
	// home: the address the session signed in from, the only one the phone
	// has PROVED it receives at (it answered the hello reply sent there).
	// Set when the session is made, never changed. While the session is
	// elsewhere ("away", session_away.go), large replies are limited and
	// for a while copies also go home.
	home       *net.UDPAddr
	away       atomic.Bool  // addr != home (read without mu on every send)
	awaySince  time.Time    // when it left home; under mu
	credit     tokenBucket  // bytes of large replies allowed to the away address; under mu
	own        tokenBucket  // bytes of everything else allowed to the away address; under mu
	limitNote  time.Time    // when a limited reply was last logged; under mu
	movesSeen  int          // moves not logged one by one (noteMove); under mu
	moveLogged time.Time    // when a move was last logged; under mu
	prev       *net.UDPAddr // the address before the last move; under mu
	acct       string       // the login account it signed in as (session_away.go)
}

type secTable struct {
	mu     sync.RWMutex
	byID   map[uint32]*secSession
	byAddr map[string]*secSession
	byHs   map[[32]byte]*secSession
	// spent: handshakes (step 3 hashes) whose session was replaced or has
	// ended, until their step 3 could no longer verify (forgetHsLocked). A
	// step 3 is never accepted twice: a replay made a second session with
	// the same keys and the counter back at 1 (an AES-GCM nonce reused).
	spent map[[32]byte]time.Time

	count      int64 // sessions in the table (atomic)
	helloCount int64 // hellos in the current second (atomic)
	helloSec   int64
}

// live reports whether any secure session exists (a cheap check for the
// packet paths, which run for every audio frame).
func (t *secTable) live() bool { return atomic.LoadInt64(&t.count) > 0 }

func (t *secTable) init() {
	if t.byID == nil {
		t.byID = map[uint32]*secSession{}
		t.byAddr = map[string]*secSession{}
		t.byHs = map[[32]byte]*secSession{}
		t.spent = map[[32]byte]time.Time{}
	}
}

func secNonce(ctr uint32) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint32(n[8:], ctr)
	return n
}

// A session's counters never come near wrapping (a wrapped counter would
// reuse an AES-GCM nonce under the same key): at secCounterLimit packets in
// either direction the session is ended (endWornSession) and the phone
// signs in again, as after any lost session. A phone needs months of
// continuous traffic to get there.
const secCounterLimit uint32 = 1 << 31

// seal wraps one packet for this session; nil once the session has used up
// its counter (the packet is not sent).
func (ss *secSession) seal(inner []byte) []byte {
	ctr := atomic.AddUint32(&ss.send, 1)
	if ctr >= secCounterLimit || ctr == 0 {
		atomic.StoreUint32(&ss.send, secCounterLimit) // never wraps
		return nil
	}
	out := make([]byte, 9, 9+len(inner)+16)
	out[0] = PacketTypeSecData
	binary.BigEndian.PutUint32(out[1:5], ss.id)
	binary.BigEndian.PutUint32(out[5:9], ctr)
	return ss.s2c.Seal(out, secNonce(ctr), inner, out[:9])
}

// open checks and decrypts one packet; nil when it is forged, replayed or old.
// newest is true when the packet's counter is above every counter seen
// before: a packet that was late, or held back and sent later, is not.
func (ss *secSession) open(pkt []byte) (inner []byte, newest bool) {
	if len(pkt) < 9+16 {
		return nil, false
	}
	ctr := binary.BigEndian.Uint32(pkt[5:9])
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if !ss.closing.IsZero() || ctr == 0 {
		return nil, false
	}
	if ctr <= ss.recvHigh {
		d := ss.recvHigh - ctr
		if d >= secReplayWindow || ss.recvMask&(1<<d) != 0 {
			return nil, false // too old, or seen before
		}
	}
	inner, err := ss.c2s.Open(nil, secNonce(ctr), pkt[9:], pkt[:9])
	if err != nil {
		return nil, false
	}
	newest = ctr > ss.recvHigh
	if newest {
		shift := ctr - ss.recvHigh
		if shift >= secReplayWindow {
			ss.recvMask = 0
		} else {
			ss.recvMask <<= shift
		}
		ss.recvMask |= 1
		ss.recvHigh = ctr
	} else {
		ss.recvMask |= 1 << (ss.recvHigh - ctr)
	}
	return inner, newest
}

// secSessionForAddr: the live or closing session bound to addr, if any.
func (s *Server) secSessionForAddr(addr string) *secSession {
	s.sec.mu.RLock()
	ss := s.sec.byAddr[addr]
	s.sec.mu.RUnlock()
	return ss
}

// addrIsSecure: packets to and from this address must use the secure layer.
func (s *Server) addrIsSecure(addr string) bool { return s.secSessionForAddr(addr) != nil }

// secCloseAddr ends the session at addr. It stays in the table for a few
// seconds so the goodbye (a revoke) still goes out encrypted.
func (s *Server) secCloseAddr(addr string) {
	if ss := s.secSessionForAddr(addr); ss != nil {
		ss.mu.Lock()
		if ss.closing.IsZero() {
			ss.closing = time.Now()
		}
		ss.mu.Unlock()
	}
}

// secReap drops sessions that were ended, and sessions whose address is no
// longer signed in. Called from the cleanup tick.
func (s *Server) secReap(now time.Time) {
	s.mu.RLock()
	signedIn := make(map[string]bool, len(s.authenticatedAddrs))
	for a := range s.authenticatedAddrs {
		signedIn[a] = true
	}
	s.mu.RUnlock()
	var ips []net.IP
	s.sec.mu.Lock()
	for id, ss := range s.sec.byID {
		ss.mu.Lock()
		addr := ss.addr.String()
		if ss.closing.IsZero() && signedIn[addr] {
			ips = append(ips, ss.addr.IP)
		}
		gone := (!ss.closing.IsZero() && now.Sub(ss.closing) > secClosingLife) ||
			(ss.closing.IsZero() && !signedIn[addr] && now.Sub(ss.created) > time.Minute)
		ss.mu.Unlock()
		if gone {
			delete(s.sec.byID, id)
			s.sec.forgetHsLocked(ss, now)
			if s.sec.byAddr[addr] == ss {
				delete(s.sec.byAddr, addr)
			}
		}
	}
	for h, until := range s.sec.spent {
		if now.After(until) {
			delete(s.sec.spent, h)
		}
	}
	atomic.StoreInt64(&s.sec.count, int64(len(s.sec.byID)))
	s.sec.mu.Unlock()
	s.awayAccts.prune(now)
	// Addresses with phones signed in come first for new sign-ins
	// (handshake_gate.go).
	s.hsGate.live(ips)
}

// secHsLife: how long after a session was made its step 3 could still
// verify: the hello's time slot and the next one (handleSecAuth), plus a
// margin for clock steps between the two reads.
const secHsLife = 2*secHelloSlot + 2*time.Second

// forgetHsLocked takes a session's handshake out of the table and, while its
// step 3 could still verify, remembers it as spent. Caller holds t.mu.
func (t *secTable) forgetHsLocked(ss *secSession, now time.Time) {
	if t.byHs[ss.hsHash] == ss {
		delete(t.byHs, ss.hsHash)
	}
	if until := ss.created.Add(secHsLife); now.Before(until) {
		if t.spent == nil {
			t.spent = map[[32]byte]time.Time{}
		}
		t.spent[ss.hsHash] = until
	}
}

// hsSeenLocked: the step 3 with this hash made a session already. The live
// session is returned when there is one (its reply is sent again), nil when
// it was replaced or has ended. Caller holds t.mu (read or write).
func (t *secTable) hsSeenLocked(th3 [32]byte) (prev *secSession, seen bool) {
	if prev = t.byHs[th3]; prev != nil {
		return prev, true
	}
	_, seen = t.spent[th3]
	return nil, seen
}

// --- packet entry points --------------------------------------------------------

// handleSecurePacket takes every 0x40-0x45 packet. Its arrival order is
// now (packets from the read loop come through handleHandshakeAt instead,
// stamped when they were read).
func (s *Server) handleSecurePacket(data []byte, addr *net.UDPAddr) {
	s.handleSecurePacketAt(data, addr, s.rxSeq.Add(1))
}

// handleHandshakeAt is handlePacket for a handshake packet read as number
// seq (ordered_dispatch.go).
func (s *Server) handleHandshakeAt(data []byte, addr *net.UDPAddr, seq uint64) {
	if len(data) == 0 || addr == nil || isConsoleAddr(addr) || isWebGuestAddr(addr) {
		return
	}
	defer s.recoverPacket(data[0], addr)
	if data[0] >= PacketTypeSecHello && data[0] <= PacketTypeSecRetry {
		s.handleSecurePacketAt(data, addr, seq)
	}
}

func (s *Server) handleSecurePacketAt(data []byte, addr *net.UDPAddr, seq uint64) {
	if s.identityKey() == nil {
		return
	}
	switch data[0] {
	case PacketTypeSecHello:
		s.handleSecHello(data, addr)
	case PacketTypeSecAuth:
		s.handleSecAuth(data, addr, seq)
	case PacketTypeSecData:
		s.handleSecData(data, addr)
	}
}

// hello: 0x40 | ver | eC[32] | cNonce[16] | [cookie[16]]
func (s *Server) handleSecHello(data []byte, addr *net.UDPAddr) {
	if len(data) < 2+32+16 || data[1] != secVersion {
		return
	}
	// An address locked out for wrong passwords is still answered: phones
	// behind it that sign in with a device key or a QR (credentials nobody
	// can guess) are let in (handleSecAuth). Its hellos take from the same
	// budgets as anyone's.
	now := time.Now()
	slot := secSlot(now)
	// Under a flood, key agreement only for addresses that proved they can
	// receive (returned the cookie).
	sec := now.Unix()
	if atomic.SwapInt64(&s.sec.helloSec, sec) != sec {
		atomic.StoreInt64(&s.sec.helloCount, 0)
	}
	retry := func(why int) {
		s.hsGate.cookie(why)
		// 18 bytes: smaller than any hello, so not an amplifier.
		out := append([]byte{PacketTypeSecRetry, secVersion}, secCookie(addr.String(), slot)...)
		s.sendRaw(out, addr)
	}
	cookieOK := helloCookieOK(data, addr, slot)
	if atomic.AddInt64(&s.sec.helloCount, 1) > secHelloBurst && !cookieOK {
		retry(hsCookieRate)
		return
	}
	// The 115-byte reply is larger than an unpadded hello (50 bytes). Such
	// hellos are answered within a per-address and server-wide budget; past
	// it, the sender is asked to come back with the cookie, which proves it
	// receives at this address (amplification.go). A returned cookie or a
	// hello padded to the reply's size is always answered.
	if !cookieOK && !s.unauthReplyAllowed(len(data), secHelloReplyLen, addr) {
		retry(hsCookieReply)
		return
	}
	// The key agreement's CPU budget (handshake_gate.go). A hello with a
	// valid cookie is served from a pool that cookie-less (possibly forged)
	// hellos cannot use up.
	if !s.hsGate.allowHello(addr, cookieOK) {
		if cookieOK {
			retry(hsCookieProven)
		} else {
			retry(hsCookieBudget)
		}
		return
	}
	k, err := s.secDeriveHello(data[2:34], data[34:50], addr.String(), slot)
	if err != nil {
		return
	}
	s.hsGate.markHello(addr, slot, cookieOK)
	// reply: 0x41 | ver | slot | eS[32] | S[32] | sNonce[16] | tag[32]
	out := make([]byte, 0, 3+32+32+16+32)
	out = append(out, PacketTypeSecHelloReply, secVersion, k.slot)
	out = append(out, k.eS.PublicKey().Bytes()...)
	out = append(out, s.identityPublic()...)
	out = append(out, k.sNonce[:]...)
	out = append(out, computeHmacSha256(k.tagKey, k.th1[:])...)
	s.sendRaw(out, addr)
}

// auth: 0x42 | ver | slot | eC[32] | cNonce[16] | nonce[12] | ciphertext
// plaintext: str username | str agency | flags | proof[32] | str client
//
// seq is the packet's arrival order: the session it makes replaces the one
// at this address only if that one came from an EARLIER auth. A phone that
// gave up waiting (the handshake queue was long) signs in again; its first
// auth, still queued, used to be finished after the second and replace the
// session the phone was using: the phone then heard nothing for ~35 s until
// its watchdog reconnected it (0.5-1.4% of phones in big reconnect storms).
func (s *Server) handleSecAuth(data []byte, addr *net.UDPAddr, seq uint64) {
	const head = 3 + 32 + 16 + 12
	if len(data) < head+16 || data[1] != secVersion {
		return
	}
	now := time.Now()
	cur := secSlot(now)
	var slot int64 = -1
	for _, c := range []int64{cur, cur - 1} {
		if byte(c) == data[2] {
			slot = c
		}
	}
	if slot < 0 {
		return // hello too old: the phone starts again
	}
	// Before any key agreement: an address locked out of the encrypted
	// sign-in, and the CPU budget (handshake_gate.go). From a locked address
	// only an auth that follows a hello reply sent there is opened (junk
	// costs nothing).
	if locked, _, _ := s.pttAuthLimit.blocked(addr.IP.String()); locked && !s.hsGate.marked(addr, slot) {
		s.hsGate.drop(hsDropLocked)
		return
	}
	if !s.hsGate.allowAuth(addr, slot) {
		return
	}
	eC, cNonce, nonce, ct := data[3:35], data[35:51], data[51:63], data[63:]
	k, err := s.secDeriveHello(eC, cNonce, addr.String(), slot)
	if err != nil {
		return
	}
	plain, err := secAEAD(k.hsC2S).Open(nil, nonce, ct, k.th1[:])
	if err != nil {
		return // not made for this hello: silently dropped
	}
	ctHash := sha256.Sum256(ct)
	th3 := secHash([]byte("MRS1-th3"), k.th1[:], nonce, ctHash[:])

	// The phone repeated its auth (our reply was lost): same answer again.
	// The auth of a session that was replaced or has ended is not answered
	// (a replay of it would make a session with the same keys).
	s.sec.mu.RLock()
	prev, seen := s.sec.hsSeenLocked(th3)
	s.sec.mu.RUnlock()
	if prev != nil {
		s.sendRaw(prev.reply, addr)
		return
	}
	if seen {
		return
	}

	reply := func(status byte, sid uint32, serverSig []byte, msg string) []byte {
		body := make([]byte, 0, 1+4+32+2+len(msg))
		body = append(body, status)
		body = binary.BigEndian.AppendUint32(body, sid)
		if serverSig == nil {
			serverSig = make([]byte, 32)
		}
		body = append(body, serverSig...)
		body = binary.BigEndian.AppendUint16(body, uint16(len(msg)))
		body = append(body, msg...)
		n := make([]byte, 12)
		rand.Read(n)
		out := append([]byte{PacketTypeSecAuthReply, secVersion}, n...)
		return secAEAD(k.hsS2C).Seal(out, n, body, th3[:])
	}
	fail := func(msg string) { s.sendRaw(reply(0, 0, nil, msg), addr) }

	r := bytes.NewReader(plain)
	username, e1 := secReadStr(r)
	agency, e2 := secReadStr(r)
	flags, e3 := r.ReadByte()
	proof := make([]byte, 32)
	_, e4 := io.ReadFull(r, proof)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || username == "" {
		return
	}
	_ = flags
	clientName, _ := secReadStr(r) // what the phone runs (clientKind); may be absent
	clientName = printable(clientName, 64)
	authMessage := secHash([]byte("MRS1-auth"), k.th1[:], []byte(username))

	// Who could this be, and what could they hold? (Read under the lock;
	// the slow verifier work happens outside it.) A name the account had
	// before a rename resolves to it for the device keys enrolled under that
	// name only (identity.go).
	type candCred struct {
		user     *UserAccount
		stored   *Verifier // a stored verifier (password, device key, setup invite)
		tokHash  string    // or a QR token's hash, verified from the cache
		token    string
		deviceID string
		invite   bool // stored is the account's pending setup invite's (setup_invites.go)
	}
	var creds []candCred
	var accts []string
	var invites []setupInviteTry // pending invites a wrong credential counts against
	tag := s.identityTag()
	s.mu.RLock()
	candidates := s.signInCandidatesLocked(agency, username)
	for _, c := range candidates {
		u := c.user
		accts = append(accts, strings.ToLower(userKey(u.AgencyID, u.Username)))
		if c.through == nil && u.Password.usableFor(username, tag) {
			creds = append(creds, candCred{user: u, stored: u.Password})
		}
		for _, d := range u.Devices {
			if c.through == nil || c.through[d.ID] {
				if v := d.verifierFor(username, tag); v != nil {
					creds = append(creds, candCred{user: u, stored: v, deviceID: d.ID})
				}
			}
		}
		if c.through != nil {
			continue // never a QR token through a former login
		}
		for t, et := range s.enrollmentTokens {
			if et.Username == u.Username && et.AgencyID == u.AgencyID && enrollTokenUsable(et, addr, now) {
				if et.invite != nil {
					// A setup invite in its retry grace: its own verifiers.
					for _, v := range et.invite.Verifiers {
						if v.usableFor(username, tag) {
							creds = append(creds, candCred{user: u, stored: v, token: t})
						}
					}
					continue
				}
				creds = append(creds, candCred{user: u, tokHash: hashPassword(et.Token), token: t})
			}
		}
		if inv := u.SetupInvite; inv.pendingAt(now) {
			invites = append(invites, setupInviteTry{user: u, invite: inv})
			for _, v := range inv.Verifiers {
				if v.usableFor(username, tag) {
					creds = append(creds, candCred{user: u, stored: v, invite: true})
				}
			}
		}
	}
	s.mu.RUnlock()
	if len(accts) == 0 {
		accts = []string{"?:" + strings.ToLower(strings.TrimSpace(username))}
	}
	ip := addr.IP.String()
	keysOnly := false
	if locked, _, _ := s.pttAuthLimit.blocked(ip, accts...); locked {
		// Locked for wrong passwords: the address (ten from it), or the
		// account (under guard, and this address has not signed in to it
		// before). Before, one device typing a wrong password ten times shut
		// every phone behind its address out for five minutes, and a guarded
		// account shut out its own phones on a new network. A device key or
		// a QR token cannot be guessed, so a phone signing in with one is
		// still let in; passwords are not checked at all (right and wrong get
		// the same answer, so the lock still stops guessing), and nothing is
		// counted against the account. A setup invite's code is let in too:
		// every wrong try counts against the invite, which ends after
		// setupInviteMaxWrongTries (setup_invites.go).
		var keys []candCred
		for _, c := range creds {
			if c.deviceID != "" || c.token != "" || c.invite {
				keys = append(keys, c)
			}
		}
		creds = keys
		if len(creds) == 0 {
			scramCheck(dummyScram, authMessage[:], proof) // the same cost either way
			s.preauthLog.lockedRefusal()
			fail("Too many attempts — try again in a few minutes")
			return
		}
		keysOnly = true
	}

	if len(creds) == 0 {
		// An unknown name costs what a known one does: one proof check.
		scramCheck(dummyScram, authMessage[:], proof)
	}
	var match *candCred
	var matchV scramVerifier
	for i := range creds {
		var v scramVerifier
		if creds[i].stored != nil {
			var ok bool
			if v, ok = creds[i].stored.scram(); !ok {
				continue
			}
		} else {
			v = s.tokenVerifier(creds[i].tokHash, username)
		}
		if scramCheck(v, authMessage[:], proof) {
			match, matchV = &creds[i], v
			break
		}
	}
	if match == nil && keysOnly {
		// A wrong device key or QR token while passwords are locked out.
		// They cannot be guessed, but each costs a check: counted against
		// the address (it stays locked), never against the account, so a
		// stranger's address cannot put someone else's account under guard.
		s.preauthLog.lockedRefusal()
		if s.pttAuthLimit.failedAddress(ip) {
			s.preauthLog.printf(preauthAuthFail, addr.IP, "Auth lockout: too many failed device-key or QR sign-ins (user %q from %s)", username, addr)
		}
		s.setupInviteWrongTries(invites, username, addr)
		fail("Too many attempts — try again in a few minutes")
		return
	}
	if match == nil {
		if len(candidates) == 0 {
			s.preauthLog.printf(preauthAuthFail, addr.IP, "Auth failed: unknown user %q from %s (secure)", username, addr)
		} else {
			s.preauthLog.printf(preauthAuthFail, addr.IP, "Auth failed: wrong password for user %q from %s (secure)", username, addr)
		}
		if s.pttAuthLimit.failed(ip, accts...) {
			s.preauthLog.printf(preauthAuthFail, addr.IP, "Auth lockout: too many wrong passwords (user %q from %s)", username, addr)
		}
		s.setupInviteWrongTries(invites, username, addr)
		fail("Invalid username or password")
		return
	}

	if s.testSecAfterVerify != nil {
		s.testSecAfterVerify() // test-only: an admin acts while the lock is released
	}
	// A one-time QR (or setup invite) gets a new device key: made before
	// the lock is taken.
	var newKey *preparedDeviceKey
	if match.token != "" || match.invite {
		if newKey, err = s.newPreparedDeviceKey(username); err != nil {
			fail("Server error — try again")
			return
		}
	}
	s.mu.Lock()
	// The same step 3 may have been finished meanwhile by another worker (a
	// duplicated packet): sessions are installed under s.mu, so this check
	// and the install below cannot interleave with another.
	s.sec.mu.RLock()
	prev, seen = s.sec.hsSeenLocked(th3)
	s.sec.mu.RUnlock()
	if seen {
		s.mu.Unlock()
		if prev != nil {
			s.sendRaw(prev.reply, addr)
		}
		return
	}
	// The account may have changed while the lock was released (deleted,
	// renamed, disabled, its password reset or its phone signed out): the
	// name must still lead to it, with this credential.
	user := match.user
	stillGood, former := s.credStillValidLocked(agency, username, user, match.stored, match.token, match.deviceID)
	if stillGood && match.token != "" {
		et := s.enrollmentTokens[match.token]
		stillGood = et != nil && enrollTokenUsable(et, addr, now)
	}
	if !stillGood {
		s.mu.Unlock()
		fail("Invalid username or password")
		return
	}
	if msg := s.tooOldMessageLocked(clientName); msg != "" {
		// The right credential from an app older than the server requires
		// (client_version.go): told to update. Not a failed sign-in (no
		// lockout, a QR is not used up), and nothing is changed.
		s.mu.Unlock()
		if s.oldClientNote.noteEvery("old#"+strings.ToLower(username)+"#"+addr.IP.String(), now, 10*time.Minute) {
			log.Printf("Sign-in refused: %q from %s runs %q, older than this server requires (min_client_versions)", username, addr, clientName)
		}
		fail(msg)
		return
	}
	if s.staleAuthLocked(addr, seq) {
		// The phone has signed in again since sending this; it no longer
		// waits for the answer. Nothing is changed and nothing is sent.
		s.mu.Unlock()
		s.hsGate.drop(hsDropStale)
		return
	}
	if s.userDisabledLocked(user) {
		// The right credential for a disabled account (or a guest whose
		// inviter is disabled). The caller is told what a wrong password is
		// told (nothing about the account), but it is not counted as a wrong
		// password: the phone of a disabled user retrying must not lock out
		// the other phones behind its address.
		s.logDisabledSignInLocked(user, username, addr, true)
		s.mu.Unlock()
		fail("Invalid username or password")
		return
	}
	usedToken := match.token
	if match.invite {
		// The invite is spent by this sign-in: from here on it is a one-time
		// record like a used QR token (setup_invites.go).
		if usedToken = s.useSetupInviteLocked(user); usedToken == "" {
			s.mu.Unlock()
			fail("Server error — try again")
			return
		}
	}
	msg, err := s.completeSignInLocked(user, usedToken, match.deviceID, addr, newKey)
	if err == nil {
		msg += s.afterDeviceSignInLocked(user, agency, match.deviceID, former)
		// The callsign the server offers a directory-managed account's
		// phones, on every sign-in path (phone_callsign.go).
		field := s.phoneCallsignFieldLocked(user, msg)
		msg += field
		if sess, ok := s.authSessions[addr.String()]; ok {
			sess.client = clientName
			sess.offered = strings.TrimPrefix(field, "|callsign=")
			s.authSessions[addr.String()] = sess
		}
	}
	// Read under the lock: the dashboard can rename or move the account at
	// any moment (a data race before).
	goodKey := strings.ToLower(userKey(user.AgencyID, user.Username))
	if err != nil {
		s.mu.Unlock()
		fail("Server error — try again")
		return
	}

	// The session: keys from the same agreement, bound to this exact
	// exchange. Installed under s.mu, so the staleness check above and the
	// install are one step for every sign-in at this address.
	ss := &secSession{
		c2s:     secAEAD(secExpand(k.prk, "MRS1 data c2s", th3[:])),
		s2c:     secAEAD(secExpand(k.prk, "MRS1 data s2c", th3[:])),
		addr:    addr,
		home:    addr,
		hsHash:  th3,
		created: now,
		authSeq: seq,
		acct:    goodKey,
		// The away allowance starts empty and fills at its rate from the
		// sign-in (session_away.go): signing sessions out and in again
		// brings no fresh burst.
		own: tokenBucket{last: monoNanos(s.awayNow())},
	}
	s.sec.mu.Lock()
	s.sec.init()
	for {
		var b [4]byte
		rand.Read(b[:])
		ss.id = binary.BigEndian.Uint32(b[:])
		if _, taken := s.sec.byID[ss.id]; ss.id != 0 && !taken {
			break
		}
	}
	ss.reply = reply(1, ss.id, computeHmacSha256(matchV.serverKey[:], authMessage[:]), msg)
	if old := s.sec.byAddr[addr.String()]; old != nil {
		delete(s.sec.byID, old.id)
		s.sec.forgetHsLocked(old, now)
	}
	s.sec.byID[ss.id] = ss
	s.sec.byAddr[addr.String()] = ss
	s.sec.byHs[th3] = ss
	atomic.StoreInt64(&s.sec.count, int64(len(s.sec.byID)))
	s.sec.mu.Unlock()
	s.mu.Unlock()
	s.pttAuthLimit.succeeded(ip, goodKey)
	s.hsGate.signedInAs(addr, goodKey)
	s.sendRaw(ss.reply, addr)
}

// staleAuthLocked: the session signed in at addr came from an auth that
// arrived after the one numbered seq. Caller holds s.mu.
func (s *Server) staleAuthLocked(addr *net.UDPAddr, seq uint64) bool {
	s.sec.mu.RLock()
	defer s.sec.mu.RUnlock()
	old := s.sec.byAddr[addr.String()]
	return old != nil && old.authSeq > seq
}

// data: 0x44 | session[4] | counter[4] | ciphertext
func (s *Server) handleSecData(data []byte, addr *net.UDPAddr) {
	if len(data) < 9+16 {
		return
	}
	s.sec.mu.RLock()
	ss := s.sec.byID[binary.BigEndian.Uint32(data[1:5])]
	s.sec.mu.RUnlock()
	if ss == nil {
		return
	}
	inner, newest := ss.open(data)
	if inner == nil || len(inner) == 0 {
		return
	}
	if binary.BigEndian.Uint32(data[5:9]) >= secCounterLimit {
		s.endWornSession(ss)
		return
	}
	// A genuine packet from a new address: the phone changed network. Its
	// sign-in and its client records follow it, but only when the packet is
	// the newest the session has sent (a packet held back on the path and
	// sent later from elsewhere is not), within a budget of moves, and never
	// onto an address where someone else is signed in (secMoveAddr).
	ss.mu.Lock()
	old := ss.addr
	moved := old.String() != addr.String()
	if !moved && ss.away.Load() {
		ss.earnCreditLocked(len(data), time.Now())
	}
	ss.mu.Unlock()
	if moved {
		if !newest {
			return
		}
		if !s.secMoveAddr(ss, old, addr, len(data), time.Now()) {
			// Not moved, but authentic and the newest the phone has sent:
			// it is handled, and answered where the session is. Dropping
			// it used to let someone replaying the phone's packets from
			// other addresses use up the moves and then silence the phone.
			ss.mu.Lock()
			addr = ss.addr
			ss.mu.Unlock()
		}
	}
	if inner[0] >= PacketTypeSecHello && inner[0] <= PacketTypeSecRetry {
		return // no nesting
	}
	s.handlePlainPacket(inner, addr)
}

// endWornSession ends a session whose counter reached secCounterLimit. It
// ends quietly (no sign-out message, which the apps treat as "signed out on
// purpose"): the phone hears nothing more, its watchdog reconnects and it
// signs in again with a fresh session.
func (s *Server) endWornSession(ss *secSession) {
	ss.mu.Lock()
	addr := ss.addr.String()
	ss.mu.Unlock()
	s.mu.Lock()
	if s.secSessionForAddr(addr) == ss {
		s.forgetAddrAuthLocked(addr)
	}
	s.mu.Unlock()
	ss.mu.Lock()
	if ss.closing.IsZero() {
		ss.closing = time.Now()
	}
	ss.mu.Unlock()
	log.Printf("Secure session %08x at %s ended: its packet counter is used up; the phone signs in again", ss.id, addr)
}

// Session moves. A phone that changes network moves its session a few times
// at most (Wi-Fi to mobile and back); more than that is someone replaying
// the phone's packets from other addresses.
const (
	secMoveBurst       = 6
	secMoveEvery       = 10 * time.Second // one more move allowed per this interval
	secMoveRefund      = time.Second      // moves back give one back at most this often ...
	secMoveRefundBurst = 30               // ... after this many
)

// secMoveAddr carries a session's sign-in from one address to another, and
// reports whether it did. It moves only what belongs to this session: the
// address's sign-in and the client records of the session's own login
// account at the old address. A record of another account that happened to
// share the old address stays where it is. It refuses (the packet is then
// handled at the session's current address) when the new address is signed
// in by someone else, or when the session has used up its moves. A move
// back to the address the session signed in from, or to the one it was at
// just before, is always free: it gives back the move spent on leaving it,
// so packets replayed from elsewhere between the phone's own cannot use up
// the phone's moves.
//
// What it cannot tell: whether the phone really receives at the new address
// (a challenge sent there and echoed back would prove it). That needs a
// client change; until then the new address is treated as unproven
// (session_away.go). See docs/SECURE_PROTOCOL.md, "Session moves".
// size is the length of the packet that moves it.
func (s *Server) secMoveAddr(ss *secSession, from, to *net.UDPAddr, size int, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	moved, acct := s.secMoveSessionLocked(ss, from, to, size, now)
	if moved && acct != "" {
		// The client records follow, once the secure-table locks are
		// released (setClientAddrLocked takes channel locks). Only the
		// agency signed in there is walked (its records are the only ones
		// a session's callsigns can be), not every client on the server.
		f := from.String()
		s.eachClientAtLocked(to.String(), func(c *Client) {
			if c.Addr != nil && c.Addr.String() == f && c.Account == acct {
				s.setClientAddrLocked(c, to)
			}
		})
	}
	return moved
}

// secMoveSessionLocked is secMoveAddr's part under the secure-table locks:
// the session and the address's sign-in. It returns whether the session
// moved, and the login account whose records follow it ("" for none).
// Caller holds s.mu (write).
func (s *Server) secMoveSessionLocked(ss *secSession, from, to *net.UDPAddr, size int, now time.Time) (bool, string) {
	f, t := from.String(), to.String()
	s.sec.mu.Lock()
	defer s.sec.mu.Unlock()
	ss.mu.Lock()
	defer ss.mu.Unlock()
	if ss.addr.String() != f {
		return ss.addr.String() == t, "" // another packet moved it meanwhile
	}
	if other := s.sec.byAddr[t]; other != nil && other != ss {
		other.mu.Lock()
		live := other.closing.IsZero()
		other.mu.Unlock()
		if live {
			s.noteMoveRefused(ss, f, t, "another secure session is signed in there", now)
			return false, ""
		}
	}
	if _, signedIn := s.authenticatedAddrs[t]; signedIn {
		s.noteMoveRefused(ss, f, t, "another sign-in is at that address", now)
		return false, ""
	}
	ns := monoNanos(now)
	moveRate := float64(time.Second) / float64(secMoveEvery)
	goingHome := t == ss.home.String()
	back := ss.prev != nil && t == ss.prev.String()
	if goingHome || back {
		// Back where it was: always allowed, and the move away is given
		// back (secMoveRefundBurst at once, then one per secMoveRefund):
		// a phone that flaps between two networks never runs out, nor does
		// one whose packets are replayed from elsewhere for a while, while
		// whoever controls the session's packets can no longer move it
		// thousands of times a second by returning between moves.
		ss.moves.level(ns, moveRate, secMoveBurst)
		if ss.refunds.take(ns, float64(time.Second)/float64(secMoveRefund), secMoveRefundBurst) {
			if ss.moves.tokens++; ss.moves.tokens > secMoveBurst {
				ss.moves.tokens = secMoveBurst
			}
		}
	} else if !ss.moves.take(ns, moveRate, secMoveBurst) {
		s.noteMoveRefused(ss, f, t, "too many moves", now)
		return false, ""
	}
	if goingHome {
		ss.away.Store(false)
		ss.awaySince = time.Time{}
	} else {
		if !ss.away.Load() {
			ss.awaySince = now
		}
		ss.away.Store(true)
		ss.startCreditLocked(size, now)
	}
	ss.prev = from
	if back && !goingHome {
		// The way back is used up: the address it came from is not free
		// to return to again (else two addresses of one's own would make
		// every move free).
		ss.prev = nil
	}
	ss.addr = to
	if s.sec.byAddr[f] == ss {
		delete(s.sec.byAddr, f)
	}
	s.sec.byAddr[t] = ss

	acct := s.authAccounts[f]
	if ag, ok := s.authenticatedAddrs[f]; ok {
		s.authenticatedAddrs[t] = ag
		delete(s.authenticatedAddrs, f)
		s.authMirror.Delete(f)
		s.authMirror.Store(t, struct{}{})
	}
	if acct != "" {
		s.authAccounts[t] = acct
		delete(s.authAccounts, f)
	}
	if a, ok := s.authSessions[f]; ok {
		s.authSessions[t] = a
		delete(s.authSessions, f)
	}
	s.noteMove(ss, f, t, now)
	return true, acct
}

// noteMove logs a move, at most one line per 10 seconds per session with
// the number of moves in between: moves back home are free, so someone
// replaying a phone's packets could otherwise write two lines per packet.
// Caller holds ss.mu.
func (s *Server) noteMove(ss *secSession, from, to string, now time.Time) {
	if !ss.moveLogged.IsZero() && now.Sub(ss.moveLogged) < 10*time.Second {
		ss.movesSeen++
		return
	}
	ss.moveLogged = now
	more := ""
	if ss.movesSeen > 0 {
		more = " (" + itoa(ss.movesSeen) + " more moves since the last such line: someone may be replaying its packets)"
		ss.movesSeen = 0
	}
	log.Printf("Secure session %08x moved %s -> %s%s", ss.id, from, to, more)
}

// noteMoveRefused logs a refused move at most once a minute per session.
// Caller holds ss.mu.
func (s *Server) noteMoveRefused(ss *secSession, from, to, why string, now time.Time) {
	if now.Sub(ss.moveNoted) < time.Minute {
		return
	}
	ss.moveNoted = now
	log.Printf("Secure session %08x not moved %s -> %s: %s", ss.id, from, to, why)
}

func secReadStr(r *bytes.Reader) (string, error) {
	var n uint16
	if err := binary.Read(r, binary.BigEndian, &n); err != nil {
		return "", err
	}
	if int(n) > r.Len() || n > 512 {
		return "", errors.New("bad length")
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", err
	}
	return string(b), nil
}
