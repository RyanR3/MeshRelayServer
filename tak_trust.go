// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// How the server decides that it is talking to the real TAK server (agency
// links and the master link; streaming port and API port alike).
//
// Before: any certificate that chained to the TAK CA was accepted, with any
// key usage — including an ordinary ATAK user's client certificate, which
// every TAK user has — and, when enrollment returned no CA, any certificate
// at all. Anyone between the two servers with a TAK client certificate could
// pose as the TAK server.
//
// Now, at every connection:
//
//  1. The certificate must chain to the CA stored at enrollment (when one
//     is stored). A chain to another CA is refused, as before.
//  2. A certificate that declares extended key usages without server
//     authentication (an ATAK user's client certificate) is never the TAK
//     server: refused, with or without a CA, also at a link's first
//     connection. Only a link that already had exactly that key pinned (from
//     before this check) keeps it, with a warning.
//  3. If it chains AND is a server certificate, it is accepted on the CA.
//     This is what a normal TAK server presents; a renewed server
//     certificate is accepted the same way. Its key is recorded. Accepted,
//     with a warning in the log and the activity feed (once per key), are a
//     certificate with no extended key usage at all, and one whose names
//     (subject alternative names) do not include the configured address
//     (TAK servers are often reached by an address their certificate does
//     not name; a certificate with no names, or only names of the other
//     kind, is not compared).
//     With "tak_strict_server_cert": true in config.json, only a
//     certificate with server-auth usage that names the configured address
//     is accepted on the CA; the others go to step 4.
//  4. Otherwise (no CA stored, or the certificate is not accepted on the CA)
//     the server's public key is pinned:
//       - no key recorded yet: this one is pinned (trust on first use) and the log
//         says so, with the fingerprint, which the dashboard shows too. For a
//         link set up before this version this happens at the first connect
//         after the upgrade;
//       - the pinned key: accepted;
//       - another key: refused. The link stays down, the log and the
//         activity feed say why, and the dashboard shows the new fingerprint
//         with a button to trust it. Nothing is sent to the new certificate
//         until an admin does.
//     Enrolling again (a new server, or new credentials) clears the pin.
//     With tak_strict_server_cert, a link with no pinned key is not pinned
//     on first use either: a certificate that does not pass the full check
//     of step 3 waits for an admin to trust it, as a changed key does.
//  5. Every acceptance that creates or moves the pinned key (a first
//     connection, a renewed or replaced server certificate accepted on the
//     CA, trust on first use) and a client-certificate pin kept from before
//     these checks are shown to super admins as a dashboard notice and in
//     the activity feed, with the certificate's subject and key fingerprint
//     (TakPinEvent). The notice offers "this is expected" (dismiss) and
//     "this was not me", which clears the pinned key and turns the link off
//     until an admin checks it.
//
// Dials of the streaming and API ports (not only enrollment) refuse loopback
// and link-local addresses at connect time, unless a server admin or the
// managing platform set the link up. Links saved before this version whose
// address is on this machine keep working (allow_local is set for them at
// start-up, and the log says so).

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// takPeer is what the last TLS handshake with a TAK server showed.
type takPeer struct {
	mode    string // "ca" (CA-signed server certificate), "pinned", "tofu"
	spki    string // SHA-256 of the certificate's public key, hex
	note    string // accepted, but worth a warning (tak_strict_server_cert would refuse it)
	subject string // the certificate's subject, for the notice
	legacy  bool   // a client certificate accepted only because it was pinned before
}

// TakPinEvent is an acceptance that created or moved a link's pinned key,
// or kept an old client-certificate pin (step 5 above), until a super admin
// has looked at it.
type TakPinEvent struct {
	Kind     string `json:"kind"` // "first", "moved", "legacy_client"
	Subject  string `json:"subject"`
	SPKI     string `json:"spki"`
	Previous string `json:"previous,omitempty"`
	At       string `json:"at"`
	Seen     bool   `json:"seen,omitempty"` // dismissed as expected
}

// errTakPinChanged: the TAK server presented a key other than the pinned one
// (or, in strict mode, a first key that does not pass the full check).
type errTakPinChanged struct {
	spki  string
	first bool
}

