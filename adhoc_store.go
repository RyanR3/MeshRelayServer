// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Ad-hoc groups across a restart, and the accounts and agencies they name.
//
// A group has no time limit. It ends when its maker or an admin removes it, or
// when its last member has left (handleGroupDisband says what that is). So it is
// kept in adhoc_groups.json, next to users.json, and is there again before the
// first phone signs in: every JOIN's reply names a unit's groups, and a phone
// keeps the rows it finds there.
//
// The file is written adhocSaveEvery after a change, outside every lock. It is
// not part of the user export: a group is a channel number and sign-ins of
// this server, neither of which means anything on another one.
//
// Locks: s.mu, then gm.mu, never the other way round. A save takes gm.saveMu,
// which nothing else does, and under it gm.mu for the copy only.

import (
	"log"
	"path/filepath"
	"sort"
	"time"
)

const (
	adhocSaveEvery = 500 * time.Millisecond
	adhocSaveRetry = 15 * time.Second // after a failed write
	// adhocNoAccount as creatorAcct: the maker's account is gone, so nobody is
	// the maker any more. No account key looks like it (they have a ":").
	adhocNoAccount = "-"
)

type adhocUnitRecord struct {
	AgencyID string `json:"agency_id"`
	Username string `json:"username"`
	Account  string `json:"account,omitempty"`
}

