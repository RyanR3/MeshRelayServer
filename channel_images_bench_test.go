// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
)

// imageBenchServer: 200 agencies with a logo each, 2,000 shared channels
// with an image each, each shared with 10 agencies.
func imageBenchServer(b *testing.B) *Server {
	s := &Server{agencies: map[string]*Agency{}, lmrBridges: map[string]*LMRBridge{}, zelloBridges: map[string]*ZelloBridge{}}
	s.dirInitLocked()
	h := func(v string) string { sum := sha256.Sum256([]byte(v)); return hex.EncodeToString(sum[:]) }
	for a := 0; a < 200; a++ {
		id := fmt.Sprintf("ag%03d", a)
		s.agencies[id] = &Agency{ID: id, Name: id, Logo: h("logo" + id)}
	}
	for i := 0; i < 2000; i++ {
		var list []string
		for k := 0; k < 10; k++ {
			list = append(list, fmt.Sprintf("ag%03d", (i+k*17)%200))
		}
		d := &DirChannel{ID: fmt.Sprintf("d%04d", i), Number: DirChannelMin + i, Name: "C", OwnerAgencyID: list[0],
			Agencies: list, Enabled: true, Image: h(fmt.Sprintf("dir%d", i))}
		s.dirChannels[d.ID], s.dirByNumber[d.Number] = d, d
	}
	return s
}

// Building one agency's visible set (the first fetch after any change).
func BenchmarkImageVisibleSetBuild(b *testing.B) {
	s := imageBenchServer(b)
	id := imageID(s.agencies["ag007"].Logo)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.catalogChanged() // a change: the set is rebuilt
		s.mu.RLock()
		if s.hashForIDLocked("ag007", id) == "" {
			b.Fatal("own logo not visible")
		}
		s.mu.RUnlock()
	}
}
