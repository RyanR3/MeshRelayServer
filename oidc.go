// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Single sign-on for the dashboard and the Command console through an OpenID
// Connect provider (infra-TAK's Authentik, or any other).
//
// The server is a confidential OIDC client using the authorization code flow
// with PKCE. It validates the ID token itself: RS256 signature against the
// provider's published keys, issuer, audience, expiry and nonce. Nothing the
// browser sends about who the user is gets trusted.
//
// Who may sign in, and as what, comes from the provider's groups claim
// (prefix "meshrelay" by default):
//
//	meshrelay-super-admins        super admin (every agency)
//	meshrelay-<agency>-admins     agency admin of <agency>
//	meshrelay-<agency>-dispatch   dispatch (Command console) for <agency>
//
// MESHRELAY_OIDC_SUPER_ADMIN_GROUPS can name more groups whose members are
// super admins (e.g. the provider's own admin group); a name matches a whole
// group name only, ignoring case and surrounding spaces.
//
// With the directory sync's switch "TAK Portal agency admins" on, a member of
// the admin group TAK Portal keeps for an approved agency is that agency's
// agency admin too, with no meshrelay-<agency>-admins group
// (tak_portal_admins.go). The groups above win at the same rank.
//
// An agency admin of several agencies starts in one of them and changes over
// with the agency switcher (agency_switch.go).
//
// The highest role wins; an agency must already exist in MeshRelay. A user in
// none of these groups is refused. On each sign-in the account's role and
// agency follow the groups, so removing someone from a group in the provider
// takes effect at their next sign-in, and their open sessions end at once
// (a session is tied to the role it was created with).
//
// SSO accounts are separate from password accounts: they have no usable
// password, and a sign-in never takes over a password account of the same
// name. Password sign-in keeps working alongside (break-glass for when the
// provider is down). A super admin who knows the provider's person is the
// holder of a password login retires that login with Switch to single
// sign-on (sso_switch.go).
//
// Environment:
//
//	MESHRELAY_OIDC_ISSUER         e.g. https://tak.example.org/application/o/meshrelay/
//	MESHRELAY_OIDC_CLIENT_ID
//	MESHRELAY_OIDC_CLIENT_SECRET
//	MESHRELAY_OIDC_CLIENT_SECRET_FILE  file holding the client secret instead
//	                              (regular file, not a symlink, mode 0600 or
//	                              stricter); the variable above wins if both are set
//	MESHRELAY_OIDC_REDIRECT_URL   https://meshrelay.example.org/api/oidc/callback
//	MESHRELAY_OIDC_GROUP_PREFIX   default "meshrelay"
//	MESHRELAY_OIDC_SUPER_ADMIN_GROUPS  comma-separated group names whose
//	                              members are also super admins, e.g. "authentik Admins"
//	MESHRELAY_OIDC_LABEL          login button text, default "Sign in with SSO"

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

type OIDCConfig struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RedirectURL  string
	GroupPrefix  string
	Label        string
	// SuperAdminGroups: exact group names (any case) whose members are
	// super admins besides <prefix>-super-admins.
	SuperAdminGroups []string
}

// oidcSecretMaxBytes: the longest client secret a secret file may hold.
const oidcSecretMaxBytes = 4096

// readOIDCSecretFile reads the client secret from path (readPrivateFile's
// rules, directory_sync.go). The secret never appears in an error.
func readOIDCSecretFile(path string) (string, error) {
	b, err := readPrivateFile(path, "client secret file", oidcSecretMaxBytes+1, true)
	if err != nil {
		return "", err
	}
	if len(b) > oidcSecretMaxBytes {
		return "", fmt.Errorf("the client secret file %s is larger than %d bytes", absPath(path), oidcSecretMaxBytes)
	}
	sec := strings.TrimSpace(string(b))
	if sec == "" {
		return "", fmt.Errorf("the client secret file %s is empty", absPath(path))
	}
	return sec, nil
}

// splitGroupList reads a comma-separated list of group names; empty entries
// are dropped.
func splitGroupList(v string) []string {
	var out []string
	for _, g := range strings.Split(v, ",") {
		if g = strings.TrimSpace(g); g != "" {
			out = append(out, g)
		}
	}
	return out
}

func (c *OIDCConfig) enabled() bool {
	return c != nil && c.Issuer != "" && c.ClientID != "" && c.ClientSecret != "" && c.RedirectURL != ""
}

