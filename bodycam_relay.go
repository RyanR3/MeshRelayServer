// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// The console's body cam relay (docs/HANDSETS.md).
//
// A media server that publishes its streams over RTSP only (WebRTC kept on
// the host, or behind a sign-in) cannot be played by a browser directly.
// With no viewer address set by the agency, this server reads the stream the
// way any RTSP client does (gortsplib, over TCP) with the login the handset
// reported (one published over SRT or RTMP is read back over RTSP from the
// same media server: streamURL.readURL), repackages its H.264 video into fragmented
// MP4 without decoding it, and sends that to the console over a WebSocket on
// this server's own address. The stream login never reaches the browser.
//
// Who may watch: the same rule as the position (consoleSeesUnit), checked at
// open and every bodycamRecheck after. The only address ever read is the one
// the unit's handset reported, or its RTSP form on the same host; addresses on this host itself (loopback,
// link-local, unspecified, multicast) are refused at dial time.
//
// One upstream session per unit, shared by every console watching it; it is
// closed when the last one leaves. A console that joins late gets the init
// segment and starts at the next keyframe. A console that cannot keep up
// skips to the next keyframe, and is closed if it keeps falling behind.
//
// Sound: an AAC (MPEG-4 audio, RFC 3640 or LATM) track is read too and
// becomes a second track. A console that cannot play it asks for video only
// (audio=0) and gets exactly what a stream without sound would give it: the
// relay makes both versions while the stream has sound (the video fragments
// are the same apart from their sequence numbers). Any other audio codec is
// left alone and the video plays as before.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/seekablebuffer"
	"github.com/gorilla/websocket"
	"github.com/pion/rtp"
)

const (
	bcViewerQueue    = 256
	bcViewerMaxSkips = 5 // times a console may fall behind before it is closed
	bcTimeScale      = 90000
)

// Limits, lowered by tests.
var (
	bcRelaysPerAgency = 8  // upstream sessions at once, per agency
	bcViewersPerRelay = 16 // consoles watching one unit at once
)

// Timings, replaced by tests.
var (
	bcUpstreamTimeout = 10 * time.Second // connect, and each RTSP read/write
	bcFirstFrameWait  = 20 * time.Second // to the first keyframe
	bodycamRecheck    = 10 * time.Second // access and stream re-checked this often
	bcWriteTimeout    = 10 * time.Second // one WebSocket write
	// bcDialCheck refuses an address on this host; tests allow loopback.
	bcDialCheck = bcRefuseLocal
)

// The console's messages (never the address or login).
const (
	bcErrFormat   = "This stream's video format cannot be shown in the console"
	bcErrReach    = "Could not reach the media server"
	bcErrLogin    = "The media server refused the stream login"
	bcErrNoVideo  = "No video arrived from the media server"
	bcErrEnded    = "The stream ended"
	bcErrStopped  = "The unit's body cam is not on"
	bcErrAccess   = "You can no longer see this unit"
	bcErrSlow     = "This connection is too slow for the video"
	bcErrBusy     = "Too many body cams are being watched for this agency"
	bcErrFull     = "Too many consoles are watching this body cam"
	bcErrChanged  = "The stream's video format changed"
	bcErrShutdown = "The server is shutting down"
)

// Which consoles a message is for, when the stream has sound.
const (
	bcForAll       = iota // a stream without sound: every console
	bcForVideoOnly        // consoles that asked for video only
	bcForAudio            // consoles that play the sound too
)

// bcMsg is one WebSocket message to a console.
type bcMsg struct {
	text bool
	data []byte
	key  bool // a fragment that starts with a keyframe
	init bool // the init segment: sent even while waiting for a keyframe
	to   int  // bcForAll, bcForVideoOnly or bcForAudio
}

type bcViewer struct {
	ch      chan bcMsg
	audio   bool // wants the sound (when the stream has it)
	needKey bool // skip fragments until a keyframe (sound included)
	skips   int
	gone    bool   // closed by the relay; errMsg says why
	errMsg  string // sent before close
	done    chan struct{}
}

