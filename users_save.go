// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Writing users.json.
//
// Every first sign-in in five minutes used to rewrite the whole file (to
// store "last login") while holding the server's main lock: about 2 MB of
// JSON for 10,000 accounts, so after a restart sign-ins went one at a time at
// 30-45 a second and heartbeats, audio and the UDP reader all waited behind
// each write. With 20,000 accounts it was 43% of the server's CPU.
//
// Now there are two kinds of write:
//   - Bookkeeping (last login, a device key's last use): markUsersDirty. The
//     file is written at most every usersSaveDelay, from a copy of the
//     accounts taken under a read lock, encoded and written outside the
//     lock; and at shutdown.
//   - Everything that matters for security (a device key issued by a QR, a
//     password change, an account disabled or removed, ...): saveUsers, as
//     before, durable when it returns.
//
// A write never replaces a newer one: every copy gets a sequence number
// under s.mu, and the file keeps the highest written.

import (
	"log"
	"sync"
	"sync/atomic"
	"time"
)

const usersSaveDelay = 3 * time.Second

type usersSaver struct {
	fileMu    sync.Mutex
	written   uint64 // sequence of the copy on disk; under fileMu
	seq       atomic.Uint64
	dirty     atomic.Bool
	scheduled atomic.Bool
}

// cloneUserForSave copies what the encoder reads, so it can run without
// s.mu. Records that are replaced, never changed in place (Verifier,
// AccountDisabled), are shared.
func cloneUserForSave(u *UserAccount) *UserAccount {
	c := *u
	if u.Devices != nil {
		c.Devices = make([]*DeviceKey, len(u.Devices))
		for i, d := range u.Devices {
			dc := *d
			dc.Verifiers = append([]*Verifier(nil), d.Verifiers...)
			c.Devices[i] = &dc
		}
	}
	if u.FormerLogins != nil {
		c.FormerLogins = make([]*FormerLogin, len(u.FormerLogins))
		for i, f := range u.FormerLogins {
			fc := *f
			fc.Devices = append([]string(nil), f.Devices...)
			c.FormerLogins[i] = &fc
		}
	}
	return &c
}

// usersSnapshotLocked copies every account. Caller holds s.mu (read or write).
func (s *Server) usersSnapshotLocked() (uint64, []*UserAccount) {
	seq := s.usersFile.seq.Add(1)
	s.usersFile.dirty.Store(false)
	users := make([]*UserAccount, 0, len(s.users))
	for _, u := range s.users {
		users = append(users, cloneUserForSave(u))
	}
	return seq, users
}

// writeUsersSnapshot writes a copy unless a newer one was written already.
func (s *Server) writeUsersSnapshot(seq uint64, users []*UserAccount) error {
	f := &s.usersFile
	f.fileMu.Lock()
	defer f.fileMu.Unlock()
	if seq <= f.written {
		return nil
	}
	if err := noteAccountSave("users", s.config.UsersFile, writeJSONFileAtomic(s.config.UsersFile, users)); err != nil {
		return err
	}
	f.written = seq
	return nil
}

// markUsersDirty: account bookkeeping changed (last login, last use of a
// device key); written within usersSaveDelay. Caller holds s.mu.
func (s *Server) markUsersDirty() {
	f := &s.usersFile
	f.dirty.Store(true)
	if f.scheduled.Swap(true) {
		return
	}
	time.AfterFunc(usersSaveDelay, func() {
		f.scheduled.Store(false)
		if err := s.flushUsers(); err != nil {
			log.Printf("Failed to save users: %v", err)
		}
	})
}

// flushUsers writes users.json if bookkeeping changed since the last write
// (the delayed save, and shutdown). Call WITHOUT s.mu held.
func (s *Server) flushUsers() error {
	if !s.usersFile.dirty.Load() || s.config == nil || s.config.UsersFile == "" {
		return nil
	}
	s.mu.RLock()
	seq, users := s.usersSnapshotLocked()
	s.mu.RUnlock()
	return s.writeUsersSnapshot(seq, users)
}
