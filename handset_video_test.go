// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// hvTest is a server with the handsets of hsServer (a1 alice and bob, a2
// carol), all able to share videos, behind a real HTTPS listener.
type hvTest struct {
	t     *testing.T
	s     *Server
	sink  *secSink
	addrs map[string]*net.UDPAddr
	web   *httptest.Server
}

func newHvTest(t *testing.T) *hvTest {
	t.Helper()
	s, sink, addrs := hsServer(t)
	s.config.HandsetVideoDir = filepath.Join(t.TempDir(), "spool")
	s.config.HandsetUploadURL = "https://dash.example.org"
	oldFree := hvDiskFree
	hvDiskFree = func(string) (int64, bool) { return 1 << 50, true }
	h := &hvTest{t: t, s: s, sink: sink, addrs: addrs, web: httptest.NewTLSServer(s.webHandler())}
	t.Cleanup(func() { h.web.Close(); hvDiskFree = oldFree })
	for _, n := range []string{"alice", "bob", "carol"} {
		h.report(n, 1)
	}
	sink.reset()
	return h
}

func (h *hvTest) report(name string, video int) {
	r := hsReport(0)
	r.Video = video
	hsSendReport(h.s, h.sink, h.addrs[name], r)
}

// api calls the dashboard as token.
func (h *hvTest) api(token, method, path string, body interface{}) (int, string) {
	h.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, h.web.URL+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.AddCookie(&http.Cookie{Name: "session", Value: token})
	}
	resp, err := h.web.Client().Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// post is one of the page's actions; want is the answer's code.
func (h *hvTest) post(token, action, agency, login string, want int, extra ...interface{}) (v handsetVideoJSON, raw string) {
	h.t.Helper()
	body := map[string]interface{}{"agency_id": agency, "login": login}
	for i := 0; i+1 < len(extra); i += 2 {
		body[extra[i].(string)] = extra[i+1]
	}
	code, b := h.api(token, "POST", "/api/my-agency/handsets/video/"+action, body)
	if code != want {
		h.t.Fatalf("%s by %s = %d %s, want %d", action, token, code, b, want)
	}
	json.Unmarshal([]byte(b), &v)
	return v, b
}

func (h *hvTest) view(login string) (v handsetVideoJSON) {
	h.t.Helper()
	code, b := h.api("tok-root", "GET", "/api/my-agency/handsets/video?agency="+map[string]string{"alice": "a1", "bob": "a1", "carol": "a2"}[login]+"&login="+login, nil)
	if code != 200 {
		h.t.Fatalf("view = %d %s", code, b)
	}
	if err := json.Unmarshal([]byte(b), &v); err != nil {
		h.t.Fatal(err)
	}
	return v
}

// got returns the 0x4F packets sent to name since the last call, by op.
func (h *hvTest) got(name string) map[byte][]*HandsetVideo {
	h.t.Helper()
	out := map[byte][]*HandsetVideo{}
	for _, p := range h.sink.take(h.addrs[name]) {
		if len(p) > 0 && p[0] == PacketTypeHandsetVideo {
			v, err := ParseHandsetVideo(p)
			if err != nil {
				h.t.Fatalf("server sent %x: %v", p, err)
			}
			out[v.Op] = append(out[v.Op], v)
		}
	}
	return out
}

func (h *hvTest) say(name string, p *HandsetVideoReply) {
	h.t.Helper()
	deliver(h.s, h.sink, h.addrs[name], SerializeHandsetVideoReply(p))
}

func hvFile(id string, size uint64) HandsetVideoFile {
	return HandsetVideoFile{ID: id, Name: "SD7_" + id + ".mp4", Start: 1798560000000, Duration: 60, Size: size}
}

// ask puts the question to name and returns the access's number.
func (h *hvTest) ask(token, agency, name string) uint32 {
	h.t.Helper()
	h.post(token, "request", agency, name, 200)
	q := h.got(name)[hvOpAsk]
	if len(q) != 1 {
		h.t.Fatalf("%d questions at %s", len(q), name)
	}
	return q[0].Access
}

// grant asks, says yes and lists files.
func (h *hvTest) grant(token, agency, name string, files ...HandsetVideoFile) uint32 {
	h.t.Helper()
	id := h.ask(token, agency, name)
	h.say(name, &HandsetVideoReply{Op: hvOpAnswer, Access: id, Answer: hvAnswerYes})
	g := h.got(name)
	if len(g[hvOpState]) != 1 || g[hvOpState][0].State != hvStateOpen || g[hvOpState][0].SecondsLeft < 3590 || len(g[hvOpList]) != 1 {
		h.t.Fatalf("after yes: %+v", g)
	}
	h.say(name, &HandsetVideoReply{Op: hvOpFiles, Access: id, List: g[hvOpList][0].List, Pages: 1, Total: len(files), Files: files})
	return id
}

// fetch chooses ids and returns the FETCH that goes out.
func (h *hvTest) fetch(token, agency, name string, ids ...string) *HandsetVideo {
	h.t.Helper()
	h.post(token, "fetch", agency, name, 200, "files", ids)
	f := h.got(name)[hvOpFetch]
	if len(f) != 1 {
		h.t.Fatalf("%d FETCH", len(f))
	}
	return f[0]
}