type bcRelay struct {
	hub      *bcRelayHub
	key      string
	agency   string
	callsign string
	raw      string // the address read (with its login): never logged

	mu      sync.Mutex
	viewers map[*bcViewer]bool
	info    []byte // {"codec","width","height"}; nil until the first keyframe
	init    []byte
	infoAV  []byte // the same with "audio", and the two-track init; nil without sound
	initAV  []byte
	ended   bool

	client *gortsplib.Client
	stop   chan struct{}
}

// bcRelayHub: the relays running now. Zero value ready.
type bcRelayHub struct {
	mu     sync.Mutex
	relays map[string]*bcRelay
	wg     sync.WaitGroup // relay and console goroutines (tests wait on it)
}

func bcRelayKey(agency, user string) string { return agency + "\x00" + callsignKey(user) }

// bcRefuseLocal refuses to read a stream from this host itself.
func bcRefuseLocal(ip net.IP) error {
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return errors.New("address not allowed")
	}
	return nil
}

// bcDial dials with the address checked after it is resolved (so a name
// cannot point the relay at this host).
func bcDial(ctx context.Context, network, address string) (net.Conn, error) {
	d := net.Dialer{Timeout: bcUpstreamTimeout, Control: func(_, addr string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return err
		}
		return bcDialCheck(net.ParseIP(host))
	}}
	return d.DialContext(ctx, network, address)
}

// join adds a console to the unit's relay, starting it when it is the
// first. Returns a console message when refused.
func (h *bcRelayHub) join(s *Server, agency, callsign, raw string, audio bool) (*bcRelay, *bcViewer, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.relays == nil {
		h.relays = map[string]*bcRelay{}
	}
	key := bcRelayKey(agency, callsign)
	r := h.relays[key]
	if r != nil && r.raw != raw {
		// The stream is read from another address now: the old relay ends.
		r.fail(bcErrEnded)
		r = nil
	}
	if r == nil {
		n := 0
		for _, o := range h.relays {
			if o.agency == agency {
				n++
			}
		}
		if n >= bcRelaysPerAgency {
			return nil, nil, bcErrBusy
		}
		r = &bcRelay{hub: h, key: key, agency: agency, callsign: callsign, raw: raw,
			viewers: map[*bcViewer]bool{}, stop: make(chan struct{})}
		h.relays[key] = r
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			r.run(s)
		}()
	}
	v := &bcViewer{ch: make(chan bcMsg, bcViewerQueue), audio: audio, needKey: true, done: make(chan struct{})}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.viewers) >= bcViewersPerRelay {
		return nil, nil, bcErrFull
	}
	r.viewers[v] = true
	if v.audio && r.infoAV != nil {
		v.ch <- bcMsg{text: true, data: r.infoAV}
		v.ch <- bcMsg{data: r.initAV}
	} else if r.info != nil {
		v.ch <- bcMsg{text: true, data: r.info}
		v.ch <- bcMsg{data: r.init}
	}
	log.Printf("Body cam relay of %q [%s]: %d console(s)", callsign, agency, len(r.viewers))
	return r, v, ""
}

// leave takes a console off; the last one out closes the relay.
func (r *bcRelay) leave(v *bcViewer) {
	r.hub.mu.Lock()
	defer r.hub.mu.Unlock()
	r.mu.Lock()
	if !r.viewers[v] {
		r.mu.Unlock()
		return
	}
	delete(r.viewers, v)
	n := len(r.viewers)
	r.mu.Unlock()
	log.Printf("Body cam relay of %q [%s]: %d console(s)", r.callsign, r.agency, n)
	if n == 0 {
		r.closeLocked("no one watching")
	}
}

// closeLocked ends the relay (caller holds hub.mu).
func (r *bcRelay) closeLocked(why string) {
	if r.hub.relays[r.key] == r {
		delete(r.hub.relays, r.key)
	}
	r.mu.Lock()
	already := r.ended
	r.ended = true
	r.mu.Unlock()
	if !already {
		close(r.stop)
		log.Printf("Body cam relay of %q [%s] stopped: %s", r.callsign, r.agency, why)
	}
}

