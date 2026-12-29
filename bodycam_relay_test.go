// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/gorilla/websocket"
	"github.com/pion/rtp"
)

// A 1920x1080 baseline SPS (picture order type 2: DTS = PTS), a PPS and
// stand-in slices: enough for the relay, which never decodes them.
var (
	brSPS   = []byte{0x67, 0x42, 0xc0, 0x28, 0xd9, 0x00, 0x78, 0x02, 0x27, 0xe5, 0x84, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60, 0xc9, 0x20}
	brPPS   = []byte{0x68, 0xce, 0x3c, 0x80}
	brIDR   = []byte{0x65, 0x88, 0x84, 0x00, 0x33, 0xff}
	brSlice = []byte{0x41, 0x9a, 0x02, 0x04, 0x05}
)

const (
	brUser = "cam"
	brPass = "re@lay: pw"
)

// fakeRTSP: an RTSP server with one stream at any path, the login
// brUser/brPass, sending a frame every 20 ms (a keyframe every 10).
type fakeRTSP struct {
	t      *testing.T
	srv    *gortsplib.Server
	stream *gortsplib.ServerStream
	addr   string

	mu       sync.Mutex
	sessions int // open now
	opened   int
	stop     chan struct{}
	stopOnce sync.Once
}

func (f *fakeRTSP) OnSessionOpen(*gortsplib.ServerHandlerOnSessionOpenCtx) {
	f.mu.Lock()
	f.sessions++
	f.opened++
	f.mu.Unlock()
}

func (f *fakeRTSP) OnSessionClose(*gortsplib.ServerHandlerOnSessionCloseCtx) {
	f.mu.Lock()
	f.sessions--
	f.mu.Unlock()
}

func (f *fakeRTSP) OnDescribe(ctx *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	if !ctx.Conn.VerifyCredentials(ctx.Request, brUser, brPass) {
		return &base.Response{StatusCode: base.StatusUnauthorized}, nil, liberrors.ErrServerAuth{}
	}
	return &base.Response{StatusCode: base.StatusOK}, f.stream, nil
}

func (f *fakeRTSP) OnSetup(ctx *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	if !ctx.Conn.VerifyCredentials(ctx.Request, brUser, brPass) {
		return &base.Response{StatusCode: base.StatusUnauthorized}, nil, liberrors.ErrServerAuth{}
	}
	return &base.Response{StatusCode: base.StatusOK}, f.stream, nil
}

func (f *fakeRTSP) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	return &base.Response{StatusCode: base.StatusOK}, nil
}

func (f *fakeRTSP) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions, f.opened
}

func (f *fakeRTSP) close() {
	f.stopOnce.Do(func() {
		close(f.stop)
		f.stream.Close()
		f.srv.Close()
	})
}

// newFakeRTSP starts one; h264 false serves M-JPEG instead.
func newFakeRTSP(t *testing.T, h264 bool) *fakeRTSP { return newFakeRTSPWith(t, h264, nil) }

// brAAC: 16 kHz mono AAC-LC, as the handset sends it.
func brAAC() *format.MPEG4Audio {
	return &format.MPEG4Audio{PayloadTyp: 97, SizeLength: 13, IndexLength: 3, IndexDeltaLength: 3,
		Config: &mpeg4audio.AudioSpecificConfig{Type: mpeg4audio.ObjectTypeAACLC, SampleRate: 16000, ChannelCount: 1, ChannelConfig: 1}}
}

// brAudioFrame: a stand-in AAC frame (never decoded), numbered.
func brAudioFrame(i int) []byte { return []byte{0x21, 0x10, 0x05, byte(i), byte(i >> 8)} }

// newFakeRTSPWith: with audio (AAC or Opus) a second track too, a sound
// packet of 1024 samples every 64 ms of stream time, sent with the video.
func newFakeRTSPWith(t *testing.T, h264 bool, audio format.Format) *fakeRTSP {
	t.Helper()
	f := &fakeRTSP{t: t, stop: make(chan struct{})}
	f.srv = &gortsplib.Server{Handler: f, RTSPAddress: "127.0.0.1:0"}
	if err := f.srv.Start(); err != nil {
		t.Fatal(err)
	}
	f.addr = f.srv.NetListener().Addr().String()
	var forma format.Format = &format.H264{PayloadTyp: 96, PacketizationMode: 1}
	if !h264 {
		forma = &format.MJPEG{}
	}
	desc := &description.Session{Medias: []*description.Media{{Type: description.MediaTypeVideo, Formats: []format.Format{forma}}}}
	if audio != nil {
		desc.Medias = append(desc.Medias, &description.Media{Type: description.MediaTypeAudio, Formats: []format.Format{audio}})
	}
	f.stream = &gortsplib.ServerStream{Server: f.srv, Desc: desc}
	if err := f.stream.Initialize(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.close)
	if h264 {
		enc, err := forma.(*format.H264).CreateEncoder()
		if err != nil {
			t.Fatal(err)
		}
		var sound func(k int) []*rtp.Packet
		switch a := audio.(type) {
		case *format.MPEG4Audio:
			aenc, err := a.CreateEncoder()
			if err != nil {
				t.Fatal(err)
			}
			sound = func(k int) []*rtp.Packet {
				pkts, _ := aenc.Encode([][]byte{brAudioFrame(k)})
				return pkts
			}
		case *format.Opus:
			aenc, err := a.CreateEncoder()
			if err != nil {
				t.Fatal(err)
			}
			sound = func(k int) []*rtp.Packet {
				pkt, _ := aenc.Encode([]byte{0xfc, 0xff, 0xfe})
				return []*rtp.Packet{pkt}
			}
		}
		go func() {
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			k := 0 // sound packets sent
			for i := 0; ; i++ {
				select {
				case <-f.stop:
					return
				case <-tick.C:
				}
				au := [][]byte{brSlice}
				if i%10 == 0 {
					au = [][]byte{brSPS, brPPS, brIDR}
				}
				pkts, err := enc.Encode(au)
				if err != nil {
					return
				}
				for _, p := range pkts {
					p.Timestamp = uint32(i * 1800)
					f.stream.WritePacketRTP(desc.Medias[0], p)
				}
				for sound != nil && k*64 <= i*20 {
					clock := 16000
					if _, opus := audio.(*format.Opus); opus {
						clock = 48000
					}
					for _, p := range sound(k) {
						p.Timestamp = uint32(k * 64 * clock / 1000)
						f.stream.WritePacketRTP(desc.Medias[1], p)
					}
					k++
				}
			}
		}()
	}
	return f
}

