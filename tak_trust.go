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
//  2. If it chains AND is a server certificate (server-auth key usage, or
//     no usage restriction at all), it is accepted. This is what a normal TAK
//     server presents; nothing else changes for those links (a renewed
//     server certificate is accepted the same way). Its key is recorded.
//  3. Otherwise (no CA stored, or the certificate is not a server
//     certificate) the server's public key is pinned:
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
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"time"
)

// takPeer is what the last TLS handshake with a TAK server showed.
type takPeer struct {
	mode string // "ca" (CA-signed server certificate), "pinned", "tofu"
	spki string // SHA-256 of the certificate's public key, hex
}

// errTakPinChanged: the TAK server presented a key other than the pinned one.
type errTakPinChanged struct{ spki string }

func (e *errTakPinChanged) Error() string {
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

// verifyTakServer applies the rules above to the certificates a TAK server
// presented.
func (c *TakConfig) verifyTakServer(raw [][]byte) (takPeer, error) {
	if len(raw) == 0 {
		return takPeer{}, errors.New("TAK server sent no certificate")
	}
	leaf, err := x509.ParseCertificate(raw[0])
	if err != nil {
		return takPeer{}, err
	}
	p := takPeer{spki: spkiFingerprint(leaf)}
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
		if _, err := leaf.Verify(opts); err == nil {
			p.mode = "ca"
			return p, nil
		}
	}
	switch {
	case c.ServerPin == "":
		p.mode = "tofu"
		return p, nil
	case c.ServerPin == p.spki:
		p.mode = "pinned"
		return p, nil
	}
	return p, &errTakPinChanged{spki: p.spki}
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
	t.mu.Unlock()
	now := time.Now().Format(time.RFC3339)
	if p.mode == "ca" {
		// A proper server certificate: accepted on its CA. Its key is
		// recorded too, so a certificate that is NOT a server certificate
		// (another TAK user's, say) can never be pinned for this link later.
		if pinned != p.spki {
			s.updateTakCfg(t, func(c *TakConfig) { c.ServerPin, c.ServerPinAt, c.PinPending = p.spki, now, "" })
		}
		return
	}
	if p.mode != "tofu" {
		return
	}
	if !s.updateTakCfg(t, func(c *TakConfig) { c.ServerPin, c.ServerPinAt, c.PinPending = p.spki, now, "" }) {
		return
	}
	log.Printf("TAK [%s]: the TAK server's certificate is not a CA-signed server certificate (or no CA was stored at enrollment); its key is now pinned (trust on first use), fingerprint SHA-256 %s. A different key will be refused until an admin trusts it.",
		t.label(), p.spki)
	t.mu.Lock()
	agency := t.cfg.AgencyID
	t.mu.Unlock()
	s.activityLog.Add("tak_pinned", "TAK", "TAK server key pinned at first connection: "+fingerprintShort(p.spki), agency)
}

// takPinRefused records a refused key (once per new key) for the dashboard.
func (s *Server) takPinRefused(t *takConn, e *errTakPinChanged) {
	t.mu.Lock()
	seen := t.cfg.PinPending == e.spki
	pinned, agency := t.cfg.ServerPin, t.cfg.AgencyID
	t.mu.Unlock()
	if seen {
		return
	}
	s.updateTakCfg(t, func(c *TakConfig) { c.PinPending = e.spki })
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
