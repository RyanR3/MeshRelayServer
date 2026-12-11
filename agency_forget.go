// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

import (
	"fmt"
	"strings"
)

// forgetAgencyLocked removes every trace of a deleted agency from shared
// ("directory") channels, LMR bridges and Zello mappings, so an agency
// created later under the same id inherits nothing: it leaves every list of
// agencies that can listen or talk, and every account grant of that agency
// goes. A shared channel it owned is disabled and owned by nobody (server
// admin only). A Zello bridge it owned is owned by nobody (server admin
// only) and a mapping whose agency it was is removed. An LMR bridge keeps
// its owner entry (the gateway account lives there). Returns what changed,
// for saving after the lock, and the shared-channel withdrawals to send
// (sendDirWithdrawals) once it is released. Caller holds s.mu for writing.
func (s *Server) forgetAgencyLocked(id string) (dir, lmr, zello bool, withdrawn []dirWithdrawal) {
	ofAgency := func(k string) bool { return strings.HasPrefix(k, id+":") }
	not := func(v string) bool { return v != id }
	// What each record looks like now, images included, so a record whose
	// only change is a cleared image is saved too.
	dirSnap := func(d *DirChannel) string {
		return fmt.Sprint(d.OwnerAgencyID, d.Enabled, d.Agencies, d.TxAgencies, d.TxUsers, d.Image)
	}
	lmrSnap := func(b *LMRBridge) string { return fmt.Sprint(b.Agencies, b.TxAgencies, b.TxUsers, b.Image, b.Grants) }
	zelloSnap := func(b *ZelloBridge) string { return fmt.Sprint(b.OwnerAgencyID, b.AgencyID, b.Mappings) } // mappings carry Image
	beforeDir, beforeLMR, beforeZello := map[string]string{}, map[string]string{}, map[string]string{}
	for k, d := range s.dirChannels {
		beforeDir[k] = dirSnap(d)
	}
	for k, b := range s.lmrBridges {
		beforeLMR[k] = lmrSnap(b)
	}
	for k, b := range s.zelloBridges {
		beforeZello[k] = zelloSnap(b)
	}
	// Its channels' images, while ownership still says whose they are
	// (channel_images.go); the files go with the next gcImages.
	s.forgetAgencyImagesLocked(id)
	for k, d := range s.dirChannels {
		before := beforeDir[k]
		if d.OwnerAgencyID == id {
			d.FormerOwner, d.OwnerAgencyID, d.Enabled = id, "", false
		}
		d.Agencies = filterStrings(d.Agencies, not)
		d.TxAgencies = filterStrings(d.TxAgencies, not)
		d.TxUsers = filterStrings(d.TxUsers, func(k string) bool { return !ofAgency(k) })
		delete(d.recAgencies, id)
		if dirSnap(d) != before {
			dir = true
			withdrawn = append(withdrawn, s.withdrawDirLocked(d, false)...)
		}
	}
	for k, b := range s.lmrBridges {
		before := beforeLMR[k]
		b.Agencies = filterStrings(b.Agencies, func(a string) bool { return a != id || a == b.ownerAgency() })
		syncLMRGrantsLocked(b, nowRFC3339()) // its grant time goes too (lmr_history.go)
		b.TxAgencies = filterStrings(b.TxAgencies, not)
		b.TxUsers = filterStrings(b.TxUsers, func(k string) bool { return !ofAgency(k) })
		lmr = lmr || lmrSnap(b) != before
	}
	for k, b := range s.zelloBridges {
		// Mappings first, while an unset mapping agency still resolves to
		// the bridge default.
		maps := b.effectiveMappings()
		before := beforeZello[k]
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
		if zelloSnap(b) != before {
			zello = true
		}
	}
	if zello {
		s.syncZelloChannelsLocked()
	}
	return
}