// brURL: the address a handset reports for the fake (login encoded).
func (f *fakeRTSP) brURL(pass string) string {
	return "rtsp://" + brUser + ":" + url.PathEscape(pass) + "@" + f.addr + "/units/x"
}

// brRig: a server with alice streaming from the fake, its web handler on
// a test listener, loopback allowed for the relay, short timings.
type brRig struct {
	s     *Server
	sink  *secSink
	addrs map[string]*net.UDPAddr
	fake  *fakeRTSP
	web   *httptest.Server
	logs  *bytes.Buffer
}

func newBrRig(t *testing.T, h264 bool) *brRig { return newBrRigWith(t, h264, nil) }

func newBrRigWith(t *testing.T, h264 bool, audio format.Format) *brRig {
	t.Helper()
	oldCheck, oldRecheck, oldFirst := bcDialCheck, bodycamRecheck, bcFirstFrameWait
	oldRelays, oldViewers := bcRelaysPerAgency, bcViewersPerRelay
	bcDialCheck = func(net.IP) error { return nil }
	bodycamRecheck = 200 * time.Millisecond
	bcFirstFrameWait = 3 * time.Second
	var srvRef *Server
	t.Cleanup(func() {
		// Every relay and console goroutine is done before the timings change
		// back (the web listener and the fake close first: cleanups run in
		// reverse).
		if srvRef != nil {
			srvRef.bodycamRelays.mu.Lock()
			for _, r := range srvRef.bodycamRelays.relays {
				r.fail(bcErrShutdown)
			}
			srvRef.bodycamRelays.mu.Unlock()
			srvRef.bodycamRelays.wg.Wait()
		}
		bcDialCheck, bodycamRecheck, bcFirstFrameWait = oldCheck, oldRecheck, oldFirst
		bcRelaysPerAgency, bcViewersPerRelay = oldRelays, oldViewers
	})
	logs := &bytes.Buffer{}
	log.SetOutput(&lockedWriter{w: logs})
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	s, sink, addrs := hsServer(t)
	srvRef = s
	addTestSession(s, "tok-d1", "desk1", "dispatch", "a1")
	addTestSession(s, "tok-d1b", "desk1b", "dispatch", "a1")
	addTestSession(s, "tok-d2", "desk2", "dispatch", "a2")
	r := &brRig{s: s, sink: sink, addrs: addrs, fake: newFakeRTSPWith(t, h264, audio), logs: logs}
	r.live("alice", r.fake.brURL(brPass))
	r.web = httptest.NewServer(s.webHandler())
	t.Cleanup(r.web.Close)
	return r
}

type lockedWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (r *brRig) logText() string {
	lw := log.Writer().(*lockedWriter)
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return r.logs.String()
}

func (r *brRig) live(user, raw string) {
	rep := hsReport(0)
	rep.Cam = "live"
	rep.URL = raw
	hsSendReport(r.s, r.sink, r.addrs[user], rep)
}

// dial opens the console stream; code is the HTTP status when refused.
func (r *brRig) dial(t *testing.T, token, query string) (*websocket.Conn, int) {
	t.Helper()
	u := "ws" + strings.TrimPrefix(r.web.URL, "http") + "/api/dispatch/bodycam/stream" + query
	hdr := http.Header{}
	if token != "" {
		hdr.Set("Cookie", "session="+token)
	}
	c, resp, err := websocket.DefaultDialer.Dial(u, hdr)
	if err != nil {
		if resp != nil {
			return nil, resp.StatusCode
		}
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c, 101
}

// next reads one message (text as a map, binary as bytes).
func brNext(t *testing.T, c *websocket.Conn) (map[string]interface{}, []byte) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	typ, data, err := c.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if typ == websocket.TextMessage {
		var m map[string]interface{}
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatalf("text %q", data)
		}
		return m, nil
	}
	return nil, data
}

// brError reads until an error message (skipping video), then expects the
// close.
func brError(t *testing.T, c *websocket.Conn) string {
	t.Helper()
	for {
		c.SetReadDeadline(time.Now().Add(8 * time.Second))
		typ, data, err := c.ReadMessage()
		if err != nil {
			t.Fatalf("closed without a message: %v", err)
		}
		if typ != websocket.TextMessage {
			continue
		}
		var m map[string]interface{}
		json.Unmarshal(data, &m)
		if e, ok := m["error"].(string); ok {
			if _, _, err := c.ReadMessage(); err == nil {
				t.Fatal("still open after the error")
			}
			return e
		}
	}
}

// brStart reads the info, the init segment and the first fragment, checking
// each.
func brStart(t *testing.T, c *websocket.Conn) {
	t.Helper()
	info, _ := brNext(t, c)
	if info["codec"] != "avc1.42c028" || info["width"] != float64(1920) || info["height"] != float64(1080) {
		t.Fatalf("info: %v", info)
	}
	_, init := brNext(t, c)
	if len(init) < 8 || string(init[4:8]) != "ftyp" {
		t.Fatalf("init: % x", init[:min(16, len(init))])
	}
	var in fmp4.Init
	if err := in.Unmarshal(bytes.NewReader(init)); err != nil || len(in.Tracks) != 1 {
		t.Fatalf("init: %v", err)
	}
	if h, ok := in.Tracks[0].Codec.(*codecs.H264); !ok || !bytes.Equal(h.SPS, brSPS) || !bytes.Equal(h.PPS, brPPS) {
		t.Fatalf("init codec: %#v", in.Tracks[0].Codec)
	}
	_, frag := brNext(t, c)
	if len(frag) < 8 || string(frag[4:8]) != "moof" {
		t.Fatalf("fragment: % x", frag[:min(16, len(frag))])
	}
}

