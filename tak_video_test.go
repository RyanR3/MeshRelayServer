// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/xml"
	"log"
	"os"
	"strings"
	"testing"
	"time"
)

// A password with XML-special characters, "@", ":" and a space, as the
// handset percent-encodes it (an RFC 3986 userinfo cannot hold < > " raw).
const (
	tvPass    = `p&'<>"@: x`
	tvPassEnc = `p&'%3C%3E%22%40%3A%20x`
	tvURL     = "rtsp://cam:" + tvPassEnc + "@media.example.org:8554/units/medic?tcp"
)

// tvVideo sets a unit's body cam as a handset report leaves it.
func (r *posRig) tvVideo(agency, user, cam, raw string) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	c := r.s.clients[userKey(agency, user)]
	c.HandsetReported = true
	c.handsetCam = cam
	c.handsetURL = ""
	if handsetCamOn(cam) {
		c.handsetURL = validReportURL(raw)
	}
	if r.s.authenticatedAddrs == nil {
		r.s.authenticatedAddrs = map[string]string{}
	}
	r.s.authenticatedAddrs[c.Addr.String()] = agency
}

type tvVideoEl struct {
	UID    string `xml:"uid,attr"`
	URL    string `xml:"url,attr"`
	Sensor string `xml:"sensor,attr"`
	CE     struct {
		UID       string `xml:"uid,attr"`
		Alias     string `xml:"alias,attr"`
		Address   string `xml:"address,attr"`
		Port      string `xml:"port,attr"`
		RoverPort string `xml:"roverPort,attr"`
		Path      string `xml:"path,attr"`
		Protocol  string `xml:"protocol,attr"`
		Timeout   string `xml:"networkTimeout,attr"`
		Buffer    string `xml:"bufferTime,attr"`
		Reliable  string `xml:"rtspReliable,attr"`
		IgnoreKLV string `xml:"ignoreEmbeddedKLV,attr"`
	} `xml:"ConnectionEntry"`
}

// tvVideoOf: the <__video> of a parsed event (nil none).
func tvVideoOf(t *testing.T, ev posEvent) *tvVideoEl {
	t.Helper()
	var doc struct {
		Detail struct {
			Video *tvVideoEl `xml:"__video"`
		} `xml:"detail"`
	}
	if err := xml.Unmarshal([]byte(ev.raw), &doc); err != nil {
		t.Fatalf("unparsable: %v", err)
	}
	return doc.Detail.Video
}