func (h *hvTest) put(token string, body []byte) (int, string) {
	h.t.Helper()
	req, _ := http.NewRequest("PUT", h.web.URL+handsetUploadPath, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/octet-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := h.web.Client().Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (h *hvTest) spool() int {
	e, _ := os.ReadDir(h.s.hvDir())
	return len(e)
}

func (h *hvTest) until(what string, f func() bool) {
	h.t.Helper()
	for i := 0; i < 300; i++ {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.t.Fatal("never: " + what)
}

// ---------------------------------------------------------------------------

func TestHandsetVideoFlow(t *testing.T) {
	h := newHvTest(t)
	h.s.users[userKey("a1", "boss")] = &UserAccount{Username: "boss", Name: "Jane Doe", AgencyID: "a1", Role: "admin"}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	v, _ := h.post("tok-a1", "request", "", "alice", 200)
	if v.State != "asking" || v.By != "boss" || v.Shown || v.Seconds < 118 {
		t.Fatalf("asked: %+v", v)
	}
	q := h.got("alice")[hvOpAsk][0]
	if q.Who != "Jane Doe" || q.Agency != "Agency a1" || q.GrantMin != 60 || q.AnswerS < 119 || q.AnswerS > 121 || q.Access == 0 {
		t.Fatalf("question: %+v", q)
	}
	// Repeated until it is on the screen.
	now := time.Now()
	h.s.hvTick(now.Add(6 * time.Second))
	if g := h.got("alice")[hvOpAsk]; len(g) != 1 || g[0].Access != q.Access {
		t.Fatalf("no repeat: %v", g)
	}
	h.say("alice", &HandsetVideoReply{Op: hvOpAnswer, Access: q.Access, Answer: hvAnswerShown})
	h.s.hvTick(now.Add(12 * time.Second))
	if g := h.got("alice"); len(g) != 0 || !h.view("alice").Shown {
		t.Fatalf("still asking: %v", g)
	}
	h.say("alice", &HandsetVideoReply{Op: hvOpAnswer, Access: q.Access, Answer: hvAnswerYes})
	g := h.got("alice")
	list := g[hvOpList][0]
	if g[hvOpState][0].State != hvStateOpen || list.Want != handsetVideoAllPages {
		t.Fatalf("yes: %+v", g)
	}
	// The yes again (our answer was lost): open again, nothing new.
	h.say("alice", &HandsetVideoReply{Op: hvOpAnswer, Access: q.Access, Answer: hvAnswerYes})
	if g := h.got("alice"); len(g[hvOpState]) != 1 || len(g[hvOpList]) != 0 {
		t.Fatalf("second yes: %+v", g)
	}

	// Two pages, one lost: only that one is asked for again.
	page := func(n int, f ...HandsetVideoFile) {
		h.say("alice", &HandsetVideoReply{Op: hvOpFiles, Access: q.Access, List: list.List, Page: n, Pages: 2, Total: 2, FileFlags: hvFilesCut, Files: f})
	}
	old, fresh := hvFile("old", 5), hvFile("new", 11)
	fresh.Start += 1000
	fresh.Name = "../../etc/<b>cam</b>\r\n.mp4"
	page(0, old)
	h.s.hvTick(now.Add(20 * time.Second))
	if g := h.got("alice")[hvOpList]; len(g) != 1 || g[0].Want != 2 || g[0].List != list.List {
		t.Fatalf("missing page: %+v", g)
	}
	page(1, fresh)
	v = h.view("alice")
	if v.State != "open" || v.List != "ready" || !v.Cut || len(v.Files) != 2 || v.Files[0].ID != "new" || strings.ContainsAny(v.Files[0].Name, "\r\n") {
		t.Fatalf("list: %+v", v)
	}

	// Two recordings: one at a time.
	f1 := h.fetch("tok-a1", "", "alice", "new", "old")
	if f1.ID != "new" || f1.Size != 11 || f1.URL != "https://dash.example.org/handset-upload" || len(f1.Token) != 43 || f1.StartS != 60 {
		t.Fatalf("fetch: %+v", f1)
	}
	h.say("alice", &HandsetVideoReply{Op: hvOpUpload, Access: q.Access, Order: f1.Order, Status: hvUploadStarts})
	h.s.hvTick(time.Now().Add(10 * time.Second))
	if g := h.got("alice"); len(g) != 0 {
		t.Fatalf("a second FETCH while one runs: %+v", g)
	}
	if code, b := h.put(f1.Token, []byte("hello video")); code != 201 {
		t.Fatalf("put = %d %s", code, b)
	}
	if code, _ := h.put(f1.Token, []byte("hello video")); code != 401 {
		t.Fatalf("token used twice = %d", code)
	}
	h.s.hvTick(time.Now())
	f2 := h.got("alice")[hvOpFetch]
	if len(f2) != 1 || f2[0].ID != "old" || f2[0].Token == f1.Token || f2[0].Order == f1.Order {
		t.Fatalf("second: %+v", f2)
	}
	if code, _ := h.put(f2[0].Token, []byte("12345")); code != 201 {
		t.Fatal("second upload")
	}
	v = h.view("alice")
	if len(v.Items) != 2 || v.Items[0].State != hvReady || v.Items[0].Got != 11 || v.Items[1].State != hvReady {
		t.Fatalf("items: %+v", v.Items)
	}

	// Private on disk, and never served by the web server as a file.
	fi, _ := os.Stat(h.s.hvDir())
	if fi.Mode().Perm() != 0o700 {
		t.Fatalf("spool mode %v", fi.Mode())
	}
	ents, _ := os.ReadDir(h.s.hvDir())
	for _, e := range ents {
		if fi, _ := e.Info(); fi.Mode().Perm() != 0o600 || !hvSpoolName.MatchString(e.Name()) {
			t.Fatalf("%s %v", e.Name(), fi.Mode())
		}
	}

	req, _ := http.NewRequest("GET", h.web.URL+"/api/my-agency/handsets/video/file/"+v.Items[0].Item, nil)
	req.AddCookie(&http.Cookie{Name: "session", Value: "tok-a1"})
	resp, err := h.web.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "hello video" || resp.ContentLength != 11 ||
		resp.Header.Get("Content-Disposition") != `attachment; filename="etc_b_cam_b.mp4"` ||
		resp.Header.Get("Content-Type") != "application/octet-stream" || resp.Header.Get("X-Content-Type-Options") != "nosniff" ||
		resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("download: %d %q %v", resp.StatusCode, b, resp.Header)
	}
	h.until("downloaded noted", func() bool { return h.view("alice").Items[0].Downloaded == "boss" })
	// Gone ten minutes later; the other after a day.
	h.s.hvTick(time.Now().Add(11 * time.Minute))
	if v = h.view("alice"); len(v.Items) != 1 || h.spool() != 1 {
		t.Fatalf("after the download: %+v, %d files", v.Items, h.spool())
	}
	h.s.hvTick(time.Now().Add(25 * time.Hour))
	if h.spool() != 0 {
		t.Fatal("still there after a day")
	}

	for _, e := range []struct{ typ, text string }{
		{"handset_video_request", "Video access asked for by boss"},
		{"handset_video_answer", "The handset's user allowed video access for 60 minutes (asked by boss)"},
		{"handset_video_list", "List of 2 recording(s) read by boss"},
		{"handset_video_fetch", `Video "SD7_old.mp4" (1 KB) asked for by boss`},
		{"handset_video_upload", `Video "SD7_old.mp4" (1 KB) arrived for boss`},
		{"handset_video_download", `Video "../../etc/<b>cam</b>??.mp4" (1 KB) downloaded by boss`},
		{"handset_video_upload", `Video "SD7_old.mp4" deleted from the server: nobody downloaded it`},
	} {
		if !activityHas(h.s, e.typ, e.text) {
			t.Errorf("activity lacks %s %q", e.typ, e.text)
		}
	}
	log.SetOutput(os.Stderr) // nothing writes to logged any more
	if strings.Contains(logged.String(), f1.Token) || strings.Contains(logged.String(), f2[0].Token) {
		t.Fatal("a token in the log")
	}
}

func TestHandsetVideoAnswers(t *testing.T) {
	for _, c := range []struct {
		answer byte
		last   string
	}{{hvAnswerNo, "the handset's user said no"}, {hvAnswerBusy, "the handset is busy"}} {
		h := newHvTest(t)
		id := h.ask("tok-a1", "", "alice")
		h.say("alice", &HandsetVideoReply{Op: hvOpAnswer, Access: id, Answer: c.answer})
		if st := h.got("alice")[hvOpState]; len(st) != 1 || st[0].State != hvStateOver {
			t.Fatalf("answer %d: %+v", c.answer, st)
		}
		if v := h.view("alice"); v.State != "" || !strings.HasPrefix(v.Last, c.last) || v.AskedWait < 25 {
			t.Fatalf("answer %d: %+v", c.answer, v)
		}
		// A yes after that opens nothing.
		h.say("alice", &HandsetVideoReply{Op: hvOpAnswer, Access: id, Answer: hvAnswerYes})
		if st := h.got("alice")[hvOpState]; len(st) != 1 || st[0].State != hvStateOver || st[0].Access != id || h.view("alice").State != "" {
			t.Fatalf("late yes: %+v", st)
		}
		h.post("tok-a1", "request", "", "alice", 429)
		h.s.hv.devs["a1:alice"].askedAt = time.Now().Add(-31 * time.Second)
		h.post("tok-a1", "request", "", "alice", 200)
		h.post("tok-root", "request", "a1", "alice", 409) // one at a time
	}
}

func TestHandsetVideoNoAnswer(t *testing.T) {
	h := newHvTest(t)
	id := h.ask("tok-a1", "", "alice")
	h.say("alice", &HandsetVideoReply{Op: hvOpAnswer, Access: id, Answer: hvAnswerShown})
	h.s.hv.devs["a1:alice"].access.until = time.Now().Add(-time.Second)
	// The yes comes after the time: over, not open.
	h.say("alice", &HandsetVideoReply{Op: hvOpAnswer, Access: id, Answer: hvAnswerYes})
	st := h.got("alice")[hvOpState]
	if len(st) != 1 || st[0].State != hvStateOver || st[0].Reason != hvOverTime || h.view("alice").Last != "no answer" {
		t.Fatalf("%+v %+v", st, h.view("alice"))
	}
	// Said three times in all.
	for i := 1; i < 6; i++ {
		h.s.hvTick(time.Now().Add(time.Duration(4*i) * time.Second))
	}
	if n := len(h.got("alice")[hvOpState]); n != hvFarewells-1 {
		t.Fatalf("%d more farewells", n)
	}
}

// Old apps and offline handsets are never asked.
func TestHandsetVideoWhoCanBeAsked(t *testing.T) {
	h := newHvTest(t)
	h.report("alice", 0)
	h.sink.reset()
	if _, b := h.post("tok-a1", "request", "", "alice", 409); !strings.Contains(b, "too old") {
		t.Fatal(b)
	}
	if g := h.got("alice"); len(g) != 0 {
		t.Fatalf("old app got %+v", g)
	}
	// A new sign-in: not before it has reported again.
	mustLogin(t, h.s, h.sink, h.addrs["bob"], "bob", "a1", "bob-password-123")
	join(h.s, h.addrs["bob"], "bob", 0)
	h.sink.reset()
	if _, b := h.post("tok-a1", "request", "", "bob", 409); !strings.Contains(b, "just signed in") {
		t.Fatal(b)
	}
	h.report("bob", 1)
	h.ask("tok-a1", "", "bob")
	h.s.mu.Lock()
	h.s.forgetAddrAuthLocked(h.addrs["carol"].String())
	h.s.mu.Unlock()
	if _, b := h.post("tok-a2", "request", "", "carol", 409); !strings.Contains(b, "offline") {
		t.Fatal(b)
	}
	// The device list says the same.
	_, b := h.api("tok-root", "GET", "/api/my-agency/handsets?agency=a1", nil)
	if !strings.Contains(b, `"video":{"state":"","items":0,"why":"The app on this handset is too old`) || !strings.Contains(b, `"video":{"state":"asking","items":0}`) {
		t.Fatal(b)
	}
}

func TestHandsetVideoPermissions(t *testing.T) {
	h := newHvTest(t)
	addTestSession(h.s, "tok-disp", "desk", "dispatch", "a1")
	h.grant("tok-a1", "", "alice", hvFile("f1", 4))
	f := h.fetch("tok-a1", "", "alice", "f1")
	if code, _ := h.put(f.Token, []byte("abcd")); code != 201 {
		t.Fatal(code)
	}
	item := h.view("alice").Items[0].Item
	file := "/api/my-agency/handsets/video/file/" + item

	routes := []struct{ method, path string }{{"GET", "?login=alice&agency=a1"}, {"POST", "/request"}, {"POST", "/end"}, {"POST", "/list"},
		{"POST", "/fetch"}, {"POST", "/remove"}, {"GET", "/file/" + item}}
	for _, who := range []struct {
		token string
		want  int
	}{{"tok-disp", 403}, {"", 401}, {"tok-a2", 404}} { // the other agency's admin: naming a1 changes nothing
		for _, r := range routes {
			var body interface{}
			if r.method == "POST" {
				body = map[string]interface{}{"agency_id": "a1", "login": "alice", "files": []string{"f1"}, "item": item}
			}
			if code, b := h.api(who.token, r.method, "/api/my-agency/handsets/video"+r.path, body); code != who.want {
				t.Errorf("%q %s %s = %d %s, want %d", who.token, r.method, r.path, code, b, who.want)
			}
		}
	}
	// Another agency's access does not reach over: not by id, not by login.
	h.grant("tok-a2", "", "carol", hvFile("c1", 4))
	if _, b := h.post("tok-a2", "fetch", "", "carol", 409, "files", []string{"f1"}); !strings.Contains(b, "not on the handset's list") {
		t.Fatal(b)
	}
	h.post("tok-a2", "remove", "", "carol", 409, "item", item)
	if v := h.view("alice"); v.State != "open" || len(v.Items) != 1 || v.Items[0].State != hvReady {
		t.Fatalf("alice: %+v", v)
	}
	// Any admin of the agency, and a super admin, may use the access.
	addTestSession(h.s, "tok-a1b", "chief", "agency_admin", "a1")
	if code, b := h.api("tok-a1b", "GET", file, nil); code != 200 || b != "abcd" {
		t.Fatalf("other admin: %d %s", code, b)
	}
	if code, _ := h.api("tok-root", "GET", file, nil); code != 200 {
		t.Fatal("super admin")
	}
	h.post("tok-a1b", "remove", "", "alice", 200, "item", item)
	if h.spool() != 0 {
		t.Fatal("removed, still on disk")
	}
	if code, _ := h.api("tok-a1", "GET", file, nil); code != 404 {
		t.Fatal("removed, still served")
	}
	// Cross-site and a form post are refused like everywhere under /api.
	req, _ := http.NewRequest("POST", h.web.URL+"/api/my-agency/handsets/video/end", strings.NewReader(`{"login":"alice"}`))
	req.Header.Set("Content-Type", "text/plain")
	req.AddCookie(&http.Cookie{Name: "session", Value: "tok-a1"})
	if resp, err := h.web.Client().Do(req); err != nil || resp.StatusCode != 403 {
		t.Fatalf("form post: %v %v", resp, err)
	}
}

// Another handset can't answer, list or report for this one.
func TestHandsetVideoWrongHandset(t *testing.T) {
	h := newHvTest(t)
	id := h.ask("tok-a1", "", "alice")
	h.say("bob", &HandsetVideoReply{Op: hvOpAnswer, Access: id, Answer: hvAnswerYes})
	if st := h.got("bob")[hvOpState]; len(st) != 1 || st[0].State != hvStateOver || h.view("alice").State != "asking" {
		t.Fatalf("bob's yes: %+v", st)
	}
	h.say("alice", &HandsetVideoReply{Op: hvOpAnswer, Access: id, Answer: hvAnswerYes})
	li := h.got("alice")[hvOpList][0].List
	h.say("bob", &HandsetVideoReply{Op: hvOpFiles, Access: id, List: li, Pages: 1, Total: 1, Files: []HandsetVideoFile{hvFile("x", 1)}})
	h.say("bob", &HandsetVideoReply{Op: hvOpEnd, Access: id})
	if v := h.view("alice"); v.State != "open" || v.List != "loading" {
		t.Fatalf("%+v", v)
	}
	// The same login on a phone with another key.
	h.s.mu.Lock()
	as := h.s.authSessions[h.addrs["alice"].String()]
	as.cred = deviceCred("other")
	h.s.authSessions[h.addrs["alice"].String()] = as
	h.s.mu.Unlock()
	h.say("alice", &HandsetVideoReply{Op: hvOpFiles, Access: id, List: li, Pages: 1, Total: 1, Files: []HandsetVideoFile{hvFile("x", 1)}})
	if v := h.view("alice"); v.List != "loading" {
		t.Fatalf("another phone's list was taken: %+v", v)
	}
}

func TestHandsetVideoUploadRefusals(t *testing.T) {
	h := newHvTest(t)
	h.grant("tok-a1", "", "alice", hvFile("a", 4), hvFile("b", 4), hvFile("c", 4))
	for _, tok := range []string{"", "x", strings.Repeat("A", 43)} {
		if code, _ := h.put(tok, []byte("abcd")); code != 401 {
			t.Fatalf("token %q = %d", tok, code)
		}
	}
	if code, _ := h.api("", "GET", handsetUploadPath, nil); code != 405 {
		t.Fatalf("GET = %d", code)
	}
	// Not the announced size: refused, and the token is gone.
	f := h.fetch("tok-a1", "", "alice", "a")
	if code, b := h.put(f.Token, []byte("abcde")); code != 400 || !strings.Contains(b, "not the size") {
		t.Fatalf("%d %s", code, b)
	}
	if code, _ := h.put(f.Token, []byte("abcd")); code != 401 {
		t.Fatal("the token lives on")
	}
	// Without a length.
	f = h.fetch("tok-a1", "", "alice", "b")
	req, _ := http.NewRequest("PUT", h.web.URL+handsetUploadPath, io.MultiReader(strings.NewReader("abcd")))
	req.Header.Set("Authorization", "Bearer "+f.Token)
	if resp, err := h.web.Client().Do(req); err != nil || resp.StatusCode != 411 {
		t.Fatalf("%v %v", resp, err)
	}
	// A connection that breaks off half way leaves nothing.
	f = h.fetch("tok-a1", "", "alice", "c")
	pr, pw := io.Pipe()
	req, _ = http.NewRequest("PUT", h.web.URL+handsetUploadPath, pr)
	req.ContentLength = 4
	req.Header.Set("Authorization", "Bearer "+f.Token)
	go func() {
		pw.Write([]byte("ab"))
		h.until("two bytes", func() bool { v := h.view("alice"); return v.Items[2].Got == 2 && v.Items[2].State == hvUploading })
		pw.CloseWithError(io.ErrUnexpectedEOF)
	}()
	if resp, err := h.web.Client().Do(req); err == nil && resp.StatusCode == 201 {
		t.Fatal("half a file accepted")
	}
	h.until("failed", func() bool { return h.view("alice").Items[2].State == hvFailed })
	h.until("empty spool", func() bool { return h.spool() == 0 })
	// Failed ones can be chosen again: one line each, not two.
	h.fetch("tok-a1", "", "alice", "a")
	if v := h.view("alice"); len(v.Items) != 3 {
		t.Fatalf("%+v", v.Items)
	}
}

// An upload longer than the web server's ordinary time-outs, over HTTP/1.1
// and HTTP/2, and one that is cancelled while the server waits for bytes.
func TestHandsetVideoSlowUpload(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("http2=%v", h2), func(t *testing.T) {
			h := newHvTest(t)
			slow := httptest.NewUnstartedServer(h.s.webHandler())
			slow.EnableHTTP2 = h2
			slow.Config.ReadTimeout, slow.Config.WriteTimeout = 300*time.Millisecond, 300*time.Millisecond
			slow.StartTLS()
			defer slow.Close()
			h.grant("tok-a1", "", "alice", hvFile("a", 5), hvFile("b", 5))
			start := func(id string) (*io.PipeWriter, chan string) {
				f := h.fetch("tok-a1", "", "alice", id)
				pr, pw := io.Pipe()
				req, _ := http.NewRequest("PUT", slow.URL+handsetUploadPath, pr)
				req.ContentLength = 5
				req.Header.Set("Authorization", "Bearer "+f.Token)
				done := make(chan string, 1)
				go func() {
					resp, err := slow.Client().Do(req)
					if err != nil {
						done <- err.Error()
						return
					}
					defer resp.Body.Close()
					done <- fmt.Sprint(resp.StatusCode, " ", resp.Proto)
				}()
				return pw, done
			}
			pw, done := start("a")
			for i := 0; i < 5; i++ {
				pw.Write([]byte("x"))
				time.Sleep(200 * time.Millisecond)
			}
			pw.Close()
			want := "201 HTTP/1.1"
			if h2 {
				want = "201 HTTP/2.0"
			}
			if got := <-done; got != want {
				t.Fatalf("slow upload: %s", got)
			}
			pw, done = start("b")
			pw.Write([]byte("x"))
			h.until("one byte", func() bool { return h.view("alice").Items[1].Got == 1 })
			h.post("tok-a1", "remove", "", "alice", 200, "item", h.view("alice").Items[1].Item)
			h.until("broken off", func() bool { return h.spool() == 1 })
			select {
			case got := <-done:
				if strings.HasPrefix(got, "201") {
					t.Fatal(got)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the handset's connection was left open")
			}
			pw.Close()
		})
	}
}

func TestHandsetVideoTokenExpires(t *testing.T) {
	h := newHvTest(t)
	h.grant("tok-a1", "", "alice", hvFile("a", 4), hvFile("b", 4))
	f := h.fetch("tok-a1", "", "alice", "a")
	h.s.hv.mu.Lock()
	h.s.hv.devs["a1:alice"].items[0].firstAt = time.Now().Add(-hvTokenTime - time.Second)
	h.s.hv.mu.Unlock()
	if code, _ := h.put(f.Token, []byte("abcd")); code != 401 {
		t.Fatal("old token taken")
	}
	// A handset that never answers a FETCH: failed, and the next one goes.
	h.post("tok-a1", "fetch", "", "alice", 200, "files", []string{"b"})
	h.got("alice")
	now := time.Now()
	for i := 0; i < 14; i++ {
		now = now.Add(4 * time.Second)
		h.s.hvTick(now)
	}
	v := h.view("alice")
	if v.Items[0].State != hvFailed || v.Items[1].State != hvFailed || v.Items[1].Why != "the handset did not answer" {
		t.Fatalf("%+v", v.Items)
	}
	if n := len(h.got("alice")[hvOpFetch]); n != hvFetchTries-1 {
		t.Fatalf("%d repeats", n)
	}
	// What the handset says went wrong.
	f = h.fetch("tok-a1", "", "alice", "a")
	h.say("alice", &HandsetVideoReply{Op: hvOpUpload, Access: f.Access, Order: f.Order, Status: hvUploadFailed, Reason: hvFailCertificate})
	if v := h.view("alice"); v.Items[1].Why != "the handset did not accept the server's certificate" {
		t.Fatalf("%+v", v.Items)
	}
	if code, _ := h.put(f.Token, []byte("abcd")); code != 401 {
		t.Fatal("token of a failed one taken")
	}
}

// Ending the access breaks a running upload off, however it ends; running
// out of time lets it finish.
func TestHandsetVideoEndDuringUpload(t *testing.T) {
	cases := map[string]struct {
		end    func(h *hvTest, id uint32)
		last   string
		finish bool
	}{
		"admin": {func(h *hvTest, id uint32) { h.post("tok-root", "end", "a1", "alice", 200) }, "the access was ended by root", false},
		"user":  {func(h *hvTest, id uint32) { h.say("alice", &HandsetVideoReply{Op: hvOpEnd, Access: id}) }, "the access ended: the handset's user ended it", false},
		"away": {func(h *hvTest, id uint32) {
			h.s.mu.Lock()
			h.s.forgetAddrAuthLocked(h.addrs["alice"].String())
			h.s.mu.Unlock()
			h.s.hvTick(time.Now())
			h.s.hvTick(time.Now().Add(4 * time.Minute))
			if h.view("alice").State != "open" {
				h.t.Fatal("ended too early")
			}
			h.s.hvTick(time.Now().Add(6 * time.Minute))
		}, "the access ended: the handset was signed out for more than 5 minutes", false},
		"person": {func(h *hvTest, id uint32) {
			h.s.mu.Lock()
			setHandsetUser(h.s.users["a1:alice"], "bob", "a1")
			h.s.mu.Unlock()
			h.s.hvTick(time.Now())
		}, "the access ended: another person is assigned to the handset", false},
		"moved": {func(h *hvTest, id uint32) {
			h.s.mu.Lock()
			u := h.s.users["a1:alice"]
			delete(h.s.users, "a1:alice")
			u.AgencyID = "a2"
			h.s.users["a2:alice"] = u
			h.s.mu.Unlock()
			h.s.hvTick(time.Now())
		}, "the access ended: the handset's account was moved, disabled or removed", false},
		"time": {func(h *hvTest, id uint32) { h.s.hvTick(time.Now().Add(61 * time.Minute)) }, "the access ended: the time is up", true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHvTest(t)
			id := h.grant("tok-a1", "", "alice", hvFile("a", 4), hvFile("b", 4))
			f := h.fetch("tok-a1", "", "alice", "a", "b")
			pr, pw := io.Pipe()
			req, _ := http.NewRequest("PUT", h.web.URL+handsetUploadPath, pr)
			req.ContentLength = 4
			req.Header.Set("Authorization", "Bearer "+f.Token)
			code := make(chan int, 1)
			go func() {
				resp, err := h.web.Client().Do(req)
				if err != nil {
					code <- 0
					return
				}
				resp.Body.Close()
				code <- resp.StatusCode
			}()
			pw.Write([]byte("ab"))
			h.until("uploading", func() bool { return h.view("alice").Items[0].Got == 2 })
			c.end(h, id)
			v := h.view("alice")
			if v.State != "" || v.Last != c.last || len(v.Files) != 0 || v.Items[1].State != hvFailed {
				t.Fatalf("%+v", v)
			}
			if c.finish {
				pw.Write([]byte("cd"))
				pw.Close()
				if got := <-code; got != 201 || h.view("alice").Items[0].State != hvReady {
					t.Fatalf("the running one did not finish: %d", got)
				}
				return
			}
			h.until("broken off", func() bool { return h.spool() == 0 })
			pw.Close()
			if got := <-code; got == 201 {
				t.Fatal("accepted")
			}
			if v := h.view("alice"); v.Items[0].State != hvFailed || v.Items[0].Why != "the video access ended" {
				t.Fatalf("%+v", v.Items)
			}
			if _, b := h.post("tok-root", "fetch", "a1", "alice", 409, "files", []string{"a"}); !strings.Contains(b, "no open video access") {
				t.Fatal(b)
			}
		})
	}
}