func brWait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting: %s", what)
}

// Init segment then fragments; a second console shares the one upstream
// session; it closes when the last one leaves; nothing logs the login.
func TestBodycamRelayStreamsAndShares(t *testing.T) {
	r := newBrRig(t, true)
	c1, code := r.dial(t, "tok-d1", "?agency=a1&unit=alice")
	if code != 101 {
		t.Fatalf("dial: %d", code)
	}
	brStart(t, c1)
	// Fragments keep coming, keyframes among them.
	for i := 0; i < 12; i++ {
		if _, frag := brNext(t, c1); len(frag) < 8 || string(frag[4:8]) != "moof" {
			t.Fatal("not a fragment")
		}
	}
	c2, _ := r.dial(t, "tok-d1b", "?unit=alice")
	brStart(t, c2) // a late joiner: info and init at once, then from a keyframe
	c3, _ := r.dial(t, "tok-root", "?agency=a1&unit=alice")
	brStart(t, c3)
	if sessions, opened := r.fake.counts(); sessions != 1 || opened != 1 {
		t.Fatalf("upstream sessions %d, opened %d: not shared", sessions, opened)
	}
	c1.Close()
	c2.Close()
	time.Sleep(300 * time.Millisecond)
	if sessions, _ := r.fake.counts(); sessions != 1 {
		t.Fatal("upstream closed while a console still watches")
	}
	c3.Close()
	brWait(t, "upstream closed after the last console left", func() bool { s, _ := r.fake.counts(); return s == 0 })
	r.s.bodycamRelays.mu.Lock()
	n := len(r.s.bodycamRelays.relays)
	r.s.bodycamRelays.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d relays left", n)
	}
	logs := r.logText()
	if !strings.Contains(logs, "Body cam relay of \"alice\" [a1] started") || !strings.Contains(logs, "stopped") ||
		!strings.Contains(logs, "watched through this server by \"desk1\"") {
		t.Fatalf("log: %s", logs)
	}
	for _, secret := range []string{brPass, url.PathEscape(brPass), "lay: pw"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("login logged: %s", logs)
		}
	}
}

// The stream endpoint: the same sessions, roles and visibility as
// /api/dispatch/bodycam.
func TestBodycamRelayRefusals(t *testing.T) {
	r := newBrRig(t, true)
	addTestSession(r.s, "tok-guest", "viewer", "agency_user", "a1")
	for _, c := range []struct {
		token, query string
		want         int
	}{
		{"", "?agency=a1&unit=alice", http.StatusUnauthorized},
		{"tok-nope", "?agency=a1&unit=alice", http.StatusUnauthorized},
		{"tok-guest", "?agency=a1&unit=alice", http.StatusForbidden},
		{"tok-d2", "?agency=a1&unit=alice", http.StatusNotFound}, // another agency's console
		{"tok-d2", "?unit=alice", http.StatusNotFound},
		{"tok-d1", "?agency=a1&unit=bob", http.StatusNotFound}, // not streaming
		{"tok-d1", "?agency=a1&unit=nobody", http.StatusNotFound},
	} {
		if _, code := r.dial(t, c.token, c.query); code != c.want {
			t.Fatalf("%s %s: %d, want %d", c.token, c.query, code, c.want)
		}
	}
	// Out of service: no position, no video.
	r.s.setUnitStatus("a1", "alice", unitStatusOutOfService, "", "")
	if _, code := r.dial(t, "tok-d1", "?unit=alice"); code != http.StatusNotFound {
		t.Fatalf("out of service: %d", code)
	}
	r.s.setUnitStatus("a1", "alice", 1, "", "")
	r.live("alice", r.fake.brURL(brPass))
	// A viewer address set: the console plays by WebRTC, not through here.
	b := hsFullBody()
	b["viewer"] = map[string]interface{}{"url": "https://webrtc.example.org"}
	hsSave(t, r.s, "tok-a1", b)
	if _, code := r.dial(t, "tok-d1", "?unit=alice"); code != http.StatusNotFound {
		t.Fatalf("viewer address set: %d", code)
	}
	b["viewer"] = map[string]interface{}{"url": ""}
	hsSave(t, r.s, "tok-a1", b)
	if c, code := r.dial(t, "tok-d1", "?unit=alice"); code != 101 {
		t.Fatalf("viewer address cleared: %d", code)
	} else {
		brStart(t, c)
	}
	// The same for a stream published over SRT.
	b["viewer"] = map[string]interface{}{"url": "https://webrtc.example.org"}
	hsSave(t, r.s, "tok-a1", b)
	r.live("alice", "srt://192.0.2.10:8890?streamid=publish:units/alice")
	if _, code := r.dial(t, "tok-d1", "?unit=alice"); code != http.StatusNotFound {
		t.Fatalf("srt with a viewer address: %d", code)
	}
}