func oidcConfigFromEnv() *OIDCConfig {
	c := &OIDCConfig{
		Issuer:       strings.TrimSpace(os.Getenv("MESHRELAY_OIDC_ISSUER")),
		ClientID:     strings.TrimSpace(os.Getenv("MESHRELAY_OIDC_CLIENT_ID")),
		ClientSecret: strings.TrimSpace(os.Getenv("MESHRELAY_OIDC_CLIENT_SECRET")),
		RedirectURL:  strings.TrimSpace(os.Getenv("MESHRELAY_OIDC_REDIRECT_URL")),
		GroupPrefix:  strings.TrimSpace(os.Getenv("MESHRELAY_OIDC_GROUP_PREFIX")),
		Label:        strings.TrimSpace(os.Getenv("MESHRELAY_OIDC_LABEL")),

		SuperAdminGroups: splitGroupList(os.Getenv("MESHRELAY_OIDC_SUPER_ADMIN_GROUPS")),
	}
	os.Unsetenv("MESHRELAY_OIDC_CLIENT_SECRET")
	if file := strings.TrimSpace(os.Getenv("MESHRELAY_OIDC_CLIENT_SECRET_FILE")); file != "" {
		if c.ClientSecret != "" {
			log.Printf("SSO: both MESHRELAY_OIDC_CLIENT_SECRET and MESHRELAY_OIDC_CLIENT_SECRET_FILE are set: using MESHRELAY_OIDC_CLIENT_SECRET, the file is not read")
		} else {
			sec, err := readOIDCSecretFile(file)
			if err != nil {
				log.Printf("SSO: MESHRELAY_OIDC_CLIENT_SECRET_FILE: %v — SSO off", err)
				return nil
			}
			c.ClientSecret = sec
		}
	}
	if c.GroupPrefix == "" {
		c.GroupPrefix = "meshrelay"
	}
	if c.Label == "" {
		c.Label = "Sign in with SSO"
	}
	if !c.enabled() {
		if c.Issuer != "" || c.ClientID != "" {
			log.Printf("SSO: incomplete OIDC settings (issuer, client id, client secret and redirect URL are all needed) — SSO off")
		}
		return nil
	}
	if !strings.HasPrefix(c.Issuer, "https://") || !strings.HasPrefix(c.RedirectURL, "https://") {
		log.Printf("SSO: issuer and redirect URL must be https:// — SSO off")
		return nil
	}
	return c
}

// --- provider metadata and keys -------------------------------------------------

type oidcProvider struct {
	cfg    *OIDCConfig
	client *http.Client
	now    func() time.Time

	mu        sync.Mutex
	meta      *oidcMeta
	metaAt    time.Time
	keys      map[string]*rsa.PublicKey
	keysAt    time.Time
	refetchAt time.Time

	pending map[string]oidcPending // state -> login in progress

	// problem: why the provider could not be used at the last attempt, nil
	// once it answers again (oidc_status.go).
	problem *oidcProblem
}

type oidcMeta struct {
	Issuer        string `json:"issuer"`
	AuthEndpoint  string `json:"authorization_endpoint"`
	TokenEndpoint string `json:"token_endpoint"`
	JWKSURI       string `json:"jwks_uri"`
	EndSession    string `json:"end_session_endpoint"`
}

type oidcPending struct {
	nonce, verifier, next string
	at                    time.Time
	// purpose: what the sign-in is for, kept here on the server and never
	// taken from the request (the callback is shared): oidcPurposeDashboard
	// or oidcPurposeEnroll (self_enroll.go).
	purpose string
}

// Sign-in purposes. Each has its own state cookie, so a browser that holds
// one kind of sign-in cannot finish it as the other.
const (
	oidcPurposeDashboard = ""
	oidcPurposeEnroll    = "enroll"
)

// oidcStateCookie is the name of the cookie that ties a sign-in of this
// purpose to the browser that started it.
func oidcStateCookie(purpose string) string {
	if purpose == oidcPurposeEnroll {
		return "oidc_enroll_state"
	}
	return "oidc_state"
}

const (
	oidcPendingTTL = 10 * time.Minute
	oidcPendingMax = 5000
	oidcCacheTTL   = time.Hour
	oidcClockSkew  = 2 * time.Minute
)

func newOIDCProvider(cfg *OIDCConfig) *oidcProvider {
	return &oidcProvider{cfg: cfg, client: &http.Client{Timeout: 10 * time.Second}, now: time.Now,
		pending: map[string]oidcPending{}}
}

