package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// mustFinish runs fn; when it is not back in time the test fails with every
// goroutine's stack (what holds which lock).
func mustFinish(t *testing.T, what string, d time.Duration, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s: stuck for %v\n%s", what, d, allStacks())
	}
}

// v4.25.0: with a group made in the app, the channel list of a console took
// GroupManager.mu twice (dispatchDirectory, then the listener count of the
// group's row) while it held s.mu, and the whole server stood still.
func TestConsoleListWithAppMadeGroup(t *testing.T) {
	s, _, _, _, ch, _ := amRig(t)
	mustFinish(t, "the console's channel list", 10*time.Second, func() {
		for _, agency := range []string{"", "a1", "a2"} {
			_, rows := s.dispatchDirectory(agency)
			n := 0
			for _, r := range rows {
				if r.Channel == ch {
					n++
					if r.Agency != "a1" || r.Kind != "adhoc" || r.Name != "Team" || r.Listening == nil {
						t.Errorf("console of %q: group row %+v", agency, r)
					}
				}
			}
			if want := map[bool]int{true: 0, false: 1}[agency == "a2"]; n != want {
				t.Errorf("console of %q: %d group rows, want %d", agency, n, want)
			}
		}
		// The incident page's channel choice reads the same list.
		if order, _ := s.incidentChannelChoices("a1"); len(order) == 0 || containsInt(order, ch) {
			t.Errorf("incident channels %v", order)
		}
	})
}

// The same through the real paths: a phone makes a group with units of two
// agencies, two radio gateways JOIN their bridge channels again and again,
// phones talk and send heartbeats, and consoles come and go.
func TestGroupGatewaysAndConsolesTogether(t *testing.T) {
	s, sink, p := inviteRig(t)
	s.networkTimeSeries = NewNetworkTimeSeries()
	addTestSession(s, "super", "root", "super_admin", "")
	addTestSession(s, "a1desk", "desk1", "dispatch", "a1")
	addTestSession(s, "a2desk", "desk2", "dispatch", "a2")
	s.mu.Lock()
	s.lmrBridges["b1"] = &LMRBridge{ID: "b1", Username: "gwone", OwnerAgencyID: "a1", Agencies: []string{"a1", "a2"}, Channel: 100, Enabled: true}
	s.lmrBridges["b2"] = &LMRBridge{ID: "b2", Username: "gwtwo", OwnerAgencyID: "a1", Agencies: []string{"a1"}, Channel: 101, Enabled: true}
	s.mu.Unlock()
	p["gwone"] = xPhoneOn(t, s, sink, "a1", "gwone", 100, false)
	p["gwtwo"] = xPhoneOn(t, s, sink, "a1", "gwtwo", 101, false)
	srv := httptest.NewServer(s.webHandler())
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws/dispatch"

	createGroup(s, p["a1u1"], "a1u1", "Team", "a1u2", "a2u1", "ghost")
	ch := s.groupMgr.adhocGroupList()[0]["channel"].(int)
	if ch != 50 {
		t.Fatalf("group on channel %d", ch)
	}

	stop := make(chan struct{})
	var busy, consoles sync.WaitGroup
	loop := func(fn func(i int)) {
		busy.Add(1)
		go func() {
			defer busy.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
					fn(i)
				}
			}
		}()
	}
	loop(func(int) { join(s, p["gwone"], "gwone", 100); join(s, p["gwtwo"], "gwtwo", 101) })
	loop(func(int) {
		for _, u := range []string{"a1u2", "a2u1"} {
			amAccept(s, p, ch, u)
			join(s, p[u], u, ch)
			s.handleHeartbeat(&HeartbeatPacket{Username: u, Flags: HeartbeatFlagCatalog}, p[u])
			join(s, p[u], u, 1)
			cmMon(s, p[u], ch)
		}
	})
	loop(func(i int) { xTalk(s, p["a1u1"], "a1u1", uint16(i)); time.Sleep(time.Millisecond) })

	watch := func(cookie string, group bool) {
		defer consoles.Done()
		for round := 0; round < 4; round++ {
			c, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Cookie": {"session=" + cookie}})
			if err != nil {
				t.Errorf("console %s: %v", cookie, err)
				return
			}
			// The list on connecting, then the one of the 2 s tick.
			for lists := 0; lists < 1+round%2; {
				var m struct {
					Type string `json:"type"`
					Data struct {
						Channels []dispatchChannel `json:"channels"`
					} `json:"data"`
				}
				_, data, err := c.ReadMessage()
				if err != nil {
					t.Errorf("console %s: %v", cookie, err)
					break
				}
				if json.Unmarshal(data, &m) != nil || m.Type != "update" {
					continue
				}
				lists++
				seen := false
				for _, r := range m.Data.Channels {
					seen = seen || r.Channel == ch && r.Kind == "adhoc"
				}
				if seen != group {
					t.Errorf("console %s: group shown %v, want %v", cookie, seen, group)
				}
			}
			c.Close()
		}
	}
	mustFinish(t, "consoles beside gateways and a group", 40*time.Second, func() {
		consoles.Add(3)
		go watch("super", true)
		go watch("a1desk", true)
		go watch("a2desk", false)
		consoles.Wait()
	})
	close(stop)
	mustFinish(t, "the phones and gateways", 10*time.Second, busy.Wait)
	srv.Close()
}

// The Handsets page read the caller's session (s.mu) again while it held
// s.mu for reading: with a writer waiting in between, both wait for ever.
func TestHandsetsPageBesideWriters(t *testing.T) {
	s, _, _ := hsServer(t)
	h := s.webHandler()
	stop := make(chan struct{})
	var writers sync.WaitGroup
	for i := 0; i < 4; i++ {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for {
				select {
				case <-stop:
					return
				default:
					s.mu.Lock()
					s.mu.Unlock() //nolint:staticcheck // only the waiting matters
				}
			}
		}()
	}
	mustFinish(t, "the Handsets page", 30*time.Second, func() {
		for i := 0; i < 1500; i++ {
			for _, path := range []string{"/api/my-agency/handsets", "/api/my-agency/handset-profile"} {
				if rec := doReq(h, "GET", path, "tok-root", ""); rec.Code != 200 {
					t.Errorf("%s: %d", path, rec.Code)
					return
				}
			}
		}
	})
	close(stop)
	writers.Wait()
}

func TestLockWatch(t *testing.T) {
	const tick = 5 * time.Millisecond
	stuck := make(chan struct{}, 8)
	bark := func() { stuck <- struct{}{} }

	// A lock that is taken often and held for a while is not stuck.
	var mu sync.Mutex
	stop, over := make(chan struct{}), make(chan struct{})
	go func() {
		lockWatch(stop, tick, 40, func() { mu.Lock(); time.Sleep(tick); mu.Unlock() }, bark)
		close(over)
	}()
	for i := 0; i < 10; i++ {
		mu.Lock()
		time.Sleep(3 * tick)
		mu.Unlock()
	}
	close(stop)
	<-over
	if len(stuck) != 0 {
		t.Fatal("called a busy lock stuck")
	}

	// One that is never given back is, once.
	mu.Lock()
	go lockWatch(make(chan struct{}), tick, 4, func() { mu.Lock(); mu.Unlock() }, bark)
	select {
	case <-stuck:
	case <-time.After(10 * time.Second):
		t.Fatal("a stuck lock was not noticed")
	}
	time.Sleep(10 * tick)
	mu.Unlock()
	if len(stuck) != 0 {
		t.Fatal("called stuck more than once")
	}
}