// A stream published over SRT or RTMP is read back over RTSP from the same
// host with the same login, on the agency's read port; the login and the SRT
// passphrase reach neither the log nor the console.
func TestBodycamRelayReadsBack(t *testing.T) {
	const passphrase = "relay-passphrase-1"
	for _, scheme := range []string{"srt", "rtmp"} {
		r := newBrRig(t, true)
		_, port, _ := net.SplitHostPort(r.fake.addr)
		n, _ := strconv.Atoi(port)
		b := hsFullBody()
		b["viewer"] = map[string]interface{}{"read_port": n}
		if code, out := hsSave(t, r.s, "tok-a1", b); code != 200 {
			t.Fatalf("save: %d %s", code, out)
		}
		login := escapeLogin(brPass)
		raw := "srt://127.0.0.1:8890?streamid=publish:units/x:" + brUser + ":" + login + "&passphrase=" + passphrase
		if scheme == "rtmp" {
			raw = "rtmp://127.0.0.1:1935/units/x?user=" + brUser + "&pass=" + login
		}
		r.live("alice", raw)
		c, code := r.dial(t, "tok-d1", "?unit=alice")
		if code != 101 {
			t.Fatalf("%s: %d", scheme, code)
		}
		brStart(t, c)
		l := r.logText()
		if strings.Contains(l, login) || strings.Contains(l, brPass) || strings.Contains(l, passphrase) ||
			!strings.Contains(l, "rtsp://"+brUser+":XX@"+r.fake.addr+"/units/x") {
			t.Fatalf("%s log: %s", scheme, l)
		}
		// Other read settings while watching: this relay ends.
		b["viewer"] = map[string]interface{}{"read_port": 1}
		hsSave(t, r.s, "tok-a1", b)
		if msg := brError(t, c); msg != bcErrStopped {
			t.Fatalf("%s: read port changed: %q", scheme, msg)
		}
	}
}

// The read-back address is refused on this host like a reported one.
func TestBodycamRelayReadBackRefusesLocal(t *testing.T) {
	r := newBrRig(t, true)
	bcDialCheck = bcRefuseLocal
	for _, raw := range []string{"srt://127.0.0.1:8890?streamid=publish:units/x", "rtmp://[::1]:1935/units/x",
		"srt://169.254.1.2:8890?streamid=publish:units/x"} {
		r.live("alice", raw)
		c, code := r.dial(t, "tok-d1", "?unit=alice")
		if code != 101 {
			t.Fatalf("%s: %d", raw, code)
		}
		if msg := brError(t, c); msg != bcErrReach {
			t.Fatalf("%s: %q", raw, msg)
		}
		r.live("alice", "rtsp://media.example.org/other") // a camera change, not spaced out
	}
	if opened, _ := r.fake.counts(); opened != 0 {
		t.Fatalf("%d sessions reached this host", opened)
	}
}

// Access lost, camera stopped or the session ending while watching: closed
// with a reason.
func TestBodycamRelayRechecks(t *testing.T) {
	r := newBrRig(t, true)
	c, _ := r.dial(t, "tok-d1", "?unit=alice")
	brStart(t, c)
	r.s.setUnitStatus("a1", "alice", unitStatusOutOfService, "", "")
	if e := brError(t, c); e != bcErrStopped {
		t.Fatalf("out of service: %q", e)
	}
	r.s.setUnitStatus("a1", "alice", 1, "", "")
	r.live("alice", r.fake.brURL(brPass))
	c, _ = r.dial(t, "tok-d1", "?unit=alice")
	brStart(t, c)
	off := hsReport(0)
	off.Cam = "off"
	hsSendReport(r.s, r.sink, r.addrs["alice"], off)
	if e := brError(t, c); e != bcErrStopped {
		t.Fatalf("camera off: %q", e)
	}
	r.live("alice", r.fake.brURL(brPass))
	c, _ = r.dial(t, "tok-d1", "?unit=alice")
	brStart(t, c)
	r.s.mu.Lock()
	delete(r.s.webSessions, "tok-d1")
	r.s.mu.Unlock()
	if e := brError(t, c); e != bcErrAccess {
		t.Fatalf("session ended: %q", e)
	}
	brWait(t, "upstream closed", func() bool { s, _ := r.fake.counts(); return s == 0 })
}

// The media server ending the stream, refusing the login, or serving
// another format: closed with the reason; the login never in a message.
func TestBodycamRelayUpstreamErrors(t *testing.T) {
	r := newBrRig(t, true)
	c, _ := r.dial(t, "tok-d1", "?unit=alice")
	brStart(t, c)
	r.fake.close()
	if e := brError(t, c); e != bcErrEnded && e != bcErrReach {
		t.Fatalf("upstream ended: %q", e)
	}

	r = newBrRig(t, true)
	r.live("alice", r.fake.brURL("wrong: pass"))
	c, _ = r.dial(t, "tok-d1", "?unit=alice")
	if e := brError(t, c); e != bcErrLogin {
		t.Fatalf("login refused: %q", e)
	}

	r = newBrRig(t, false)
	c, _ = r.dial(t, "tok-d1", "?unit=alice")
	if e := brError(t, c); e != bcErrFormat {
		t.Fatalf("M-JPEG: %q", e)
	}

	// Nothing listening.
	r = newBrRig(t, true)
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	r.live("alice", "rtsp://"+brUser+":"+url.PathEscape(brPass)+"@127.0.0.1:"+strconv.Itoa(port)+"/units/x")
	c, _ = r.dial(t, "tok-d1", "?unit=alice")
	if e := brError(t, c); e != bcErrReach {
		t.Fatalf("unreachable: %q", e)
	}
	if strings.Contains(r.logText(), brPass) {
		t.Fatal("login logged")
	}
}

// This host itself is never read from (loopback, link-local and the like),
// checked on the address actually dialled.
// The login message follows the RTSP answer, not digits in the error text
// (a port such as 54033 was once taken for a 403).
func TestBodycamUpstreamMessage(t *testing.T) {
	u := &streamURL{}
	for _, c := range []struct {
		err  error
		want string
	}{
		{errors.New("dial tcp 127.0.0.1:54033: connect: connection refused"), bcErrReach},
		{errors.New("dial tcp 127.0.0.1:40123: connect: connection refused"), bcErrReach},
		{liberrors.ErrClientBadStatusCode{Code: base.StatusUnauthorized, Message: "Unauthorized"}, bcErrLogin},
		{fmt.Errorf("describe: %w", liberrors.ErrClientBadStatusCode{Code: base.StatusForbidden}), bcErrLogin},
		{liberrors.ErrClientAuthSetup{Err: errors.New("no supported method")}, bcErrLogin},
	} {
		if got := bcUpstreamMsg(c.err, u); got != c.want {
			t.Errorf("%v: %q, want %q", c.err, got, c.want)
		}
	}
	if got := bcUpstreamMsg(liberrors.ErrClientBadStatusCode{Code: base.StatusNotFound, Message: "path 401"}, u); got == bcErrLogin {
		t.Errorf("404 answered as a refused login")
	}
}

