// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"strings"
)

// forgetAgencyLocked removes every trace of a deleted agency from LMR
// bridges and Zello mappings, so an agency created later under the same id
// inherits nothing: it leaves every list of agencies that can listen or
// talk, and every account grant of that agency goes. A Zello bridge it owned
// is owned by nobody (server admin only) and a mapping whose agency it was
// is removed. An LMR bridge keeps its owner entry (the gateway account
// lives there). Returns what changed, for saving after the lock. Caller
// holds s.mu for writing.
func (s *Server) forgetAgencyLocked(id string) (lmr, zello bool) {
	ofAgency := func(k string) bool { return strings.HasPrefix(k, id+":") }
	not := func(v string) bool { return v != id }
	for _, b := range s.lmrBridges {
		before := fmt.Sprint(b.Agencies, b.TxAgencies, b.TxUsers)
		b.Agencies = filterStrings(b.Agencies, func(a string) bool { return a != id || a == b.ownerAgency() })
		b.TxAgencies = filterStrings(b.TxAgencies, not)
		b.TxUsers = filterStrings(b.TxUsers, func(k string) bool { return !ofAgency(k) })
		lmr = lmr || fmt.Sprint(b.Agencies, b.TxAgencies, b.TxUsers) != before
	}
	for _, b := range s.zelloBridges {
		// Mappings first, while an unset mapping agency still resolves to
		// the bridge default.
		maps := b.effectiveMappings()
		before := fmt.Sprint(b.OwnerAgencyID, b.AgencyID, b.Mappings)
		if b.OwnerAgencyID == id {
			b.OwnerAgencyID = ""
		}
		if b.AgencyID == id {
			b.AgencyID = ""
		}
		var kept []ZelloMapping
		for _, m := range maps {
			if m.AgencyID == id {
				continue // its primary agency is gone: so is the mapping
			}
			m.ExtraAgencies = filterStrings(m.ExtraAgencies, not)
			m.TxAgencies = filterStrings(m.TxAgencies, not)
			m.TxUsers = filterStrings(m.TxUsers, func(k string) bool { return !ofAgency(k) })
			kept = append(kept, m)
		}
		b.Mappings = kept
		if fmt.Sprint(b.OwnerAgencyID, b.AgencyID, b.Mappings) != before {
			zello = true
		}
	}
	if zello {
		s.syncZelloChannelsLocked()
	}
	return
}