// fail ends the relay and every console on it with msg. Caller holds
// hub.mu.
func (r *bcRelay) fail(msg string) {
	r.mu.Lock()
	for v := range r.viewers {
		v.gone, v.errMsg = true, msg
		close(v.done)
		delete(r.viewers, v)
	}
	r.mu.Unlock()
	r.closeLocked(msg)
}

// endUnit ends the unit's relay, if one runs, telling its consoles msg.
// May be called under s.mu (the hub never takes it).
func (h *bcRelayHub) endUnit(agency, callsign, msg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r := h.relays[bcRelayKey(agency, callsign)]; r != nil {
		r.fail(msg)
	}
}

func (r *bcRelay) failHub(msg string) {
	r.hub.mu.Lock()
	defer r.hub.mu.Unlock()
	r.fail(msg)
}

// broadcast queues a message for every console it is for; a fragment
// (sound included) waits for a keyframe on a console that just joined or
// fell behind.
func (r *bcRelay) broadcast(m bcMsg) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var slow []*bcViewer
	for v := range r.viewers {
		if (m.to == bcForVideoOnly && v.audio) || (m.to == bcForAudio && !v.audio) {
			continue
		}
		if !m.text && !m.init && v.needKey {
			if !m.key {
				continue
			}
			v.needKey = false
		}
		select {
		case v.ch <- m:
		default:
			v.needKey = true
			v.skips++
			if v.skips > bcViewerMaxSkips {
				slow = append(slow, v)
			}
		}
	}
	for _, v := range slow {
		v.gone, v.errMsg = true, bcErrSlow
		close(v.done)
		delete(r.viewers, v)
	}
}

// run reads the stream until it ends or the relay is stopped.
func (r *bcRelay) run(s *Server) {
	msg := r.read(s)
	select {
	case <-r.stop:
		return // stopped by the hub: nothing more to tell
	default:
	}
	r.failHub(msg)
}