func (e *errTakPinChanged) Error() string {
	if e.first {
		return "the TAK server's certificate does not pass the full check of tak_strict_server_cert (a CA-signed server certificate naming the configured address): not trusted on first use; an admin can trust it on the dashboard (fingerprint " + fingerprintShort(e.spki) + ")"
	}
	return "the TAK server's certificate changed and is not signed by its CA as a server certificate: refused until an admin trusts the new one on the dashboard (fingerprint " + fingerprintShort(e.spki) + ")"
}

func spkiFingerprint(c *x509.Certificate) string {
	sum := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

func fingerprintShort(fp string) string {
	if len(fp) > 16 {
		return fp[:16] + "..."
	}
	return fp
}

// takStrictServerCert is the tak_strict_server_cert setting (set at start).
var takStrictServerCert atomic.Bool

// errTakNotServer: the certificate says it may not be used by a server (it
// declares key usages and server authentication is not among them): an
// ATAK user's client certificate, for one. Never pinned, never offered to
// an admin for trust.
type errTakNotServer struct{ spki string }

func (e *errTakNotServer) Error() string {
	return "the TAK server presented a certificate that is not a server certificate (its extended key usage excludes server authentication, as a TAK user's client certificate does): refused (fingerprint " + fingerprintShort(e.spki) + ")"
}

// takEKU classifies a certificate's extended key usage: "server" (server
// authentication, or any usage), "none" (no restriction declared), "other"
// (declared, without server authentication).
func takEKU(c *x509.Certificate) string {
	if len(c.ExtKeyUsage) == 0 && len(c.UnknownExtKeyUsage) == 0 {
		return "none"
	}
	for _, u := range c.ExtKeyUsage {
		if u == x509.ExtKeyUsageServerAuth || u == x509.ExtKeyUsageAny {
			return "server"
		}
	}
	return "other"
}

// takNameCheck compares the certificate's names (subject alternative names
// only; the common name is not a name) with the configured address:
// "match", "mismatch", or "unknown" when the certificate names nothing of
// that kind (an address configured, only DNS names in the certificate, or
// no names at all). TAK servers are often reached by an address their
// certificate does not name.
func takNameCheck(c *x509.Certificate, host string) string {
	host = strings.TrimSuffix(strings.TrimSpace(host), ".")
	if host == "" {
		return "unknown"
	}
	if ip := net.ParseIP(host); ip != nil {
		if len(c.IPAddresses) == 0 {
			return "unknown"
		}
		for _, a := range c.IPAddresses {
			if a.Equal(ip) {
				return "match"
			}
		}
		return "mismatch"
	}
	if len(c.DNSNames) == 0 {
		return "unknown"
	}
	if c.VerifyHostname(host) == nil {
		return "match"
	}
	return "mismatch"
}

// verifyTakServer applies the rules at the top of this file to the
// certificates a TAK server presented.
func (c *TakConfig) verifyTakServer(raw [][]byte) (takPeer, error) {
	if len(raw) == 0 {
		return takPeer{}, errors.New("TAK server sent no certificate")
	}
	leaf, err := x509.ParseCertificate(raw[0])
	if err != nil {
		return takPeer{}, err
	}
	p := takPeer{spki: spkiFingerprint(leaf), subject: leaf.Subject.String()}
	strict := takStrictServerCert.Load()
	eku := takEKU(leaf)
	names := "unknown"
	if !c.Managed {
		// A managed link reaches TAK through the platform's network, by an
		// address the certificate does not name.
		names = takNameCheck(leaf, c.Host)
	}
	if len(c.CAPEMs) > 0 {
		pool := x509.NewCertPool()
		for _, pemText := range c.CAPEMs {
			pool.AppendCertsFromPEM([]byte(pemText))
		}
		inter := x509.NewCertPool()
		for _, r := range raw[1:] {
			if ic, err := x509.ParseCertificate(r); err == nil {
				inter.AddCert(ic)
			}
		}
		opts := x509.VerifyOptions{Roots: pool, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}
		if _, err := leaf.Verify(opts); err != nil {
			return p, fmt.Errorf("TAK server certificate not signed by its enrollment CA: %w", err)
		}
		opts.KeyUsages = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		serverChain := eku != "other"
		if serverChain {
			_, err := leaf.Verify(opts) // the usages along the chain, too
			serverChain = err == nil
		}
		switch {
		case !serverChain:
			// Not a server certificate: never accepted on the CA.
		case strict:
			if eku == "server" && names == "match" {
				p.mode = "ca"
				return p, nil
			}
		case eku == "server" && names == "mismatch":
			p.mode = "ca"
			p.note = "its certificate does not name the configured address " + c.Host + " (names: " + strings.Join(certNames(leaf), ", ") + ")"
			return p, nil
		case eku == "none" && names != "match":
			p.mode = "ca"
			p.note = "its certificate does not say it is a server certificate (no extended key usage)"
			return p, nil
		default:
			p.mode = "ca"
			return p, nil
		}
	}
	if eku == "other" {
		if !strict && c.ServerPin == p.spki {
			// Pinned before this check existed: kept, with a warning.
			p.mode = "pinned"
			p.note = "its certificate is not a server certificate (extended key usage without server authentication)"
			p.legacy = true
			return p, nil
		}
		return p, &errTakNotServer{spki: p.spki}
	}
	switch {
	case c.ServerPin == "" && strict:
		// Strict: no trust on first use for a certificate that failed the
		// full check above; an admin trusts it (or not) on the dashboard.
		return p, &errTakPinChanged{spki: p.spki, first: true}
	case c.ServerPin == "":
		p.mode = "tofu"
		return p, nil
	case c.ServerPin == p.spki:
		p.mode = "pinned"
		return p, nil
	}
	return p, &errTakPinChanged{spki: p.spki}
}

func certNames(c *x509.Certificate) []string {
	out := append([]string(nil), c.DNSNames...)
	for _, ip := range c.IPAddresses {
		out = append(out, ip.String())
	}
	return out
}

// allowLocalDial: may this link connect to an address on this machine?
func (c *TakConfig) allowLocalDial(master bool) bool {
	return master || c.Managed || c.AllowLocal
}

// takDialer refuses loopback and link-local addresses at connect time
// (after DNS), unless allowLocal.
func takDialer(timeout time.Duration, allowLocal bool) *net.Dialer {
	return &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second, Control: takDialControl(allowLocal)}
}

