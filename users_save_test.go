// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func readUsersFile(t *testing.T, s *Server) map[string]*UserAccount {
	t.Helper()
	b, err := os.ReadFile(s.config.UsersFile)
	if err != nil {
		return nil
	}
	var list []*UserAccount
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	out := map[string]*UserAccount{}
	for _, u := range list {
		out[userKey(u.AgencyID, u.Username)] = u
	}
	return out
}

// A sign-in does not write users.json under the lock; its last login is
// written within usersSaveDelay, and at shutdown.
func TestSignInLastLoginIsDebounced(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "bob", "bob-password-123")
	mustLogin(t, s, sink, udp(7400), "bob", "a1", "bob-password-123")
	if f := readUsersFile(t, s); f != nil && f[userKey("a1", "bob")] != nil && f[userKey("a1", "bob")].LastLogin != "" {
		t.Fatal("the sign-in wrote users.json at once")
	}
	if !s.usersFile.dirty.Load() {
		t.Fatal("the last login is not marked for writing")
	}
	// Shutdown writes it.
	if err := s.flushUsers(); err != nil {
		t.Fatal(err)
	}
	f := readUsersFile(t, s)
	if f[userKey("a1", "bob")] == nil || f[userKey("a1", "bob")].LastLogin == "" {
		t.Fatal("last login not written by the flush")
	}
	if s.usersFile.dirty.Load() {
		t.Fatal("still dirty after the flush")
	}
}

// The delayed write happens by itself.
func TestDelayedUsersWrite(t *testing.T) {
	if testing.Short() {
		t.Skip("waits usersSaveDelay")
	}
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "carol", "carol-password-123")
	mustLogin(t, s, sink, udp(7401), "carol", "a1", "carol-password-123")
	deadline := time.Now().Add(usersSaveDelay + 3*time.Second)
	for time.Now().Before(deadline) {
		if f := readUsersFile(t, s); f != nil && f[userKey("a1", "carol")] != nil && f[userKey("a1", "carol")].LastLogin != "" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("last login never written")
}

// A QR's device key is written through: on disk when the sign-in returns.
func TestQRDeviceKeyWrittenThrough(t *testing.T) {
	s, sink := newSecTestServer(t)
	addUser(s, "a1", "dave", "dave-password-123")
	token := s.GenerateEnrollmentToken("dave", "a1")
	if ok, _ := loginWith(t, s, sink, udp(7402), "dave", "a1", token); !ok {
		t.Fatal("QR sign-in failed")
	}
	f := readUsersFile(t, s)
	if f[userKey("a1", "dave")] == nil || len(f[userKey("a1", "dave")].Devices) != 1 {
		t.Fatal("the device key issued by the QR is not on disk")
	}
}

// An older copy never replaces a newer one on disk, however the writers
// interleave: a write-through change (disable) made while a delayed write
// is in flight survives.
func TestUsersWriteNeverGoesBack(t *testing.T) {
	s, _ := newSecTestServer(t)
	addUser(s, "a1", "erin", "erin-password-123")
	s.mu.RLock()
	oldSeq, oldCopy := s.usersSnapshotLocked() // a delayed write took its copy...
	s.mu.RUnlock()
	s.mu.Lock()
	s.users[userKey("a1", "erin")].Disabled = &AccountDisabled{At: "now", Reason: "lost phone"}
	if err := s.saveUsers(); err != nil { // ...then a disable is written through
		t.Fatal(err)
	}
	s.mu.Unlock()
	if err := s.writeUsersSnapshot(oldSeq, oldCopy); err != nil { // the delayed write lands late
		t.Fatal(err)
	}
	if f := readUsersFile(t, s); f[userKey("a1", "erin")].Disabled == nil {
		t.Fatal("a late, older write undid the disable on disk")
	}
	// Many writers at once: the file always ends with the newest state.
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); s.mu.Lock(); s.markUsersDirty(); s.mu.Unlock(); s.flushUsers() }()
		go func(i int) {
			defer wg.Done()
			s.mu.Lock()
			s.users[userKey("a1", "erin")].Name = strings.Repeat("x", i+1)
			s.saveUsers()
			s.mu.Unlock()
		}(i)
	}
	wg.Wait()
	s.mu.RLock()
	want := s.users[userKey("a1", "erin")].Name
	s.mu.RUnlock()
	if got := readUsersFile(t, s)[userKey("a1", "erin")].Name; got != want {
		t.Fatalf("file has %q, memory %q", got, want)
	}
}
