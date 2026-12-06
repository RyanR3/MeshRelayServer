// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"testing"
	"time"
)

// R-B6 / B-04: the transmit limit counts per radio, so alternating between
// the bridge's own channel and a shared channel linked to the same radio
// does not keep it keyed past bridgeMaxTx.
func TestRB6RadioLimitAcrossTwoChannels(t *testing.T) {
	f := newRadioFix(t)
	f.link(t, "b1", true)
	f.s.mu.RLock()
	c := *f.s.clients[userKey("a1", "olive")]
	radio := f.s.radioSlotLocked(&Client{Username: "olive", AgencyID: "a1", Account: c.Account, Addr: c.Addr, Channel: f.d.Number})
	f.s.mu.RUnlock()
	if radio != "b1" {
		t.Fatalf("fixture: the shared channel does not key the radio (%q)", radio)
	}
	t0 := time.Now()
	passed := 0
	for d := time.Duration(0); d < 150*time.Second; d += 500 * time.Millisecond {
		cc := c
		if (d/(50*time.Second))%2 == 1 {
			cc.Channel = f.d.Number
		} else {
			cc.Channel = 100
		}
		if f.s.bridgeTxAllowed(&cc, t0.Add(d)) {
			passed++
		}
	}
	if max := int(bridgeMaxTx/(500*time.Millisecond)) + 2; passed > max {
		t.Fatalf("%d frames passed over 150 s of alternating channels; at most %d (one %v transmission)", passed, max, bridgeMaxTx)
	}
}