// takHostIsLocal: the host is, or resolves to, a loopback or link-local
// address (used once, for links saved before allow_local existed).
func takHostIsLocal(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		addrs, _ := net.DefaultResolver.LookupIPAddr(ctx, host)
		for _, a := range addrs {
			ips = append(ips, a.IP)
		}
	}
	for _, ip := range ips {
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			return true
		}
	}
	return false
}

// grandfatherLocalTak keeps a link saved before this version working when it
// points at this machine: allow_local is set for it, once.
func grandfatherLocalTak(c *TakConfig, label string) {
	if c.AllowLocal || c.Managed || c.Host == "" || c.LocalChecked {
		return
	}
	c.LocalChecked = true
	if takHostIsLocal(c.Host) {
		c.AllowLocal = true
		log.Printf("TAK [%s]: %q is on this machine; the link was set up before connections to local addresses needed a server admin, so it is allowed to keep connecting there", label, c.Host)
	}
}

// takPeerSeen records what a successful connection showed: a first pin, or
// the current mode for the dashboard.
func (s *Server) takPeerSeen(t *takConn, p takPeer) {
	t.mu.Lock()
	t.peerMode = p.mode
	pinned := t.cfg.ServerPin
	agency := t.cfg.AgencyID
	t.mu.Unlock()
	now := time.Now().Format(time.RFC3339)
	if p.note != "" && takNoteOnce(t.label(), p.spki, "note") {
		log.Printf("TAK [%s]: WARNING: the TAK server was accepted, but %s (key SHA-256 %s). If this is your TAK server's normal certificate, nothing needs doing; "+
			"tak_strict_server_cert in config.json would refuse it unless its key is the pinned one. If the certificate changed unexpectedly, check with the TAK administrator.",
			t.label(), p.note, p.spki)
		s.activityLog.Add("tak_cert_warning", "TAK", "TAK server accepted with a warning: "+p.note, agency)
	}
	if p.legacy {
		// A client-certificate pin kept from before the checks: shown until
		// a super admin has looked at it.
		t.mu.Lock()
		ev := t.cfg.PinEvent
		t.mu.Unlock()
		if ev == nil || ev.SPKI != p.spki || ev.Kind != "legacy_client" {
			s.takPinEvent(t, &TakPinEvent{Kind: "legacy_client", Subject: p.subject, SPKI: p.spki, At: now}, nil)
		}
		return
	}
	if p.mode == "ca" {
		// A proper server certificate: accepted on its CA. Its key is
		// recorded too, so a certificate that is NOT a server certificate
		// (another TAK user's, say) can never be pinned for this link later.
		if pinned != p.spki {
			kind := "moved"
			if pinned == "" {
				kind = "first"
			}
			s.takPinEvent(t, &TakPinEvent{Kind: kind, Subject: p.subject, SPKI: p.spki, Previous: pinned, At: now},
				func(c *TakConfig) { c.ServerPin, c.ServerPinAt, c.PinPending = p.spki, now, "" })
		}
		return
	}
	if p.mode != "tofu" {
		return
	}
	if !s.takPinEvent(t, &TakPinEvent{Kind: "first", Subject: p.subject, SPKI: p.spki, At: now},
		func(c *TakConfig) { c.ServerPin, c.ServerPinAt, c.PinPending = p.spki, now, "" }) {
		return
	}
	log.Printf("TAK [%s]: the TAK server's certificate is not a CA-signed server certificate (or no CA was stored at enrollment); its key is now pinned (trust on first use), fingerprint SHA-256 %s. A different key will be refused until an admin trusts it.",
		t.label(), p.spki)
}

