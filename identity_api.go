// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

package main

// Dashboard API for the identity groundwork (identity.go, docs/IDENTITY.md).
//
//	POST /api/users/{username}/disable?agency=     {"reason": "..."}   admins
//	POST /api/users/{username}/enable?agency=                          admins
//	POST /api/users/{username}/former-logins/release?agency=
//	                                    {"agency_id": "...", "name": "..."} admins
//	PUT  /api/users/{username}/external-id?agency=
//	                     {"external_source": "...", "external_id": "..."}  super admin
//	PUT  /api/agencies/{id}/external-id   (same body)                      super admin
//
// An agency admin is pinned to its own agency (the ?agency= it sends is
// ignored) and cannot act on super admins or on itself.

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gorilla/mux"
)

// identityTarget resolves the {username} + ?agency= of a request the way the
// other user routes do: an agency admin always means its own agency.
func (s *Server) identityTarget(r *http.Request, sess *WebSession) (agencyID, username string) {
	username = mux.Vars(r)["username"]
	agencyID = r.URL.Query().Get("agency")
	if !isSuperAdmin(sess) {
		agencyID = sess.AgencyID
	}
	if agencyID == "" {
		agencyID = "default"
	}
	return
}

func identityError(w http.ResponseWriter, err error) {
	var hr *httpRefusal
	switch {
	case errors.As(err, &hr):
		writeJSONError(w, hr.code, hr.msg)
	case errors.Is(err, errNotFound):
		writeJSONError(w, http.StatusNotFound, "user not found")
	case errors.Is(err, errDisableSelf), errors.Is(err, errDisableForbidden):
		writeJSONError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, errLastSuperAdmin), errors.Is(err, errConflict), errors.Is(err, errInviterDisabled):
		writeJSONError(w, http.StatusConflict, err.Error())
	default:
		writeJSONError(w, http.StatusBadRequest, err.Error())
	}
}

func (s *Server) handleSetUserDisabled(disable bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		sess := s.getSession(r)
		if sess == nil {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		var body struct {
			Reason string `json:"reason"`
		}
		if r.ContentLength != 0 {
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid request")
				return
			}
		}
		agencyID, username := s.identityTarget(r, sess)
		self, targetAdmin := s.passwordTargetLocked(sess, agencyID, username)
		req := disableRequest{agencyID: agencyID, username: username, callerKey: sess.adminKey,
			callerName: sess.Username, callerAgency: sess.AgencyID, callerSuper: isSuperAdmin(sess)}
		if !disable {
			body.Reason = ""
		}
		res, err := s.SetAccountDisabled(req, disable, body.Reason)
		if err != nil {
			identityError(w, err)
			return
		}
		if disable && !res.Already && targetAdmin && !self {
			s.peerAdminAction(sess, agencyID, username, "disabled", "") // web_name_hold.go
		}
		out := map[string]interface{}{"status": "ok", "disabled": disable, "unchanged": res.Already,
			"guests": res.Guests}
		if res.Voided > 0 {
			out["invites_cancelled"] = res.Voided
		}
		if res.StillCutOffBy != "" {
			// Enabled, but still cut off through the account that invited it.
			out["still_disabled_by_inviter"] = res.StillCutOffBy
		}
		json.NewEncoder(w).Encode(out)
	}
}

func (s *Server) handleReleaseFormerLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	sess := s.getSession(r)
	if sess == nil {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var body struct {
		AgencyID string `json:"agency_id"`
		Name     string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil || body.Name == "" {
		writeJSONError(w, http.StatusBadRequest, "name and agency_id of the former login are required")
		return
	}
	agencyID, username := s.identityTarget(r, sess)
	if !isSuperAdmin(sess) && !s.agencyAdminMayManage(sess.AgencyID, username) {
		writeJSONError(w, http.StatusForbidden, "cannot edit this user")
		return
	}
	if body.AgencyID == "" {
		body.AgencyID = agencyID
	}
	n, err := s.ReleaseFormerLogin(agencyID, username, body.AgencyID, body.Name, sess.Username)
	if err != nil {
		if errors.Is(err, errNotFound) {
			writeJSONError(w, http.StatusNotFound, "no such former login on this user")
			return
		}
		identityError(w, err)
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"status": "ok", "phones_removed": n})
}

type externalRefBody struct {
	Source string `json:"external_source"`
	ID     string `json:"external_id"`
}

func readExternalRef(w http.ResponseWriter, r *http.Request) (externalRefBody, bool) {
	var body externalRefBody
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request")
		return body, false
	}
	return body, true
}

// handleUserExternalID: super admin only (route wrapper and role table).
func (s *Server) handleUserExternalID(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	sess := s.getSession(r)
	body, ok := readExternalRef(w, r)
	if !ok {
		return
	}
	agencyID, username := s.identityTarget(r, sess)
	if err := s.SetUserExternalID(agencyID, username, body.Source, body.ID, sess.Username); err != nil {
		identityError(w, err)
		return
	}
	src, id := normalizeExternalRef(body.Source, body.ID)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "external_source": src, "external_id": id})
}

// handleAgencyExternalID: super admin only.
func (s *Server) handleAgencyExternalID(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	sess := s.getSession(r)
	body, ok := readExternalRef(w, r)
	if !ok {
		return
	}
	if err := s.SetAgencyExternalID(mux.Vars(r)["id"], body.Source, body.ID, sess.Username); err != nil {
		if errors.Is(err, errNotFound) {
			writeJSONError(w, http.StatusNotFound, "agency not found")
			return
		}
		identityError(w, err)
		return
	}
	src, id := normalizeExternalRef(body.Source, body.ID)
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "external_source": src, "external_id": id})
}