func TestBodycamRelayRefusesLocalAddresses(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "::1", "0.0.0.0", "::", "169.254.1.1", "fe80::1", "224.0.0.1"} {
		if bcRefuseLocal(net.ParseIP(ip)) == nil {
			t.Fatalf("%s allowed", ip)
		}
	}
	for _, ip := range []string{"192.0.2.10", "10.0.0.5", "2001:db8::7"} {
		if bcRefuseLocal(net.ParseIP(ip)) != nil {
			t.Fatalf("%s refused", ip)
		}
	}
	r := newBrRig(t, true)
	bcDialCheck = bcRefuseLocal // the fake listens on loopback
	c, _ := r.dial(t, "tok-d1", "?unit=alice")
	if e := brError(t, c); e != bcErrReach {
		t.Fatalf("loopback read: %q", e)
	}
	if _, opened := r.fake.counts(); opened != 0 {
		t.Fatal("a session reached the loopback server")
	}
}

// At most bcRelaysPerAgency units relayed per agency, and
// bcViewersPerRelay consoles per unit.
func TestBodycamRelayLimits(t *testing.T) {
	r := newBrRig(t, true)
	bcRelaysPerAgency, bcViewersPerRelay = 1, 1
	c, _ := r.dial(t, "tok-d1", "?unit=alice")
	brStart(t, c)
	c2, _ := r.dial(t, "tok-d1b", "?unit=alice")
	if e := brError(t, c2); e != bcErrFull {
		t.Fatalf("second console: %q", e)
	}
	r.live("bob", r.fake.brURL(brPass))
	c3, _ := r.dial(t, "tok-d1", "?unit=bob")
	if e := brError(t, c3); e != bcErrBusy {
		t.Fatalf("second unit: %q", e)
	}
	// Another agency has its own allowance.
	r.live("carol", r.fake.brURL(brPass))
	addTestSession(r.s, "tok-d2", "desk2", "dispatch", "a2")
	c4, _ := r.dial(t, "tok-d2", "?unit=carol")
	brStart(t, c4)
}

// A console that falls behind skips to the next keyframe, and is closed
// when it keeps falling behind; a new console starts at a keyframe.
func TestBodycamRelaySlowConsole(t *testing.T) {
	r := &bcRelay{viewers: map[*bcViewer]bool{}}
	v := &bcViewer{ch: make(chan bcMsg, 2), done: make(chan struct{})}
	fresh := &bcViewer{ch: make(chan bcMsg, 64), needKey: true, done: make(chan struct{})}
	r.viewers[v], r.viewers[fresh] = true, true
	r.broadcast(bcMsg{data: []byte("p1")})
	if len(fresh.ch) != 0 {
		t.Fatal("a new console got a frame before a keyframe")
	}
	r.broadcast(bcMsg{data: []byte("k1"), key: true})
	r.broadcast(bcMsg{data: []byte("p2")})
	if len(fresh.ch) != 2 || (<-fresh.ch).key != true {
		t.Fatal("a new console starts at the keyframe")
	}
	// v's queue (2) is full now: the next frame is skipped, and so is
	// everything up to a keyframe.
	r.broadcast(bcMsg{data: []byte("p3")})
	if !v.needKey || v.skips != 1 {
		t.Fatalf("skip: %+v", v)
	}
	<-v.ch
	<-v.ch
	r.broadcast(bcMsg{data: []byte("p4")})
	if len(v.ch) != 0 {
		t.Fatal("a frame after a skip without a keyframe")
	}
	r.broadcast(bcMsg{data: []byte("k2"), key: true})
	if len(v.ch) != 1 {
		t.Fatal("resumed at the keyframe")
	}
	for i := 0; i < 20 && r.viewers[v]; i++ {
		r.broadcast(bcMsg{data: []byte("k"), key: true})
	}
	if r.viewers[v] || !v.gone || v.errMsg != bcErrSlow {
		t.Fatalf("a console that keeps falling behind: %+v", v)
	}
	select {
	case <-v.done:
	default:
		t.Fatal("not told")
	}
}

// The muxer: waits for the parameters and a keyframe, one fragment per
// frame with rising times, ends on a changed SPS.
func TestBodycamMuxer(t *testing.T) {
	m := &bcMuxer{}
	if out, e := m.push([][]byte{brSlice}, 0); len(out) != 0 || e != "" {
		t.Fatal("started without a keyframe")
	}
	out, e := m.push([][]byte{brSPS, brPPS, brIDR}, 3000)
	if e != "" || len(out) != 2 || !out[0].text || !out[1].init {
		t.Fatalf("start: %+v %q", out, e)
	}
	var times []uint64
	for i := 2; i < 6; i++ {
		out, e = m.push([][]byte{brSlice}, int64(i)*3000)
		if e != "" || len(out) != 1 || out[0].text || out[0].init {
			t.Fatalf("frame %d: %+v %q", i, out, e)
		}
		var parts fmp4.Parts
		if err := parts.Unmarshal(out[0].data); err != nil || len(parts) != 1 || len(parts[0].Tracks[0].Samples) != 1 {
			t.Fatalf("fragment: %v", err)
		}
		pt := parts[0].Tracks[0]
		times = append(times, pt.BaseTime)
		if pt.Samples[0].Duration != 3000 {
			t.Fatalf("duration %d", pt.Samples[0].Duration)
		}
		if (i == 2) == pt.Samples[0].IsNonSyncSample {
			t.Fatalf("keyframe flag on frame %d", i)
		}
		if out[0].key != (i == 2) {
			t.Fatalf("key flag on frame %d", i)
		}
	}
	if times[0] != 0 || times[1] != 3000 || times[3] != 9000 {
		t.Fatalf("times: %v", times)
	}
	other := append([]byte(nil), brSPS...)
	other[3] = 0x1f
	if _, e := m.push([][]byte{other, brPPS, brIDR}, 30000); e != bcErrChanged {
		t.Fatalf("changed SPS: %q", e)
	}
	if _, e := (&bcMuxer{}).push([][]byte{{0x67, 0x00}, brPPS, brIDR}, 0); e != bcErrFormat {
		t.Fatalf("bad SPS: %q", e)
	}
}