// read: one upstream session. Returns the console message to end with.
func (r *bcRelay) read(s *Server) string {
	u, err := parseStreamURL(r.raw)
	if err != nil || (u.Scheme != "rtsp" && u.Scheme != "rtsps") {
		return bcErrFormat
	}
	bu, err := base.ParseURL(r.raw)
	if err != nil {
		return bcErrReach
	}
	tcp := gortsplib.ProtocolTCP
	c := &gortsplib.Client{Scheme: bu.Scheme, Host: bu.Host, Protocol: &tcp,
		ReadTimeout: bcUpstreamTimeout, WriteTimeout: bcUpstreamTimeout, DialContext: bcDial}
	if err := c.Start(); err != nil {
		return bcErrReach
	}
	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-r.stop:
		case <-s.shutdown:
		case <-stopped:
		}
		c.Close()
	}()
	desc, _, err := c.Describe(bu)
	if err != nil {
		return bcUpstreamMsg(err, u)
	}
	var forma *format.H264
	medi := desc.FindFormat(&forma)
	if medi == nil {
		return bcErrFormat
	}
	dec, err := forma.CreateDecoder()
	if err != nil {
		return bcErrFormat
	}
	if _, err := c.Setup(desc.BaseURL, medi, 0, 0); err != nil {
		return bcUpstreamMsg(err, u)
	}
	mux := &bcMuxer{sps: forma.SPS, pps: forma.PPS}
	audio := bcFindAudio(desc.Medias, medi)
	if audio != nil {
		if _, err := c.Setup(desc.BaseURL, audio.medi, 0, 0); err != nil {
			log.Printf("Body cam relay of %q [%s]: sound not available, video only", r.callsign, r.agency)
			audio = nil
		} else {
			mux.aac = audio.config
		}
	}
	var muxMu sync.Mutex // the video and sound callbacks share the muxer
	muxFail := make(chan string, 1)
	failed := false
	first := make(chan struct{})
	var firstOnce sync.Once
	send := func(out []bcOut) {
		for _, m := range out {
			if m.text || m.init {
				r.mu.Lock()
				switch {
				case m.text && m.to == bcForAudio:
					r.infoAV = m.data
				case m.text:
					r.info = m.data
				case m.to == bcForAudio:
					r.initAV = m.data
				default:
					r.init = m.data
				}
				r.mu.Unlock()
			}
			if m.text {
				firstOnce.Do(func() { close(first) })
			}
			r.broadcast(bcMsg{text: m.text, data: m.data, key: m.key, init: m.init, to: m.to})
		}
	}
	var vOff, aOff int64 // sender clock minus packet time, microseconds
	var vClock, aClock bool
	began := time.Now()
	c.OnPacketRTP(medi, forma, func(pkt *rtp.Packet) {
		muxMu.Lock()
		defer muxMu.Unlock()
		if failed {
			return
		}
		pts, ok := c.PacketPTS(medi, pkt)
		if !ok {
			return
		}
		if !vClock {
			if ntp, ok := c.PacketNTP(medi, pkt); ok {
				vOff, vClock = ntp.UnixMicro()-multiplyDivide(pts, 1000000, bcTimeScale), true
			}
		}
		au, ts, err := dec.Decode2(pkt)
		if err != nil {
			return // a frame still in pieces (rtph264.ErrMorePacketsNeeded) or a lost start
		}
		pts += int64(int32(ts - pkt.Timestamp))
		out, e := mux.push(au, pts)
		if e != "" {
			failed = true
			muxFail <- e // the session is closed outside this callback
			return
		}
		send(out)
	})
	if audio != nil {
		c.OnPacketRTP(audio.medi, audio.forma, func(pkt *rtp.Packet) {
			muxMu.Lock()
			defer muxMu.Unlock()
			if failed {
				return
			}
			pts, ok := c.PacketPTS(audio.medi, pkt)
			if !ok {
				return
			}
			// Sound and video are lined up on the sender's own clock (its
			// RTCP reports), like any player does: the packet times alone
			// only say when each track's first packet arrived, which was
			// tens of milliseconds out, different on every connection.
			// Sound waits for both clocks, a few seconds at most; without
			// them it plays on the packet times.
			rate := int64(audio.forma.ClockRate())
			if !aClock {
				if ntp, ok := c.PacketNTP(audio.medi, pkt); ok {
					aOff, aClock = ntp.UnixMicro()-multiplyDivide(pts, 1000000, rate), true
				}
			}
			if aClock && vClock {
				pts += multiplyDivide(aOff-vOff, rate, 1000000)
			} else if time.Since(began) < bcClockWait {
				return
			}
			aus := audio.decode(pkt)
			if len(aus) == 0 {
				return // a frame still in pieces, or one that cannot be read: skipped
			}
			send(mux.pushAudio(aus, pts))
		})
	}
	if _, err := c.Play(nil); err != nil {
		return bcUpstreamMsg(err, u)
	}
	log.Printf("Body cam relay of %q [%s] started (%s)", r.callsign, r.agency, u.masked())
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	timer := time.NewTimer(bcFirstFrameWait)
	defer timer.Stop()
	for {
		select {
		case <-first:
			first = nil
			continue
		case <-timer.C:
			if first != nil {
				c.Close()
				<-done
				return bcErrNoVideo
			}
			continue
		case e := <-muxFail:
			c.Close()
			<-done
			return e
		case err := <-done:
			select {
			case e := <-muxFail:
				return e
			default:
			}
			return bcUpstreamMsg(err, u)
		}
	}
}

// bcUpstreamMsg: the console's message for an upstream error, which may
// carry the address, so it is never shown or logged as is.
func bcUpstreamMsg(err error, u *streamURL) string {
	if err == nil {
		return bcErrEnded
	}
	// The login is judged by the RTSP answer, never by the text: that holds
	// the address, and a port such as 54033 is not a 403.
	var status liberrors.ErrClientBadStatusCode
	var auth liberrors.ErrClientAuthSetup
	if errors.As(err, &status) && (status.Code == base.StatusUnauthorized || status.Code == base.StatusForbidden) || errors.As(err, &auth) {
		return bcErrLogin
	}
	e := err.Error()
	switch {
	case strings.Contains(e, "dial") || strings.Contains(e, "address not allowed") || strings.Contains(e, "connection refused") ||
		strings.Contains(e, "no such host") || strings.Contains(e, "certificate") || strings.Contains(e, "tls"):
		return bcErrReach
	}
	return bcErrEnded
}

// --- the sound track ---------------------------------------------------------