func TestHandsetVideoCancelUpload(t *testing.T) {
	h := newHvTest(t)
	h.grant("tok-a1", "", "alice", hvFile("a", 4))
	f := h.fetch("tok-a1", "", "alice", "a")
	h.post("tok-a1", "remove", "", "alice", 200, "item", h.view("alice").Items[0].Item)
	if g := h.got("alice")[hvOpCancel]; len(g) != 1 || g[0].Order != f.Order || len(h.view("alice").Items) != 0 {
		t.Fatalf("%+v", g)
	}
	if code, _ := h.put(f.Token, []byte("abcd")); code != 401 {
		t.Fatal("cancelled token taken")
	}
}

func TestHandsetVideoLimits(t *testing.T) {
	h := newHvTest(t)
	h.s.config.HandsetVideoFileMaxMB, h.s.config.HandsetVideoSpoolMaxMB = 10, 30
	mb := uint64(1 << 20)
	h.grant("tok-a1", "", "alice", hvFile("huge", 1<<63+5), hvFile("big", 11*mb), hvFile("nil", 0), hvFile("m1", 9*mb), hvFile("m2", 9*mb))
	v := h.view("alice")
	if v.FileMax != 10<<20 || v.Files[0].Why == "" || v.Files[1].Why == "" || v.Files[2].Why == "" || v.Files[3].Why != "" {
		t.Fatalf("%+v", v.Files)
	}
	for _, id := range []string{"huge", "big", "nil", "nope"} {
		h.post("tok-a1", "fetch", "", "alice", 409, "files", []string{id})
	}
	h.post("tok-a1", "fetch", "", "alice", 409, "files", []string{})
	// Half of the room at most for one agency.
	if _, b := h.post("tok-a1", "fetch", "", "alice", 409, "files", []string{"m1", "m2"}); !strings.Contains(b, "your agency has room for 15.0 MB") {
		t.Fatal(b)
	}
	h.post("tok-a1", "fetch", "", "alice", 200, "files", []string{"m1", "m1"})
	if n := len(h.view("alice").Items); n != 1 {
		t.Fatalf("%d items", n)
	}
	h.s.config.HandsetVideoSpoolMaxMB = 17
	h.grant("tok-a2", "", "carol", hvFile("c", 9*mb))
	if _, b := h.post("tok-a2", "fetch", "", "carol", 409, "files", []string{"c"}); !strings.Contains(b, "the server has room for 8.0 MB") {
		t.Fatal(b)
	}
	h.s.config.HandsetVideoSpoolMaxMB = 100
	hvDiskFree = func(string) (int64, bool) { return hvDiskMargin + 17<<20, true }
	if _, b := h.post("tok-a2", "fetch", "", "carol", 409, "files", []string{"c"}); !strings.Contains(b, "too full") {
		t.Fatal(b)
	}
	hvDiskFree = func(string) (int64, bool) { return hvDiskMargin + 19<<20, true }
	h.post("tok-a2", "fetch", "", "carol", 200, "files", []string{"c"})
}

