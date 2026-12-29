// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// TAK Portal agency admins as MeshRelay agency admins (docs/DIRECTORY_SYNC.md,
// "TAK Portal agency admins"). Off by default: the super admin's switch
// takportal_agency_admins of the directory sync.
//
// TAK Portal keeps one Authentik group per agency for the agency's admins,
// named authentik-...-AgencyAdmin and stamped with the agency's permanent id
// (the group attribute agency_id). The names can change and say nothing that
// can be relied on, so a name alone never gives a role:
//
//   - every pass of the sync reads each user's groups (the same view-only
//     token, include_groups=true) and keeps, per agency_id, the names of the
//     groups stamped with it and the identifiers (uid, uuid) of their active
//     members;
//   - a single sign-on gives the role agency_admin of a MeshRelay agency only
//     when the ID token's groups name such a group AND the token's subject is
//     one of the members the sync read AND that agency_id is approved here (a
//     MeshRelay agency carries takportal/<agency_id>) AND the sync read the
//     directory recently (portalAdminsMaxAge).
//
// The explicit groups (meshrelay-..., the super admin groups) are looked at
// first (oidc.go) and win at the same rank. An admin of several agencies
// starts in the agency of their own synced account when it is one of them,
// else in the first by MeshRelay agency ID, and changes over with the agency
// switcher (agency_switch.go).
//
// Leaving the group: the next successful pass removes the login and ends its
// sessions; so do turning the switch or the sync off.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
)

// roleSourcePortal: WebAdmin.RoleSource of a login whose role comes from TAK
// Portal's agency admin group ("" for the explicit groups).
const roleSourcePortal = "takportal"

const (
	portalAdminPrefix = "authentik-"
	portalAdminSuffix = "-agencyadmin"
	// portalAdminsMinAge: what the sync read counts for at least this long
	// (portalAdminsMaxAge); portalKickEvery: a refused sign-in asks for a
	// pass at most this often.
	portalAdminsMinAge = 15 * time.Minute
	portalKickEvery    = 20 * time.Second
)

// portalAdmins is what the last complete read said about TAK Portal's agency
// admins (kept in directory_sync.json).
type portalAdmins struct {
	At string `json:"at,omitempty"`
	// Problem: why the last read could not tell (At is then an older one).
	Problem string `json:"problem,omitempty"`
	// Agencies by TAK Portal agency_id, lower case.
	Agencies map[string]*portalAgencyAdmins `json:"agencies,omitempty"`
}

type portalAgencyAdmins struct {
	Groups []string `json:"groups"`
	// Admins: number of active members; Subjects: their uids and uuids.
	Admins   int      `json:"admins"`
	Subjects []string `json:"subjects"`
}

// isPortalAdminGroupName: the shape of TAK Portal's names for these groups.
// Never enough for a role: the group must carry the agency_id too.
func isPortalAdminGroupName(name string) bool {
	n := strings.ToLower(name)
	return len(n) > len(portalAdminPrefix)+len(portalAdminSuffix) && len(n) <= 255 &&
		strings.HasPrefix(n, portalAdminPrefix) && strings.HasSuffix(n, portalAdminSuffix)
}

// akGroups: a user's groups_obj. Only TAK Portal's agency admin groups are
// kept, the rest is dropped while the page is parsed. A value that is not a
// list of groups reads as absent.
type akGroups struct {
	present bool
	admin   []akAdminGroup
}

type akAdminGroup struct{ name, agencyID string }

func (g *akGroups) UnmarshalJSON(b []byte) error {
	*g = akGroups{}
	b = bytes.TrimSpace(b)
	if len(b) == 0 || b[0] != '[' {
		return nil
	}
	var in []struct {
		Name       akAttr          `json:"name"`
		Attributes json.RawMessage `json:"attributes"`
	}
	if json.Unmarshal(b, &in) != nil {
		return nil
	}
	g.present = true
	for _, x := range in {
		if x.Name.Long || !isPortalAdminGroupName(x.Name.V) {
			continue
		}
		var a struct {
			AgencyID akAttr `json:"agency_id"`
		}
		if json.Unmarshal(x.Attributes, &a) != nil || a.AgencyID.Long || !dirAgencyIDRe.MatchString(a.AgencyID.V) {
			continue // not stamped with an agency_id: the name alone says nothing
		}
		g.admin = append(g.admin, akAdminGroup{name: x.Name.V, agencyID: strings.ToLower(a.AgencyID.V)})
	}
	return nil
}

