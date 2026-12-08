// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems
//
// Settings > Self-Service Phone Setup (self_enroll.go): the server's switch
// (super admin) and the agency's own switches (agency admin, or a super
// admin choosing the agency). Uses app.js's currentRole and showStatus.

function selfEnrollAgencyId() {
    const sel = document.getElementById('self-enroll-agency');
    return (currentRole === 'super_admin' && sel && sel.value) ? sel.value : '';
}

function initSelfEnrollPanel() {
    const url = document.getElementById('self-enroll-url');
    if (url) url.textContent = window.location.origin + '/enroll';
    const sel = document.getElementById('self-enroll-agency');
    if (currentRole === 'super_admin' && sel) {
        fetch('/api/agencies').then(r => r.json()).then(agencies => {
            const current = sel.value;
            sel.innerHTML = (agencies || []).map(a =>
                `<option value="${escapeHtml(a.id)}">${escapeHtml(a.name)}</option>`).join('');
            if (current && (agencies || []).some(a => a.id === current)) sel.value = current;
            fetchSelfEnroll();
        }).catch(() => fetchSelfEnroll());
    } else {
        fetchSelfEnroll();
    }
}

function fetchSelfEnroll() {
    const toggle = document.getElementById('self-enroll-toggle');
    if (!toggle) return;
    const agency = selfEnrollAgencyId();
    fetch('/api/my-agency/self-enroll' + (agency ? '?agency=' + encodeURIComponent(agency) : ''))
        .then(r => r.json())
        .then(data => {
            if (data.error) { showStatus('self-enroll-status', data.error, 'error'); return; }
            toggle.checked = !!data.enabled;
            const srv = document.getElementById('self-enroll-server-toggle');
            if (srv) srv.checked = !!data.server_enabled;
            const first = document.getElementById('self-enroll-first-toggle');
            if (first) first.checked = !!data.first_phone_only;
            const sso = document.getElementById('self-enroll-sso');
            // sso_problem: why single sign-on cannot reach its provider (the
            // cause for a super admin, a short line for an agency admin).
            if (sso) sso.textContent = !data.sso_configured ? 'Single sign-on is not configured, so the page is not available.'
                : (data.sso_problem || '');
            const desc = document.getElementById('self-enroll-description');
            if (desc) {
                desc.textContent = (data.server_enabled ? '' : 'Off on this server for now. ') +
                    `A code works once, for ${data.code_life_minutes} minutes; at most ${data.codes_per_hour} codes per person per hour ` +
                    `and ${data.codes_per_day} per day. Every code issued this way is listed in the activity log with the address it was asked from.`;
            }
        })
        .catch(err => showStatus('self-enroll-status', 'Failed to load: ' + err.message, 'error'));
}

function putSelfEnroll(body, okText) {
    const agency = selfEnrollAgencyId();
    if (agency) body.agency_id = agency;
    fetch('/api/my-agency/self-enroll', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('self-enroll-status', data.error, 'error'); fetchSelfEnroll(); return; }
        showStatus('self-enroll-status', okText, 'success');
    })
    .catch(err => { showStatus('self-enroll-status', 'Failed to save: ' + err.message, 'error'); fetchSelfEnroll(); });
}

function saveSelfEnroll() {
    const toggle = document.getElementById('self-enroll-toggle');
    putSelfEnroll({ enabled: toggle.checked }, toggle.checked
        ? 'Members of this agency can get their own phone QR code'
        : 'Self-service phone setup is off for this agency');
}

function saveSelfEnrollFirstPhone() {
    const toggle = document.getElementById('self-enroll-first-toggle');
    putSelfEnroll({ first_phone_only: toggle.checked }, toggle.checked
        ? 'The page now sets up first phones only'
        : 'The page can set up more phones for an account');
}

function saveSelfEnrollServer() {
    const srv = document.getElementById('self-enroll-server-toggle');
    fetch('/api/config', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ self_enroll: srv.checked })
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('self-enroll-status', data.error, 'error'); fetchSelfEnroll(); return; }
        showStatus('self-enroll-status', srv.checked
            ? 'The self-service page is on' : 'The self-service page is off', 'success');
        fetchSelfEnroll();
    })
    .catch(err => { showStatus('self-enroll-status', 'Failed to save: ' + err.message, 'error'); fetchSelfEnroll(); });
}