// A restart: nothing is left, and the handset hears that its access is over.
func TestHandsetVideoRestart(t *testing.T) {
	h := newHvTest(t)
	id := h.grant("tok-a1", "", "alice", hvFile("a", 4))
	f := h.fetch("tok-a1", "", "alice", "a")
	h.put(f.Token, []byte("abcd"))
	other := filepath.Join(h.s.hvDir(), "keep.txt")
	os.WriteFile(other, []byte("x"), 0o600)
	h.s.hv = hvStore{}
	h.s.hvEmptySpool()
	if _, err := os.Stat(other); err != nil || h.spool() != 1 {
		t.Fatalf("spool: %d files, %v", h.spool(), err)
	}
	h.got("alice")
	h.say("alice", &HandsetVideoReply{Op: hvOpCheck, Access: id})
	if st := h.got("alice")[hvOpState]; len(st) != 1 || st[0].State != hvStateOver || st[0].Reason != hvOverUnknown || st[0].Access != id {
		t.Fatalf("%+v", st)
	}
	if code, _ := h.put(f.Token, []byte("abcd")); code != 401 {
		t.Fatal(code)
	}
	if v := h.view("alice"); v.State != "" || len(v.Items) != 0 {
		t.Fatalf("%+v", v)
	}
}

// CHECK after a new sign-in: the access goes on, an unanswered question comes again.
func TestHandsetVideoReconnect(t *testing.T) {
	h := newHvTest(t)
	id := h.ask("tok-a1", "", "alice")
	h.say("alice", &HandsetVideoReply{Op: hvOpAnswer, Access: id, Answer: hvAnswerShown})
	back := func() {
		mustLogin(t, h.s, h.sink, h.addrs["alice"], "alice", "a1", "alice-password-123")
		join(h.s, h.addrs["alice"], "alice", 0)
		h.sink.reset()
		h.say("alice", &HandsetVideoReply{Op: hvOpCheck, Access: id})
	}
	back()
	if q := h.got("alice")[hvOpAsk]; len(q) != 1 || q[0].Access != id {
		t.Fatalf("%+v", q)
	}
	h.say("alice", &HandsetVideoReply{Op: hvOpAnswer, Access: id, Answer: hvAnswerYes})
	back()
	if st := h.got("alice")[hvOpState]; len(st) != 1 || st[0].State != hvStateOpen || h.view("alice").State != "open" {
		t.Fatalf("%+v", st)
	}
}

