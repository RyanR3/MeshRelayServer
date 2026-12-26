// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"log"
	"math"
	"os"
	"strings"
	"testing"
	"time"
)

type camSensor struct {
	Azimuth string `xml:"azimuth,attr"`
	FOV     string `xml:"fov,attr"`
	Range   string `xml:"range,attr"`
	Alpha   string `xml:"fovAlpha,attr"`
	Red     string `xml:"fovRed,attr"`
	Green   string `xml:"fovGreen,attr"`
	Blue    string `xml:"fovBlue,attr"`
	Stroke  string `xml:"strokeColor,attr"`
}

type camEvent struct {
	posEvent
	Sensor camSensor
}

// camEvents: the positions in doc with their <sensor> (zero: none) and the
// uids of the deletes. Anything about a separate camera marker fails.
func camEvents(t *testing.T, doc string) (shown []camEvent, deleted []string) {
	t.Helper()
	if strings.Contains(doc, "-CAM") || strings.Contains(doc, "b-m-p-s-p-loc") || strings.Contains(doc, "Body Cam") ||
		strings.Contains(doc, "hideFov") {
		t.Fatalf("a separate camera marker, or hideFov: %s", doc)
	}
	evs, deleted := posEvents(t, doc)
	for _, ev := range evs {
		var det struct {
			Detail struct {
				Sensor camSensor `xml:"sensor"`
			} `xml:"detail"`
		}
		if err := xml.Unmarshal([]byte(ev.raw), &det); err != nil {
			t.Fatal(err)
		}
		if strings.Count(ev.raw, "<sensor ") > 1 || ev.Type != "a-f-G-U-C" {
			t.Fatalf("event: %s", ev.raw)
		}
		shown = append(shown, camEvent{ev, det.Detail.Sensor})
	}
	return shown, deleted
}

// camCollapsed: the <sensor> that takes a cone off the map.
func camCollapsed(s camSensor) bool { return s.Range == "0" && s.FOV == "0" && s.Alpha == "0.0" }

// loc replaces a unit's position (a new fix now).
func (r *posRig) loc(agency, user string, l UnitLocation) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	l.At, l.Battery = r.now, -1
	r.s.clients[userKey(agency, user)].Loc = &l
}

// camOne: exactly one position and no delete.
func camOne(t *testing.T, what, doc string) camEvent {
	t.Helper()
	shown, del := camEvents(t, doc)
	if len(shown) != 1 || len(del) != 0 {
		t.Fatalf("%s: shown %d deleted %v: %s", what, len(shown), del, doc)
	}
	return shown[0]
}

func camNone(t *testing.T, what, doc string) {
	t.Helper()
	if shown, del := camEvents(t, doc); len(shown)+len(del) != 0 {
		t.Fatalf("%s: shown %d deleted %v", what, len(shown), del)
	}
}

// camOff: the dot stays, its cone collapsed and its link gone.
func camOff(t *testing.T, what, doc string) {
	t.Helper()
	if ev := camOne(t, what, doc); !camCollapsed(ev.Sensor) || strings.Contains(ev.raw, "__video") || ev.Stale == ev.Time {
		t.Fatalf("%s: %s", what, ev.raw)
	}
}

// camWithdrawn: the dot itself goes: stale-now copy (no link, collapsed cone)
// and delete.
func camWithdrawn(t *testing.T, what, doc string) {
	t.Helper()
	shown, del := camEvents(t, doc)
	if len(shown) != 1 || len(del) != 1 || del[0] != shown[0].UID {
		t.Fatalf("%s: shown %d deleted %v: %s", what, len(shown), del, doc)
	}
	if ev := shown[0]; ev.Stale != ev.Time || strings.Contains(ev.raw, "__video") || !camCollapsed(ev.Sensor) {
		t.Fatalf("%s: withdraw copy: %s", what, ev.raw)
	}
}