// bcAudio: the stream's AAC track, when it has one the console can play.
type bcAudio struct {
	medi   *description.Media
	forma  format.Format
	config *mpeg4audio.AudioSpecificConfig
	decode func(*rtp.Packet) [][]byte // the AAC frames in a packet; nil until complete
}

// bcFindAudio: the first AAC-LC track (RFC 3640, or LATM with its
// configuration in the description). Anything else is left alone.
func bcFindAudio(medias []*description.Media, video *description.Media) *bcAudio {
	for _, me := range medias {
		if me == video {
			continue
		}
		for _, f := range me.Formats {
			switch f := f.(type) {
			case *format.MPEG4Audio:
				if !bcPlayableAAC(f.Config) {
					continue
				}
				dec, err := f.CreateDecoder()
				if err != nil {
					continue
				}
				return &bcAudio{medi: me, forma: f, config: f.Config, decode: func(pkt *rtp.Packet) [][]byte {
					aus, err := dec.Decode(pkt)
					if err != nil {
						return nil
					}
					return aus
				}}
			case *format.MPEG4AudioLATM:
				smc := f.StreamMuxConfig
				if f.CPresent || smc == nil || len(smc.Programs) != 1 || len(smc.Programs[0].Layers) != 1 ||
					!bcPlayableAAC(smc.Programs[0].Layers[0].AudioSpecificConfig) {
					continue
				}
				dec, err := f.CreateDecoder()
				if err != nil {
					continue
				}
				return &bcAudio{medi: me, forma: f, config: smc.Programs[0].Layers[0].AudioSpecificConfig,
					decode: func(pkt *rtp.Packet) [][]byte {
						buf, err := dec.Decode(pkt)
						if err != nil {
							return nil
						}
						ame := mpeg4audio.AudioMuxElement{StreamMuxConfig: smc}
						if ame.Unmarshal(buf) != nil {
							return nil
						}
						var aus [][]byte
						for _, sub := range ame.Payloads {
							if len(sub) > 0 && len(sub[0]) > 0 {
								aus = append(aus, sub[0][0])
							}
						}
						return aus
					}}
			}
		}
	}
	return nil
}

func bcPlayableAAC(c *mpeg4audio.AudioSpecificConfig) bool {
	return c != nil && c.Type == mpeg4audio.ObjectTypeAACLC && c.SampleRate > 0 && c.SampleRate <= 96000
}

// --- H.264 to fragmented MP4 ---------------------------------------------------

type bcOut struct {
	text, init, key bool
	data            []byte
	to              int // bcForAll, or which version when the stream has sound
}

// bcMuxer turns access units into the init segment and one fragment per
// frame. A frame goes out when the next arrives (its duration is known
// then). With sound (aac set) it makes two versions: video only, exactly as
// for a stream without sound, and video with sound (track 2, its own
// timescale = the sample rate, one fragment per packet as it arrives).
//
// Timing: gortsplib gives each track's times on one clock, started from
// the arrival of each track's first packet (PacketPTS; it does not use the
// sender reports). Both tracks count from the first keyframe's time: sound
// from before it is dropped, and sound is never waited for.
type bcMuxer struct {
	sps, pps []byte
	started  bool
	dtsx     h264.DTSExtractor
	firstDTS int64
	seq      uint32
	prev     *fmp4.Sample
	prevDTS  int64

	aac      *mpeg4audio.AudioSpecificConfig // nil: video only
	avSeq    uint32                          // fragments of the version with sound
	aStarted bool
	aNext    int64 // where the next sound frame goes, in samples from the first keyframe
}

const (
	bcVideoTrack = 1
	bcAudioTrack = 2
)