func TestHandsetVideoUploadAddress(t *testing.T) {
	s, _, _ := hsServer(t)
	try := func(setting, host, xfh string, tls, proxy bool) string {
		s.config.HandsetUploadURL = setting
		s.config.TrustProxy = proxy
		r := httptest.NewRequest("GET", "http://"+host+"/", nil)
		r.RemoteAddr = "127.0.0.1:999"
		if tls {
			r = httptest.NewRequest("GET", "https://"+host+"/", nil)
			r.RemoteAddr = "127.0.0.1:999"
		}
		if xfh != "" {
			r.Header.Set("X-Forwarded-Host", xfh)
			r.Header.Set("X-Forwarded-Proto", "https")
		}
		base, _, err := s.hvUploadAddress(r)
		if err != nil {
			return "refused"
		}
		return base
	}
	for i, c := range []struct {
		setting, host, xfh string
		tls, proxy         bool
		want               string
	}{
		{"", "dash.example.org:9443", "", true, false, "https://dash.example.org:9443"},
		{"", "192.0.2.7:8080", "", true, false, "https://192.0.2.7:8080"},
		{"", "[2001:db8::1]:8080", "", true, false, "https://[2001:db8::1]:8080"},
		{"", "dash.example.org", "", false, false, "refused"},
		{"", "localhost:8080", "", true, false, "refused"},
		{"", "127.0.0.1:8080", "", true, false, "refused"},
		{"", "127.0.0.1:8770", "relay.example.org", false, true, "https://relay.example.org"},
		{"", "dash.example.org", "evil.example.org", true, false, "https://dash.example.org"},
		{"https://up.example.org:444/", "localhost", "", false, false, "https://up.example.org:444"},
		{"http://up.example.org", "dash.example.org", "", true, false, "refused"},
		{"https://up.example.org/path", "dash.example.org", "", true, false, "refused"},
	} {
		if got := try(c.setting, c.host, c.xfh, c.tls, c.proxy); got != c.want {
			t.Errorf("%d: %s, want %s", i, got, c.want)
		}
	}
	// The pin is the certificate's public key, as the dashboard serves it.
	cert, _, err := temporarySelfSigned([]string{"dash.example.org"})
	if err != nil {
		t.Fatal(err)
	}
	s.webCerts = &certReloader{cert: &cert, lastCheck: time.Now()}
	if pin := s.webCertPin(); len(pin) != sha256.Size {
		t.Fatalf("pin %s", hex.EncodeToString(pin))
	}
}