func TestTakConeOnPosition(t *testing.T) {
	r := newPosRig(t)
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{Contacts: true})
	r.step(time.Second)
	if ev := camOne(t, "camera off", own.take(t)); ev.Sensor != (camSensor{}) || strings.Contains(ev.raw, "<sensor") {
		t.Fatalf("a sensor without a camera: %s", ev.raw)
	}
	camOne(t, "camera off, master", r.master.take(t))

	r.tvVideo("alpha", "medic", "live", tvURL)
	r.step(250 * time.Millisecond) // at once, no minimum gap
	ev := camOne(t, "camera on", own.take(t))
	if ev.UID != takPosUID(r.s.lmrServerID(), "alpha", "medic") || ev.Detail.Contact.Callsign != "medic" ||
		ev.Detail.MeshRelay == nil || ev.Detail.MeshRelay.Kind != "position" ||
		parseCotTime(ev.Stale).Sub(parseCotTime(ev.Time)) != takPosStale {
		t.Fatalf("event: %s", ev.raw)
	}
	if ev.Sensor != (camSensor{Azimuth: "90", FOV: "44", Range: "50", Alpha: "0.3", Red: "0.1216", Green: "0.4353",
		Blue: "0.9216", Stroke: "-14716949"}) {
		t.Fatalf("sensor: %+v", ev.Sensor)
	}
	if v := tvVideoOf(t, ev.posEvent); v == nil || v.URL != tvURL || v.Sensor != ev.UID {
		t.Fatalf("video: %+v", v)
	}
	if m := camOne(t, "master", r.master.take(t)); m.UID != ev.UID || m.Sensor != ev.Sensor {
		t.Fatalf("master: %s", m.raw)
	}
	r.tvVideo("alpha", "medic", "off", "")
	r.step(250 * time.Millisecond)
	camOff(t, "camera off again", own.take(t))
	// Every later copy too: a TAK client that missed the first one.
	r.step(takPosKeepAlive)
	camOff(t, "keep-alive after it", own.take(t))
	r.tvVideo("alpha", "medic", "live", tvURL)
	r.step(time.Second)
	if ev := camOne(t, "on again", own.take(t)); ev.Sensor.Range != "50" {
		t.Fatalf("on again: %s", ev.raw)
	}
	if l := logs.String(); strings.Contains(l, tvPassEnc) || strings.Contains(l, tvPass) || strings.Contains(l, "media.example.org") {
		t.Fatalf("log: %s", l)
	}
}

func TestTakConeAzimuthSources(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{})
	base := UnitLocation{Lat: 41.5, Lon: -74.5}
	still := base
	still.Speed, still.Heading = 0.4, 200 // standing: its course means nothing
	r.loc("alpha", "medic", still)
	r.tvVideo("alpha", "medic", "live", tvURL)
	r.step(time.Second)
	if ev := camOne(t, "no direction", own.take(t)); !camCollapsed(ev.Sensor) || tvVideoOf(t, ev.posEvent) == nil {
		t.Fatalf("no direction: %s", ev.raw)
	}
	for _, c := range []struct {
		what string
		loc  UnitLocation
		want string
	}{
		{"facing over course", UnitLocation{Lat: 41.5, Lon: -74.5, Speed: 3, Heading: 200, Facing: 10, FacingKnown: true}, "10"},
		{"course while moving", UnitLocation{Lat: 41.5, Lon: -74.5, Speed: 3, Heading: 200}, "200"},
		{"the last one", still, "200"},
		{"a bad course", UnitLocation{Lat: 41.5, Lon: -74.5, Speed: 3, Heading: float32(math.NaN())}, "200"},
		{"facing north", UnitLocation{Lat: 41.5, Lon: -74.5, FacingKnown: true}, "0"},
		{"just under north", UnitLocation{Lat: 41.5, Lon: -74.5, Facing: 359.7, FacingKnown: true}, "0"},
	} {
		r.now = r.now.Add(5 * time.Second)
		r.loc("alpha", "medic", c.loc)
		r.p.pass()
		if ev := camOne(t, c.what, own.take(t)); ev.Sensor.Azimuth != c.want || ev.Sensor.Range != "50" {
			t.Fatalf("%s: %+v", c.what, ev.Sensor)
		}
	}
	// A new camera session does not start with the old direction.
	r.loc("alpha", "medic", still)
	r.tvVideo("alpha", "medic", "off", "")
	r.step(time.Second)
	camOff(t, "off", own.take(t))
	r.tvVideo("alpha", "medic", "live", tvURL)
	r.step(time.Second)
	if ev := camOne(t, "on again", own.take(t)); ev.Sensor.Range != "0" {
		t.Fatalf("old direction kept: %+v", ev.Sensor)
	}
}