// takPinEvent records ev (with the pin change fn, if any) for the link, and
// says so in the log and the activity feed.
func (s *Server) takPinEvent(t *takConn, ev *TakPinEvent, fn func(*TakConfig)) bool {
	if !s.updateTakCfg(t, func(c *TakConfig) {
		if fn != nil {
			fn(c)
		}
		e := *ev
		c.PinEvent = &e
	}) {
		return false
	}
	t.mu.Lock()
	agency := t.cfg.AgencyID
	t.mu.Unlock()
	what := map[string]string{
		"first":         "pinned the TAK server's key at the first connection",
		"moved":         "accepted a new TAK server certificate signed by its CA and moved the pinned key to it",
		"legacy_client": "kept a pinned key whose certificate is a client certificate (pinned before these checks)",
	}[ev.Kind]
	log.Printf("TAK [%s]: %s: subject %q, key SHA-256 %s%s. If this was not expected, use \"This was not me\" in the dashboard notice: "+
		"it clears the pinned key and turns the link off.", t.label(), what, ev.Subject, ev.SPKI,
		map[bool]string{true: " (previous " + ev.Previous + ")", false: ""}[ev.Previous != ""])
	if s.activityLog != nil {
		s.activityLog.Add("tak_pin_"+ev.Kind, "TAK", "TAK link "+what+": "+ev.Subject+", "+fingerprintShort(ev.SPKI), agency)
	}
	return true
}