func (p *oidcProvider) getJSON(u string, out interface{}) error {
	resp, err := p.client.Get(u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d", u, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}

func (p *oidcProvider) metadata() (*oidcMeta, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.meta != nil && p.now().Sub(p.metaAt) < oidcCacheTTL {
		return p.meta, nil
	}
	var m oidcMeta
	u := strings.TrimRight(p.cfg.Issuer, "/") + "/.well-known/openid-configuration"
	if err := p.getJSON(u, &m); err != nil {
		if p.meta != nil {
			return p.meta, nil // keep working on the cached copy
		}
		p.noteFailureLocked(p.cfg.Issuer, err)
		return nil, err
	}
	if strings.TrimRight(m.Issuer, "/") != strings.TrimRight(p.cfg.Issuer, "/") {
		err := fmt.Errorf("provider says its issuer is %q, configured %q", m.Issuer, p.cfg.Issuer)
		p.noteFailureLocked(p.cfg.Issuer, err)
		return nil, err
	}
	for _, e := range []string{m.AuthEndpoint, m.TokenEndpoint, m.JWKSURI} {
		if !strings.HasPrefix(e, "https://") {
			err := fmt.Errorf("provider endpoint %q is not https", e)
			p.noteFailureLocked(p.cfg.Issuer, err)
			return nil, err
		}
	}
	p.meta, p.metaAt, p.problem = &m, p.now(), nil
	return p.meta, nil
}

// key returns the RSA key with this id, refetching the key set once when an
// unknown id shows up (the provider rotated its keys), at most every 30 s.
func (p *oidcProvider) key(kid string) (*rsa.PublicKey, error) {
	m, err := p.metadata()
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	k, fresh := p.keys[kid], p.now().Sub(p.keysAt) < oidcCacheTTL
	canRefetch := p.now().After(p.refetchAt)
	p.mu.Unlock()
	if k != nil && fresh {
		return k, nil
	}
	if k == nil && !canRefetch && fresh {
		return nil, fmt.Errorf("unknown signing key %q", kid)
	}
	var set struct {
		Keys []struct {
			Kty, Kid, Use, Alg, N, E string
		} `json:"keys"`
	}
	if err := p.getJSON(m.JWKSURI, &set); err != nil {
		if k != nil {
			return k, nil
		}
		p.noteFailure(m.JWKSURI, err)
		return nil, err
	}
	keys := map[string]*rsa.PublicKey{}
	for _, jk := range set.Keys {
		if jk.Kty != "RSA" || (jk.Use != "" && jk.Use != "sig") {
			continue
		}
		n, err1 := base64.RawURLEncoding.DecodeString(jk.N)
		e, err2 := base64.RawURLEncoding.DecodeString(jk.E)
		if err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		ev := 0
		for _, b := range e {
			ev = ev<<8 | int(b)
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: ev}
		if pub.N.BitLen() < 2048 {
			continue
		}
		keys[jk.Kid] = pub
	}
	p.mu.Lock()
	p.keys, p.keysAt, p.refetchAt = keys, p.now(), p.now().Add(30*time.Second)
	k = keys[kid]
	p.mu.Unlock()
	if k == nil {
		return nil, fmt.Errorf("unknown signing key %q", kid)
	}
	return k, nil
}

// --- ID token ------------------------------------------------------------------

type idClaims struct {
	Iss               string      `json:"iss"`
	Sub               string      `json:"sub"`
	Aud               interface{} `json:"aud"`
	Azp               string      `json:"azp"`
	Exp               float64     `json:"exp"`
	Iat               float64     `json:"iat"`
	Nbf               float64     `json:"nbf"`
	Nonce             string      `json:"nonce"`
	PreferredUsername string      `json:"preferred_username"`
	Email             string      `json:"email"`
	Name              string      `json:"name"`
	Groups            []string    `json:"groups"`
}

func (c *idClaims) audiences() []string {
	switch v := c.Aud.(type) {
	case string:
		return []string{v}
	case []interface{}:
		var out []string
		for _, a := range v {
			if s, ok := a.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// verifyIDToken checks signature, issuer, audience, time and nonce.
func (p *oidcProvider) verifyIDToken(raw, nonce string) (*idClaims, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed ID token")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("malformed ID token header")
	}
	var hdr struct{ Alg, Kid, Typ string }
	if err := json.Unmarshal(hb, &hdr); err != nil {
		return nil, errors.New("malformed ID token header")
	}
	if hdr.Alg != "RS256" {
		return nil, fmt.Errorf("ID token algorithm %q not accepted (RS256 only)", hdr.Alg)
	}
	key, err := p.key(hdr.Kid)
	if err != nil {
		return nil, err
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("malformed ID token signature")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig); err != nil {
		return nil, errors.New("ID token signature is not valid")
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("malformed ID token payload")
	}
	var c idClaims
	if err := json.Unmarshal(pb, &c); err != nil {
		return nil, errors.New("malformed ID token payload")
	}
	m, err := p.metadata()
	if err != nil {
		return nil, err
	}
	if c.Iss != m.Issuer {
		return nil, fmt.Errorf("ID token issuer %q is not %q", c.Iss, m.Issuer)
	}
	aud := c.audiences()
	okAud := false
	for _, a := range aud {
		if a == p.cfg.ClientID {
			okAud = true
		}
	}
	if !okAud || (len(aud) > 1 && c.Azp != p.cfg.ClientID) {
		return nil, errors.New("ID token is not for this client")
	}
	now := p.now()
	if c.Exp == 0 || now.After(time.Unix(int64(c.Exp), 0).Add(oidcClockSkew)) {
		return nil, errors.New("ID token has expired")
	}
	if c.Nbf != 0 && now.Add(oidcClockSkew).Before(time.Unix(int64(c.Nbf), 0)) {
		return nil, errors.New("ID token is not valid yet")
	}
	if c.Iat != 0 && now.Add(oidcClockSkew).Before(time.Unix(int64(c.Iat), 0)) {
		return nil, errors.New("ID token was issued in the future")
	}
	if nonce == "" || c.Nonce != nonce {
		return nil, errors.New("ID token nonce does not match this sign-in")
	}
	if c.Sub == "" {
		return nil, errors.New("ID token has no subject")
	}
	return &c, nil
}

// --- groups → role -------------------------------------------------------------

// oidcRole maps group names to the strongest MeshRelay role. agencyExists
// decides which agency groups count. superGroups are more group names whose
// members are super admins: whole names, any case, never a prefix.
func oidcRole(prefix string, groups []string, superGroups []string, agencyExists func(string) bool) (role, agency string) {
	p := strings.ToLower(prefix) + "-"
	rank := map[string]int{"dispatch": 1, "agency_admin": 2, "super_admin": 3}
	sort.Strings(groups) // deterministic when two agencies give the same rank
	for _, g := range groups {
		for _, sg := range superGroups {
			if sg = strings.TrimSpace(sg); sg != "" && strings.EqualFold(strings.TrimSpace(g), sg) {
				return "super_admin", ""
			}
		}
	}
	for _, g := range groups {
		lg := strings.ToLower(strings.TrimSpace(g))
		if !strings.HasPrefix(lg, p) {
			continue
		}
		rest := strings.TrimSpace(g)[len(p):]
		var r, a string
		switch {
		case strings.EqualFold(rest, "super-admins"):
			r = "super_admin"
		case len(rest) > len("-admins") && strings.HasSuffix(strings.ToLower(rest), "-admins"):
			r, a = "agency_admin", rest[:len(rest)-len("-admins")]
		case len(rest) > len("-dispatch") && strings.HasSuffix(strings.ToLower(rest), "-dispatch"):
			r, a = "dispatch", rest[:len(rest)-len("-dispatch")]
		default:
			continue
		}
		if r != "super_admin" && !agencyExists(a) {
			continue
		}
		if rank[r] > rank[role] {
			role, agency = r, a
		}
	}
	return role, agency
}

// oidcSuperGroupsNote names the extra super-admin groups for log lines.
func oidcSuperGroupsNote(groups []string) string {
	if len(groups) == 0 {
		return ""
	}
	return fmt.Sprintf(" and in none of %q", groups)
}

// --- HTTP ----------------------------------------------------------------------

func randomURLToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// safeNext keeps the post-login redirect on this site.
func safeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") ||
		strings.HasPrefix(next, "/\\") || strings.ContainsAny(next, "\r\n") {
		return "/"
	}
	return next
}

// signedInPage: where a sign-in ends, the same rule as afterLogin in
// login.html. Only known pages; dispatch otherwise always lands in Command.
func signedInPage(next, role string) string {
	switch {
	case next == consoleSignedInPath:
		return next
	case next == "/command", role == "dispatch":
		return "/command"
	}
	return "/"
}

func (s *Server) handleOIDCConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if s.oidc == nil {
		w.Write([]byte(`{"enabled":false}`))
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"enabled": true, "label": s.oidc.cfg.Label})
}

func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.NotFound(w, r)
		return
	}
	if err := s.oidcBegin(w, r, oidcPurposeDashboard, safeNext(r.URL.Query().Get("next"))); err != nil {
		// The visitor is not told the cause (an address, a certificate
		// detail); the log and the super admin's dashboard are.
		s.logOIDCProblem(err)
		http.Redirect(w, r, "/login.html?sso_error="+url.QueryEscape(oidcUnavailableDashboardText), http.StatusFound)
	}
}

