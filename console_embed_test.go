package main

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	ceMap   = "https://map.example.org"
	ceOther = "https://other.example.org"
)

func TestParseConsoleOrigin(t *testing.T) {
	good := map[string]string{
		"https://map.example.org":      "https://map.example.org",
		"HTTPS://Map.Example.ORG":      "https://map.example.org",
		"https://map.example.org:443":  "https://map.example.org",
		"https://map.example.org:8443": "https://map.example.org:8443",
		"https://192.0.2.7:9000":       "https://192.0.2.7:9000",
		"https://[2001:DB8::1]:9000":   "https://[2001:db8::1]:9000",
		"http://localhost:8080":        "http://localhost:8080",
		"http://localhost:80":          "http://localhost",
		"http://127.0.0.1:5173":        "http://127.0.0.1:5173",
		"http://[::1]:5173":            "http://[::1]:5173",
	}
	for in, want := range good {
		if got, err := parseConsoleOrigin(in); err != nil || got != want {
			t.Errorf("%q: %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "*", "null", "map.example.org", "//map.example.org", "https://", "https:map.example.org",
		"https://*.example.org", "https://map.example.org/", "https://map.example.org/panel",
		"https://map.example.org?x=1", "https://map.example.org?", "https://map.example.org#a", "https://map.example.org#",
		"https://user@map.example.org", "https://map.example.org:", "https://map.example.org:0", "https://map.example.org:99999",
		"https://map.example.org:x", "https://map example.org", "https://.example.org", "https://m\u00e4p.example.org",
		"http://map.example.org", "http://localhost.example.org", "http://192.0.2.7", "ws://map.example.org", "file:///tmp",
		"https://map.example.org,https://other.example.org",
	} {
		if got, err := parseConsoleOrigin(in); err == nil {
			t.Errorf("%q taken as %q", in, got)
		}
	}
}

func TestLoadConsoleOrigins(t *testing.T) {
	list := func(s *Server) string {
		s.loadConsoleOrigins()
		var out []string
		for o := range s.consoleOrigins {
			out = append(out, o)
		}
		sort.Strings(out)
		return strings.Join(out, " ")
	}
	s := newWebTestServer(t)
	if got := list(s); got != "" {
		t.Fatalf("default: %q", got)
	}
	s.config.ConsoleOrigins = []string{" https://map.example.org ", "https://*.example.org", "", "https://MAP.example.org:443", "http://map.example.org"}
	if got := list(s); got != ceMap {
		t.Fatalf("file: %q", got)
	}
	// Empty in the environment (as the compose file passes it) = the file's.
	t.Setenv("MESHRELAY_CONSOLE_ORIGINS", "")
	applyEnvOverrides(s.config)
	if got := list(s); got != ceMap {
		t.Fatalf("empty environment: %q", got)
	}
	t.Setenv("MESHRELAY_CONSOLE_ORIGINS", "https://a.example.org, https://b.example.org:8443")
	applyEnvOverrides(s.config)
	if got := list(s); got != "https://a.example.org https://b.example.org:8443" {
		t.Fatalf("environment: %q", got)
	}
	// Saving the settings keeps the file's list, never the environment's.
	file := filepath.Join(t.TempDir(), "config.json")
	if err := s.config.Save(file); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(file); !bytes.Contains(data, []byte("map.example.org")) || bytes.Contains(data, []byte("a.example.org")) {
		t.Fatalf("saved: %s", data)
	}
	s.config.consoleOriginsEnv = nil
	s.config.ConsoleOrigins = nil
	for i := 0; i < consoleOriginsMax+3; i++ {
		s.config.ConsoleOrigins = append(s.config.ConsoleOrigins, "https://m"+itoa(i)+".example.org")
	}
	if s.loadConsoleOrigins(); len(s.consoleOrigins) != consoleOriginsMax {
		t.Fatalf("%d origins", len(s.consoleOrigins))
	}
}

// ceDo sends one request; origin "" = none.
func ceDo(h http.Handler, method, path, session, origin string, more ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	if session != "" {
		r.AddCookie(&http.Cookie{Name: "session", Value: session})
	}
	if origin != "" {
		r.Header.Set("Origin", origin)
	}
	for i := 0; i+1 < len(more); i += 2 {
		r.Header.Set(more[i], more[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func ceCORS(w *httptest.ResponseRecorder) string {
	var out []string
	for k, v := range w.Header() {
		if strings.HasPrefix(k, "Access-Control-") {
			out = append(out, k[len("Access-Control-"):]+"="+strings.Join(v, "|"))
		}
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func TestConsoleWhoami(t *testing.T) {
	s := newWebTestServer(t)
	s.config.ConsoleOrigins = []string{ceMap}
	h := s.webHandler()
	who := func(w *httptest.ResponseRecorder) (m map[string]interface{}) {
		if json.Unmarshal(w.Body.Bytes(), &m) != nil {
			t.Fatalf("not JSON: %q", w.Body)
		}
		return m
	}
	const yes = "Allow-Credentials=true Allow-Origin=" + ceMap

	w := ceDo(h, "GET", consoleWhoamiPath, "firedispatch", ceMap)
	want := map[string]interface{}{"signed_in": true, "username": "desk1", "agency": "fire", "role": "dispatch", "console_allowed": true, "version": Version}
	if w.Code != 200 || !reflect.DeepEqual(who(w), want) || ceCORS(w) != yes ||
		w.Header().Get("Vary") != "Origin" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("listed: %d %s %v", w.Code, w.Body, w.Header())
	}
	if m := who(ceDo(h, "GET", consoleWhoamiPath, "super", ceMap)); m["agency"] != "" || m["role"] != "super_admin" || m["console_allowed"] != true {
		t.Fatalf("super admin: %v", m)
	}
	// Nobody signed in: a 401 the page can read, never a sign-in page.
	for _, cookie := range []string{"", "gone"} {
		w = ceDo(h, "GET", consoleWhoamiPath, cookie, ceMap)
		if w.Code != 401 || who(w)["signed_in"] != false || ceCORS(w) != yes {
			t.Fatalf("not signed in: %d %s %v", w.Code, w.Body, w.Header())
		}
	}
	// A password change is due: the socket is refused, and this says so.
	for _, a := range s.webAdmins {
		if a.Username == "desk1" {
			a.MustChangePassword = true
		}
	}
	if m := who(ceDo(h, "GET", consoleWhoamiPath, "firedispatch", ceMap)); m["console_allowed"] != false || m["why"] == nil {
		t.Fatalf("password change due: %v", m)
	}

	// Not listed: an answer without CORS headers, which no page can read.
	for _, o := range []string{"", ceOther, "null", "http://map.example.org", ceMap + ":8443", ceMap + "/", "https://MAP.example.org",
		"https://map.example.org.evil.example", "https://evil-map.example.org", ceMap + ", " + ceOther} {
		if w = ceDo(h, "GET", consoleWhoamiPath, "super", o); ceCORS(w) != "" || w.Header().Get("Vary") != "Origin" {
			t.Errorf("origin %q: %v", o, w.Header())
		}
	}
	r := httptest.NewRequest("GET", consoleWhoamiPath, nil)
	r.Header["Origin"] = []string{ceMap, ceOther}
	rec := httptest.NewRecorder()
	if h.ServeHTTP(rec, r); ceCORS(rec) != "" {
		t.Errorf("two Origin headers: %v", rec.Header())
	}
}

func TestConsoleCORSPreflightAndTheRest(t *testing.T) {
	s := newWebTestServer(t)
	s.config.ConsoleOrigins = []string{ceMap}
	h := s.webHandler()
	pre := []string{"Access-Control-Request-Method", "GET"}
	w := ceDo(h, "OPTIONS", consoleWhoamiPath, "", ceMap, pre...)
	if w.Code != 204 || ceCORS(w) != "Allow-Credentials=true Allow-Methods=GET Allow-Origin="+ceMap {
		t.Fatalf("preflight: %d %v", w.Code, w.Header())
	}
	if w = ceDo(h, "OPTIONS", consoleWhoamiPath, "", ceOther, pre...); w.Code == 204 || ceCORS(w) != "" {
		t.Fatalf("preflight, not listed: %d %v", w.Code, w.Header())
	}
	// Nothing else is opened to the listed origin.
	for _, p := range []string{"/api/session", "/api/users", "/api/config", "/api/dispatch/clients",
		"/api/recordings/", "/api/recordings/x", "/api/recordings/x/audio/", "/api/recordings/x/y/audio", "/api/recordings/x%2Fy/audio",
		"/api/recordings/../audio", "/api/recordings//audio", "/api/my-agency/recording",
		"/api/dispatch/bodycam/", "/api/dispatch/bodycam/stream", "/bodycam",
		"/api/dispatch/channel", "/api/console/whoami/", "/api/console", "/command", "/", "/health"} {
		for _, m := range []string{"GET", "OPTIONS"} {
			if w = ceDo(h, m, p, "super", ceMap, pre...); ceCORS(w) != "" {
				t.Errorf("%s %s: %v", m, p, w.Header())
			}
		}
	}
	for _, p := range []string{consoleWhoamiPath, "/api/dispatch/bodycam", "/api/recordings", "/api/recordings/x/audio", "/api/dispatch/channel", "/api/logout", "/api/login", "/api/session/agency", "/api/users"} {
		for _, m := range []string{"POST", "PUT", "PATCH", "DELETE"} {
			if w = ceDo(h, m, p, "super", ceMap); w.Code != 403 || !strings.Contains(w.Body.String(), "cross-site") || ceCORS(w) != "" {
				t.Errorf("%s %s: %d %s", m, p, w.Code, w.Body)
			}
			if w = ceDo(h, m, p, "super", "", "Sec-Fetch-Site", "same-site"); w.Code != 403 {
				t.Errorf("%s %s from the same site: %d", m, p, w.Code)
			}
		}
	}
	// The list can't be changed over the settings API.
	r := httptest.NewRequest("POST", "/api/config", strings.NewReader(`{"console_origins":["https://other.example.org"]}`))
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(&http.Cookie{Name: "session", Value: "super"})
	h.ServeHTTP(httptest.NewRecorder(), r)
	if !reflect.DeepEqual(s.config.ConsoleOrigins, []string{ceMap}) {
		t.Fatalf("settings API: %v", s.config.ConsoleOrigins)
	}
}

func TestConsoleOriginsOffByDefault(t *testing.T) {
	var logged bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logged)
	s := newWebTestServer(t)
	h := s.webHandler()
	log.SetOutput(prev)
	if logged.Len() != 0 {
		t.Errorf("logged: %s", logged.String())
	}
	for _, m := range []string{"GET", "OPTIONS"} {
		w := ceDo(h, m, consoleWhoamiPath, "firedispatch", ceMap, "Access-Control-Request-Method", "GET")
		if ceCORS(w) != "" || w.Header().Get("Vary") != "" || w.Code == 204 {
			t.Errorf("%s: %d %v", m, w.Code, w.Header())
		}
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	if code, _ := ceDial(t, srv, "/ws/dispatch", "firedispatch", ceMap); code != 403 {
		t.Errorf("socket: %d", code)
	}
}

// ceDial opens a socket; code is the answer when it is refused.
func ceDial(t *testing.T, srv *httptest.Server, path, session, origin string) (int, *websocket.Conn) {
	t.Helper()
	hdr := http.Header{}
	if session != "" {
		hdr.Set("Cookie", "session="+session)
	}
	if origin != "" {
		hdr.Set("Origin", origin)
	}
	d := *websocket.DefaultDialer
	d.HandshakeTimeout = 5 * time.Second
	c, resp, err := d.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+path, hdr)
	if err != nil {
		if resp == nil {
			t.Fatalf("%s: %v", path, err)
		}
		return resp.StatusCode, nil
	}
	t.Cleanup(func() { c.Close() })
	return 101, c
}

func TestConsoleSocketFromListedOrigin(t *testing.T) {
	s := newWebTestServer(t)
	s.config.ConsoleOrigins = []string{ceMap}
	srv := httptest.NewServer(s.webHandler())
	defer srv.Close()

	// What a client gets first, without sending anything.
	code, c := ceDial(t, srv, "/ws/dispatch", "firedispatch", ceMap)
	if code != 101 {
		t.Fatalf("listed: %d", code)
	}
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for _, want := range []string{"update", "messages"} {
		var m map[string]interface{}
		if err := c.ReadJSON(&m); err != nil || m["type"] != want {
			t.Fatalf("want %s: %v %v", want, m, err)
		}
	}

	own := "http" + strings.TrimPrefix(srv.URL, "http")
	for _, x := range []struct {
		path, session, origin string
		want                  int
	}{
		{"/ws/dispatch", "firedispatch", own, 101},
		{"/ws/dispatch", "firedispatch", "", 101},
		{"/ws/dispatch", "firedispatch", ceOther, 403},
		{"/ws/dispatch", "firedispatch", "null", 403},
		{"/ws/dispatch", "firedispatch", "http://map.example.org", 403},
		{"/ws/dispatch", "firedispatch", ceMap + ":8443", 403},
		{"/ws/dispatch", "", ceMap, 302}, // no session: as before
		{"/ws/dispatch", "gone", ceMap, 302},
		{"/ws/dispatch?session_agency=ems", "fireadmin", ceMap, 409},
		{"/ws", "super", ceMap, 403}, // the dashboard's own socket stays closed
	} {
		if code, _ := ceDial(t, srv, x.path, x.session, x.origin); code != x.want {
			t.Errorf("%s session %q origin %q: %d, want %d", x.path, x.session, x.origin, code, x.want)
		}
	}
}

// --- the page a sign-in from another web app ends on -------------------------

func TestSignedInPage(t *testing.T) {
	for _, c := range []struct{ next, role, want string }{
		{"/console-signed-in", "dispatch", "/console-signed-in"},
		{"/console-signed-in", "super_admin", "/console-signed-in"},
		{"/command", "agency_admin", "/command"},
		{"/", "agency_admin", "/"},
		{"/", "dispatch", "/command"},
		{"/console-signed-in/", "agency_admin", "/"},
		{"/console-signed-in?x=1", "agency_admin", "/"},
		{"//example.org", "agency_admin", "/"},
		{"https://example.org/console-signed-in", "dispatch", "/command"},
	} {
		if got := signedInPage(c.next, c.role); got != c.want {
			t.Errorf("signedInPage(%q, %q) = %q, want %q", c.next, c.role, got, c.want)
		}
	}
}

func TestConsoleSignedInHandler(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	rec := doReq(h, "GET", "/console-signed-in", "", "")
	if rec.Code != 302 || rec.Header().Get("Location") != "/login.html?next=/console-signed-in" {
		t.Fatalf("signed out: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	rec = doReq(h, "GET", "/console-signed-in", "firedispatch", "")
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, "You are signed in to MeshRelay. You can close this window.") ||
		!strings.Contains(body, "window.close()") || strings.Contains(body, "WebSocket") || strings.Contains(body, "src=") {
		t.Fatalf("signed in: %d %s", rec.Code, body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("headers %v", rec.Header())
	}
	s.mu.Lock()
	k := s.webSessions["firedispatch"].adminKey
	if s.webAdmins[k] == nil {
		s.webAdmins[k] = &WebAdmin{Username: "desk1", AgencyID: "fire", Role: "dispatch"}
	}
	s.webAdmins[k].MustChangePassword = true
	s.mu.Unlock()
	rec = doReq(h, "GET", "/console-signed-in", "firedispatch", "")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "password has to be changed") {
		t.Fatalf("password change due: %d %s", rec.Code, rec.Body)
	}
}

// --- recordings --------------------------------------------------------------

func TestConsoleRecordings(t *testing.T) {
	const (
		yes    = "Allow-Credentials=true Allow-Origin=" + ceMap
		expose = "Allow-Credentials=true Allow-Origin=" + ceMap + " Expose-Headers=Accept-Ranges, Content-Length, Content-Range"
	)
	s := newWebTestServer(t)
	s.config.ConsoleOrigins = []string{ceMap}
	addTestSession(s, "emsdispatch", "desk2", "dispatch", "ems")
	addTestSession(s, "plain", "nobody", "user", "fire")
	s.recorder = &Recorder{s: s, dir: t.TempDir(), retention: 7, active: map[string]*activeRec{}}
	h := s.webHandler()

	at := time.Now()
	add := func(agency string, channel int, user string, opus []byte) RecordingInfo {
		t.Helper()
		a := s.recorder.open(agency, channel, user, at)
		if a == nil {
			t.Fatal("no recording")
		}
		a.w.Write(append([]byte{0, 0, 0, 0, 0, byte(len(opus))}, opus...))
		a.w.Flush()
		a.f.Close()
		s.recorder.appendIndex(a.info)
		at = at.Add(time.Millisecond)
		return a.info
	}
	day := at.Format(recDayFmt)
	fire := add("fire", 3, "unit12", []byte("0123456789"))
	add("fire", 4, "unit14", []byte("x"))
	ems := add("ems", 3, "medic1", []byte("y"))
	list, audio := "/api/recordings?date="+day, func(id string) string { return "/api/recordings/" + id + "/audio" }
	ids := func(w *httptest.ResponseRecorder) string {
		var rows []RecordingInfo
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &rows) != nil {
			t.Fatalf("list: %d %s", w.Code, w.Body)
		}
		var out []string
		for _, r := range rows {
			out = append(out, r.User)
		}
		return strings.Join(out, " ")
	}

	// The list: the same as on the server's own page, for each person.
	for _, x := range []struct{ session, query, want string }{
		{"firedispatch", "", "unit14 unit12"},
		{"firedispatch", "&agency=fire&channel=3", "unit12"},
		{"firedispatch", "&limit=1", "unit14"},
		{"firedispatch", "&agency=ems", ""}, // asking for another agency's
		{"fireadmin", "&session_agency=fire", "unit14 unit12"},
		{"emsdispatch", "", "medic1"},
		{"super", "", "medic1 unit14 unit12"},
	} {
		w, own := ceDo(h, "GET", list+x.query, x.session, ceMap), ceDo(h, "GET", list+x.query, x.session, "")
		if got := ids(w); got != x.want || w.Body.String() != own.Body.String() {
			t.Errorf("%s %q: %q, want %q (own page: %s)", x.session, x.query, got, x.want, own.Body)
		}
		if ceCORS(w) != yes || w.Header().Get("Vary") != "Origin" || ceCORS(own) != "" {
			t.Errorf("%s %q: %v", x.session, x.query, w.Header())
		}
	}

	// The audio, whole and in part.
	w := ceDo(h, "GET", audio(fire.ID), "firedispatch", ceMap)
	if w.Code != 200 || w.Body.String() != "\x00\x00\x00\x00\x00\x0a0123456789" || ceCORS(w) != expose || w.Header().Get("Vary") != "Origin" ||
		w.Header().Get("Accept-Ranges") != "bytes" || w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("audio: %d %q %v", w.Code, w.Body, w.Header())
	}
	w = ceDo(h, "GET", audio(fire.ID), "firedispatch", ceMap, "Range", "bytes=6-8")
	if w.Code != 206 || w.Body.String() != "012" || w.Header().Get("Content-Range") != "bytes 6-8/16" || ceCORS(w) != expose {
		t.Fatalf("range: %d %q %v", w.Code, w.Body, w.Header())
	}

	// Refusals: as on the server's own page, and the app can read them.
	for _, x := range []struct {
		path, session string
		want          int
	}{
		{list, "", 401}, {audio(fire.ID), "", 401}, {list, "gone", 401}, {audio(fire.ID), "gone", 401},
		{list, "plain", 403}, {audio(fire.ID), "plain", 403},
		{audio(ems.ID), "firedispatch", 404}, {audio(ems.ID), "fireadmin", 404}, {audio(fire.ID), "emsdispatch", 404},
		{audio("20260101-1-abcdef"), "firedispatch", 404}, {audio("x"), "firedispatch", 404},
		{list + "&session_agency=ems", "fireadmin", 409}, {audio(fire.ID) + "?session_agency=ems", "fireadmin", 409},
	} {
		w, own := ceDo(h, "GET", x.path, x.session, ceMap), ceDo(h, "GET", x.path, x.session, "")
		if w.Code != x.want || own.Code != x.want || w.Body.String() != own.Body.String() || !strings.HasPrefix(ceCORS(w), yes) {
			t.Errorf("%s as %q: %d %s %v, own page %d", x.path, x.session, w.Code, w.Body, w.Header(), own.Code)
		}
		if x.want == 401 && (w.Header().Get("Content-Type") != "application/json" || !json.Valid(w.Body.Bytes())) {
			t.Errorf("%s: 401 is not JSON: %v", x.path, w.Header())
		}
	}
	// Another agency's id gets the very answer an unknown one gets.
	a, b := ceDo(h, "GET", audio(ems.ID), "firedispatch", ceMap), ceDo(h, "GET", audio("20260101-1-abcdef"), "firedispatch", ceMap)
	if a.Body.String() != b.Body.String() || !reflect.DeepEqual(a.Header(), b.Header()) {
		t.Errorf("another agency's id can be told from an unknown one: %v %v", a.Header(), b.Header())
	}

	// Preflight: GET only; Range only on the audio.
	pre := []string{"Access-Control-Request-Method", "GET", "Access-Control-Request-Headers", "range"}
	if w = ceDo(h, "OPTIONS", list, "", ceMap, pre...); w.Code != 204 || ceCORS(w) != "Allow-Credentials=true Allow-Methods=GET Allow-Origin="+ceMap {
		t.Errorf("preflight, list: %d %v", w.Code, w.Header())
	}
	if w = ceDo(h, "OPTIONS", audio(fire.ID), "", ceMap, pre...); w.Code != 204 || ceCORS(w) != "Allow-Credentials=true Allow-Headers=Range Allow-Methods=GET Allow-Origin="+ceMap {
		t.Errorf("preflight, audio: %d %v", w.Code, w.Header())
	}

	// Not listed: no CORS headers at all.
	for _, o := range []string{ceOther, "null", ceMap + ":8443"} {
		for _, p := range []string{list, audio(fire.ID)} {
			for _, m := range []string{"GET", "OPTIONS"} {
				if w = ceDo(h, m, p, "firedispatch", o, pre...); ceCORS(w) != "" || w.Code == 204 {
					t.Errorf("%s %s from %q: %d %v", m, p, o, w.Code, w.Header())
				}
			}
		}
	}

	// No origins set: the origin makes no difference at all.
	s.consoleOrigins = nil
	for _, p := range []string{list, audio(fire.ID), audio(ems.ID)} {
		for _, m := range []string{"GET", "OPTIONS"} {
			w, own := ceDo(h, m, p, "firedispatch", ceMap, pre...), ceDo(h, m, p, "firedispatch", "", pre...)
			if w.Code != own.Code || w.Body.String() != own.Body.String() || !reflect.DeepEqual(w.Header(), own.Header()) ||
				ceCORS(w) != "" || w.Header().Get("Vary") != "" || w.Code == 204 {
				t.Errorf("off, %s %s: %d %v, without origin %d %v", m, p, w.Code, w.Header(), own.Code, own.Header())
			}
		}
	}
}
