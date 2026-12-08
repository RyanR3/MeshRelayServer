// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Why single sign-on is not working, in words an operator can act on.
//
// When the server cannot use its sign-in (OIDC issuer) address, the person
// at the browser is anonymous: the dashboard login page and /enroll tell
// them only that sign-in is not available and to contact their
// administrator (oidcUnavailableText). The cause, with the address and what
// fixes it, goes to the server log and to the super admin: a banner on the
// dashboard (security notice "sso_unavailable") and the self-service phone
// setup settings (sso_problem). Nothing here relaxes certificate checks:
// the fix is always a certificate this server trusts.

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// What a visitor is told when the provider cannot be used. No address,
// certificate detail or error text: those are for administrators only.
const (
	oidcUnavailableText          = "Sign-in is not available right now. Contact your administrator."
	oidcUnavailableDashboardText = "Single sign-on is not available right now. Sign in with your MeshRelay password, or contact your administrator."
)

// Kinds of failure to reach the provider (oidcProblem.Kind).
const (
	oidcProblemUntrusted   = "untrusted"     // certificate from an authority this server does not trust
	oidcProblemName        = "name_mismatch" // certificate not issued for the host name
	oidcProblemExpired     = "expired"       // certificate expired or not valid yet
	oidcProblemUnreachable = "unreachable"   // DNS, refused, timed out, no route
	oidcProblemOther       = "other"
)

// oidcProblem is the last failure to reach the provider.
type oidcProblem struct {
	Kind    string
	Address string // the address that failed (issuer or endpoint), no query
	Detail  string // what went wrong, for administrators only
	At      time.Time
}

// classifyOIDCError sorts a failure to fetch from the provider into a kind,
// with a short detail for administrators.
func classifyOIDCError(err error) (kind, detail string) {
	var unknown x509.UnknownAuthorityError
	var host x509.HostnameError
	var invalid x509.CertificateInvalidError
	var dnsErr *net.DNSError
	var opErr *net.OpError
	switch {
	case errors.As(err, &unknown):
		return oidcProblemUntrusted, "certificate signed by an authority this server does not trust"
	case errors.As(err, &host):
		return oidcProblemName, host.Error()
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return oidcProblemExpired, invalid.Error()
	case errors.As(err, &dnsErr):
		if dnsErr.IsNotFound {
			return oidcProblemUnreachable, fmt.Sprintf("the host name %s does not resolve (DNS)", dnsErr.Name)
		}
		return oidcProblemUnreachable, fmt.Sprintf("DNS lookup of %s failed", dnsErr.Name)
	case errors.Is(err, syscall.ECONNREFUSED):
		return oidcProblemUnreachable, "connection refused"
	case errors.Is(err, os.ErrDeadlineExceeded) || isTimeout(err):
		return oidcProblemUnreachable, "timed out"
	case errors.As(err, &opErr) && opErr.Op == "dial":
		return oidcProblemUnreachable, opErr.Err.Error()
	}
	var tlsErr *tls.CertificateVerificationError
	if errors.As(err, &tlsErr) {
		return oidcProblemOther, tlsErr.Error()
	}
	return oidcProblemOther, err.Error()
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// oidcAddress is u without its query and fragment (never a secret, but not
// needed to find the fault either).
func oidcAddress(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return u
	}
	p.RawQuery, p.Fragment = "", ""
	return p.String()
}

