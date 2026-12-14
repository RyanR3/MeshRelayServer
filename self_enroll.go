// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Self-service phone enrolment (docs/SELF_ENROLL.md).
//
// A person who has a MeshRelay phone account opens /enroll (linked, for
// example, from a "Setup My Device" card of an identity portal), signs in
// through the organisation's single sign-on provider, and is shown their OWN
// one-time enrolment QR code: the same kind of code, with the same payload,
// expiry and single use, as the dashboard's "QR Code" button. Nothing else:
// the page gives no dashboard access and no role.
//
//   - The sign-in uses the dashboard's OIDC client and its one registered
//     redirect address (/api/oidc/callback). What a sign-in is for is kept in
//     the server's own record of it (oidcPending.purpose), never in anything
//     the browser sends, and each purpose has its own state cookie: an
//     enrolment sign-in can never end as a dashboard session, nor the reverse.
//   - The enrolment session is its own cookie (selfEnrollCookie, path
//     /enroll, HttpOnly, Secure, SameSite=Strict like the dashboard's),
//     lasts selfEnrollSessionTTL and is bound to the one phone account it was
//     matched to. Every dashboard route ignores it.
//   - Matching: only by the provider's verified subject ("sub"), through the
//     directory (directorySubjectLookup), else an external ID of source
//     selfEnrollExternalSource ("sso", set by a super admin), else (older
//     links) an external ID of source "authentik" on an account the
//     directory does not manage (no directory_managed mark). Never by a
//     name or an e-mail address. The
//     subject is kept in the enrolment session and matched again on every
//     request: the session ends when the link is removed or changed.
//   - Never for: a disabled account (or a guest of a disabled inviter),
//     guests, guest-event and radio gateway logins, server admin accounts
//     (by the phone account's role or a super admin dashboard login linked
//     to it), an agency that switched it off (Agency.NoSelfEnroll), or a
//     server with self_enroll off. With Agency.SelfEnrollFirstPhoneOnly, not
//     for an account that already has an enrolled phone.
//   - A code is only ever issued by a POST from the page itself (cross-site
//     checks and the session's token), never by loading a page, and a
//     sign-in only starts from the landing page's button (a POST with the
//     cross-site checks): a link from elsewhere cannot get anyone a code.
//   - At most selfEnrollPerHour codes per account per hour and
//     selfEnrollPerDay per day through this page; a new code ends the
//     previous unused one from this page; every code is in the activity log
//     of the account's agency, with the address it was asked from. Switching
//     the page off (server or agency), or a session's account being refused
//     later, ends the unused codes it gave.
//   - When a code from this page is used, the account's phones that are
//     online are told by a server text, and when the account already had a
//     phone, the dashboard shows a notice to super admins and the agency's
//     admins (selfEnrollNotices).

import (
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
)

const (
	selfEnrollCookie      = "meshrelay_enroll"
	selfEnrollCookiePath  = "/enroll"
	selfEnrollSessionTTL  = 10 * time.Minute
	selfEnrollSessionsMax = 5000
	selfEnrollPerHour     = 3
	selfEnrollPerDay      = 10
	// selfEnrollStartsPerAddr sign-ins may be started from one address per
	// selfEnrollStartWindow (each holds a slot shared with dashboard SSO).
	selfEnrollStartsPerAddr = 20
	selfEnrollStartWindow   = 10 * time.Minute
	selfEnrollAddrsMax      = 10000
	// selfEnrollExternalSource: the external ID source of an account a
	// super admin links by hand to the provider's subject value (identity.go).
	// The directory sync never changes such an account (directory_sync.go).
	selfEnrollExternalSource = handLinkSource
	selfEnrollCSRFHeader     = "X-Enroll-CSRF"
	// The dashboard notice about new phones of accounts that already had
	// one: at most selfEnrollNoticesMax entries, each for selfEnrollNoticeTTL.
	selfEnrollNoticesMax = 50
	selfEnrollNoticeTTL  = 7 * 24 * time.Hour
	// selfEnrollPhoneText: the server text to an account's phones online
	// when a code from the page sets up another phone for it.
	selfEnrollPhoneText = "A new phone was set up for your login from the self-service page. If this was not you, tell your administrator."
)

// directorySubjectLookup finds the phone account of a directory user by the
// provider's subject: the directory sync's own lookup (directory_sync.go).
var directorySubjectLookup = (*Server).LookupUserByDirectorySubject

// selfEnrollState: enrolment sessions and the page's own limits. In memory
// only: a restart ends every enrolment session and starts the counts again.
// Lock order: s.mu before selfEnrollState.mu, never the other way.
type selfEnrollState struct {
	mu       sync.Mutex
	sessions map[string]*enrollSession // cookie value -> session
	issued   map[string][]time.Time    // users key -> codes issued in the last day
	lastCode map[string]string         // users key -> last code issued here
	starts   map[string][]time.Time    // address (IPv6: its /64) -> sign-ins started
	// notices: phones set up with a code from the page for accounts that
	// already had a phone, newest last (selfEnrollNotices).
	notices []selfEnrollNotice
}

type enrollSession struct {
	user *UserAccount
	key  string // users key when matched; a rename or move ends the session
	// sub: the provider's subject the session was matched by, and how. It
	// is matched again on every request (selfEnrollSessionRefusal).
	sub, how string
	csrf     string
	code     string // the code this session shows
	created  time.Time
}

// selfEnrollNotice: a phone set up with a code from the page for an account
// that already had a phone (or had one online).
type selfEnrollNotice struct {
	at                 time.Time
	agency, user, from string
	devices            int    // enrolled phones the account had before
	via                string // "" = a code from the page; noticeViaInvite = a setup invite (setup_invites.go)
}

// noticeViaInvite marks a notice entry for a phone set up with a setup
// invite: listed in its own notice, setupInviteNoticeID.
const noticeViaInvite = "invite"

const (
	selfEnrollNoticeID  = "self_enroll_new_phones"
	setupInviteNoticeID = "setup_invite_new_phones"
)

// addEnrollNotice adds an entry to the dashboard notices (pruned, capped).
func (s *Server) addEnrollNotice(n selfEnrollNotice) {
	st := &s.selfEnroll
	st.mu.Lock()
	st.notices = append(pruneSelfEnrollNotices(st.notices, n.at), n)
	if len(st.notices) > selfEnrollNoticesMax {
		st.notices = append([]selfEnrollNotice(nil), st.notices[len(st.notices)-selfEnrollNoticesMax:]...)
	}
	st.mu.Unlock()
}

func (st *selfEnrollState) initLocked() {
	if st.sessions == nil {
		st.sessions = map[string]*enrollSession{}
		st.issued = map[string][]time.Time{}
		st.lastCode = map[string]string{}
		st.starts = map[string][]time.Time{}
	}
}