// While a unit's body cam is live, its TAK position carries the video link
// in the ICU shape, values exactly as reported and XML-escaped.
func TestTakVideoLinkOnPosition(t *testing.T) {
	r := newPosRig(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	ownB := r.ownConn(t, "bravo", "tak-b.example.org", 8089)
	r.on("alpha", TakPositions{})
	r.on("bravo", TakPositions{})
	r.tvVideo("alpha", "medic", "live", tvURL)
	r.step(time.Second)
	g := own.take(t)
	shown, _ := posEvents(t, g)
	if len(shown) != 1 {
		t.Fatalf("dots: %s", g)
	}
	v := tvVideoOf(t, shown[0])
	if v == nil {
		t.Fatalf("no video link: %s", shown[0].raw)
	}
	if v.UID != "MR-medic" || v.URL != tvURL || v.Sensor != shown[0].UID || v.CE.UID != "MR-medic" || v.CE.Alias != "medic" ||
		v.CE.Address != "cam:"+tvPassEnc+"@media.example.org" || v.CE.Port != "8554" || v.CE.RoverPort != "-1" ||
		v.CE.Path != "/units/medic" || v.CE.Protocol != "rtsp" || v.CE.Timeout != "5000" || v.CE.Buffer != "-1" ||
		v.CE.Reliable != "1" || v.CE.IgnoreKLV != "false" {
		t.Fatalf("video: %+v", v)
	}
	if !strings.Contains(shown[0].raw, `p&amp;&#39;%3C`) {
		t.Fatalf("not escaped by the encoder: %s", shown[0].raw)
	}
	// The other agency's unit (and the master's copy of it) never carries it.
	sb, _ := posEvents(t, ownB.take(t))
	if len(sb) != 1 || tvVideoOf(t, sb[0]) != nil || strings.Contains(sb[0].raw, "media.example.org") {
		t.Fatalf("leaked into another unit: %+v", sb)
	}
	for _, ev := range func() []posEvent { e, _ := posEvents(t, r.master.take(t)); return e }() {
		vv := tvVideoOf(t, ev)
		if ev.UID == shown[0].UID {
			if vv == nil || vv.URL != tvURL {
				t.Fatalf("master copy of the unit: %s", ev.raw)
			}
		} else if vv != nil {
			t.Fatalf("leaked on the master: %s", ev.raw)
		}
	}

	// Camera off: re-sent without it, at once.
	r.tvVideo("alpha", "medic", "off", "")
	r.step(time.Second)
	s, _ := posEvents(t, own.take(t))
	if len(s) != 1 || tvVideoOf(t, s[0]) != nil {
		t.Fatalf("camera off: %+v", s)
	}
	// Camera on again (no ?tcp, no port): re-sent with it.
	r.tvVideo("alpha", "medic", "reconnecting", "rtsps://media.example.org/units/medic")
	r.step(5 * time.Second)
	s, _ = posEvents(t, own.take(t))
	if len(s) != 1 {
		t.Fatalf("camera on: %d", len(s))
	}
	if v := tvVideoOf(t, s[0]); v == nil || v.CE.Reliable != "0" || v.CE.Port != "8554" || v.CE.Protocol != "rtsps" ||
		v.CE.Address != "media.example.org" {
		t.Fatalf("camera on again: %s", s[0].raw)
	}
	// Published over rtmp or srt: the RTSP address it is read back from, on
	// the default port, then as the agency's profile says.
	const srtPass = "p%40ss%3A%20x"
	for _, c := range []struct {
		raw    string
		viewer *HandsetViewer
		url    string
		port   string
	}{
		{"rtmp://media.example.org/units/medic?user=cam&pass=" + srtPass, nil, "rtsp://cam:" + srtPass + "@media.example.org:8554/units/medic", "8554"},
		{"srt://media.example.org:8890?streamid=publish:units/medic:cam:" + srtPass + "&passphrase=top-secret-phrase",
			&HandsetViewer{ReadPort: 18554}, "rtsp://cam:" + srtPass + "@media.example.org:18554/units/medic", "18554"},
		// A viewer address is for the console only.
		{"srt://media.example.org:8890?streamid=publish:units/medic:cam:" + srtPass + "&passphrase=top-secret-phrase",
			&HandsetViewer{URL: "https://webrtc.example.org", ReadProtocol: "rtsps"}, "rtsps://cam:" + srtPass + "@media.example.org:8322/units/medic", "8322"},
	} {
		r.s.mu.Lock()
		r.s.agencies["alpha"].HandsetProfile = &HandsetProfile{Viewer: c.viewer}
		r.s.mu.Unlock()
		r.tvVideo("alpha", "medic", "live", c.raw)
		r.step(2 * time.Second)
		g = own.take(t)
		s, _ = posEvents(t, g)
		if len(s) != 1 {
			t.Fatalf("%s: %d dots", c.url, len(s))
		}
		scheme, _, _ := strings.Cut(c.url, ":")
		if v := tvVideoOf(t, s[0]); v == nil || v.URL != c.url || v.Sensor != s[0].UID || v.CE.Port != c.port || v.CE.Protocol != scheme ||
			v.CE.Path != "/units/medic" || v.CE.Address != "cam:"+srtPass+"@media.example.org" || v.CE.Reliable != "0" ||
			!strings.Contains(s[0].raw, `<sensor azimuth="90" fov="44"`) {
			t.Fatalf("want %s: %s", c.url, s[0].raw)
		}
		if strings.Contains(g, "top-secret") || strings.Contains(g, "srt:") || strings.Contains(g, "rtmp:") {
			t.Fatalf("publish address or passphrase in TAK: %s", g)
		}
	}
	r.s.mu.Lock()
	r.s.agencies["alpha"].HandsetProfile = nil
	r.s.mu.Unlock()
	// Starting (not yet publishing): no link.
	r.tvVideo("alpha", "medic", "starting", tvURL)
	r.step(5 * time.Second)
	if s, _ = posEvents(t, own.take(t)); len(s) == 1 && tvVideoOf(t, s[0]) != nil {
		t.Fatal("link while starting")
	}

	// Out of service: the dot is withdrawn, and the withdraw copy has no link.
	r.tvVideo("alpha", "medic", "live", tvURL)
	r.step(5 * time.Second)
	if s, _ = posEvents(t, own.take(t)); len(s) != 1 || tvVideoOf(t, s[0]) == nil {
		t.Fatal("live again")
	}
	r.s.setUnitStatus("alpha", "medic", unitStatusOutOfService, "", "")
	r.step(time.Second)
	g = own.take(t)
	if _, del := posEvents(t, g); len(del) != 1 || strings.Contains(g, "__video") {
		t.Fatalf("out of service: %s", g)
	}
	if r.s.clients[userKey("alpha", "medic")].handsetURL != "" {
		t.Fatal("address kept while out of service")
	}
	if strings.Contains(logs.String(), tvPassEnc) || strings.Contains(logs.String(), srtPass) || strings.Contains(logs.String(), "media.example.org") {
		t.Fatalf("the address was logged: %s", logs.String())
	}
}

// Not shared to TAK: no position, so no link.
func TestTakVideoLinkOnlyWherePositionGoes(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.tvVideo("alpha", "medic", "live", tvURL)
	r.step(time.Second)
	if g := own.take(t) + r.master.take(t); strings.Contains(g, "__video") || strings.Contains(g, "media.example.org") {
		t.Fatalf("sent with positions off: %s", g)
	}
	// App units off: the same.
	r.on("alpha", TakPositions{NoApp: true})
	r.step(time.Second)
	if g := own.take(t) + r.master.take(t); strings.Contains(g, "__video") {
		t.Fatalf("sent with app units off: %s", g)
	}
}

// The detail itself: rtsp/rtsps only, an IPv6 host, encoded path segments.
func TestTakVideoDetail(t *testing.T) {
	if d := takVideoDetail("rtsp://[2001:db8::7]:8554/a%2Db", "M&1", "uid-1"); !strings.Contains(d, `address="[2001:db8::7]"`) ||
		!strings.Contains(d, `path="/a%2Db"`) || !strings.Contains(d, `alias="M&amp;1"`) || !strings.Contains(d, `uid="MR-M&amp;1"`) {
		t.Fatalf("detail: %s", d)
	}
	for _, raw := range []string{"", "rtmp://media.example.org/a", "srt://media.example.org?streamid=publish:a", "http://media.example.org/a",
		"rtsp://media.example.org/a b"} {
		if d := takVideoDetail(raw, "m", "u"); d != "" {
			t.Fatalf("%q: %s", raw, d)
		}
	}
}