// takPinNotices: the links with a pin event no super admin has looked at.
func (s *Server) takPinNotices() []securityNotice {
	m := s.tak()
	type item struct {
		link, label string
		ev          TakPinEvent
	}
	var items []item
	m.mu.Lock()
	for id, c := range m.cfgs {
		if c.PinEvent != nil && !c.PinEvent.Seen {
			items = append(items, item{id, "agency " + id, *c.PinEvent})
		}
	}
	if m.masterCfg != nil && m.masterCfg.PinEvent != nil && !m.masterCfg.PinEvent.Seen {
		items = append(items, item{"master", "the master TAK link", *m.masterCfg.PinEvent})
	}
	m.mu.Unlock()
	sort.Slice(items, func(i, j int) bool { return items[i].link < items[j].link })
	var out []securityNotice
	for _, it := range items {
		what := map[string]string{
			"first":         "pinned the TAK server's key at its first connection",
			"moved":         "accepted a new certificate signed by the TAK CA and now trusts its key instead of the previous one",
			"legacy_client": "is connected to a server that presents a client certificate, accepted only because its key was pinned before these checks",
		}[it.ev.Kind]
		text := fmt.Sprintf("On %s, the TAK link of %s %s. Certificate subject: %s; key SHA-256: %s.", it.ev.At, it.label, what, it.ev.Subject, it.ev.SPKI)
		if it.ev.Previous != "" {
			text += " Previous key: " + it.ev.Previous + "."
		}
		text += " If you expected this (a new link, a renewed TAK server certificate), mark it as expected. If not, \"This was not me\" clears the pinned key and turns the link off until an admin checks it."
		out = append(out, securityNotice{ID: "tak_pin_" + it.link, Title: "TAK server certificate accepted", Text: text,
			Action: "tak_pin_review", Link: it.link, Key: it.ev.SPKI})
	}
	return out
}