// push takes one access unit; returns what to send, or a console message
// when the stream cannot go on.
func (m *bcMuxer) push(au [][]byte, pts int64) ([]bcOut, string) {
	var sps, pps []byte
	for _, n := range au {
		if len(n) == 0 {
			continue
		}
		switch h264.NALUType(n[0] & 0x1F) {
		case h264.NALUTypeSPS:
			sps = n
		case h264.NALUTypePPS:
			pps = n
		}
	}
	var out []bcOut
	if m.started {
		if (sps != nil && !bytesEqual(sps, m.sps)) || (pps != nil && !bytesEqual(pps, m.pps)) {
			return nil, bcErrChanged
		}
	} else {
		if sps != nil {
			m.sps = append([]byte(nil), sps...)
		}
		if pps != nil {
			m.pps = append([]byte(nil), pps...)
		}
		if m.sps == nil || m.pps == nil || !h264.IsRandomAccess(au) {
			return nil, "" // waiting for the parameters and a keyframe
		}
		var p h264.SPS
		if err := p.Unmarshal(m.sps); err != nil || len(m.sps) < 4 {
			return nil, bcErrFormat
		}
		fields := map[string]interface{}{"codec": "avc1." + hex.EncodeToString(m.sps[1:4]),
			"width": p.Width(), "height": p.Height()}
		info, _ := json.Marshal(fields)
		video := &fmp4.InitTrack{ID: bcVideoTrack, TimeScale: bcTimeScale,
			Codec: &codecs.H264{SPS: m.sps, PPS: m.pps}}
		var buf seekablebuffer.Buffer
		init := fmp4.Init{Tracks: []*fmp4.InitTrack{video}}
		if err := init.Marshal(&buf); err != nil {
			return nil, bcErrFormat
		}
		if m.aac == nil {
			out = append(out, bcOut{text: true, data: info}, bcOut{init: true, data: buf.Bytes()})
		} else {
			fields["audio"] = "mp4a.40." + strconv.Itoa(int(m.aac.Type))
			infoAV, _ := json.Marshal(fields)
			var bufAV seekablebuffer.Buffer
			initAV := fmp4.Init{Tracks: []*fmp4.InitTrack{video, {ID: bcAudioTrack,
				TimeScale: uint32(m.aac.SampleRate), Codec: &codecs.MPEG4Audio{Config: *m.aac}}}}
			if err := initAV.Marshal(&bufAV); err != nil {
				return nil, bcErrFormat
			}
			out = append(out, bcOut{text: true, data: info, to: bcForVideoOnly},
				bcOut{init: true, data: buf.Bytes(), to: bcForVideoOnly},
				bcOut{text: true, data: infoAV, to: bcForAudio},
				bcOut{init: true, data: bufAV.Bytes(), to: bcForAudio})
		}
		m.dtsx.Initialize()
		m.started = true
	}
	// Parameter sets travel in the init segment; access unit delimiters are
	// dropped, and so is anything that is not a real unit: some encoders send
	// the parameter sets again before each keyframe with their start code
	// still on (first byte 0), as a unit of its own with the keyframe's time.
	// A unit without a picture must not become a sample: browsers stop
	// playing on one.
	var nalus [][]byte
	picture := false
	for _, n := range au {
		if len(n) == 0 {
			continue
		}
		t := n[0] & 0x1F
		switch h264.NALUType(t) {
		case h264.NALUTypeSPS, h264.NALUTypePPS, h264.NALUTypeAccessUnitDelimiter:
			continue
		}
		if t == 0 || t > 23 || n[0]&0x80 != 0 {
			continue
		}
		if t >= 1 && t <= 5 {
			picture = true
		}
		nalus = append(nalus, n)
	}
	if !picture {
		return out, ""
	}
	dts, err := m.dtsx.Extract(au, pts)
	if err != nil {
		return out, "" // a frame the extractor cannot place: skipped
	}
	payload, err := h264.AVCC(nalus).Marshal()
	if err != nil {
		return out, ""
	}
	cur := &fmp4.Sample{PTSOffset: int32(pts - dts), IsNonSyncSample: !h264.IsRandomAccess(au), Payload: payload}
	if m.prev == nil {
		m.firstDTS = dts
	} else {
		d := dts - m.prevDTS
		if d <= 0 || d > 10*bcTimeScale {
			d = bcTimeScale / 30
		}
		m.prev.Duration = uint32(d)
		out = append(out, m.fragment()...)
	}
	m.prev, m.prevDTS = cur, dts
	return out, ""
}