// Some encoders repeat the parameter sets before each keyframe with the
// start code still on, as a unit of their own carrying the keyframe's
// time. It has no picture, so it must not become a sample.
func TestBodycamMuxerSkipsUnitsWithoutPicture(t *testing.T) {
	m := &bcMuxer{}
	if out, e := m.push([][]byte{brSPS, brPPS, brIDR}, 0); e != "" || len(out) != 2 {
		t.Fatalf("start: %+v %q", out, e)
	}
	if out, e := m.push([][]byte{brSlice}, 3000); e != "" || len(out) != 1 {
		t.Fatalf("frame: %+v %q", out, e)
	}
	sc := []byte{0, 0, 0, 1}
	junk := [][]byte{append(append([]byte(nil), sc...), brSPS...), append(append([]byte(nil), sc...), brPPS...)}
	if out, e := m.push(junk, 6000); e != "" || len(out) != 0 {
		t.Fatalf("a unit without a picture became a sample: %+v %q", out, e)
	}
	out, e := m.push([][]byte{brSPS, brPPS, brIDR}, 6000)
	if e != "" || len(out) != 1 {
		t.Fatalf("keyframe after it: %+v %q", out, e)
	}
	var parts fmp4.Parts
	if err := parts.Unmarshal(out[0].data); err != nil || parts[0].Tracks[0].Samples[0].Duration != 3000 {
		t.Fatalf("the frame before kept its real duration: %v", err)
	}
}

// brFrag reads one fragment: its sequence number, track, start and length
// (in the track's units), and whether it starts with a keyframe.
type brFragInfo struct {
	seq      uint32
	track    int
	base     uint64
	duration uint64
	key      bool
}

func brFrag(t *testing.T, c *websocket.Conn) brFragInfo {
	t.Helper()
	m, data := brNext(t, c)
	if m != nil {
		t.Fatalf("text in the fragments: %v", m)
	}
	var parts fmp4.Parts
	if err := parts.Unmarshal(data); err != nil || len(parts) != 1 || len(parts[0].Tracks) != 1 {
		t.Fatalf("fragment: %v", err)
	}
	pt := parts[0].Tracks[0]
	f := brFragInfo{seq: parts[0].SequenceNumber, track: pt.ID, base: pt.BaseTime, key: !pt.Samples[0].IsNonSyncSample}
	for _, smp := range pt.Samples {
		f.duration += uint64(smp.Duration)
	}
	return f
}

// brStartAudio reads the info and the two-track init of a console that
// plays the sound.
func brStartAudio(t *testing.T, c *websocket.Conn) {
	t.Helper()
	info, _ := brNext(t, c)
	if info["codec"] != "avc1.42c028" || info["audio"] != "mp4a.40.2" || info["width"] != float64(1920) {
		t.Fatalf("info: %v", info)
	}
	_, init := brNext(t, c)
	var in fmp4.Init
	if err := in.Unmarshal(bytes.NewReader(init)); err != nil || len(in.Tracks) != 2 {
		t.Fatalf("init: %v", err)
	}
	if _, ok := in.Tracks[0].Codec.(*codecs.H264); !ok || in.Tracks[0].ID != 1 || in.Tracks[0].TimeScale != 90000 {
		t.Fatalf("video track: %#v", in.Tracks[0])
	}
	a, ok := in.Tracks[1].Codec.(*codecs.MPEG4Audio)
	if !ok || in.Tracks[1].ID != 2 || in.Tracks[1].TimeScale != 16000 || a.Config.SampleRate != 16000 ||
		a.Config.ChannelCount != 1 || a.Config.Type != mpeg4audio.ObjectTypeAACLC {
		t.Fatalf("sound track: %#v %#v", in.Tracks[1], in.Tracks[1].Codec)
	}
}

// brCheckAV reads n fragments of the version with sound: a video keyframe
// first, both tracks, mixed as they arrive, each track's times rising
// without overlap, sequence numbers rising.
func brCheckAV(t *testing.T, c *websocket.Conn, n int) {
	t.Helper()
	var last [3]*brFragInfo
	var lastSeq uint32
	var order []int
	for i := 0; i < n; i++ {
		f := brFrag(t, c)
		if i == 0 && (f.track != 1 || !f.key) {
			t.Fatalf("first fragment: %+v (want a video keyframe)", f)
		}
		if f.track != 1 && f.track != 2 {
			t.Fatalf("track %d", f.track)
		}
		if i > 0 && f.seq <= lastSeq {
			t.Fatalf("sequence %d after %d", f.seq, lastSeq)
		}
		lastSeq = f.seq
		if p := last[f.track]; p != nil && f.base < p.base+p.duration {
			t.Fatalf("track %d: %d after %d+%d", f.track, f.base, p.base, p.duration)
		}
		if f.track == 2 && f.duration != 1024 {
			t.Fatalf("sound frame length %d", f.duration)
		}
		ff := f
		last[f.track] = &ff
		order = append(order, f.track)
	}
	// Interleaved: video, then sound, then video again somewhere.
	switches := 0
	for i := 1; i < len(order); i++ {
		if order[i] != order[i-1] {
			switches++
		}
	}
	if last[2] == nil || switches < 4 {
		t.Fatalf("tracks not mixed: %v", order)
	}
}