func TestTakConeThrottle(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	r.on("alpha", TakPositions{})
	r.tvVideo("alpha", "medic", "live", tvURL)
	face := func(lat float64, deg float32) {
		r.loc("alpha", "medic", UnitLocation{Lat: lat, Lon: -74.5, Facing: deg, FacingKnown: true})
	}
	face(41.5, 358)
	r.step(time.Second)
	camOne(t, "first", own.take(t))
	face(41.5, 40)
	r.step(time.Second)
	camNone(t, "a turn 1 s later", own.take(t))
	r.step(time.Second)
	if ev := camOne(t, "a turn after 2 s", own.take(t)); ev.Sensor.Azimuth != "40" {
		t.Fatalf("%+v", ev.Sensor)
	}
	face(41.5, 44)
	r.step(3 * time.Second)
	camNone(t, "a 4 degree turn", own.take(t))
	r.step(2 * time.Second)
	if ev := camOne(t, "with the regular re-send", own.take(t)); ev.Sensor.Azimuth != "44" {
		t.Fatalf("%+v", ev.Sensor)
	}
	face(41.5, 49)
	r.step(2 * time.Second)
	camOne(t, "a 5 degree turn", own.take(t))
	face(41.5001, 49)
	r.step(2 * time.Second)
	camOne(t, "moved", own.take(t))
	face(41.5001, 358)
	r.step(2 * time.Second)
	camOne(t, "to 358", own.take(t))
	face(41.5001, 1)
	r.step(2 * time.Second)
	camNone(t, "358 to 1 is 3 degrees", own.take(t))
	r.step(4 * time.Second)
	camOne(t, "its new fix", own.take(t))
	r.step(takPosKeepAlive - time.Second)
	camNone(t, "unchanged", own.take(t))
	r.step(time.Second)
	camOne(t, "keep-alive", own.take(t))
}

func TestTakConeEnds(t *testing.T) {
	// The dot stays, without its cone.
	stays := map[string]bool{"camera off": true, "camera failed": true, "now rtmp": true, "now srt": true,
		"new sign-in": true, "signed out": true}
	cases := map[string]func(r *posRig){
		"camera off":    func(r *posRig) { r.tvVideo("alpha", "medic", "off", "") },
		"camera failed": func(r *posRig) { r.tvVideo("alpha", "medic", "failed", "") },
		"now rtmp":      func(r *posRig) { r.tvVideo("alpha", "medic", "live", "rtmp://media.example.org/units/medic") },
		"now srt": func(r *posRig) {
			r.tvVideo("alpha", "medic", "live", "srt://media.example.org:8890?streamid=publish:a")
		},
		"out of service": func(r *posRig) { r.s.setUnitStatus("alpha", "medic", unitStatusOutOfService, "", "") },
		"app units off":  func(r *posRig) { r.on("alpha", TakPositions{NoApp: true}) },
		"new sign-in": func(r *posRig) {
			r.s.mu.Lock()
			r.s.bodycamGoneLocked(r.s.clients[userKey("alpha", "medic")])
			r.s.mu.Unlock()
		},
		"session dropped": func(r *posRig) { r.s.mu.Lock(); r.s.dropClientLocked(userKey("alpha", "medic")); r.s.mu.Unlock() },
		"positions off": func(r *posRig) {
			r.s.mu.Lock()
			r.s.agencies["alpha"].TakPositions = nil
			r.s.mu.Unlock()
		},
		"signed out": func(r *posRig) {
			r.s.mu.Lock()
			delete(r.s.authenticatedAddrs, r.s.clients[userKey("alpha", "medic")].Addr.String())
			r.s.mu.Unlock()
		},
	}
	for what, end := range cases {
		t.Run(what, func(t *testing.T) {
			r := newPosRig(t)
			own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
			r.on("alpha", TakPositions{})
			r.tvVideo("alpha", "medic", "live", tvURL)
			r.step(time.Second)
			camOne(t, "live", own.take(t))
			camOne(t, "live on the master", r.master.take(t))
			end(r)
			r.step(250 * time.Millisecond) // no minimum gap
			ended := camWithdrawn
			if stays[what] {
				ended = camOff
			}
			ended(t, what, own.take(t))
			ended(t, what+" on the master", r.master.take(t))
			r.step(10 * time.Second)
			camNone(t, "afterwards", own.take(t))
		})
	}
}