func TestHandsetVideoWireRejects(t *testing.T) {
	good := SerializeHandsetVideoReply(&HandsetVideoReply{Op: hvOpFiles, Access: 7, List: 9, Pages: 1, Total: 1, Files: []HandsetVideoFile{hvFile("a", 4)}})
	if _, _, err := ParsePacket(good); err != nil {
		t.Fatal(err)
	}
	for n := 1; n < len(good); n++ {
		if _, _, err := ParsePacket(good[:n]); err == nil {
			t.Fatalf("cut to %d bytes: accepted", n)
		}
	}
	for i, f := range []HandsetVideoReply{
		{Op: hvOpFiles, Pages: 0}, {Op: hvOpFiles, Pages: 33}, {Op: hvOpFiles, Page: 1, Pages: 1},
		{Op: hvOpFiles, Pages: 1, Files: []HandsetVideoFile{{ID: "../x"}}},
		{Op: hvOpFiles, Pages: 1, Files: []HandsetVideoFile{{ID: ""}}},
		{Op: hvOpFiles, Pages: 1, Files: []HandsetVideoFile{{ID: strings.Repeat("a", 33)}}},
		{Op: hvOpFiles, Pages: 1, Files: []HandsetVideoFile{{ID: "a", Name: strings.Repeat("n", 121)}}},
		{Op: hvOpFiles, Pages: 1, Files: []HandsetVideoFile{{ID: "a", Name: "\xff"}}},
	} {
		if _, _, err := ParsePacket(SerializeHandsetVideoReply(&f)); err == nil {
			t.Errorf("%d accepted", i)
		}
	}
	// The largest FETCH the server builds fits one packet.
	if n := len(buildHandsetVideoFetch(1, 2, strings.Repeat("a", 32), 1, 60, make([]byte, 32), strings.Repeat("u", 300), strings.Repeat("t", 43))); n > handsetVideoMaxPacket {
		t.Fatal(n)
	}
	for k := range map[string]bool{"handset_video_file_max_mb": true, "handset_video_spool_max_mb": true} {
		if configEditable[k] == nil {
			t.Error(fmt.Sprint(k, " is not editable"))
		}
	}
}