// oidcBegin records a sign-in for purpose and sends the browser to the
// provider. It returns an error (and writes nothing) only when the
// provider cannot be reached.
func (s *Server) oidcBegin(w http.ResponseWriter, r *http.Request, purpose, next string) error {
	m, err := s.oidc.metadata()
	if err != nil {
		return err
	}
	state, nonce, verifier := randomURLToken(24), randomURLToken(24), randomURLToken(48)
	now := s.oidc.now()
	s.oidc.mu.Lock()
	for k, v := range s.oidc.pending {
		if now.Sub(v.at) > oidcPendingTTL {
			delete(s.oidc.pending, k)
		}
	}
	if len(s.oidc.pending) >= oidcPendingMax {
		s.oidc.mu.Unlock()
		http.Error(w, "too many sign-ins in progress, try again shortly", http.StatusServiceUnavailable)
		return nil
	}
	s.oidc.pending[state] = oidcPending{nonce: nonce, verifier: verifier, next: next, at: now, purpose: purpose}
	s.oidc.mu.Unlock()

	// Ties the callback to THIS browser (login CSRF). Lax: the provider's
	// redirect back is a top-level GET.
	http.SetCookie(w, &http.Cookie{Name: oidcStateCookie(purpose), Value: state, Path: "/api/oidc/",
		MaxAge: int(oidcPendingTTL / time.Second), HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})

	ch := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {s.oidc.cfg.ClientID},
		"redirect_uri":          {s.oidc.cfg.RedirectURL},
		"scope":                 {"openid profile email"},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(ch[:])},
		"code_challenge_method": {"S256"},
	}
	sep := "?"
	if strings.Contains(m.AuthEndpoint, "?") {
		sep = "&"
	}
	http.Redirect(w, r, m.AuthEndpoint+sep+q.Encode(), http.StatusFound)
	return nil
}