// fragment: the held frame, in each version.
func (m *bcMuxer) fragment() []bcOut {
	key := !m.prev.IsNonSyncSample
	m.seq++
	if m.aac == nil {
		return []bcOut{{data: m.videoPart(m.seq), key: key}}
	}
	m.avSeq++
	return []bcOut{{data: m.videoPart(m.seq), key: key, to: bcForVideoOnly},
		{data: m.videoPart(m.avSeq), key: key, to: bcForAudio}}
}

func (m *bcMuxer) videoPart(seq uint32) []byte {
	part := fmp4.Part{SequenceNumber: seq, Tracks: []*fmp4.PartTrack{{ID: bcVideoTrack,
		BaseTime: uint64(m.prevDTS - m.firstDTS), Samples: []*fmp4.Sample{m.prev}}}}
	var buf seekablebuffer.Buffer
	part.Marshal(&buf)
	return buf.Bytes()
}

// pushAudio takes the AAC frames of one packet (pts: the first one's time,
// in samples) and returns their fragment for the version with sound.
// Nothing before the first keyframe; a small gap or overlap against the
// previous packet is closed up so the sound plays without clicks.
func (m *bcMuxer) pushAudio(aus [][]byte, pts int64) []bcOut {
	if m.aac == nil || m.prev == nil || len(aus) == 0 {
		return nil // no sound track, or no keyframe yet
	}
	rate := int64(m.aac.SampleRate)
	frame := int64(mpeg4audio.SamplesPerAccessUnit)
	if m.aac.FrameLengthFlag {
		frame = 960
	}
	t := pts - multiplyDivide(m.firstDTS, rate, bcTimeScale)
	if t < 0 {
		return nil // from before the first keyframe
	}
	if m.aStarted {
		if d := t - m.aNext; d < frame/2 && d > -10*frame {
			t = m.aNext
		} else if d <= -10*frame {
			return nil // far behind what was sent already: dropped
		}
	}
	samples := make([]*fmp4.Sample, 0, len(aus))
	for _, au := range aus {
		samples = append(samples, &fmp4.Sample{Duration: uint32(frame), Payload: au})
	}
	m.aStarted = true
	m.aNext = t + frame*int64(len(aus))
	m.avSeq++
	part := fmp4.Part{SequenceNumber: m.avSeq, Tracks: []*fmp4.PartTrack{{ID: bcAudioTrack,
		BaseTime: uint64(t), Samples: samples}}}
	var buf seekablebuffer.Buffer
	if part.Marshal(&buf) != nil {
		return nil
	}
	return []bcOut{{data: buf.Bytes(), to: bcForAudio}}
}

// bcClockWait: how long sound waits for the sender's clock reports.
const bcClockWait = 6 * time.Second

// multiplyDivide: v*m/d without overflow for stream times.
func multiplyDivide(v, m, d int64) int64 {
	return (v/d)*m + (v%d)*m/d
}

func bytesEqual(a, b []byte) bool { return string(a) == string(b) }

// --- the console's WebSocket ----------------------------------------------------

// bodycamRelayed: the address this server reads the unit's stream from when
// the console plays it through this server (no viewer address for its
// agency). Caller holds s.mu.
func (s *Server) bodycamRelayed(c *Client) *streamURL {
	u := s.bodycamReadLocked(c)
	if u == nil {
		return nil
	}
	if a := s.agencies[c.AgencyID]; a != nil && a.HandsetProfile != nil && a.HandsetProfile.Viewer != nil {
		if _, _, err := parseViewerURL(a.HandsetProfile.Viewer.URL); err == nil {
			return nil
		}
	}
	return u
}

// bodycamRelayedFor: bodycamRelayed, but for a console in another web app
// (embedded) every stream that can be read is played through this server,
// the agency's viewer address or not: that app then needs neither the media
// server's address nor the stream login. Caller holds s.mu.
func (s *Server) bodycamRelayedFor(c *Client, embedded bool) *streamURL {
	if embedded {
		return s.bodycamReadLocked(c)
	}
	return s.bodycamRelayed(c)
}