// A stream with AAC sound: two tracks, mixed in arrival order, times
// rising per track; a late joiner starts at a keyframe with both; a console
// that asks for video only gets one track with unbroken numbering; one
// upstream session for all.
func TestBodycamRelayAudio(t *testing.T) {
	r := newBrRigWith(t, true, brAAC())
	c1, code := r.dial(t, "tok-d1", "?agency=a1&unit=alice")
	if code != 101 {
		t.Fatalf("dial: %d", code)
	}
	brStartAudio(t, c1)
	brCheckAV(t, c1, 60)

	c2, _ := r.dial(t, "tok-d1b", "?unit=alice")
	brStartAudio(t, c2)
	brCheckAV(t, c2, 40)

	c3, _ := r.dial(t, "tok-root", "?agency=a1&unit=alice&audio=0")
	info, _ := brNext(t, c3)
	if _, has := info["audio"]; has || info["codec"] != "avc1.42c028" {
		t.Fatalf("video-only info: %v", info)
	}
	_, init := brNext(t, c3)
	var in fmp4.Init
	if err := in.Unmarshal(bytes.NewReader(init)); err != nil || len(in.Tracks) != 1 {
		t.Fatalf("video-only init: %v", err)
	}
	var prev brFragInfo
	for i := 0; i < 30; i++ {
		f := brFrag(t, c3)
		if f.track != 1 {
			t.Fatalf("sound sent to a video-only console: %+v", f)
		}
		if i == 0 && !f.key {
			t.Fatal("video-only console did not start at a keyframe")
		}
		if i > 0 && (f.seq != prev.seq+1 || f.base != prev.base+prev.duration) {
			t.Fatalf("video-only: %+v after %+v", f, prev)
		}
		prev = f
	}
	if sessions, opened := r.fake.counts(); sessions != 1 || opened != 1 {
		t.Fatalf("upstream sessions %d, opened %d: not shared", sessions, opened)
	}
}

// A stream whose sound is not AAC (here Opus): the video plays exactly as
// without sound, for every console.
func TestBodycamRelayIgnoresOtherAudio(t *testing.T) {
	r := newBrRigWith(t, true, &format.Opus{PayloadTyp: 111, ChannelCount: 1})
	for _, q := range []string{"?unit=alice", "?unit=alice&audio=0"} {
		c, code := r.dial(t, "tok-d1", q)
		if code != 101 {
			t.Fatalf("dial: %d", code)
		}
		brStart(t, c)
		for i := 0; i < 15; i++ {
			if f := brFrag(t, c); f.track != 1 {
				t.Fatalf("track %d", f.track)
			}
		}
		c.Close()
	}
	if strings.Contains(r.logText(), "sound not available") {
		t.Fatal("an Opus track was set up")
	}
}

// Which sound tracks are taken: AAC-LC by RFC 3640 or LATM (configuration
// in the description); not HE-AAC, LATM with in-band configuration, Opus or
// G.711, and never the video's own track. LATM frames come out whole.
func TestBodycamFindAudio(t *testing.T) {
	video := &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{&format.H264{PayloadTyp: 96, PacketizationMode: 1}}}
	media := func(f format.Format) *description.Media {
		return &description.Media{Type: description.MediaTypeAudio, Formats: []format.Format{f}}
	}
	he := brAAC()
	he.Config = &mpeg4audio.AudioSpecificConfig{Type: mpeg4audio.ObjectTypeSBR, SampleRate: 16000, ChannelCount: 1, ChannelConfig: 1}
	lc := &mpeg4audio.AudioSpecificConfig{Type: mpeg4audio.ObjectTypeAACLC, SampleRate: 44100, ChannelCount: 2, ChannelConfig: 2}
	smc := &mpeg4audio.StreamMuxConfig{Programs: []*mpeg4audio.StreamMuxConfigProgram{{
		Layers: []*mpeg4audio.StreamMuxConfigLayer{{AudioSpecificConfig: lc, LatmBufferFullness: 255}}}}}
	latm := &format.MPEG4AudioLATM{PayloadTyp: 98, StreamMuxConfig: smc}
	inband := &format.MPEG4AudioLATM{PayloadTyp: 98, CPresent: true, StreamMuxConfig: smc}
	for _, f := range []format.Format{he, inband, &format.Opus{PayloadTyp: 111, ChannelCount: 1},
		&format.G711{PayloadTyp: 0, MULaw: true, SampleRate: 8000, ChannelCount: 1}} {
		if a := bcFindAudio([]*description.Media{video, media(f)}, video); a != nil {
			t.Fatalf("%T taken", f)
		}
	}
	if a := bcFindAudio([]*description.Media{video, media(he), media(brAAC())}, video); a == nil || a.config.SampleRate != 16000 {
		t.Fatal("AAC-LC after HE-AAC not found")
	}
	a := bcFindAudio([]*description.Media{video, media(latm)}, video)
	if a == nil || a.config.SampleRate != 44100 || a.config.ChannelCount != 2 {
		t.Fatal("LATM AAC-LC not found")
	}
	frame := brAudioFrame(7)
	ame, err := mpeg4audio.AudioMuxElement{StreamMuxConfig: smc, Payloads: [][][][]byte{{{frame}}}}.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	enc, err := latm.CreateEncoder()
	if err != nil {
		t.Fatal(err)
	}
	pkts, err := enc.Encode(ame)
	if err != nil || len(pkts) != 1 {
		t.Fatalf("encode: %v", err)
	}
	if aus := a.decode(pkts[0]); len(aus) != 1 || !bytes.Equal(aus[0], frame) {
		t.Fatalf("LATM frames: %x", aus)
	}
}