// bodycamGoneLocked asks for a pass, so the cone does not wait for the tick.
func TestTakConeGoneKicks(t *testing.T) {
	r := newPosRig(t)
	r.tvVideo("alpha", "medic", "live", tvURL)
	select {
	case <-r.p.kick:
	default:
	}
	r.s.mu.Lock()
	r.s.dropClientLocked(userKey("alpha", "medic"))
	r.s.mu.Unlock()
	select {
	case <-r.p.kick:
	default:
		t.Fatal("no pass asked for")
	}
}

// An aged fix, a link that is down, the unit's own TAK client: no cone stays.
func TestTakConeNoOrphan(t *testing.T) {
	r := newPosRig(t)
	own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
	link := func(status string) {
		own.tc.mu.Lock()
		own.tc.status, own.tc.since = status, r.now
		own.tc.mu.Unlock()
	}
	r.on("alpha", TakPositions{})
	r.tvVideo("alpha", "medic", "live", tvURL)
	// Aged: withdrawn once its last copy would be stale, not left with a cone.
	r.step(0)
	own.take(t)
	r.step(takPosFresh)
	camOne(t, "last keep-alive", own.take(t))
	r.step(takPosStale)
	camNone(t, "aged", own.take(t))
	r.step(time.Second)
	camWithdrawn(t, "aged and stale", own.take(t))

	// The camera goes off while the fix is aged: told once, not made fresh.
	r.fix("alpha", "medic", 41.5, -74.5)
	r.step(0)
	own.take(t)
	r.step(takPosFresh)
	own.take(t)
	r.step(30 * time.Second)
	r.tvVideo("alpha", "medic", "off", "")
	r.step(0)
	ev := camOne(t, "off while aged", own.take(t))
	if !camCollapsed(ev.Sensor) || parseCotTime(ev.Stale).Sub(parseCotTime(ev.Time)) != takPosStale-30*time.Second {
		t.Fatalf("off while aged: %s", ev.raw)
	}
	r.step(time.Second)
	camNone(t, "told twice", own.take(t))
	r.step(takPosStale)
	camWithdrawn(t, "then stale", own.take(t))

	// Off while the link is down for long: collapsed when it is back.
	r.fix("alpha", "medic", 41.5, -74.5)
	r.tvVideo("alpha", "medic", "live", tvURL)
	r.step(time.Second)
	camOne(t, "fresh again", own.take(t))
	link("error")
	r.step(takPosStale + time.Minute)
	r.tvVideo("alpha", "medic", "off", "")
	r.step(time.Second)
	link("connected")
	r.step(time.Second)
	camOff(t, "off while the link was down", own.take(t))

	// The unit leaves while the link is down: withdrawn when it is back,
	// though it was wanted for a while after the last copy went stale.
	r.fix("alpha", "medic", 41.5, -74.5)
	r.tvVideo("alpha", "medic", "live", tvURL)
	r.step(time.Second)
	own.take(t)
	link("error")
	r.step(takPosStale + time.Minute)
	r.step(time.Second)
	r.s.mu.Lock()
	c := r.s.clients[userKey("alpha", "medic")]
	delete(r.s.clients, userKey("alpha", "medic"))
	r.s.mu.Unlock()
	r.step(time.Second)
	link("connected")
	r.step(time.Second)
	camWithdrawn(t, "left while the link was down", own.take(t))
	r.s.mu.Lock()
	r.s.clients[userKey("alpha", "medic")] = c
	r.s.mu.Unlock()

	// Withdrawn, then back without a camera: a plain dot again.
	r.tvVideo("alpha", "medic", "off", "")
	r.fix("alpha", "medic", 41.5, -74.5)
	r.step(time.Second)
	if ev := camOne(t, "back", own.take(t)); ev.Sensor != (camSensor{}) {
		t.Fatalf("back: %s", ev.raw)
	}
	r.tvVideo("alpha", "medic", "live", tvURL)
	r.step(time.Second)
	camOne(t, "live", own.take(t))
	own.feed(t, pli("ANDROID-medic", "Medic"))
	r.step(time.Second)
	camWithdrawn(t, "own TAK client", own.take(t))
}