// portalAdminsFrom collects the agency admins of a complete read. ok is
// false when the directory sent no groups for any user.
func portalAdminsFrom(users []akUser) (out map[string]*portalAgencyAdmins, ok bool) {
	type group struct {
		name, id string
		mixed    bool
		members  []int
	}
	groups := map[string]*group{}
	for i := range users {
		u := &users[i]
		ok = ok || u.Groups.present
		if u.IsActive == nil || !*u.IsActive {
			continue
		}
		for _, g := range u.Groups.admin {
			k := strings.ToLower(g.name)
			x := groups[k]
			if x == nil {
				x = &group{name: g.name, id: g.agencyID}
				groups[k] = x
			}
			// One name with two agency ids (changed during the read):
			// not used until a read agrees.
			x.mixed = x.mixed || x.id != g.agencyID
			x.members = append(x.members, i)
		}
	}
	out = map[string]*portalAgencyAdmins{}
	members := map[string]map[int]bool{}
	names := make([]string, 0, len(groups))
	for k := range groups {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		g := groups[k]
		if g.mixed {
			continue
		}
		a := out[g.id]
		if a == nil {
			a = &portalAgencyAdmins{}
			out[g.id], members[g.id] = a, map[int]bool{}
		}
		a.Groups = append(a.Groups, g.name)
		for _, i := range g.members {
			if members[g.id][i] {
				continue
			}
			members[g.id][i] = true
			a.Admins++
			for _, id := range []akText{users[i].UID.akText, users[i].UUID.akText} {
				if id.V != "" && !id.Long && len(id.V) <= dirSyncMaxIDLen {
					a.Subjects = append(a.Subjects, id.V)
				}
			}
		}
		sort.Strings(a.Subjects)
	}
	return out, ok
}

// portalAdminsOn: the switch and the sync are on.
func (c *DirectorySyncConfig) portalAdminsOn() bool {
	return c != nil && c.Enabled && c.PortalAdmins
}

// portalAdminsMaxAge: how long a read counts when no newer one succeeds. An
// abbreviation given to another agency takes the group name with it, so an
// old reading is not used.
func (c *DirectorySyncConfig) portalAdminsMaxAge() time.Duration {
	return max(portalAdminsMinAge, 3*c.interval())
}

// portalLearnLocked stores what a complete read said. Caller holds d.mu.
func (d *directorySync) portalLearnLocked(cfg *DirectorySyncConfig, read map[string]*portalAgencyAdmins, ok bool) {
	switch {
	case !cfg.portalAdminsOn():
		d.state.PortalAdmins = nil
	case !ok:
		if d.state.PortalAdmins == nil {
			d.state.PortalAdmins = &portalAdmins{}
		}
		d.state.PortalAdmins.Problem = "Authentik sent no groups with its users, so the agency admins of TAK Portal are not known"
		d.logPortalProblemLocked()
	default:
		d.state.PortalAdmins = &portalAdmins{At: d.clock().Format(time.RFC3339), Agencies: read}
	}
}

func (d *directorySync) logPortalProblemLocked() {
	if now := time.Now(); now.Sub(d.portalLogAt) > time.Hour {
		d.portalLogAt = now
		log.Printf("Directory sync: %s", d.state.PortalAdmins.Problem)
	}
}

// portalAgencyLocked: the MeshRelay agency a TAK Portal agency_id (any
// letter case) is approved as, or "". Caller holds s.mu and d.mu.
func (s *Server) portalAgencyLocked(portalID string) string {
	found := ""
	for id, r := range s.dsync.state.Agencies {
		if r == nil || r.State != "linked" || !strings.EqualFold(id, portalID) {
			continue
		}
		a := s.agencyByExternalIDLocked(dirSyncAgencySource, id)
		if a == nil {
			continue
		}
		if found != "" && found != a.ID {
			return "" // two agencies for one id: nothing is guessed
		}
		found = a.ID
	}
	return found
}

// portalReadingLocked: why the last reading of TAK Portal's agency admins
// does not count ("" = it does). Caller holds s.mu and d.mu, state loaded.
func (s *Server) portalReadingLocked() string {
	d, cfg := &s.dsync, s.config.DirectorySync
	pa := d.state.PortalAdmins
	if pa == nil || pa.At == "" || d.state.LastURL != dirNormURL(cfg.address()) {
		return "the directory's agency admins have not been read yet"
	}
	at, err := time.Parse(time.RFC3339, pa.At)
	if err != nil || d.clock().Sub(at) > cfg.portalAdminsMaxAge() {
		return "the directory's agency admins were last read at " + pa.At + ", too long ago"
	}
	return ""
}