type adhocRecord struct {
	ID             string            `json:"id"`
	AgencyID       string            `json:"agency_id"`
	Channel        int               `json:"channel"`
	Name           string            `json:"name"`
	Type           string            `json:"type"`
	CreatedBy      string            `json:"created_by"`
	CreatorAccount string            `json:"creator_account,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	Members        []adhocUnitRecord `json:"members"`
	Invited        []adhocUnitRecord `json:"invited,omitempty"`
}

type adhocFile struct {
	Groups []adhocRecord `json:"groups"`
}

func (s *Server) adhocGroupsFile() string {
	return filepath.Join(filepath.Dir(s.config.UsersFile), "adhoc_groups.json")
}

func adhocUnitRecords(units map[string]string) []adhocUnitRecord {
	out := []adhocUnitRecord{}
	for k, acct := range units {
		ag, name := splitUserKey(k)
		out = append(out, adhocUnitRecord{AgencyID: ag, Username: name, Account: acct})
	}
	sort.Slice(out, func(i, j int) bool {
		return userKey(out[i].AgencyID, out[i].Username) < userKey(out[j].AgencyID, out[j].Username)
	})
	return out
}

// save writes the groups if they changed since the last write. No other lock
// may be held.
func (gm *GroupManager) save(now time.Time) {
	gm.saveMu.Lock()
	defer gm.saveMu.Unlock()
	if gm.file == "" || now.Before(gm.saveAfter) {
		return
	}
	gm.mu.Lock()
	if !gm.dirty {
		gm.mu.Unlock()
		return
	}
	gm.dirty = false
	f := adhocFile{Groups: []adhocRecord{}}
	for key, a := range gm.adhoc {
		f.Groups = append(f.Groups, adhocRecord{ID: a.id, AgencyID: agencyFromKey(key), Channel: a.channel, Name: a.name,
			Type: a.groupType, CreatedBy: a.createdBy, CreatorAccount: a.creatorAcct, CreatedAt: a.createdAt,
			Members: adhocUnitRecords(a.memberKeys), Invited: adhocUnitRecords(a.invited)})
	}
	gm.mu.Unlock()
	sort.Slice(f.Groups, func(i, j int) bool { return f.Groups[i].ID < f.Groups[j].ID })
	err := writeJSONFileAtomic(gm.file, f)
	if err != nil {
		gm.mu.Lock()
		gm.dirty = true
		gm.mu.Unlock()
		gm.saveAfter = now.Add(adhocSaveRetry)
		if !gm.saveFailed {
			log.Printf("WARNING: %s could not be saved (%v): a restart loses the changes to ad-hoc groups since then. Trying again.", absPath(gm.file), err)
		}
	} else if gm.saveFailed {
		log.Printf("%s was saved again", absPath(gm.file))
	}
	gm.saveFailed = err != nil
}

// loadAdhocGroups puts the saved groups back. Called once, before the server
// listens, after the accounts, agencies, links and bridges are loaded.
//
// A file that cannot be read is copied aside (adhoc_groups.json.damaged-<time>)
// and the server starts without groups; when no copy could be made, nothing is
// written over it. A group of an agency that is gone is dropped, and so is a
// unit whose account is (adhocPrune). A group whose number a mutual-aid link or
// a Zello channel has by now gets another one.
func (s *Server) loadAdhocGroups() {
	gm := s.groupMgr
	path := s.adhocGroupsFile()
	var f adhocFile
	_, err := readAccountFile(path, &f)
	if err != nil {
		if aside := keepDamagedAside(path); aside != "" {
			log.Printf("WARNING: %s could not be loaded (%v): the server starts without the ad-hoc groups in it. A copy of it is kept as %s.", absPath(path), err, absPath(aside))
			gm.file = path
		} else {
			log.Printf("WARNING: %s could not be loaded (%v) and no copy of it could be made: the server starts without the ad-hoc groups in it and does not save groups until it is restarted with the file repaired or moved away.", absPath(path), err)
		}
		return
	}
	gm.file = path

	s.mu.Lock()
	taken := s.usedHighChannels()
	var moved []*adhocChannel
	put := func(a *adhocChannel, agency string, ch int) {
		a.channel, a.key = ch, channelKey(agency, ch)
		s.ensureSharedExtChannelLocked(agency, ch)
		gm.mu.Lock()
		gm.adhoc[a.key] = a
		gm.mu.Unlock()
	}
	ids := map[string]bool{}
	for _, r := range f.Groups {
		a := &adhocChannel{key: channelKey(r.AgencyID, r.Channel), channel: r.Channel, name: r.Name, groupType: r.Type,
			createdBy: r.CreatedBy, creatorAcct: r.CreatorAccount, createdAt: r.CreatedAt, id: r.ID,
			memberKeys: map[string]string{}, invited: map[string]string{}}
		if a.groupType != GroupTypeBroadcast {
			a.groupType = GroupTypePreconfigured
		}
		for _, u := range r.Members {
			a.memberKeys[userKey(u.AgencyID, u.Username)] = u.Account
		}
		for _, u := range r.Invited {
			a.invited[userKey(u.AgencyID, u.Username)] = u.Account
		}
		if r.ID == "" || ids[r.ID] || r.AgencyID == "" || !sharedBlock.contains(r.Channel) || len(a.memberKeys) == 0 {
			log.Printf("Ad-hoc group %q (ch %d) [%q] not loaded: its entry in %q is not right", r.Name, r.Channel, r.AgencyID, path)
			gm.markDirty()
			continue
		}
		ids[r.ID] = true
		if taken[r.Channel] {
			moved = append(moved, a)
			continue
		}
		taken[r.Channel] = true
		put(a, r.AgencyID, r.Channel)
	}
	for _, a := range moved {
		old, agency := a.channel, agencyFromKey(a.key)
		ch := s.pickAdhocChannel(agency)
		gm.markDirty()
		if ch < 0 {
			log.Printf("WARNING: ad-hoc group %q [%s] ended: channel %d is used by a mutual-aid link, a Zello channel or another group now, and no other number is free", a.name, agency, old)
			continue
		}
		put(a, agency, ch)
		log.Printf("Ad-hoc group %q [%s] moved from channel %d, which has another use now, to channel %d", a.name, agency, old, ch)
	}
	s.mu.Unlock()
	s.adhocPrune()
	if n := len(gm.adhocGroupList()); n > 0 {
		log.Printf("Loaded %d ad-hoc group(s)", n)
	}
}

func (gm *GroupManager) markDirty() {
	gm.mu.Lock()
	gm.dirty = true
	gm.mu.Unlock()
}

// adhocLoop saves the groups after a change and drops what names an account
// or agency that is gone.
func (s *Server) adhocLoop() {
	t := time.NewTicker(adhocSaveEvery)
	defer t.Stop()
	for {
		select {
		case <-s.shutdown:
			return
		case now := <-t.C:
			s.adhocPrune()
			s.groupMgr.save(now)
		}
	}
}

// adhocPrune takes out members and invites whose account or agency no longer
// exists (deleted, or moved to another agency), and ends a group with no member
// left or whose agency is gone. An account made later under the same name is
// then not in the group. A disabled account stays: it can be enabled again.
func (s *Server) adhocPrune() {
	gm := s.groupMgr
	if !gm.anyAdhoc() {
		return
	}
	if s.storeLoadFailed(s.config.UsersFile) || s.storeLoadFailed(s.config.AgenciesFile) {
		return // the accounts are not gone, they could not be read
	}
	var ended []*adhocChannel
	s.mu.RLock()
	gone := func(unit, acct string) bool {
		ag, _ := splitUserKey(unit)
		return s.agencies[ag] == nil || acct != "" && s.users[acct] == nil
	}
	gm.mu.Lock()
	for key, a := range gm.adhoc {
		for _, list := range []map[string]string{a.memberKeys, a.invited} {
			for unit, acct := range list {
				if gone(unit, acct) {
					log.Printf("Ad-hoc group %q (ch %d): %q is out of it, its account or agency is gone", a.name, a.channel, unit)
					gm.dropUnitLocked(a, unit)
				}
			}
		}
		if a.creatorAcct != "" && a.creatorAcct != adhocNoAccount && s.users[a.creatorAcct] == nil {
			cp := *a
			cp.creatorAcct = adhocNoAccount
			a = &cp
			gm.adhoc[key] = a
			gm.changed()
		}
		if len(a.memberKeys) == 0 || s.agencies[agencyFromKey(key)] == nil {
			delete(gm.adhoc, key)
			gm.changed()
			ended = append(ended, a)
		}
	}
	gm.mu.Unlock()
	s.mu.RUnlock()
	for _, a := range ended {
		s.dissolveAdhocChannel(a)
	}
}

// accountRenamed: login account oldKey is newKey now (the same agency). Its
// units keep their callsigns until they sign in again (adhocFollowLocked).
func (gm *GroupManager) accountRenamed(oldKey, newKey string) {
	if gm == nil {
		return
	}
	gm.mu.Lock()
	defer gm.mu.Unlock()
	for key, a := range gm.adhoc {
		cp, hit := *a, false
		if a.creatorAcct == oldKey {
			cp.creatorAcct, hit = newKey, true
		}
		cp.memberKeys, cp.invited = map[string]string{}, map[string]string{}
		for _, m := range []struct{ from, to map[string]string }{{a.memberKeys, cp.memberKeys}, {a.invited, cp.invited}} {
			for unit, acct := range m.from {
				if acct == oldKey {
					acct, hit = newKey, true
				}
				m.to[unit] = acct
			}
		}
		if hit {
			gm.adhoc[key] = &cp
			gm.changed()
		}
	}
}

// adhocFollowLocked: c JOINs. A member of a group under another callsign of
// c's account is in it under c's callsign from now on, unless another phone is
// on under the other one, when the two are surely one unit: its login was
// renamed, the handset got another callsign, both are the login name or the
// callsign the server gives it, or c is the only phone the login has. Phones
// that share a login under callsigns of their own are units of their own.
// Caller holds s.mu for writing.
func (s *Server) adhocFollowLocked(c *Client) {
	gm := s.groupMgr
	u := s.users[c.Account]
	if u == nil || c.Addr == nil || isConsoleAddr(c.Addr) || !gm.anyAdhoc() {
		return
	}
	unit := userKey(c.AgencyID, c.Username)
	type seat struct{ key, unit string }
	var seats []seat
	gm.mu.Lock()
	for key, a := range gm.adhoc {
		if _, in := a.memberKeys[unit]; in {
			continue
		}
		for k, acct := range a.memberKeys {
			if ag, _ := splitUserKey(k); acct == c.Account && ag == c.AgencyID {
				seats = append(seats, seat{key, k})
			}
		}
	}
	gm.mu.Unlock()
	if len(seats) == 0 {
		return
	}
	v := s.phoneCSLocked()
	given := func(name string) bool { return name == u.Username || v != nil && v.byAccount[c.Account] == name }
	only := len(u.Devices) == 1 && s.authSessions[c.Addr.String()].cred == deviceCred(u.Devices[0].ID)
	for _, st := range seats {
		_, name := splitUserKey(st.unit)
		former := only || given(name) && given(c.Username) || s.handsetOwnNameLocked(u, c.Account, name)
		for _, f := range u.FormerLogins {
			former = former || f.Name == name && f.AgencyID == c.AgencyID
		}
		if o := s.clients[st.unit]; !former || o != nil && o != c && !(o.Addr != nil && s.sameHandsetLocked(o, c)) {
			continue
		}
		gm.renameUnit(st.key, st.unit, unit)
	}
}

// renameUnit: member from of the group at key has the callsign of to now.
func (gm *GroupManager) renameUnit(key, from, to string) {
	gm.mu.Lock()
	defer gm.mu.Unlock()
	a := gm.adhoc[key]
	if a == nil {
		return
	}
	acct, ok := a.memberKeys[from]
	if _, in := a.memberKeys[to]; !ok || in {
		return
	}
	_, oldName := splitUserKey(from)
	ag, name := splitUserKey(to)
	if a.createdBy == oldName && agencyFromKey(key) == ag && a.creatorAcct == acct {
		cp := *a // createdBy is read without the lock elsewhere
		cp.createdBy = name
		a = &cp
		gm.adhoc[key] = a
	}
	gm.dropUnitLocked(a, from)
	a.memberKeys[to] = acct
	log.Printf("Ad-hoc group %q (ch %d): member %q is %q now", a.name, a.channel, from, to)
	gm.changed()
}
