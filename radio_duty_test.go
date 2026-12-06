// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"testing"
	"time"
)

type radioOver struct {
	who      string
	from, to time.Duration // offsets of the over's first and last frame
}

// playRadio sends 20 ms frames for each over on the bridge's channel 100
// and returns, per over, how many frames passed and were sent.
func playRadio(t *testing.T, f *radioFix, overs []radioOver) (passed, sent []int, longest time.Duration) {
	t.Helper()
	t0 := time.Now()
	f.s.mu.RLock()
	cl := map[string]Client{}
	for _, o := range overs {
		cl[o.who] = *f.s.clients[userKey("a1", o.who)]
	}
	f.s.mu.RUnlock()
	var runStart, last time.Duration = -1, -10 * time.Second
	for _, o := range overs {
		p, n := 0, 0
		c := cl[o.who]
		for d := o.from; d <= o.to; d += 20 * time.Millisecond {
			n++
			if f.s.bridgeTxAllowed(&c, t0.Add(d)) {
				p++
				if d-last > time.Second {
					runStart = d
				}
				last = d
				longest = max(longest, d-runStart)
			}
		}
		passed, sent = append(passed, p), append(sent, n)
	}
	return passed, sent, longest
}

// B-04: two accounts taking 50-second turns do not keep a radio keyed
// without a break; the radio unkeys after radio_max_continuous_s.
func TestB04RadioTwoAccountsTakingTurns(t *testing.T) {
	f := newRadioFix(t)
	f.ph["pat"] = xPhoneOn(t, f.s, f.sink, "a1", "pat", 100, true)
	var overs []radioOver
	at := time.Duration(0)
	for i := 0; i < 6; i++ {
		who := "olive"
		if i%2 == 1 {
			who = "pat"
		}
		overs = append(overs, radioOver{who, at, at + 50*time.Second})
		at += 50*time.Second + 500*time.Millisecond
	}
	_, _, longest := playRadio(t, f, overs)
	if longest > f.s.radioMaxContinuous()+time.Second {
		t.Fatalf("the radio was keyed without a break for %v (ceiling %v)", longest, f.s.radioMaxContinuous())
	}
}

// B-04: one phone pausing 2 seconds between 59-second overs gets several
// such overs, not an unlimited number.
func TestB04RadioSameAccountShortPauses(t *testing.T) {
	f := newRadioFix(t)
	var overs []radioOver
	at := time.Duration(0)
	for i := 0; i < 10; i++ {
		overs = append(overs, radioOver{"olive", at, at + 59*time.Second})
		at += 61 * time.Second
	}
	passed, sent, _ := playRadio(t, f, overs)
	for i := 0; i < 5; i++ {
		if passed[i] != sent[i] {
			t.Fatalf("the first five overs were cut: %v of %v", passed, sent)
		}
	}
	cut := 0
	for i := 5; i < 10; i++ {
		cut += sent[i] - passed[i]
	}
	if cut < sent[5] {
		t.Fatalf("one phone kept keying with 2 s pauses: %v of %v frames passed", passed, sent)
	}
}

// B-04 regressions: ordinary radio traffic is never cut.
func TestB04RadioOrdinaryTrafficPasses(t *testing.T) {
	f := newRadioFix(t)
	f.ph["pat"] = xPhoneOn(t, f.s, f.sink, "a1", "pat", 100, true)
	f.ph["quinn"] = xPhoneOn(t, f.s, f.sink, "a1", "quinn", 100, true)
	// Three users, eight overs of 8 to 25 s, one second between.
	var overs []radioOver
	at := time.Duration(0)
	for i, l := range []int{8, 25, 12, 20, 25, 9, 18, 25} {
		who := []string{"olive", "pat", "quinn"}[i%3]
		overs = append(overs, radioOver{who, at, at + time.Duration(l)*time.Second})
		at += time.Duration(l)*time.Second + time.Second + 20*time.Millisecond
	}
	// One user: 40 s, a second, 40 s.
	at += 30 * time.Second
	overs = append(overs, radioOver{"olive", at, at + 40*time.Second},
		radioOver{"olive", at + 41020*time.Millisecond, at + 81*time.Second})
	passed, sent, _ := playRadio(t, f, overs)
	for i := range passed {
		if passed[i] != sent[i] {
			t.Fatalf("over %d of ordinary traffic was cut: %d of %d frames", i, passed[i], sent[i])
		}
	}
	// Right after, the same user: a 70 s over is cut at 60 s (not
	// before); a 5 s over 3 s later passes in full.
	at += 84 * time.Second
	passed, sent, _ = playRadio(t, f, []radioOver{{"olive", at, at + 70*time.Second}, {"olive", at + 73*time.Second, at + 78*time.Second}})
	if passed[0] >= sent[0] || passed[0] < 2990 || passed[1] != sent[1] {
		t.Fatalf("70 s then 5 s: %v of %v frames passed", passed, sent)
	}
}

// Radio cut-off: a phone whose transmission onto a radio is cut (one over
// past the per-transmission limit, or its airtime spent) is sent a text
// saying why, next to the "Transmit limit" floor packet.
func TestB04RadioCutIsExplainedByText(t *testing.T) {
	f := newRadioFix(t)
	f.sink.reset()
	playRadio(t, f, []radioOver{{"olive", 0, 70 * time.Second}})
	if !textWith(f.sink.take(f.ph["olive"]), "may last") {
		t.Fatal("a 70-second over was cut without a text saying why")
	}
	f2 := newRadioFix(t)
	var overs []radioOver
	at := time.Duration(0)
	for i := 0; i < 10; i++ {
		overs = append(overs, radioOver{"olive", at, at + 59*time.Second})
		at += 61 * time.Second
	}
	f2.sink.reset()
	playRadio(t, f2, overs)
	if !textWith(f2.sink.take(f2.ph["olive"]), "has used its airtime") {
		t.Fatal("an over cut for airtime was not explained by a text")
	}
}