func TestTakConeNotSent(t *testing.T) {
	for what, set := range map[string]func(r *posRig){
		"positions off": func(r *posRig) { r.tvVideo("alpha", "medic", "live", tvURL) },
		"rtmp": func(r *posRig) {
			r.on("alpha", TakPositions{})
			r.tvVideo("alpha", "medic", "live", "rtmp://media.example.org/units/medic")
		},
		"srt": func(r *posRig) {
			r.on("alpha", TakPositions{})
			r.tvVideo("alpha", "medic", "live", "srt://media.example.org:8890?streamid=publish:units/medic")
		},
		"starting": func(r *posRig) {
			r.on("alpha", TakPositions{})
			r.tvVideo("alpha", "medic", "starting", tvURL)
		},
		"withheld": func(r *posRig) {
			r.on("alpha", TakPositions{})
			r.tvVideo("alpha", "medic", "live", tvURL)
			r.s.setUnitStatus("alpha", "medic", unitStatusOutOfService, "", "")
		},
		"no position": func(r *posRig) {
			r.on("alpha", TakPositions{})
			r.tvVideo("alpha", "medic", "live", tvURL)
			r.s.mu.Lock()
			r.s.clients[userKey("alpha", "medic")].Loc = nil
			r.s.mu.Unlock()
		},
	} {
		r := newPosRig(t)
		own := r.ownConn(t, "alpha", "tak-a.example.org", 8089)
		set(r)
		r.step(time.Second)
		if g := own.take(t) + r.master.take(t); strings.Contains(g, "<sensor") || strings.Contains(g, "__video") ||
			strings.Contains(g, "-CAM") {
			t.Fatalf("%s: %s", what, g)
		}
	}
}

func TestLocationReportFacing(t *testing.T) {
	old := locationPayload(41.5, -74.5)
	with := func(v float32) []byte {
		b := make([]byte, 4)
		binary.BigEndian.PutUint32(b, math.Float32bits(v))
		return append(append([]byte{}, old...), b...)
	}
	nan, inf := float32(math.NaN()), float32(math.Inf(1))
	for _, c := range []struct {
		what string
		data []byte
		want float32
	}{
		{"older app", old, -1}, {"position only", old[:16], -1}, {"cut short", with(90)[:len(old)+3], -1},
		{"known", with(123.5), 123.5}, {"north", with(0), 0}, {"360", with(360), 0}, {"unknown", with(-1), -1},
		{"too large", with(360.5), -1}, {"NaN", with(nan), -1}, {"inf", with(inf), -1}, {"-inf", with(-inf), -1},
		{"newer app", append(with(45), 1, 2, 3), 45},
	} {
		p, err := ParseLocationReport(c.data)
		if err != nil || p.Facing != c.want || p.Lat != 41.5 {
			t.Fatalf("%s: %+v %v", c.what, p, err)
		}
	}
	s, _, _, _ := dispatchTestServer(t)
	signInAll(s)
	alice := s.clients[userKey("ag", "alice")]
	for _, c := range []struct {
		deg   float32
		known bool
	}{{77, true}, {0, true}, {-1, false}} {
		p, _ := ParseLocationReport(with(c.deg))
		s.handleLocationReport(p, alice.Addr)
		if alice.Loc == nil || alice.Loc.FacingKnown != c.known || (c.known && alice.Loc.Facing != c.deg) {
			t.Fatalf("%v: %+v", c.deg, alice.Loc)
		}
		if _, ok := alice.Loc.json()["facing"]; ok {
			t.Fatal("the console's position changed")
		}
	}
}

// The document's examples are what the code builds.
func TestTakConeDocExample(t *testing.T) {
	doc, err := os.ReadFile("docs/TAK_POSITIONS.md")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 14, 5, 0, 0, time.UTC)
	it := takPosItem{UID: takPosUID("", "alpha", "medic"), Callsign: "medic", Color: "Cyan",
		Loc: UnitLocation{Lat: 41.5, Lon: -74.5, Accuracy: 8, Battery: 77, At: now}, Cone: true, Azimuth: 90, AzimuthKnown: true,
		Video: "rtsp://cam:example%20pass@media.example.org:8554/medic", VideoName: "medic"}
	if want := takPositionCoT(it, now, takPosStale); !strings.Contains(string(doc), "```xml\n"+want+"\n```") {
		t.Fatalf("the document's example is not what the code builds:\n%s", want)
	}
	if want := takSensorDetail(0, false); !strings.Contains(string(doc), "```xml\n"+want+"\n```") {
		t.Fatalf("the document's collapsed cone is not what the code builds:\n%s", want)
	}
}