// --- routes -------------------------------------------------------------------

// selfEnrollPublicPath: served without a dashboard session (authMiddleware).
func selfEnrollPublicPath(p string) bool {
	return p == "/enroll" || strings.HasPrefix(p, "/enroll/")
}

func (s *Server) registerSelfEnrollRoutes(r *mux.Router, api *mux.Router) {
	h := func(f http.HandlerFunc) http.Handler { return enrollHeaders(f) }
	r.Handle("/enroll", h(s.handleEnrollLanding)).Methods("GET", "HEAD")
	// A sign-in starts only from the landing page's button (a POST); a
	// link to the start address just shows the landing page.
	r.Handle("/enroll/start", h(s.handleEnrollLanding)).Methods("GET", "HEAD")
	r.Handle("/enroll/start", h(s.handleEnrollStart)).Methods("POST")
	// Loading the code page never issues a code: its button POSTs to
	// /enroll/code/new.
	r.Handle("/enroll/code", h(s.handleEnrollCode)).Methods("GET")
	r.Handle("/enroll/code/new", h(s.handleEnrollNewCode)).Methods("POST")
	r.Handle("/enroll/signout", h(s.handleEnrollSignOut)).Methods("POST")
	r.Handle("/enroll/enroll.js", h(s.enrollAsset("enroll.js"))).Methods("GET", "HEAD")
	r.Handle("/enroll/enroll.css", h(s.enrollAsset("enroll.css"))).Methods("GET", "HEAD")
	r.Handle("/enroll/qrcode.js", h(s.enrollAsset("vendor/qrcodejs/qrcode.min.js"))).Methods("GET", "HEAD")
	r.PathPrefix("/enroll/").Handler(h(http.NotFound))
	// The agency's switch, for its admin (or a super admin naming it).
	api.HandleFunc("/my-agency/self-enroll", s.requireAdmin(s.handleGetAgencySelfEnroll)).Methods("GET")
	api.HandleFunc("/my-agency/self-enroll", s.requireAdmin(s.handleUpdateAgencySelfEnroll)).Methods("PUT")
	// New phones of accounts that already had one (super admins: all;
	// agency admins: their agency's).
	api.HandleFunc("/self-enroll/notices", s.requireAdmin(s.handleSelfEnrollNotices)).Methods("GET")
	api.HandleFunc("/self-enroll/notices/dismiss", s.requireAdmin(s.handleDismissSelfEnrollNotices)).Methods("POST")
}

// enrollCSP: the enrolment pages run only their own script files.
const enrollCSP = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"

// enrollHeaders: nothing on these pages is stored, framed or sent on as a
// referrer (the page carries a one-time code).
func enrollHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setEnrollHeaders(w)
		next.ServeHTTP(w, r)
	})
}

func setEnrollHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", enrollCSP)
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
}

func (s *Server) enrollAsset(rel string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(s.config.webDir(), filepath.FromSlash(rel)))
	}
}

// --- pages ----------------------------------------------------------------------

type enrollPage struct {
	Kind    string // what the page says (tests and the page script read it)
	Title   string
	Paras   []string
	SignIn  bool // the sign-in button (a POST form to /enroll/start)
	Code    *enrollCodeView
	Show    bool // offer the first code ("Show my code")
	Again   bool // offer a new code
	SignOut bool
	CSRF    string
}

// Referrer: the referrer policy of a page. A page with the sign-in button
// sends its own origin on that POST (same-origin), so the start can check
// where it came from; every other page sends no referrer. The failed
// sign-in page is at the provider's callback address, whose query is never
// sent on: its button's POST carries Origin "null", which the start takes
// only with Sec-Fetch-Site same-origin (enrollStartCrossSite).
func (p enrollPage) Referrer() string {
	if p.SignIn && p.Kind != "signin_failed" {
		return "same-origin"
	}
	return "no-referrer"
}

type enrollCodeView struct {
	Username, AgencyID, Token string
	Port                      int
	SPK, Fingerprint          string
	ExpiresMs                 int64
	ExpiresUTC                string
}