// portalAdminAgencies: the MeshRelay agencies the person with subject sub,
// whose ID token names groups, is an agency admin of through TAK Portal,
// the one to use first. why (for the log and, as retry, for the person)
// says why there is none although a group of the token looks like one.
func (s *Server) portalAdminAgencies(sub string, groups []string) (agencies []string, why string) {
	named := map[string]bool{}
	for _, g := range groups {
		if g = strings.TrimSpace(g); isPortalAdminGroupName(g) {
			named[strings.ToLower(g)] = true
		}
	}
	if len(named) == 0 || sub == "" || !s.dirSyncConfigCopy().portalAdminsOn() {
		return nil, ""
	}
	home, _, _ := s.LookupUserByDirectorySubject(sub)

	s.mu.RLock()
	defer s.mu.RUnlock()
	d := &s.dsync
	d.mu.Lock()
	defer d.mu.Unlock()
	if s.dirSyncLoadLocked() != nil {
		return nil, "the directory sync cannot read its own state"
	}
	if why := s.portalReadingLocked(); why != "" {
		return nil, why
	}
	pa := d.state.PortalAdmins
	why = "the sync has read no group of that name with an agency_id"
	for id, a := range pa.Agencies {
		if a == nil {
			continue
		}
		hit := false
		for _, g := range a.Groups {
			hit = hit || named[strings.ToLower(g)]
		}
		if !hit {
			continue
		}
		if !hasSorted(a.Subjects, sub) {
			why = "the sync has not read this person (by the token's sub: the uid or uuid) as a member of the group"
			continue
		}
		mr := s.portalAgencyLocked(id)
		if mr == "" {
			why = "TAK Portal agency " + id + " is not approved here"
			continue
		}
		agencies = append(agencies, mr)
	}
	if len(agencies) == 0 {
		return nil, why
	}
	sort.Slice(agencies, func(i, j int) bool {
		if h := agencies[i] == home; h != (agencies[j] == home) {
			return h
		}
		return agencies[i] < agencies[j]
	})
	return agencies, ""
}

func hasSorted(list []string, v string) bool {
	i := sort.SearchStrings(list, v)
	return i < len(list) && list[i] == v
}

// kickPortalAdmins asks for a pass now, so that a person just made an agency
// admin in TAK Portal gets in at their next try.
func (s *Server) kickPortalAdmins() {
	d := &s.dsync
	d.mu.Lock()
	now := time.Now()
	due := now.Sub(d.portalKickAt) > portalKickEvery
	if due {
		d.portalKickAt = now
	}
	d.mu.Unlock()
	if due {
		s.kickDirectorySync()
	}
}

// endLostPortalRoles ends the logins whose role came from TAK Portal and
// which the last read no longer gives it (all of them when the switch or
// the sync is off): sessions end and the login is removed, or, when it is
// disabled, kept without a role (as in dropSSORoles). Takes s.mu and d.mu.
func (s *Server) endLostPortalRoles(why string) {
	type ended struct{ username, agency string }
	var list []ended
	s.mu.Lock()
	keep := map[string]bool{} // agency + "\x00" + subject
	if s.config != nil && s.config.DirectorySync.portalAdminsOn() {
		usable := false
		s.dirSyncLocked(func(d *directorySync) {
			if s.dirSyncLoadLocked() != nil || d.state.PortalAdmins == nil || d.state.PortalAdmins.Problem != "" {
				return
			}
			usable = true
			for id, a := range d.state.PortalAdmins.Agencies {
				if mr := s.portalAgencyLocked(id); a != nil && mr != "" {
					for _, sub := range a.Subjects {
						keep[mr+"\x00"+sub] = true
					}
				}
			}
		})
		if !usable {
			s.mu.Unlock()
			return // nothing known: nothing ended
		}
	}
	// An agency lost while the person works in another leaves their list
	// (agency_switch.go); the logins below lose their sessions.
	changed := s.filterSSOAgenciesLocked(func(a *WebAdmin, g ssoAgency) bool {
		return g.Source != roleSourcePortal || keep[g.ID+"\x00"+a.Subject]
	})
	for k, a := range s.webAdmins {
		if !a.SSO || a.RoleSource != roleSourcePortal || a.Role == "" || keep[a.AgencyID+"\x00"+a.Subject] {
			continue
		}
		s.revokeWebSessionsLocked(k, "")
		list = append(list, ended{a.Username, a.AgencyID})
		changed = true
		if a.Disabled != nil {
			a.Role, a.RoleSource, a.Agencies = "", "", nil
			continue
		}
		delete(s.webAdmins, k)
	}
	if changed {
		if err := s.saveWebAdmins(); err != nil {
			log.Printf("SSO: saving after a TAK Portal agency admin role ended: %v", err)
		}
	}
	s.mu.Unlock()
	for _, e := range list {
		log.Printf("SSO: %q is no longer agency admin of %q through TAK Portal (%s): sessions ended", e.username, e.agency, why)
		s.activityLog.Add("sso_role_ended", e.username, fmt.Sprintf("Agency admin role from TAK Portal ended (%s); open dashboard sessions ended", why), e.agency)
	}
}

// withoutPortal: the agencies that do not come from TAK Portal.
func withoutPortal(list []ssoAgency) []ssoAgency {
	var out []ssoAgency
	for _, g := range list {
		if g.Source != roleSourcePortal {
			out = append(out, g)
		}
	}
	return out
}