// The muxer with sound: the video-only version is byte for byte what a
// stream without sound gives; sound counts from the first keyframe, nothing
// from before it, small gaps closed up; nothing before the first video.
func TestBodycamMuxerAudio(t *testing.T) {
	cfg := brAAC().Config
	plain := &bcMuxer{}
	av := &bcMuxer{aac: cfg}
	var plainOut, videoOnly, withAudio [][]byte
	var audioFrags []fmp4.Parts
	collect := func(out []bcOut, isPlain bool) {
		for _, o := range out {
			switch {
			case isPlain:
				if o.to != bcForAll {
					t.Fatalf("a stream without sound marked %d", o.to)
				}
				plainOut = append(plainOut, o.data)
			case o.to == bcForVideoOnly:
				videoOnly = append(videoOnly, o.data)
			case o.to == bcForAudio:
				withAudio = append(withAudio, o.data)
				var parts fmp4.Parts
				if !o.text && !o.init {
					if err := parts.Unmarshal(o.data); err == nil && parts[0].Tracks[0].ID == 2 {
						audioFrags = append(audioFrags, parts)
					}
				}
			default:
				t.Fatalf("a stream with sound sent to all: %+v", o)
			}
		}
	}
	// Sound before any video: dropped.
	if out := av.pushAudio([][]byte{brAudioFrame(0)}, 0); len(out) != 0 {
		t.Fatal("sound before the first keyframe")
	}
	// The first keyframe at 1 s (90000), then frames every 50 ms.
	for i := 0; i < 8; i++ {
		au := [][]byte{brSlice}
		if i%4 == 0 {
			au = [][]byte{brSPS, brPPS, brIDR}
		}
		pts := int64(90000 + i*4500)
		o1, e1 := plain.push(au, pts)
		o2, e2 := av.push(au, pts)
		if e1 != "" || e2 != "" {
			t.Fatal(e1, e2)
		}
		collect(o1, true)
		collect(o2, false)
		switch i {
		case 0:
			// One frame from before the keyframe (1 s = 16000 samples): dropped.
			if out := av.pushAudio([][]byte{brAudioFrame(1)}, 16000-1024); len(out) != 0 {
				t.Fatal("sound from before the keyframe")
			}
		case 1:
			collect(av.pushAudio([][]byte{brAudioFrame(2), brAudioFrame(3)}, 16000), false)
		case 2:
			collect(av.pushAudio([][]byte{brAudioFrame(4)}, 16000+2048+5), false) // 5 samples late: closed up
		case 3:
			collect(av.pushAudio([][]byte{brAudioFrame(5)}, 16000+5*1024), false) // a lost packet: the gap stays
		}
	}
	if len(plainOut) != len(videoOnly) || len(plainOut) < 6 {
		t.Fatalf("%d plain, %d video-only", len(plainOut), len(videoOnly))
	}
	for i := range plainOut {
		if !bytes.Equal(plainOut[i], videoOnly[i]) {
			t.Fatalf("video-only message %d differs from a stream without sound", i)
		}
	}
	var info map[string]interface{}
	if json.Unmarshal(withAudio[0], &info) != nil || info["audio"] != "mp4a.40.2" {
		t.Fatalf("info with sound: %s", withAudio[0])
	}
	want := []uint64{0, 2048, 5 * 1024}
	if len(audioFrags) != len(want) {
		t.Fatalf("%d sound fragments", len(audioFrags))
	}
	for i, parts := range audioFrags {
		if parts[0].Tracks[0].BaseTime != want[i] {
			t.Fatalf("sound fragment %d at %d, want %d", i, parts[0].Tracks[0].BaseTime, want[i])
		}
	}
	if n := len(audioFrags[0][0].Tracks[0].Samples); n != 2 || !bytes.Equal(audioFrags[0][0].Tracks[0].Samples[1].Payload, brAudioFrame(3)) {
		t.Fatalf("two frames in one packet: %d", n)
	}
	// Sequence numbers of the version with sound: one series for both tracks.
	var seqs []uint32
	for _, d := range withAudio[2:] {
		var parts fmp4.Parts
		if parts.Unmarshal(d) != nil {
			t.Fatal("not a fragment")
		}
		seqs = append(seqs, parts[0].SequenceNumber)
	}
	for i := 1; i < len(seqs); i++ {
		if seqs[i] != seqs[i-1]+1 {
			t.Fatalf("sequence: %v", seqs)
		}
	}
}

// The handset's session ending (Log Out, which leaves the camera on, or a
// killed app timing out) ends the relay at once with "not on".
func TestBodycamRelayEndsWithSession(t *testing.T) {
	r := newBrRig(t, true)
	bodycamRecheck = time.Hour // only the session ending may close it
	c, code := r.dial(t, "tok-d1", "?unit=alice")
	if code != 101 {
		t.Fatalf("dial: %d", code)
	}
	brStart(t, c)
	deliver(r.s, r.sink, r.addrs["alice"], []byte{PacketTypeLeave})
	r.s.bodycamRelays.mu.Lock()
	n := len(r.s.bodycamRelays.relays)
	r.s.bodycamRelays.mu.Unlock()
	if n != 0 {
		t.Fatal("relay still running after the sign-out")
	}
	if e := brError(t, c); e != bcErrStopped {
		t.Fatalf("error %q", e)
	}
}

// The body cam window (Pop out): its own page for a signed-in browser, with
// the site's policy and nothing inline; signed out it says so instead of
// opening the sign-in page (and so a second console) in that window.
func TestBodycamWindowPage(t *testing.T) {
	s := newWebTestServer(t)
	addTestSession(s, "disp", "disp", "dispatch", "ag")
	h := s.webHandler()
	rec := doReq(h, "GET", "/bodycam?agency=ag&unit=UNIT-1", "disp", "")
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, `src="bodycam.js?v=`) || !strings.Contains(body, `src="bodycam-player.js?v=`) {
		t.Fatalf("/bodycam: %d %s", rec.Code, body)
	}
	if strings.Contains(body, "<script>") || strings.Contains(body, "onclick=") || strings.Contains(body, "dispatch.js") {
		t.Error("the body cam window must have no inline script and not load the console")
	}
	if got, want := rec.Header().Get("Content-Security-Policy"), contentSecurityPolicyFor(false); got != want {
		t.Errorf("policy: %s", got)
	}
	for _, p := range []string{"/bodycam.js", "/bodycam-player.js"} {
		if rec := doReq(h, "GET", p, "disp", ""); rec.Code != http.StatusOK {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	rec = doReq(h, "GET", "/bodycam?agency=ag&unit=UNIT-1", "", "")
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "Signed out") {
		t.Errorf("signed out: %d %s", rec.Code, rec.Body.String())
	}
}
