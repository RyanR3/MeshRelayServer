// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// The web server has a header time-out and a header size limit: a client
// that sends a huge, never-finished header no longer holds a megabyte for the
// whole read time-out.
func TestWebServerHeaderLimits(t *testing.T) {
	s := newWebTestServer(t)
	srv := s.newWebServer("127.0.0.1:0", s.webHandler())
	if srv.ReadHeaderTimeout <= 0 || srv.ReadHeaderTimeout > 15*time.Second {
		t.Fatalf("ReadHeaderTimeout %v", srv.ReadHeaderTimeout)
	}
	if srv.MaxHeaderBytes <= 0 || srv.MaxHeaderBytes > 64<<10 {
		t.Fatalf("MaxHeaderBytes %d", srv.MaxHeaderBytes)
	}
	if srv.IdleTimeout <= 0 {
		t.Fatal("no idle time-out")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	defer srv.Close()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprintf(c, "GET /login.html HTTP/1.1\r\nHost: x\r\n")
	for i := 0; i < 20; i++ {
		fmt.Fprintf(c, "X-A: %s\r\n", strings.Repeat("a", 8000))
	}
	fmt.Fprintf(c, "\r\n")
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	line, _ := bufio.NewReader(c).ReadString('\n')
	if !strings.Contains(line, "431") {
		t.Fatalf("160 KB of headers answered %q, want 431", line)
	}
}

type fakeAddrConn struct {
	net.Conn
	remote net.Addr
}

func (c fakeAddrConn) RemoteAddr() net.Addr { return c.remote }

type fakeListener struct{ conns chan net.Conn }

func (l *fakeListener) Accept() (net.Conn, error) {
	c, ok := <-l.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l *fakeListener) Close() error   { return nil }
func (l *fakeListener) Addr() net.Addr { return &net.TCPAddr{} }

// One address can hold only so many connections open; others are not
// affected, and a closed connection frees its place.
func TestConnLimitPerAddress(t *testing.T) {
	fl := &fakeListener{conns: make(chan net.Conn, 10)}
	proxy := net.ParseIP("192.0.2.50")
	ll := newConnLimitListener(fl, 2, func(ip net.IP) bool { return ip.Equal(proxy) })
	mk := func(ip string) net.Conn {
		a, _ := net.Pipe()
		return fakeAddrConn{a, &net.TCPAddr{IP: net.ParseIP(ip), Port: 1000}}
	}
	for i := 0; i < 3; i++ {
		fl.conns <- mk("198.51.100.1")
	}
	fl.conns <- mk("198.51.100.2")
	var held []net.Conn
	for i := 0; i < 3; i++ { // the third from .1 is closed and skipped
		c, err := ll.Accept()
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	if got := held[2].RemoteAddr().String(); !strings.HasPrefix(got, "198.51.100.2") {
		t.Fatalf("third accepted connection from %s, want the other address", got)
	}
	if n := ll.open("198.51.100.1"); n != 2 {
		t.Fatalf("open from .1 = %d", n)
	}
	held[0].Close()
	held[0].Close() // twice: counted once
	if n := ll.open("198.51.100.1"); n != 1 {
		t.Fatalf("after a close, open from .1 = %d", n)
	}
	for i := 0; i < 5; i++ { // the trusted proxy is not limited
		fl.conns <- mk("192.0.2.50")
	}
	for i := 0; i < 5; i++ {
		if _, err := ll.Accept(); err != nil {
			t.Fatal(err)
		}
	}
}

// An agency admin cannot write unbounded data into the server-wide config
// through the MCX group-type route.
func TestChannelGroupTypeInputLimits(t *testing.T) {
	s := newWebTestServer(t)
	s.configFile = t.TempDir() + "/config.json"
	h := s.webHandler()
	big := strings.Repeat("A", 5<<20)
	for name, body := range map[string]string{
		"5 MB broadcast user":  `{"channel":3,"group_type":"broadcast","broadcast_user":"` + big + `"}`,
		"markup":               `{"channel":3,"group_type":"broadcast","broadcast_user":"<img src=x onerror=alert(1)>"}`,
		"channel out of range": `{"channel":900001,"group_type":"emergency"}`,
		"negative channel":     `{"channel":-1,"group_type":"emergency"}`,
	} {
		rec := doReq(h, "POST", "/api/channel-group-types", "fireadmin", body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, rec.Code)
		}
	}
	if len(s.config.ChannelGroupTypes)+len(s.config.BroadcastUsers) != 0 {
		t.Fatalf("refused requests stored entries: %v %v", s.config.ChannelGroupTypes, s.config.BroadcastUsers)
	}
	if rec := doReq(h, "POST", "/api/channel-group-types", "fireadmin", `{"channel":3,"group_type":"broadcast","broadcast_user":"Engine 7"}`); rec.Code != http.StatusOK {
		t.Fatalf("valid broadcast setting: %d %s", rec.Code, rec.Body.String())
	}
	for ch := 0; ch < maxGroupTypesPerAgency+5; ch++ {
		doReq(h, "POST", "/api/channel-group-types", "fireadmin", fmt.Sprintf(`{"channel":%d,"group_type":"emergency"}`, ch))
	}
	if n := countKeysWithPrefix(s.config.ChannelGroupTypes, "fire:"); n > maxGroupTypesPerAgency {
		t.Fatalf("%d entries for one agency", n)
	}
}

// Every state-changing API route has a body cap, even one whose handler
// sets none.
func TestDefaultBodyLimitOnAPI(t *testing.T) {
	var read int64
	h := limitBodies(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := bufio.NewReader(r.Body).Discard(10 << 20)
		read = int64(n)
	}))
	req := httptest.NewRequest("PUT", "/api/my-agency/tak/groups", strings.NewReader(strings.Repeat("x", 3<<20)))
	h.ServeHTTP(httptest.NewRecorder(), req)
	if read > webDefaultBodyMax {
		t.Fatalf("handler read %d bytes, cap is %d", read, webDefaultBodyMax)
	}
}