// relayTarget: the unit's relayed stream while the session may watch it.
func (s *Server) relayTarget(token, agency, unit string, embedded bool) (*WebSession, *Client, *streamURL) {
	session := s.sessionFor(token)
	if session == nil || (session.Role != "dispatch" && session.Role != "agency_admin" && session.Role != "super_admin") {
		return nil, nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := s.clients[userKey(agency, unit)]
	if !consoleSeesUnit(session.AgencyID, c) {
		return session, nil, nil
	}
	return session, c, s.bodycamRelayedFor(c, embedded)
}

// GET /api/dispatch/bodycam/stream?agency=<id>&unit=<callsign>[&audio=0] (WebSocket)
//
// Text {"codec","width","height"} (plus "audio", e.g. "mp4a.40.2", when the
// stream has sound and audio=0 was not asked), then binary: the init
// segment, then one fragment per frame from the next keyframe, and with
// sound one per sound packet as it arrives. Text {"error": "..."} before a
// close for a reason. For whoever may see the unit's position, while its
// camera is on, re-checked every bodycamRecheck. From this server's own page
// or a listed web app (console_embed.go).
func (s *Server) handleDispatchBodycamStream(w http.ResponseWriter, r *http.Request) {
	token := sessionToken(r)
	agency := r.URL.Query().Get("agency")
	unit := r.URL.Query().Get("unit")
	session := s.sessionFor(token)
	if session == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if agency == "" {
		agency = session.AgencyID
	}
	embedded := s.embeddedConsole(r) // console_embed.go
	_, c, u := s.relayTarget(token, agency, unit, embedded)
	if c == nil {
		writeJSONError(w, http.StatusNotFound, "unit not found")
		return
	}
	if u == nil {
		writeJSONError(w, http.StatusNotFound, "the unit's body cam is not on, or is not played through this server")
		return
	}
	s.mu.RLock()
	callsign, unitAgency := c.Username, c.AgencyID
	s.mu.RUnlock()
	up := upgrader
	where := ""
	if embedded {
		up.CheckOrigin = func(*http.Request) bool { return true }
		where = " (in another web app)"
	}
	conn, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetReadLimit(1 << 10)
	sendErr := func(msg string) {
		b, _ := json.Marshal(map[string]string{"error": msg})
		conn.SetWriteDeadline(time.Now().Add(bcWriteTimeout))
		conn.WriteMessage(websocket.TextMessage, b)
		conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	}
	s.bodycamRelays.wg.Add(1)
	defer s.bodycamRelays.wg.Done()
	relay, v, refused := s.bodycamRelays.join(s, unitAgency, callsign, u.Raw, r.URL.Query().Get("audio") != "0")
	if refused != "" {
		sendErr(refused)
		return
	}
	defer relay.leave(v)
	log.Printf("Body cam of %q [%s] watched through this server by %q%s", callsign, unitAgency, session.Username, where)

	closed := make(chan struct{})
	go func() { // the console sends nothing; this notices it leaving
		defer close(closed)
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
	check := time.NewTicker(bodycamRecheck)
	defer check.Stop()
	for {
		select {
		case m := <-v.ch:
			typ := websocket.BinaryMessage
			if m.text {
				typ = websocket.TextMessage
			}
			conn.SetWriteDeadline(time.Now().Add(bcWriteTimeout))
			if err := conn.WriteMessage(typ, m.data); err != nil {
				return
			}
		case <-v.done:
			// Whatever was queued first, then the reason.
			for {
				select {
				case m := <-v.ch:
					typ := websocket.BinaryMessage
					if m.text {
						typ = websocket.TextMessage
					}
					conn.SetWriteDeadline(time.Now().Add(bcWriteTimeout))
					if conn.WriteMessage(typ, m.data) != nil {
						return
					}
					continue
				default:
				}
				break
			}
			sendErr(v.errMsg)
			return
		case <-closed:
			return
		case <-s.shutdown:
			sendErr(bcErrShutdown)
			return
		case <-session.ended: // switched to another agency (agency_switch.go)
			sendErr(bcErrAccess)
			return
		case <-check.C:
			_, c2, u2 := s.relayTarget(token, unitAgency, callsign, embedded)
			switch {
			case c2 == nil:
				sendErr(bcErrAccess)
				return
			case u2 == nil || u2.Raw != relay.raw:
				sendErr(bcErrStopped)
				return
			}
		}
	}
}