var enrollTmpl = template.Must(template.New("enroll").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="{{.Referrer}}">
<meta name="robots" content="noindex">
<title>MeshRelay phone setup</title>
<link rel="stylesheet" href="/style.css">
<link rel="stylesheet" href="/enroll/enroll.css">
<script src="/enroll/qrcode.js" defer></script>
<script src="/enroll/enroll.js?v=2" defer></script>
</head>
<body class="enroll-page" data-page="{{.Kind}}"{{if .CSRF}} data-csrf="{{.CSRF}}"{{end}}>
<main class="enroll-card">
<img src="/logo.png" alt="MeshRelay" class="enroll-logo">
<h1>{{.Title}}</h1>
{{range .Paras}}<p>{{.}}</p>
{{end}}{{if .SignIn}}<form method="post" action="/enroll/start" class="enroll-form"><button type="submit" class="enroll-btn">Sign in to get your phone code</button></form>
{{end}}{{with .Code}}<div id="enroll-qr" class="enroll-qr" data-username="{{.Username}}" data-agency="{{.AgencyID}}" data-code="{{.Token}}" data-port="{{.Port}}" data-spk="{{.SPK}}" data-expires="{{.ExpiresMs}}"></div>
<div id="enroll-expiry" class="qr-expiry active">One phone only. Expires at {{.ExpiresUTC}} UTC.</div>
<ol class="enroll-steps">
<li>Install MeshRelay on the phone you are setting up.</li>
<li>Open MeshRelay and choose <strong>Scan server login QR code</strong> (first start, or Settings).</li>
<li>Scan this code. It works once, for one phone.</li>
</ol>
<details class="enroll-manual">
<summary>Setting up the phone this page is open on?</summary>
<p>A phone cannot scan its own screen. Open this page on another screen and scan it, or type these into MeshRelay's Settings by hand:</p>
<dl>
<dt>Server address</dt><dd id="enroll-server"></dd>
<dt>Port</dt><dd>{{.Port}}</dd>
<dt>Agency ID</dt><dd>{{.AgencyID}}</dd>
<dt>Login username</dt><dd>{{.Username}}</dd>
<dt>Password (one-time code)</dt><dd class="enroll-mono">{{.Token}}</dd>
<dt>Server key fingerprint</dt><dd class="enroll-mono">{{.Fingerprint}}</dd>
</dl>
<p>The code works once. After the first sign-in the phone keeps its own key, and the code no longer works.</p>
</details>
{{end}}{{if or .Show .Again .SignOut}}<div class="enroll-actions">
{{if .Show}}<button type="button" id="enroll-show" class="enroll-btn">Show my code</button>
{{end}}{{if .Again}}<button type="button" id="enroll-new" class="enroll-btn">Get a new code</button>
{{end}}{{if .SignOut}}<button type="button" id="enroll-signout" class="enroll-btn enroll-btn-secondary">Sign out</button>
{{end}}</div>
<div id="enroll-msg" class="enroll-msg" role="status"></div>
{{end}}</main>
</body>
</html>
`))

func (s *Server) renderEnroll(w http.ResponseWriter, status int, p enrollPage) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Referrer-Policy", p.Referrer())
	w.WriteHeader(status)
	if err := enrollTmpl.Execute(w, p); err != nil {
		log.Printf("Self-service enrolment page: %v", err)
	}
}

// Pages that say why there is no code. One per reason; the "not set up"
// page is the same whatever the reason no account was matched.
var enrollRefusalPages = map[string]enrollPage{
	"no_sso": {Title: "Phone setup needs single sign-on",
		Paras: []string{"Self-service phone setup works only when this MeshRelay server signs people in through the organisation's single sign-on. Ask your agency administrator for a QR code."}},
	"off": {Title: "Phone setup is turned off",
		Paras: []string{"Self-service phone setup is turned off on this server. Ask your agency administrator for a QR code."}},
	"not_set_up": {Title: "Not set up yet",
		Paras: []string{"Your account is not set up for MeshRelay yet. Ask your agency administrator."}},
	"disabled": {Title: "Account disabled",
		Paras: []string{"Your MeshRelay account is disabled. Contact your administrator."}},
	"guest": {Title: "Not for guest accounts",
		Paras: []string{"Guest accounts cannot get a phone code here. Ask the person who invited you or your administrator."}},
	"gateway": {Title: "Not for radio gateways",
		Paras: []string{"This account is a radio gateway login. Its QR code comes from the dashboard."}},
	"server_admin": {Title: "Not for server admin accounts",
		Paras: []string{"Server admin accounts cannot get a phone code here. Use the dashboard."}},
	"agency_off": {Title: "Turned off for your agency",
		Paras: []string{"Your agency has turned off self-service phone setup. Ask your agency administrator for a QR code."}},
	"has_phone": {Title: "You already have a phone set up",
		Paras: []string{"This page sets up only your first phone. To set up another phone, ask your administrator for a new code."}},
	"cross_site": {Title: "Start from this page",
		Paras:  []string{"Sign-in starts only from the button on this page. Press it to continue."},
		SignIn: true},
	"busy": {Title: "Try again shortly",
		Paras: []string{"Too many sign-ins are in progress. Try again in a few minutes."}},
	"too_many_starts": {Title: "Try again shortly",
		Paras: []string{"Too many sign-ins were started from your network. Try again in a few minutes."}},
	"unreachable": {Title: "Sign-in unavailable",
		Paras: []string{oidcUnavailableText}}, // the cause is for the administrator (oidc_status.go)
}

func (s *Server) renderEnrollRefusal(w http.ResponseWriter, kind string) {
	p := enrollRefusalPages[kind]
	p.Kind = kind
	status := http.StatusForbidden
	switch kind {
	case "no_sso", "off", "unreachable":
		status = http.StatusServiceUnavailable
	case "busy", "too_many_starts":
		status = http.StatusTooManyRequests
	}
	if kind != "no_sso" && kind != "off" && kind != "busy" && kind != "too_many_starts" && kind != "unreachable" && kind != "cross_site" {
		p.Paras = append(p.Paras, "You can close this page.")
	}
	s.renderEnroll(w, status, p)
}

// logEnroll writes a line about the enrolment page, at most one per kind and
// address every logLimitGap (log_limit.go).
func (s *Server) logEnroll(kind, ip, format string, args ...interface{}) {
	s.logEvery("selfenroll|"+kind+"|"+ip, "Self-service enrolment: "+format, args...)
}

// selfEnrollAvailable: "" when the page may be used, else the refusal kind.
func (s *Server) selfEnrollAvailable() string {
	if s.oidc == nil {
		return "no_sso"
	}
	s.mu.RLock()
	on := s.config.SelfEnroll
	s.mu.RUnlock()
	if !on {
		return "off"
	}
	return ""
}

func (s *Server) handleEnrollLanding(w http.ResponseWriter, r *http.Request) {
	if kind := s.selfEnrollAvailable(); kind != "" {
		s.renderEnrollRefusal(w, kind)
		return
	}
	s.renderEnroll(w, http.StatusOK, enrollPage{Kind: "landing", Title: "Set up MeshRelay on your phone",
		Paras:  []string{"Sign in with your organisation account to get a one-time QR code for the MeshRelay app. Scan it with the phone you are setting up."},
		SignIn: true})
}

// handleEnrollStart: POST from the landing page's button. A request from
// another site (or one that cannot show it came from this page) is shown
// the landing page again instead of starting a sign-in.
func (s *Server) handleEnrollStart(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	if kind := s.selfEnrollAvailable(); kind != "" {
		s.renderEnrollRefusal(w, kind)
		return
	}
	ip := s.clientIP(r)
	if s.enrollStartCrossSite(r) {
		s.logEnroll("cross-site", ip, "sign-in start from another site refused (from %s)", ip)
		s.renderEnrollRefusal(w, "cross_site")
		return
	}
	if !s.selfEnroll.allowStart(ip, time.Now()) {
		s.logEnroll("starts", ip, "too many sign-ins started from %s", ip)
		s.renderEnrollRefusal(w, "too_many_starts")
		return
	}
	if err := s.oidcBegin(w, r, oidcPurposeEnroll, ""); err != nil {
		s.logOIDCProblem(err)
		s.logEnroll("unreachable", ip, "sign-in from %s not started: single sign-on is not available (the SSO: line says why)", ip)
		s.renderEnrollRefusal(w, "unreachable")
	}
}

// enrollStartCrossSite: the start request did not come from this server's
// own page. The browser's Sec-Fetch-Site says so (cross-site or same-site:
// another host under the same domain is another site here too), or its
// Origin names another host. Origin "null" (a page with no referrer) passes
// only when Sec-Fetch-Site says same-origin. A browser that sends neither
// header is old enough to send nothing a site could forge across origins.
func (s *Server) enrollStartCrossSite(r *http.Request) bool {
	site := strings.ToLower(r.Header.Get("Sec-Fetch-Site"))
	if site == "cross-site" || site == "same-site" {
		return true
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		if origin == "null" {
			return site != "same-origin"
		}
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" || !s.isOwnHost(r, u.Host) {
			return true
		}
	}
	return false
}

// startKey: the address a start is counted against: an IPv4 address, or
// the /64 of an IPv6 address (one subscriber usually holds a whole /64).
func startKey(ip string) string {
	p := net.ParseIP(ip)
	if p == nil || p.To4() != nil {
		return ip
	}
	return p.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// allowStart counts a sign-in started from ip.
func (st *selfEnrollState) allowStart(ip string, now time.Time) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.initLocked()
	ip = startKey(ip)
	if _, known := st.starts[ip]; !known && len(st.starts) >= selfEnrollAddrsMax {
		for a, ts := range st.starts {
			if len(ts) == 0 || now.Sub(ts[len(ts)-1]) > selfEnrollStartWindow {
				delete(st.starts, a)
			}
		}
		// Still full: the address heard from least recently makes room, so
		// many addresses cannot lock everyone else out.
		for len(st.starts) >= selfEnrollAddrsMax {
			oldest, at := "", time.Time{}
			for a, ts := range st.starts {
				var last time.Time
				if len(ts) > 0 {
					last = ts[len(ts)-1]
				}
				if oldest == "" || last.Before(at) {
					oldest, at = a, last
				}
			}
			delete(st.starts, oldest)
		}
	}
	ts := keepSince(st.starts[ip], now.Add(-selfEnrollStartWindow))
	if len(ts) >= selfEnrollStartsPerAddr {
		st.starts[ip] = ts
		return false
	}
	st.starts[ip] = append(ts, now)
	return true
}

// keepSince drops the times before t (times are in order).
func keepSince(ts []time.Time, t time.Time) []time.Time {
	i := 0
	for i < len(ts) && ts[i].Before(t) {
		i++
	}
	return append([]time.Time(nil), ts[i:]...)
}

// enrollOIDCFail ends an enrolment sign-in that failed at the provider or in
// its checks, on the enrolment page (never the dashboard's sign-in page).
func (s *Server) enrollOIDCFail(w http.ResponseWriter, r *http.Request, userMsg, logMsg string) {
	ip := s.clientIP(r)
	s.logEnroll("signin", ip, "sign-in refused from %s: %q", ip, logMsg)
	setEnrollHeaders(w)
	clearOIDCStateCookie(w, oidcPurposeEnroll)
	s.renderEnroll(w, http.StatusBadRequest, enrollPage{Kind: "signin_failed", Title: "Sign-in did not work",
		Paras: []string{userMsg}, SignIn: true})
}

// finishEnrollSignIn completes an enrolment sign-in (its state and cookie
// already checked by handleOIDCCallback): verifies the provider's answer,
// matches the person to a phone account and opens an enrolment session.
// It never touches dashboard accounts or sessions.
func (s *Server) finishEnrollSignIn(w http.ResponseWriter, r *http.Request, pend oidcPending) {
	setEnrollHeaders(w)
	claims, userMsg, logMsg := s.oidcExchange(r, pend)
	if claims == nil {
		s.enrollOIDCFail(w, r, userMsg, logMsg)
		return
	}
	clearOIDCStateCookie(w, oidcPurposeEnroll)
	ip := s.clientIP(r)
	if kind := s.selfEnrollAvailable(); kind != "" {
		s.renderEnrollRefusal(w, kind)
		return
	}
	u, key, how := s.matchSelfEnrollAccount(claims.Sub, ip)
	if u == nil {
		s.renderEnrollRefusal(w, "not_set_up")
		return
	}
	s.mu.RLock()
	kind := s.selfEnrollRefusalLocked(u, key)
	if kind == "" && s.firstPhoneOnlyRefusedLocked(u) {
		kind = "has_phone"
	}
	name, agency := u.Username, u.AgencyID
	s.mu.RUnlock()
	if kind != "" {
		s.logEnroll("refused-"+kind, ip, "refused for %q [%s] (%s) from %s", name, agency, kind, ip)
		s.renderEnrollRefusal(w, kind)
		return
	}
	token, csrf := randomURLToken(32), randomURLToken(24)
	now := time.Now()
	st := &s.selfEnroll
	st.mu.Lock()
	st.initLocked()
	for t, es := range st.sessions {
		if now.Sub(es.created) > selfEnrollSessionTTL {
			delete(st.sessions, t)
		}
	}
	full := len(st.sessions) >= selfEnrollSessionsMax
	if !full {
		st.sessions[token] = &enrollSession{user: u, key: key, sub: claims.Sub, how: how, csrf: csrf, created: now}
	}
	st.mu.Unlock()
	if full {
		s.logEnroll("busy", ip, "too many enrolment sessions open; refused %q [%s]", name, agency)
		s.renderEnrollRefusal(w, "busy")
		return
	}
	log.Printf("Self-service enrolment: %q [%s] signed in (matched by %s) from %s", name, agency, how, ip)
	http.SetCookie(w, &http.Cookie{Name: selfEnrollCookie, Value: token, Path: selfEnrollCookiePath,
		MaxAge: int(selfEnrollSessionTTL / time.Second), HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
	// SameSite=Strict cookies are not sent on the redirect chain that began
	// at the provider: move on from a page of our own origin.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, `<!doctype html><meta charset="utf-8"><meta name="referrer" content="no-referrer"><meta http-equiv="refresh" content="0;url=/enroll/code"><title>Signing in</title><a href="/enroll/code">Continue</a>`)
}

// subjectAccountKey: the users key of the phone account linked to the
// provider's subject sub, and how it is linked: through the directory, else
// an external ID of source selfEnrollExternalSource, else (links made before
// that source existed) an external ID of the sync's source "authentik" on an
// account without the directory_managed mark (one with the mark is found
// through the directory, or not at all). Only the verified subject links a
// person to an account, never a name or an e-mail address. Call without s.mu
// held.
func (s *Server) subjectAccountKey(sub string) (key, how string, ok bool) {
	if strings.TrimSpace(sub) == "" {
		return "", "", false
	}
	agency, name, ok := directorySubjectLookup(s, sub)
	how = "directory"
	if !ok {
		agency, name, ok = s.LookupUserByExternalID(selfEnrollExternalSource, sub)
		how = "external ID"
	}
	if !ok {
		// An older hand link: the sync's source without the directory's
		// mark (an account the directory manages is found above, or not
		// at all).
		s.mu.RLock()
		if u := s.userByExternalIDLocked(dirSyncUserSource, sub); u != nil && !dirManaged(u) {
			agency, name, ok = u.AgencyID, u.Username, true
		}
		s.mu.RUnlock()
	}
	if !ok {
		return "", "", false
	}
	return userKey(agency, name), how, true
}

// matchSelfEnrollAccount finds the signed-in person's phone account by the
// provider's subject (see the top of this file). how says which link
// matched. Whatever the reason nothing matched, the caller shows the same
// "not set up" page.
func (s *Server) matchSelfEnrollAccount(sub, ip string) (u *UserAccount, key, how string) {
	key, how, ok := s.subjectAccountKey(sub)
	if !ok {
		s.logEnroll("unknown", ip, "no account is linked to the signed-in person (from %s)", ip)
		return nil, "", ""
	}
	s.mu.RLock()
	u = s.users[key]
	s.mu.RUnlock()
	if u == nil {
		s.logEnroll("unknown", ip, "the account linked to the signed-in person is gone (from %s)", ip)
		return nil, "", ""
	}
	return u, key, how
}

// selfEnrollRefusalLocked: "" when account u (at users key) may get a code
// from the page now, else the refusal kind. Caller holds s.mu.
func (s *Server) selfEnrollRefusalLocked(u *UserAccount, key string) string {
	if s.oidc == nil {
		return "no_sso"
	}
	if !s.config.SelfEnroll {
		return "off"
	}
	if s.users[key] != u {
		return "not_set_up" // deleted, renamed or moved since
	}
	if s.userDisabledLocked(u) {
		return "disabled"
	}
	if u.GuestExpiresAt != nil || strings.HasPrefix(u.AgencyID, "event-") {
		return "guest"
	}
	for _, ev := range s.guestEvents {
		if ev.Username == u.Username && ev.AgencyID == u.AgencyID {
			return "guest"
		}
	}
	for _, b := range s.lmrBridges {
		if userKey(b.ownerAgency(), b.Username) == key {
			return "gateway"
		}
	}
	if u.Role == "super_admin" || s.superAdminLoginOfLocked(u) {
		return "server_admin"
	}
	if a := s.agencies[u.AgencyID]; a == nil || a.NoSelfEnroll {
		return "agency_off"
	}
	return ""
}

// superAdminLoginOfLocked: a super admin dashboard login (with a password
// or single sign-on) belongs to phone account u (identity.go). Its phone
// is a server admin's phone whatever the phone account's own role. Caller
// holds s.mu.
func (s *Server) superAdminLoginOfLocked(u *UserAccount) bool {
	if _, a := s.dashboardLoginLocked(u); a != nil && a.Role == "super_admin" {
		return true
	}
	if s.ssoSuperAdminOfLocked(u) != nil { // sso_switch.go
		return true
	}
	for _, k := range s.adminKeysForUserLocked(u) {
		if a := s.webAdmins[k]; a != nil && a.Role == "super_admin" {
			return true
		}
	}
	return false
}

// firstPhoneOnlyRefusedLocked: u's agency lets the page set up a first
// phone only, and u already has an enrolled phone. Caller holds s.mu.
func (s *Server) firstPhoneOnlyRefusedLocked(u *UserAccount) bool {
	a := s.agencies[u.AgencyID]
	return a != nil && a.SelfEnrollFirstPhoneOnly && len(u.Devices) > 0
}

// --- the enrolment session --------------------------------------------------------

// enrollSessionFor returns the request's enrolment session and its cookie
// value, or nil when there is none or it has ended.
func (s *Server) enrollSessionFor(r *http.Request) (*enrollSession, string) {
	c, err := r.Cookie(selfEnrollCookie)
	if err != nil || c.Value == "" {
		return nil, ""
	}
	st := &s.selfEnroll
	st.mu.Lock()
	defer st.mu.Unlock()
	es := st.sessions[c.Value]
	if es == nil {
		return nil, ""
	}
	if time.Since(es.created) > selfEnrollSessionTTL {
		delete(st.sessions, c.Value)
		return nil, ""
	}
	return es, c.Value
}

func (s *Server) endEnrollSession(w http.ResponseWriter, cookie string) {
	st := &s.selfEnroll
	st.mu.Lock()
	if st.sessions != nil {
		delete(st.sessions, cookie)
	}
	st.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: selfEnrollCookie, Value: "", Path: selfEnrollCookiePath,
		MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode})
}

// enrollSessionRefusal checks the session again on every request: its
// subject must still be linked to the same account (a link removed or
// changed ends it), and the account must still be allowed. A refusal ends
// the session and the unused code it shows.
func (s *Server) enrollSessionRefusal(w http.ResponseWriter, es *enrollSession, cookie string) string {
	kind := ""
	if key, _, ok := s.subjectAccountKey(es.sub); !ok || key != es.key {
		kind = "not_set_up"
	}
	if kind == "" {
		s.mu.RLock()
		kind = s.selfEnrollRefusalLocked(es.user, es.key)
		s.mu.RUnlock()
	}
	if kind == "" {
		return ""
	}
	s.mu.Lock()
	s.selfEnroll.mu.Lock()
	code := es.code
	es.code = ""
	s.selfEnroll.mu.Unlock()
	s.dropSelfServiceCodeLocked(code)
	s.mu.Unlock()
	s.endEnrollSession(w, cookie)
	return kind
}

// dropSelfServiceCodeLocked ends code if it is an unused code from the
// page. Caller holds s.mu for writing.
func (s *Server) dropSelfServiceCodeLocked(code string) {
	if et := s.enrollmentTokens[code]; code != "" && et != nil && et.selfService && et.UsedAt.IsZero() {
		delete(s.enrollmentTokens, code)
	}
}

// dropSelfServiceCodesLocked ends every unused code from the page of
// agency (every agency when ""): the page was switched off. Returns how
// many. Caller holds s.mu for writing.
func (s *Server) dropSelfServiceCodesLocked(agency string) int {
	n := 0
	for t, et := range s.enrollmentTokens {
		if et.selfService && et.UsedAt.IsZero() && (agency == "" || et.AgencyID == agency) {
			delete(s.enrollmentTokens, t)
			n++
		}
	}
	return n
}

// enrollCodeState says what became of a code: "live", "used" or "gone"
// (expired, or replaced by a newer one). Caller holds s.mu.
func (s *Server) enrollCodeStateLocked(code string, now time.Time) (string, *EnrollmentToken) {
	et := s.enrollmentTokens[code]
	switch {
	case code == "" || et == nil:
		return "gone", nil
	case !et.UsedAt.IsZero():
		return "used", et
	case now.After(et.ExpiresAt):
		return "gone", et
	}
	return "live", et
}

// codeLimitLocked returns the account's codes from the page in the last
// day, and a message for the person when it may have no more now. Caller
// holds st.mu.
func (st *selfEnrollState) codeLimitLocked(key string, now time.Time) ([]time.Time, string) {
	st.initLocked()
	times := keepSince(st.issued[key], now.Add(-24*time.Hour))
	hour := 0
	for _, t := range times {
		if now.Sub(t) < time.Hour {
			hour++
		}
	}
	if hour < selfEnrollPerHour && len(times) < selfEnrollPerDay {
		return times, ""
	}
	var next time.Time
	if len(times) >= selfEnrollPerDay {
		next = times[len(times)-selfEnrollPerDay].Add(24 * time.Hour)
	} else {
		next = times[len(times)-selfEnrollPerHour].Add(time.Hour)
	}
	wait := next.Sub(now).Round(time.Minute)
	if wait < time.Minute {
		wait = time.Minute
	}
	return times, fmt.Sprintf("You have asked for %d codes in the last hour or %d today, the most this page gives. Try again in %s, or ask your agency administrator.",
		selfEnrollPerHour, selfEnrollPerDay, wait)
}

// issueSelfEnrollCode gives the session's account a new one-time code,
// within the page's limits. Only a checked POST from the page comes here.
// refusal is a message for the person when no code was issued.
func (s *Server) issueSelfEnrollCode(es *enrollSession, ip string) (refusal string) {
	if key, _, ok := s.subjectAccountKey(es.sub); !ok || key != es.key {
		return enrollRefusalPages["not_set_up"].Paras[0]
	}
	now := time.Now()
	st := &s.selfEnroll
	s.mu.Lock()
	kind := s.selfEnrollRefusalLocked(es.user, es.key)
	if kind == "" && s.firstPhoneOnlyRefusedLocked(es.user) {
		kind = "has_phone"
	}
	if kind != "" {
		s.mu.Unlock()
		return enrollRefusalPages[kind].Paras[0]
	}
	name, agency := es.user.Username, es.user.AgencyID
	st.mu.Lock()
	times, msg := st.codeLimitLocked(es.key, now)
	if msg != "" {
		st.issued[es.key] = times
		st.mu.Unlock()
		s.mu.Unlock()
		s.logEnroll("limit", ip, "code limit reached for %q [%s] (from %s)", name, agency, ip)
		return msg
	}
	// A new code ends the previous unused one from this page (a used one is
	// left to finish its sign-in; its phone keeps its key either way).
	s.dropSelfServiceCodeLocked(st.lastCode[es.key])
	token := s.newEnrollmentTokenLocked(name, agency, now)
	if token == "" {
		st.mu.Unlock()
		s.mu.Unlock()
		return "A code could not be made. Try again."
	}
	s.enrollmentTokens[token].selfService = true
	st.issued[es.key] = append(times, now)
	st.lastCode[es.key] = token
	es.code = token
	st.mu.Unlock()
	s.mu.Unlock()
	log.Printf("Self-service enrolment code issued for %q [%s] from %s", name, agency, ip)
	s.activityLog.Add("self_enroll", name, fmt.Sprintf("Self-service enrolment code issued for %s [%s] from %s", name, agency, ip), agency)
	return ""
}

// handleEnrollCode shows the session's code while it is live, or what became
// of it. It never issues one: without a code the page offers "Show my
// code", a POST to /enroll/code/new (a link from another site that ends up
// here therefore gets nobody a code, and ends nobody's code).
func (s *Server) handleEnrollCode(w http.ResponseWriter, r *http.Request) {
	es, cookie := s.enrollSessionFor(r)
	if es == nil {
		http.Redirect(w, r, "/enroll", http.StatusFound)
		return
	}
	if kind := s.enrollSessionRefusal(w, es, cookie); kind != "" {
		s.renderEnrollRefusal(w, kind)
		return
	}
	st := &s.selfEnroll
	st.mu.Lock()
	code := es.code
	st.mu.Unlock()
	now := time.Now()
	s.mu.RLock()
	state, et := s.enrollCodeStateLocked(code, now)
	firstOnly := s.firstPhoneOnlyRefusedLocked(es.user)
	name, agency := es.user.Username, es.user.AgencyID
	var view *enrollCodeView
	if state == "live" {
		view = &enrollCodeView{Username: et.Username, AgencyID: et.AgencyID, Token: et.Token,
			Port: s.config.PTTPort, ExpiresMs: et.ExpiresAt.UnixMilli(),
			ExpiresUTC: et.ExpiresAt.UTC().Format("15:04")}
	}
	s.mu.RUnlock()
	signedIn := fmt.Sprintf("Signed in as %s (agency %s).", name, agency)
	if code == "" {
		if firstOnly {
			s.endEnrollSession(w, cookie)
			s.renderEnrollRefusal(w, "has_phone")
			return
		}
		st.mu.Lock()
		_, msg := st.codeLimitLocked(es.key, now)
		st.mu.Unlock()
		if msg != "" {
			s.renderEnroll(w, http.StatusTooManyRequests, enrollPage{Kind: "limit", Title: "No new code right now",
				Paras: []string{msg}, SignOut: true, CSRF: es.csrf})
			return
		}
		s.renderEnroll(w, http.StatusOK, enrollPage{Kind: "ready", Title: "Get your MeshRelay phone code",
			Paras: []string{signedIn, fmt.Sprintf("Have the phone you are setting up at hand, then press Show my code. The code works once, for %d minutes.",
				int(enrollTokenLife/time.Minute))},
			Show: true, SignOut: true, CSRF: es.csrf})
		return
	}
	switch state {
	case "used":
		more := "Need to set up another phone? Get a new code."
		if firstOnly {
			more = "To set up another phone, ask your administrator for a new code."
		}
		s.renderEnroll(w, http.StatusOK, enrollPage{Kind: "used", Title: "Your phone is set up",
			Paras: []string{"This code has been used: the phone that scanned it signs in with its own key now. " + more},
			Again: !firstOnly, SignOut: true, CSRF: es.csrf})
		return
	case "gone":
		more := "Get a new code to set up your phone."
		if firstOnly {
			more = "Your account has a phone set up now: to set up another one, ask your administrator for a new code."
		}
		s.renderEnroll(w, http.StatusOK, enrollPage{Kind: "expired", Title: "This code has ended",
			Paras: []string{"This code expired or was replaced by a newer one. " + more},
			Again: !firstOnly, SignOut: true, CSRF: es.csrf})
		return
	}
	if view.Port == 0 {
		view.Port = 5000
	}
	if pub := s.identityPublic(); pub != nil {
		view.SPK = hex.EncodeToString(pub)
		fp := strings.ToUpper(s.identityFingerprint())
		var groups []string
		for i := 0; i < len(fp); i += 4 {
			groups = append(groups, fp[i:min(i+4, len(fp))])
		}
		view.Fingerprint = strings.Join(groups, " ")
	}
	s.renderEnroll(w, http.StatusOK, enrollPage{Kind: "code", Title: "Your MeshRelay phone code",
		Paras: []string{fmt.Sprintf("Signed in as %s (agency %s).", view.Username, view.AgencyID)},
		Code:  view, Again: !firstOnly, SignOut: true, CSRF: es.csrf})
}

// enrollPostCheck applies the dashboard's cross-site rules to the page's
// POSTs, and the session's own token (sent by enroll.js in a header).
func (s *Server) enrollPostCheck(w http.ResponseWriter, r *http.Request, es *enrollSession) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	w.Header().Set("Content-Type", "application/json")
	if why := s.crossSiteReason(r); why != "" {
		writeJSONError(w, http.StatusForbidden, why)
		return false
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeJSONError(w, http.StatusForbidden, "send JSON with Content-Type: application/json")
		return false
	}
	if es == nil {
		writeJSONError(w, http.StatusUnauthorized, "your sign-in has ended; sign in again")
		return false
	}
	got := r.Header.Get(selfEnrollCSRFHeader)
	if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(es.csrf)) != 1 {
		writeJSONError(w, http.StatusForbidden, "this page is out of date; reload it")
		return false
	}
	return true
}

// handleEnrollNewCode: "Show my code" and "Get a new code" (the only way a
// code is issued).
func (s *Server) handleEnrollNewCode(w http.ResponseWriter, r *http.Request) {
	es, cookie := s.enrollSessionFor(r)
	if !s.enrollPostCheck(w, r, es) {
		return
	}
	if kind := s.enrollSessionRefusal(w, es, cookie); kind != "" {
		writeJSONError(w, http.StatusForbidden, enrollRefusalPages[kind].Paras[0])
		return
	}
	if msg := s.issueSelfEnrollCode(es, s.clientIP(r)); msg != "" {
		writeJSONError(w, http.StatusTooManyRequests, msg)
		return
	}
	w.Write([]byte(`{"status":"ok"}`))
}

// handleEnrollSignOut ends the enrolment session; the code it shows, if not
// used yet, ends with it. The cross-site checks come first, with or
// without a session.
func (s *Server) handleEnrollSignOut(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	w.Header().Set("Content-Type", "application/json")
	if why := s.crossSiteReason(r); why != "" {
		writeJSONError(w, http.StatusForbidden, why)
		return
	}
	es, cookie := s.enrollSessionFor(r)
	if es == nil {
		s.endEnrollSession(w, "")
		w.Write([]byte(`{"status":"ok"}`))
		return
	}
	if !s.enrollPostCheck(w, r, es) {
		return
	}
	s.mu.Lock()
	s.selfEnroll.mu.Lock()
	code := es.code
	es.code = ""
	s.selfEnroll.mu.Unlock()
	s.dropSelfServiceCodeLocked(code)
	s.mu.Unlock()
	s.endEnrollSession(w, cookie)
	w.Write([]byte(`{"status":"ok"}`))
}

// --- the agency's switches (dashboard) -------------------------------------------------

func (s *Server) handleGetAgencySelfEnroll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	agencyID, isSuper := s.callerAgency(r)
	if isSuper {
		if q := r.URL.Query().Get("agency"); q != "" {
			agencyID = q
		}
	}
	s.mu.RLock()
	a := s.agencies[agencyID]
	enabled := a != nil && !a.NoSelfEnroll
	firstOnly := a != nil && a.SelfEnrollFirstPhoneOnly
	serverOn := s.config.SelfEnroll
	s.mu.RUnlock()
	if a == nil {
		writeJSONError(w, http.StatusNotFound, "agency not found")
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"agency_id":         agencyID,
		"enabled":           enabled,
		"first_phone_only":  firstOnly,
		"server_enabled":    serverOn,
		"sso_configured":    s.oidc != nil,
		"sso_problem":       ssoProblemFor(s.oidc, isSuper),
		"codes_per_hour":    selfEnrollPerHour,
		"codes_per_day":     selfEnrollPerDay,
		"session_minutes":   int(selfEnrollSessionTTL / time.Minute),
		"code_life_minutes": int(enrollTokenLife / time.Minute),
	})
}

// handleUpdateAgencySelfEnroll sets the agency's switches: enabled (the
// page for its members) and first_phone_only (the page sets up an
// account's first phone only). Either or both. Switching the page off ends
// the unused codes it gave the agency's members.
func (s *Server) handleUpdateAgencySelfEnroll(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	agencyID, isSuper := s.callerAgency(r)
	var req struct {
		AgencyID       *string `json:"agency_id"` // super_admin only
		Enabled        *bool   `json:"enabled"`
		FirstPhoneOnly *bool   `json:"first_phone_only"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil ||
		(req.Enabled == nil && req.FirstPhoneOnly == nil) {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if isSuper && req.AgencyID != nil && *req.AgencyID != "" {
		agencyID = *req.AgencyID
	}
	s.mu.Lock()
	a := s.agencies[agencyID]
	var err error
	dropped := 0
	if a != nil {
		if req.Enabled != nil {
			a.NoSelfEnroll = !*req.Enabled
			if a.NoSelfEnroll {
				dropped = s.dropSelfServiceCodesLocked(agencyID)
			}
		}
		if req.FirstPhoneOnly != nil {
			a.SelfEnrollFirstPhoneOnly = *req.FirstPhoneOnly
		}
		err = s.saveAgencies() // under the lock: it iterates s.agencies
	}
	s.mu.Unlock()
	if a == nil {
		writeJSONError(w, http.StatusNotFound, "agency not found")
		return
	}
	if err != nil {
		log.Printf("Saving agencies: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "the setting was applied but could not be saved")
		return
	}
	who := ""
	if sess := s.getSession(r); sess != nil {
		who = sess.Username
	}
	onOff := func(b bool) string {
		if b {
			return "on"
		}
		return "off"
	}
	if req.Enabled != nil {
		log.Printf("Self-service phone enrolment for agency %s turned %s by %q (%d unused codes ended)", agencyID, onOff(*req.Enabled), who, dropped)
		s.activityLog.Add("auth_toggle", who, fmt.Sprintf("Self-service phone enrolment turned %s for agency %s", onOff(*req.Enabled), agencyID), agencyID)
	}
	if req.FirstPhoneOnly != nil {
		log.Printf("Self-service phone enrolment first phone only for agency %s turned %s by %q", agencyID, onOff(*req.FirstPhoneOnly), who)
		s.activityLog.Add("auth_toggle", who, fmt.Sprintf("Self-service phone setup for first phones only turned %s for agency %s", onOff(*req.FirstPhoneOnly), agencyID), agencyID)
	}
	w.Write([]byte(`{"status":"ok"}`))
}

// selfEnrollConfigChangedLocked runs after POST /api/config changed the
// server's settings (config_api.go): the page switched off ends every
// unused code it gave. Caller holds s.mu for writing.
func (s *Server) selfEnrollConfigChangedLocked() {
	if !s.config.SelfEnroll {
		if n := s.dropSelfServiceCodesLocked(""); n > 0 {
			log.Printf("Self-service enrolment switched off: %d unused codes from the page ended", n)
		}
	}
}

// --- a code from the page used (phone sign-in) ---------------------------------------

// selfEnrollCodeUsedLocked runs when a code from the page first signs in a
// phone (completeSignInLocked, server.go). The account's other phones that
// are online get a server text, and when the account already had a phone
// (enrolled, or online), the dashboard notice lists it. addr is the new
// phone's address; hadDevices the account's enrolled phones before it.
// Caller holds s.mu for writing.
func (s *Server) selfEnrollCodeUsedLocked(u *UserAccount, addr *net.UDPAddr, hadDevices int) {
	key := userKey(u.AgencyID, u.Username)
	told := map[string]bool{}
	s.eachClientOfLocked(map[string]bool{u.AgencyID: true}, func(c *Client) {
		if c.Addr == nil || !strings.EqualFold(c.Account, key) || c.Addr.String() == addr.String() || told[c.Addr.String()] {
			return
		}
		told[c.Addr.String()] = true
		s.sendPacket(SerializeTextPacket(&TextMessagePacket{Sender: "Server", Recipient: c.Username,
			Content: selfEnrollPhoneText, Timestamp: time.Now().UnixMilli()}), c.Addr)
	})
	from := addr.IP.String()
	if hadDevices == 0 && len(told) == 0 {
		return
	}
	s.addEnrollNotice(selfEnrollNotice{at: time.Now(), agency: u.AgencyID, user: u.Username, from: from, devices: hadDevices})
	log.Printf("Self-service enrolment: another phone set up for %q [%s] from %s (it had %d enrolled, %d online were told)",
		u.Username, u.AgencyID, from, hadDevices, len(told))
	s.activityLog.Add("self_enroll", u.Username, fmt.Sprintf("Another phone set up for %s [%s] with a self-service code from %s (the account already had a phone)",
		u.Username, u.AgencyID, from), u.AgencyID)
}

// pruneSelfEnrollNotices drops the entries older than selfEnrollNoticeTTL.
func pruneSelfEnrollNotices(ns []selfEnrollNotice, now time.Time) []selfEnrollNotice {
	i := 0
	for i < len(ns) && now.Sub(ns[i].at) > selfEnrollNoticeTTL {
		i++
	}
	return ns[i:]
}

// selfEnrollNoticeFor: the dashboard notice for a super admin (every agency)
// or an agency's admin (agency), or nil when there is nothing to show.
func (s *Server) selfEnrollNoticeFor(agency string, super bool) *securityNotice {
	lines := s.enrollNoticeLines(agency, super, "")
	if len(lines) == 0 {
		return nil
	}
	return &securityNotice{
		ID:    selfEnrollNoticeID,
		Title: "Phones added through the self-service page",
		Text: "A code from the self-service phone page set up another phone for these accounts, which already had one. " +
			"Their phones that were online got a text about it. If one was not expected, sign out that account's phones " +
			"(Sign out phones on the Users page) and ask the person. Entries are kept for 7 days.",
		Action: "dismiss_self_enroll",
		Paths:  lines,
	}
}

// setupInviteNoticeFor: the same for phones set up with a setup invite on
// accounts that already had an enrolled phone (setup_invites.go).
func (s *Server) setupInviteNoticeFor(agency string, super bool) *securityNotice {
	lines := s.enrollNoticeLines(agency, super, noticeViaInvite)
	if len(lines) == 0 {
		return nil
	}
	return &securityNotice{
		ID:    setupInviteNoticeID,
		Title: "Phones added with a setup invite",
		Text: "A setup invite set up another phone for these accounts, which already had one. If one was not expected, " +
			"sign out that account's phones (Sign out phones on the Users page) and ask the person. Entries are kept for 7 days.",
		Action: "dismiss_self_enroll",
		Paths:  lines,
	}
}

// enrollNoticeLines: the notice entries of kind via the caller sees,
// newest first.
func (s *Server) enrollNoticeLines(agency string, super bool, via string) []string {
	st := &s.selfEnroll
	st.mu.Lock()
	defer st.mu.Unlock()
	st.notices = pruneSelfEnrollNotices(st.notices, time.Now())
	var lines []string
	for i := len(st.notices) - 1; i >= 0; i-- { // newest first
		n := st.notices[i]
		if (!super && n.agency != agency) || n.via != via {
			continue
		}
		had := "it had a phone online"
		if n.devices == 1 {
			had = "it had 1 phone set up"
		} else if n.devices > 1 {
			had = fmt.Sprintf("it had %d phones set up", n.devices)
		}
		lines = append(lines, fmt.Sprintf("%s UTC: %s [%s], from %s (%s)", n.at.UTC().Format("2006-01-02 15:04"), n.user, n.agency, n.from, had))
	}
	return lines
}

// GET /api/self-enroll/notices: {"notices": [...]} (admins).
func (s *Server) handleSelfEnrollNotices(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	agency, super := s.callerAgency(r)
	notices := []securityNotice{}
	if n := s.selfEnrollNoticeFor(agency, super); n != nil {
		notices = append(notices, *n)
	}
	if n := s.setupInviteNoticeFor(agency, super); n != nil {
		notices = append(notices, *n)
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"notices": notices})
}

// POST /api/self-enroll/notices/dismiss {"id": notice id}: removes the
// entries of that notice the caller sees (a super admin: all; an agency
// admin: their agency's). No id: both notices.
func (s *Server) handleDismissSelfEnrollNotices(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	agency, super := s.callerAgency(r)
	if !super && agency == "" {
		writeJSONError(w, http.StatusForbidden, "admin access required")
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req) // an empty body: both
	st := &s.selfEnroll
	st.mu.Lock()
	kept := st.notices[:0:0]
	gone := 0
	for _, n := range st.notices {
		mine := req.ID == "" || (req.ID == setupInviteNoticeID) == (n.via == noticeViaInvite)
		if mine && (super || n.agency == agency) {
			gone++
			continue
		}
		kept = append(kept, n)
	}
	st.notices = kept
	st.mu.Unlock()
	who := ""
	if sess := s.getSession(r); sess != nil {
		who = sess.Username
	}
	if gone > 0 {
		log.Printf("Self-service enrolment notice: %d entries dismissed by %q", gone, who)
	}
	w.Write([]byte(`{"status":"ok"}`))
}

func init() {
	// The server-wide switch, set by a super admin (config_api.go).
	configEditable["self_enroll"] = setBool(func(c *Config) *bool { return &c.SelfEnroll })
}