// A phone that waits before it shows the question, and answers that come
// after the question or the access is over.
func TestHandsetVideoLateAnswers(t *testing.T) {
	h := newHvTest(t)
	id := h.ask("tok-a1", "", "alice")
	// Silent for most of the time: asked on, then shown and answered.
	now := time.Now()
	for i := 1; i <= 20; i++ {
		h.s.hvTick(now.Add(time.Duration(i) * 5 * time.Second))
	}
	if n := len(h.got("alice")[hvOpAsk]); n != 20 {
		t.Fatalf("%d repeats", n)
	}
	h.say("alice", &HandsetVideoReply{Op: hvOpAnswer, Access: id, Answer: hvAnswerShown})
	if v := h.view("alice"); !v.Shown || v.State != "asking" {
		t.Fatalf("%+v", v)
	}
	yes := func(access uint32) *HandsetVideo {
		t.Helper()
		h.got("alice")
		h.say("alice", &HandsetVideoReply{Op: hvOpAnswer, Access: access, Answer: hvAnswerYes})
		g := h.got("alice")
		if len(g[hvOpState]) != 1 || g[hvOpState][0].Access != access {
			t.Fatalf("%+v", g)
		}
		return g[hvOpState][0]
	}
	// Withdrawn: a Yes, also from a new sign-in, opens nothing.
	h.post("tok-a1", "end", "", "alice", 200)
	for i := 0; i < 2; i++ {
		if st := yes(id); st.State != hvStateOver || h.view("alice").State != "" {
			t.Fatalf("yes after withdrawal: %+v", st)
		}
		mustLogin(t, h.s, h.sink, h.addrs["alice"], "alice", "a1", "alice-password-123")
		join(h.s, h.addrs["alice"], "alice", 0)
		h.report("alice", 1)
	}
	// Shown after it is over: told so.
	h.got("alice")
	h.say("alice", &HandsetVideoReply{Op: hvOpAnswer, Access: id, Answer: hvAnswerShown})
	if st := h.got("alice")[hvOpState]; len(st) != 1 || st[0].State != hvStateOver {
		t.Fatalf("late shown: %+v", st)
	}
	// Old numbers do not touch a newer question or access.
	h.s.hv.devs["a1:alice"].askedAt = time.Now().Add(-31 * time.Second)
	second := h.ask("tok-a1", "", "alice")
	if st := yes(id); st.State != hvStateOver || h.view("alice").State != "asking" {
		t.Fatalf("old yes, new question: %+v", st)
	}
	if st := yes(second); st.State != hvStateOpen {
		t.Fatalf("%+v", st)
	}
	until := h.s.hv.devs["a1:alice"].access.until
	if st := yes(second); st.State != hvStateOpen || h.s.hv.devs["a1:alice"].access.until != until {
		t.Fatal("a second Yes made the access longer")
	}
	h.say("alice", &HandsetVideoReply{Op: hvOpEnd, Access: id})
	if h.view("alice").State != "open" {
		t.Fatal("an old END ended the new access")
	}
	// Every LIST comes with the state.
	h.got("alice")
	h.s.hvTick(time.Now().Add(4 * time.Second))
	if g := h.got("alice"); len(g[hvOpList]) != 1 || len(g[hvOpState]) != 1 || g[hvOpState][0].State != hvStateOpen {
		t.Fatalf("%+v", g)
	}
	for i := 0; i < 2; i++ {
		h.got("alice")
		h.say("alice", &HandsetVideoReply{Op: hvOpEnd, Access: second})
		if st := h.got("alice")[hvOpState]; len(st) != 1 || st[0].State != hvStateOver {
			t.Fatalf("END %d: %+v", i, st)
		}
	}
	if st := yes(second); st.State != hvStateOver || h.view("alice").State != "" {
		t.Fatal("a Yes after END opened it again")
	}
}