// The bulk CSV upload has a row cap.
func TestBulkUsersRowCap(t *testing.T) {
	s := newWebTestServer(t)
	h := s.webHandler()
	var b strings.Builder
	b.WriteString("username,name,password,agency_id,role\n")
	for i := 0; i <= maxBulkUserRows; i++ {
		fmt.Fprintf(&b, "u%d,U %d,Long-Password-%d,fire,user\n", i, i, i)
	}
	rec := doReq(h, "POST", "/api/users/bulk", "fireadmin", b.String())
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("%d-row upload: %d, want 400", maxBulkUserRows+1, rec.Code)
	}
	if len(s.users) != 0 {
		t.Fatalf("%d users created from a refused upload", len(s.users))
	}
}

// The dashboard WebSocket refuses a large frame from the browser.
func TestDashboardWebSocketReadLimit(t *testing.T) {
	s := newWebTestServer(t)
	srv := httptest.NewServer(s.webHandler())
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"
	c, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Cookie": {"session=fireadmin"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("x", 1<<20)))
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for {
		if _, _, err := c.ReadMessage(); err != nil {
			if strings.Contains(err.Error(), "timeout") {
				t.Fatal("socket still open after a 1 MB frame")
			}
			return
		}
	}
}

// A console cannot queue messages for an unbounded number of invented units.
func TestPendingConsoleMessagesBounded(t *testing.T) {
	s := newWebTestServer(t)
	console := &Client{Username: "desk1", AgencyID: "fire"}
	for i := 0; i < pendingUnitsMax+50; i++ {
		s.consoleSendMessage(console, "hello", &messageTarget{Agency: "fire", User: fmt.Sprintf("nobody-%d", i)}, "", "")
	}
	o := s.ops()
	o.mu.Lock()
	n := len(o.pending)
	o.mu.Unlock()
	if n > pendingUnitsMax {
		t.Fatalf("%d queues, cap %d", n, pendingUnitsMax)
	}
}

// Error replies are valid JSON whatever the error text holds.
func TestErrorBodyIsJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	writeErrorBody(rec, `user "a\b" exists`)
	var v map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || v["error"] != `user "a\b" exists` {
		t.Fatalf("%q: %v", rec.Body.String(), err)
	}
}