// handleTakPinReview: a super admin marks a pin event as expected
// ({"link","key","action":"ok"}) or revokes it ("not_me": the pinned key is
// cleared and the link turned off).
func (s *Server) handleTakPinReview(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	var req struct {
		Link   string `json:"link"`
		Key    string `json:"key"`
		Action string `json:"action"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil || (req.Action != "ok" && req.Action != "not_me") {
		writeJSONError(w, http.StatusBadRequest, "bad request")
		return
	}
	by := "super admin"
	if sess := s.getSession(r); sess != nil {
		by = sess.Username
	}
	m := s.tak()
	apply := func(c *TakConfig) bool {
		if c == nil || c.PinEvent == nil || c.PinEvent.SPKI != req.Key {
			return false
		}
		if req.Action == "ok" {
			c.PinEvent.Seen = true
			return true
		}
		c.ServerPin, c.ServerPinAt, c.PinPending, c.Enabled = "", "", "", false
		c.PinEvent = nil
		return true
	}
	ok := false
	agency := ""
	m.mu.Lock()
	if req.Link == "master" {
		ok = apply(m.masterCfg)
		if ok && m.master != nil {
			m.master.mu.Lock()
			apply(&m.master.cfg)
			m.master.mu.Unlock()
		}
	} else if c, has := m.cfgs[req.Link]; has {
		if ok = apply(&c); ok {
			m.cfgs[req.Link] = c
			agency = req.Link
			if tc := m.conns[req.Link]; tc != nil {
				tc.mu.Lock()
				apply(&tc.cfg)
				tc.mu.Unlock()
			}
		}
	}
	m.mu.Unlock()
	if !ok {
		writeJSONError(w, http.StatusConflict, "that certificate is not waiting for review")
		return
	}
	var err error
	if req.Link == "master" {
		if req.Action == "not_me" {
			s.stopTakMaster()
		}
		err = s.saveTakMaster()
	} else {
		if req.Action == "not_me" {
			s.stopTak(req.Link)
		}
		err = s.saveTakConnections()
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if req.Action == "not_me" {
		log.Printf("TAK [%s]: %q said the accepted certificate (key SHA-256 %s) was not expected: the pinned key was cleared and the link turned off.", req.Link, by, req.Key)
		s.logActivityAgency("tak_pin_revoked", by, "TAK link turned off and its pinned key cleared: the accepted certificate "+fingerprintShort(req.Key)+" was not expected", agency)
	} else {
		s.logActivityAgency("tak_pin_reviewed", by, "TAK certificate "+fingerprintShort(req.Key)+" marked as expected", agency)
	}
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (s *Server) logActivityAgency(kind, by, details, agency string) {
	if s.activityLog != nil {
		s.activityLog.Add(kind, by, details, agency)
	}
}

// takNotesLogged: (link, key, kind) already logged, so a link that retries
// does not repeat itself.
var takNotesLogged sync.Map

func takNoteOnce(label, spki, kind string) bool {
	_, seen := takNotesLogged.LoadOrStore(label+"|"+spki+"|"+kind, true)
	return !seen
}

// takNotServerRefused logs (once per key) that a link was refused because
// the certificate is not a server certificate.
func (s *Server) takNotServerRefused(t *takConn, e *errTakNotServer) {
	if !takNoteOnce(t.label(), e.spki, "notserver") {
		return
	}
	t.mu.Lock()
	agency := t.cfg.AgencyID
	t.mu.Unlock()
	log.Printf("TAK [%s]: REFUSED: the TAK server presented a certificate whose extended key usage excludes server authentication (key SHA-256 %s), "+
		"as an ATAK user's client certificate does. A real TAK server does not; check what is between this server and the TAK server.", t.label(), e.spki)
	s.activityLog.Add("tak_not_server", "TAK", "TAK link refused: the other side presented a client certificate, not a server certificate", agency)
}

// takPinRefused records a refused key (once per new key) for the dashboard.
func (s *Server) takPinRefused(t *takConn, e *errTakPinChanged) {
	t.mu.Lock()
	seen := t.cfg.PinPending == e.spki
	pinned, agency, host := t.cfg.ServerPin, t.cfg.AgencyID, t.cfg.Host
	t.mu.Unlock()
	if seen {
		return
	}
	s.updateTakCfg(t, func(c *TakConfig) { c.PinPending = e.spki })
	if e.first {
		log.Printf("TAK [%s]: REFUSED at the first connection: tak_strict_server_cert is on and the TAK server's certificate (key SHA-256 %s) is not a CA-signed server certificate naming %q. The link stays down until an admin trusts the certificate on the dashboard.",
			t.label(), e.spki, host)
		s.activityLog.Add("tak_pin_changed", "TAK", "TAK server certificate not trusted on first use (strict mode): link refused until an admin trusts it", agency)
		return
	}
	log.Printf("TAK [%s]: REFUSED: the TAK server presented a different key (SHA-256 %s) than the pinned one (%s), and its certificate is not a CA-signed server certificate. The link stays down until an admin trusts the new certificate on the dashboard.",
		t.label(), e.spki, pinned)
	s.activityLog.Add("tak_pin_changed", "TAK", "TAK server certificate changed: link refused until an admin trusts it", agency)
}

// updateTakCfg changes the stored settings of t's link (and t's copy) and
// saves them. false when the link is no longer the current one.
func (s *Server) updateTakCfg(t *takConn, fn func(*TakConfig)) bool {
	m := s.tak()
	m.mu.Lock()
	ok := false
	if t.master {
		if m.master == t && m.masterCfg != nil {
			fn(m.masterCfg)
			ok = true
		}
	} else if m.conns[t.cfg.AgencyID] == t {
		if c, has := m.cfgs[t.cfg.AgencyID]; has {
			fn(&c)
			m.cfgs[t.cfg.AgencyID] = c
			ok = true
		}
	}
	m.mu.Unlock()
	if !ok {
		return false
	}
	t.mu.Lock()
	fn(&t.cfg)
	t.mu.Unlock()
	var err error
	if t.master {
		err = s.saveTakMaster()
	} else {
		err = s.saveTakConnections()
	}
	if err != nil {
		log.Printf("TAK [%s]: saving the pinned key: %v", t.label(), err)
	}
	return true
}

// acceptTakPin makes the refused key the pinned one (the admin confirmed it).
func acceptTakPin(c *TakConfig, fp string) error {
	fp = strings.ToLower(strings.TrimSpace(fp))
	if c.PinPending == "" || fp != c.PinPending {
		return errors.New("that is not the certificate waiting to be trusted")
	}
	c.ServerPin, c.ServerPinAt, c.PinPending = fp, time.Now().Format(time.RFC3339), ""
	return nil
}

// takTrustStatus adds what the dashboard shows about the server's identity.
func takTrustStatus(out map[string]interface{}, cfg TakConfig, tc *takConn) {
	out["server_pin"] = cfg.ServerPin
	out["server_pin_at"] = cfg.ServerPinAt
	out["server_pin_pending"] = cfg.PinPending
	if tc != nil {
		tc.mu.Lock()
		out["server_trust"] = tc.peerMode
		tc.mu.Unlock()
	}
}