// AdminText says what failed, at which address, and what fixes it.
func (p *oidcProblem) AdminText() string {
	switch p.Kind {
	case oidcProblemUntrusted:
		return fmt.Sprintf("The certificate of the sign-in address %s is not trusted by this server (%s; for example a self-signed certificate or one from a private CA). "+
			"Single sign-on and the /enroll page do not work until it is. Fix: give the identity provider a certificate this server trusts, "+
			"or add the CA that issued it to this server's system trust store (inside the container when MeshRelay runs in Docker), then restart MeshRelay.", p.Address, p.Detail)
	case oidcProblemName:
		return fmt.Sprintf("The certificate of the sign-in address %s is not issued for that host name (%s). "+
			"Fix: set MESHRELAY_OIDC_ISSUER to a host name the certificate is issued for, or give the identity provider a certificate that includes this name.", p.Address, p.Detail)
	case oidcProblemExpired:
		return fmt.Sprintf("The certificate of the sign-in address %s has expired or is not valid yet (%s). "+
			"Fix: renew the identity provider's certificate, and check that this server's clock is right.", p.Address, p.Detail)
	case oidcProblemUnreachable:
		return fmt.Sprintf("This server cannot reach the sign-in address %s (%s). "+
			"Fix: check the address in MESHRELAY_OIDC_ISSUER, DNS, and that the network and firewalls let this server connect to the identity provider.", p.Address, p.Detail)
	}
	return fmt.Sprintf("Single sign-on cannot use the sign-in address %s: %s.", p.Address, p.Detail)
}

// noteFailureLocked records that fetching addr failed with err. Caller
// holds p.mu.
func (p *oidcProvider) noteFailureLocked(addr string, err error) {
	kind, detail := classifyOIDCError(err)
	p.problem = &oidcProblem{Kind: kind, Address: oidcAddress(addr), Detail: detail, At: p.now()}
}

// noteFailure is noteFailureLocked for a caller that does not hold p.mu.
func (p *oidcProvider) noteFailure(addr string, err error) {
	p.mu.Lock()
	p.noteFailureLocked(addr, err)
	p.mu.Unlock()
}

// noteWorking clears the record: the provider answered.
func (p *oidcProvider) noteWorking() {
	p.mu.Lock()
	p.problem = nil
	p.mu.Unlock()
}

// lastProblem is the failure recorded since the provider last answered,
// or nil.
func (p *oidcProvider) lastProblem() *oidcProblem {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.problem == nil {
		return nil
	}
	c := *p.problem
	return &c
}

// oidcProblemNotices: the super admin's banner while single sign-on cannot
// reach its provider (security_notices.go).
func (s *Server) oidcProblemNotices() []securityNotice {
	pr := s.oidc.lastProblem()
	if pr == nil {
		return nil
	}
	return []securityNotice{{ID: "sso_unavailable", Title: "Single sign-on is not working",
		Text: pr.AdminText() + " Until then people see only that sign-in is not available; password sign-in to the dashboard still works. " +
			"Last tried " + pr.At.UTC().Format("2006-01-02 15:04 UTC") + "."}}
}

// oidcProbe checks the provider once at start-up, so the log and the
// dashboard say what is wrong before the first person tries to sign in.
func (s *Server) oidcProbe() {
	if s.oidc == nil {
		return
	}
	if _, err := s.oidc.metadata(); err != nil {
		s.logOIDCProblem(err)
	}
}

// logOIDCProblem writes the cause of a failure to use the provider to the
// log, in the words the dashboard uses. err comes from metadata() or a
// fetch that recorded its problem.
func (s *Server) logOIDCProblem(err error) {
	if pr := s.oidc.lastProblem(); pr != nil {
		s.logEvery("oidc-problem|"+pr.Kind+"|"+pr.Address, "SSO: %s", pr.AdminText())
		return
	}
	s.logEvery("oidc-problem|"+strings.TrimSpace(err.Error()), "SSO: the sign-in provider cannot be used: %v", err)
}

// ssoProblemFor: what the self-service settings say about a provider that
// cannot be used. The cause is for a super admin; an agency admin is told
// only that it is not working and who sees why.
func ssoProblemFor(p *oidcProvider, super bool) string {
	pr := p.lastProblem()
	if pr == nil {
		return ""
	}
	if super {
		return pr.AdminText()
	}
	return "Single sign-on is not working right now, so the page is not available. A server admin sees the cause on the dashboard."
}