// clearOIDCStateCookie removes the state cookie of a sign-in of purpose,
// with the attributes it was set with (oidcBegin).
func clearOIDCStateCookie(w http.ResponseWriter, purpose string) {
	http.SetCookie(w, &http.Cookie{Name: oidcStateCookie(purpose), Value: "", Path: "/api/oidc/",
		MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
}

func (s *Server) oidcFail(w http.ResponseWriter, r *http.Request, userMsg, logMsg string) {
	log.Printf("SSO sign-in refused from %s: %q", s.clientIP(r), logMsg)
	clearOIDCStateCookie(w, oidcPurposeDashboard)
	http.Redirect(w, r, "/login.html?sso_error="+url.QueryEscape(userMsg), http.StatusFound)
}

// oidcNoRoleText is what a person without a role is told (ordinary users of
// the identity provider land here): the same whether or not this server
// knows them, and nothing about the agencies on it.
const oidcNoRoleText = "You are signed in, but you do not have access to the MeshRelay dashboard. Your agency's MeshRelay administrator can give it to you. " +
	"If they just did, wait a minute and try again."

// oidcNoRole refuses a person the provider signed in but who has no role
// here. This browser's own MeshRelay cookie goes too: whoever was signed in
// on it before, this person must not carry on in that session. The sign-in
// page shows the text in place of its form, with a link to the self-service
// phone setup when this server offers it.
func (s *Server) oidcNoRole(w http.ResponseWriter, r *http.Request, userMsg, logMsg string) {
	log.Printf("SSO sign-in refused from %s: %q", s.clientIP(r), logMsg)
	clearOIDCStateCookie(w, oidcPurposeDashboard)
	http.SetCookie(w, &http.Cookie{Name: "session", Value: "", Path: "/", HttpOnly: true,
		MaxAge: -1, Secure: true, SameSite: http.SameSiteStrictMode})
	to := "/login.html?no_role=1&sso_error=" + url.QueryEscape(userMsg)
	if s.selfEnrollAvailable() == "" {
		to += "&enroll=1"
	}
	http.Redirect(w, r, to, http.StatusFound)
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	state := q.Get("state")
	// What the sign-in is for comes from the server's record of it, never
	// from the request. Before that record is found, a failure is shown on
	// the page of the sign-in this browser has started (a hint for the
	// message only).
	fail := s.oidcFail
	if _, err := r.Cookie(oidcStateCookie(oidcPurposeDashboard)); err != nil {
		if _, err := r.Cookie(oidcStateCookie(oidcPurposeEnroll)); err == nil {
			fail = s.enrollOIDCFail
		}
	}
	if state == "" {
		fail(w, r, "Sign-in expired or was started in another browser. Try again.", "state missing")
		return
	}
	s.oidc.mu.Lock()
	pend, ok := s.oidc.pending[state]
	if ok {
		// The browser must hold this sign-in's state in the cookie of its
		// purpose: a dashboard state in the enrolment cookie (or the
		// reverse) does not match.
		if c, err := r.Cookie(oidcStateCookie(pend.purpose)); err != nil || c.Value != state {
			s.oidc.mu.Unlock()
			if pend.purpose == oidcPurposeEnroll {
				fail = s.enrollOIDCFail
			} else {
				fail = s.oidcFail
			}
			fail(w, r, "Sign-in expired or was started in another browser. Try again.", "state not this browser's")
			return
		}
		delete(s.oidc.pending, state)
	}
	s.oidc.mu.Unlock()
	if !ok || s.oidc.now().Sub(pend.at) > oidcPendingTTL {
		fail(w, r, "Sign-in expired. Try again.", "unknown or expired state")
		return
	}
	if pend.purpose == oidcPurposeEnroll {
		s.finishEnrollSignIn(w, r, pend) // self_enroll.go
		return
	}
	claims, userMsg, logMsg := s.oidcExchange(r, pend)
	if claims == nil {
		s.oidcFail(w, r, userMsg, logMsg)
		return
	}
	username := strings.TrimSpace(claims.PreferredUsername)
	if username == "" {
		username = strings.TrimSpace(claims.Email)
	}
	if username == "" || len(username) > 64 || strings.ContainsAny(username, "\r\n\t:/\\<>\"'") || dirSyncActorName(username) {
		s.oidcFail(w, r, "Your account has no usable username.", fmt.Sprintf("unusable username %q (sub %s)", username, claims.Sub))
		return
	}
	s.mu.RLock()
	role, agency := oidcRole(s.oidc.cfg.GroupPrefix, claims.Groups, s.oidc.cfg.SuperAdminGroups, func(a string) bool {
		for id := range s.agencies {
			if strings.EqualFold(id, a) {
				return true
			}
		}
		return false
	})
	// Agency ids are case-sensitive in the stores; use the stored spelling.
	for id := range s.agencies {
		if agency != "" && strings.EqualFold(id, agency) {
			agency = id
		}
	}
	explicit := oidcAdminAgencies(s.oidc.cfg.GroupPrefix, claims.Groups, s.agencies)
	s.mu.RUnlock()
	source, whyNot := "", ""
	// Every agency the person is agency admin of, for the agency switcher
	// (agency_switch.go); the sign-in starts in one of them.
	var agencies []ssoAgency
	if ssoRank[role] <= ssoRank["agency_admin"] {
		var portal []string
		portal, whyNot = s.portalAdminAgencies(claims.Sub, claims.Groups)
		if role != "agency_admin" && len(portal) > 0 {
			role, agency, source = "agency_admin", portal[0], roleSourcePortal
		}
		if role == "agency_admin" {
			agencies = mergeSSOAgencies(explicit, portal)
		}
	}
	if role == "" {
		// A dispatcher chosen on the Users page (sso_dispatch.go).
		s.mu.RLock()
		u, why := s.ssoDispatchForLocked(claims.Sub)
		s.mu.RUnlock()
		if u != nil {
			role, agency, source = "dispatch", u.AgencyID, roleSourceChosen
		} else if why != "" {
			// The person is told what everyone without a role is told.
			log.Printf("SSO: %q is chosen as a dispatcher, but it does not count now: %s", username, why)
			s.kickPortalAdmins()
		}
	}
	if role == "" {
		// The provider no longer gives this person a MeshRelay role: their
		// single sign-on logins stop counting (open sessions end, and the
		// phone account of a former super admin is an ordinary account
		// again, sso_switch.go). A disabled login is kept, without a role,
		// so the disabled state stays with the person.
		s.dropSSORoles(claims.Sub)
		if whyNot != "" {
			// An agency admin in TAK Portal whose role does not count here
			// (yet): read the directory now, for the next try.
			s.kickPortalAdmins()
			s.oidcNoRole(w, r, "MeshRelay does not have your TAK Portal agency admin role yet. Try again in a minute. "+
				"If this stays, ask a MeshRelay administrator whether your agency is approved here.",
				fmt.Sprintf("%s is in a TAK Portal agency admin group, but %s", username, whyNot))
			return
		}
		s.oidcNoRole(w, r, oidcNoRoleText,
			fmt.Sprintf("%s is in no %s-* group%s", username, s.oidc.cfg.GroupPrefix, oidcSuperGroupsNote(s.oidc.cfg.SuperAdminGroups)))
		return
	}

	key := userKey(agency, username)
	// The person's synced phone account, found by the permanent subject: it
	// may be in another agency than the one TAK Portal makes them admin of.
	own := ""
	if source != "" {
		if a, u, ok := s.LookupUserByDirectorySubject(claims.Sub); ok {
			own = userKey(a, u)
		}
	}
	s.mu.Lock()
	if !s.config.DirectorySync.portalAdminsOn() {
		agencies = withoutPortal(agencies)
	}
	if source == roleSourcePortal && !s.config.DirectorySync.portalAdminsOn() {
		s.mu.Unlock() // switched off while this sign-in was under way
		s.oidcNoRole(w, r, oidcNoRoleText,
			fmt.Sprintf("%s: the TAK Portal agency admins switch was turned off", username))
		return
	}
	if source == roleSourceChosen {
		// Unmarked or moved while this sign-in was under way.
		u, _ := s.ssoDispatchForLocked(claims.Sub)
		if u == nil || u.AgencyID != agency {
			s.mu.Unlock()
			s.oidcNoRole(w, r, oidcNoRoleText, fmt.Sprintf("%s: the dispatcher role ended during the sign-in", username))
			return
		}
		own = userKey(u.AgencyID, u.Username)
		// The login would belong to the account of its own name: never to
		// somebody else's.
		if x := s.users[key]; x != nil && x != u {
			s.mu.Unlock()
			s.oidcNoRole(w, r, oidcNoRoleText,
				fmt.Sprintf("%s [%s] is another person's account here; the dispatcher's own is %s", username, agency, own))
			return
		}
	}
	admin := s.webAdmins[key]
	// A disabled account (its MeshRelay account at this agency and name, or
	// this person's SSO login) is not let in by the provider either
	// (identity.go). The caller is signed in at the provider, so it is told.
	//
	// Every SSO login this person already has counts, with its EFFECTIVE
	// state (an SSO login that shares its key with a phone account is
	// disabled on that account, a super admin's through its linked phone
	// account), and it is checked BEFORE those logins are dropped or
	// re-keyed below: when the provider changes the person's groups or
	// username, the new key must not let a disabled person back in. A
	// refused sign-in keeps the old login, so the state stays with it.
	disabled := s.accountDisabledLocked(key) || (own != "" && s.userDisabledLocked(s.users[own]))
	for k, a := range s.webAdmins {
		if a.SSO && a.Subject == claims.Sub && s.accountDisabledLocked(k) {
			disabled = true
		}
	}
	if disabled {
		s.mu.Unlock()
		s.oidcFail(w, r, "Your MeshRelay account is disabled. Contact your administrator.",
			fmt.Sprintf("%s [%s] is disabled", username, agency))
		return
	}
	if admin != nil && !admin.SSO {
		s.mu.Unlock()
		// The provider's username alone does not prove that this person holds
		// that password; a super admin who knows they are the same person
		// retires the password login (sso_switch.go).
		s.oidcFail(w, r, "A MeshRelay password login with your name already exists, so single sign-on will not take it over. "+
			"Sign in with its password, or ask a super admin to use Switch to single sign-on for your account on the Users page.",
			fmt.Sprintf("%s [%s] is a password account; SSO will not take it over (a super admin can retire it with Switch to single sign-on on the Users page)", username, agency))
		return
	}
	// One SSO identity, one account: drop this person's SSO account in another
	// agency/role key (their groups changed). The phone account the dropped
	// login belonged to stays linked to this person (identity.go): carried
	// to the new login unless a phone account sits at its own key. A login in
	// another agency they still administer stays, with its sessions
	// (agency_switch.go).
	carried := ""
	for k, a := range s.webAdmins {
		if a.SSO && a.Subject == claims.Sub && k != key {
			if u := s.linkedUserLocked(a); u != nil {
				carried = userKey(u.AgencyID, u.Username)
			}
			still := false
			for _, g := range agencies {
				if a.Role == "agency_admin" && a.AgencyID == g.ID && k == userKey(g.ID, username) {
					a.RoleSource, a.Agencies, still = g.Source, agencies, true
				}
			}
			if !still {
				delete(s.webAdmins, k)
			}
		}
	}
	admin = s.ssoLoginLocked(key, username, claims.Sub)
	admin.Role, admin.AgencyID, admin.MustChangePassword = role, agency, false
	admin.RoleSource, admin.Agencies = source, agencies
	if carried == "" && admin.PhoneAccount == "" && s.users[own] != nil {
		carried = own
	}
	if carried != "" && s.users[key] == nil {
		admin.PhoneAccount = carried
	}
	// A super admin and the one phone account of their name are one person
	// (sso_switch.go).
	s.autoLinkSSOLocked(admin)
	snap := *admin
	s.mu.Unlock()
	s.saveWebAdminsUnlocked()

	token := s.createWebSession(key, &snap)
	clearOIDCStateCookie(w, oidcPurposeDashboard)
	setSessionCookie(w, token)
	from, more := "", ""
	switch source {
	case roleSourcePortal:
		from = ", from TAK Portal"
	case roleSourceChosen:
		from = ", chosen on the Users page"
	}
	if others := snap.otherAgencies(); len(others) > 0 {
		more = fmt.Sprintf(", also available through the agency switcher: %q", others)
	}
	log.Printf("Web login successful (SSO): %q (role: %s%s, agency: %s%s) from %s", username, role, from, agency, more, s.clientIP(r))
	s.activityLog.Add("admin_login", username, fmt.Sprintf("Web dashboard login via SSO (role: %s%s)", role, from), agency)

	// SameSite=Strict cookies are not sent on the redirect chain that started
	// at the provider, so land on a tiny page that moves on from our own origin.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	next := signedInPage(pend.next, role)
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><meta http-equiv="refresh" content="0;url=%s"><title>Signing in…</title><a href="%s">Continue</a>`,
		htmlAttrEscape(next), htmlAttrEscape(next))
}

// oidcExchange turns the callback's code into verified ID token claims. On
// failure claims is nil, with a message for the person and one for the log.
func (s *Server) oidcExchange(r *http.Request, pend oidcPending) (claims *idClaims, userMsg, logMsg string) {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		return nil, "The sign-in service did not sign you in.", "provider error " + e
	}
	code := q.Get("code")
	if code == "" {
		return nil, "Sign-in failed. Try again.", "no code"
	}
	// A provider that cannot be used is the administrator's to fix: the
	// person is told only that, the log and the dashboard say why
	// (oidc_status.go).
	m, err := s.oidc.metadata()
	if err != nil {
		s.logOIDCProblem(err)
		return nil, oidcUnavailableText, err.Error()
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {s.oidc.cfg.RedirectURL},
		"code_verifier": {pend.verifier},
	}
	req, _ := http.NewRequest("POST", m.TokenEndpoint, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(s.oidc.cfg.ClientID), url.QueryEscape(s.oidc.cfg.ClientSecret))
	resp, err := s.oidc.client.Do(req)
	if err != nil {
		s.oidc.noteFailure(m.TokenEndpoint, err)
		s.logOIDCProblem(err)
		return nil, oidcUnavailableText, "token request: " + err.Error()
	}
	defer resp.Body.Close()
	s.oidc.noteWorking()
	var tok struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
	}
	json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&tok)
	if resp.StatusCode != 200 || tok.IDToken == "" {
		return nil, "Sign-in failed. Try again.", fmt.Sprintf("token endpoint HTTP %d %s", resp.StatusCode, tok.Error)
	}
	c, err := s.oidc.verifyIDToken(tok.IDToken, pend.nonce)
	if err != nil {
		return nil, "Sign-in failed. Try again.", err.Error()
	}
	return c, "", ""
}

func htmlAttrEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")
	return r.Replace(s)
}