// An emergency on the handset: the ordered upload says why it failed, the
// others wait for its end.
func TestHandsetVideoEmergency(t *testing.T) {
	h := newHvTest(t)
	h.grant("tok-a1", "", "alice", hvFile("a", 4), hvFile("b", 4))
	f := h.fetch("tok-a1", "", "alice", "a", "b")
	set := func(on bool) {
		activeEmergMu.Lock()
		defer activeEmergMu.Unlock()
		if on {
			activeEmerg["a1|alice"] = map[string]interface{}{"user": "alice"}
		} else {
			delete(activeEmerg, "a1|alice")
		}
	}
	set(true)
	defer set(false)
	h.say("alice", &HandsetVideoReply{Op: hvOpUpload, Access: f.Access, Order: f.Order, Status: hvUploadFailed, Reason: hvFailBroken})
	v := h.view("alice")
	if v.Items[0].State != hvFailed || v.Items[0].Why != hvWhyEmergency || v.Items[1].State != hvQueued || !strings.Contains(v.Items[1].Why, "emergency") {
		t.Fatalf("%+v", v.Items)
	}
	if g := h.got("alice")[hvOpFetch]; len(g) != 0 {
		t.Fatalf("FETCH during the emergency: %+v", g)
	}
	set(false)
	h.s.hvTick(time.Now())
	if g := h.got("alice")[hvOpFetch]; len(g) != 1 || g[0].ID != "b" {
		t.Fatalf("after it: %+v", g)
	}
	// An upload without a byte for a while is shown as paused.
	h.s.hv.mu.Lock()
	it := h.s.hv.devs["a1:alice"].items[1]
	it.state, it.gotAt = hvUploading, time.Now().Add(-6*time.Second)
	h.s.hv.mu.Unlock()
	if v := h.view("alice"); !strings.HasPrefix(v.Items[1].Why, "paused") {
		t.Fatalf("%+v", v.Items[1])
	}
	if hvStall < 55*time.Second+30*time.Second {
		t.Fatal("a phone pauses its upload for up to 55 seconds")
	}
}
