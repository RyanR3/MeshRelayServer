// Directory sync page (super admin): directory_sync.go / directory_sync_api.go.
// Every value from the server is placed with textContent (never as HTML).
(function () {
    'use strict';

    let state = null;
    let skippedPage = 1;
    let skippedKind = '';
    let pollTimer = null;
    let urlEdited = false; // the address field was changed by the admin

    function el(tag, attrs, children) {
        const e = document.createElement(tag);
        Object.entries(attrs || {}).forEach(([k, v]) => {
            if (v === undefined || v === null || v === false) return;
            if (k === 'text') e.textContent = v;
            else if (k === 'onclick') e.addEventListener('click', v);
            else if (k === 'onchange') e.addEventListener('change', v);
            else if (k === 'style') e.style.cssText = v;
            else if (k === 'class') e.className = v;
            else if (v === true) e.setAttribute(k, '');
            else e.setAttribute(k, String(v));
        });
        (children || []).forEach(c => { if (c) e.appendChild(typeof c === 'string' ? document.createTextNode(c) : c); });
        return e;
    }

    function api(method, path, body) {
        const opts = { method, credentials: 'same-origin', headers: {} };
        if (body !== undefined) {
            opts.headers['Content-Type'] = 'application/json';
            opts.body = JSON.stringify(body);
        }
        return fetch(path, opts).then(r => r.text().then(t => {
            let d = {};
            try { d = t ? JSON.parse(t) : {}; } catch (e) { d = { error: 'unexpected answer (' + r.status + ')' }; }
            if (!r.ok) throw new Error(d.error || ('HTTP ' + r.status));
            return d;
        }));
    }

    function say(msg, type) {
        if (typeof showStatus === 'function') showStatus('dsync-status-msg', msg, type || 'success');
    }

    function when(iso) {
        if (!iso) return 'never';
        const d = new Date(iso);
        return isNaN(d) ? iso : d.toLocaleString();
    }

    function panel(id, title) {
        const p = document.getElementById(id);
        p.textContent = '';
        p.appendChild(el('h3', { text: title }));
        return p;
    }

    function row(label, desc, control) {
        return el('div', { class: 'settings-row' }, [
            el('div', { class: 'settings-info' }, [
                el('div', { class: 'settings-label', text: label }),
                desc ? el('div', { class: 'settings-description', text: desc }) : null,
            ]),
            control || null,
        ]);
    }

    // --- load and render ---------------------------------------------------------

    function load() {
        api('GET', '/api/directory-sync').then(d => {
            state = d;
            render();
            clearTimeout(pollTimer);
            if (d.running) pollTimer = setTimeout(load, 2000);
        }).catch(e => say('Could not load the directory sync: ' + e.message, 'error'));
        loadSkipped();
    }

    function render() {
        renderReady();
        renderAddress();
        renderPaused();
        renderMoves();
        renderHandLinks();
        renderStatus();
        renderSettings();
        renderAgencies();
    }

    // --- set up, not switched on ---------------------------------------------------

    const ENABLE_WARNING = 'Nothing is read until you switch it on. When you do, every TAK Portal user in an agency you approve gets a phone account here.';

    function confirmFirstEnable() {
        return confirm('Switch the directory sync on?\n\n' + ENABLE_WARNING);
    }

    // Shown while the sync is off and the connection is set up (or set up
    // by the installer with a problem to fix first).
    function renderReady() {
        const p = document.getElementById('dsync-ready-panel');
        const st = state.settings || {};
        const show = !st.enabled && (st.connection_ready || st.connection_source === 'installer');
        p.hidden = !show;
        if (!show) return;
        panel('dsync-ready-panel', 'Directory sync is set up');
        p.appendChild(el('p', { class: 'modal-hint', text: 'The connection to the directory is set up. ' + ENABLE_WARNING }));
        const from = { installer: 'set up by the installer', server: 'set on the server', dashboard: 'entered on this page' }[st.connection_source];
        p.appendChild(row('Directory', (st.authentik_url || '') + (from ? ' (' + from + ')' : '') + '. API token: ' +
            (st.token_set ? 'present' : 'not usable')));
        if (st.token_problem) p.appendChild(el('div', { class: 'status-message error', style: 'display:block', text: st.token_problem }));
        if (st.enabled_env === 'off') {
            p.appendChild(el('div', { class: 'status-message warning', style: 'display:block',
                text: 'MESHRELAY_DIRECTORY_SYNC=0 keeps the sync off on this server. Remove it from the server settings to switch it on here.' }));
        }
        const tick = el('input', { id: 'dsync-ready-enabled', type: 'checkbox', checked: false, disabled: st.enabled_env === 'off', style: 'width:auto; margin:0;' });
        tick.addEventListener('change', () => {
            if (!tick.checked) return;
            if (!confirmFirstEnable()) { tick.checked = false; return; }
            api('PUT', '/api/directory-sync/settings', { enabled: true })
                .then(() => { say('The directory sync is on'); load(); })
                .catch(e => { tick.checked = false; say(e.message, 'error'); });
        });
        p.appendChild(el('div', { style: 'display:flex; gap:16px; align-items:center;' }, [
            el('label', { style: 'display:inline-flex; gap:6px; align-items:center;' }, [tick, 'Enabled']),
            el('button', { class: 'btn-secondary', text: 'Test connection', onclick: testConnection }),
        ]));
    }

    function renderStatus() {
        const p = panel('dsync-status-panel', 'Status');
        const st = state.settings || {};
        const last = state.last;
        let line = st.enabled ? 'On' : 'Off: nothing is read or changed';
        if (state.running) line = 'A pass is running (since ' + when(state.running_since) + ')';
        p.appendChild(row('Sync', line + (st.enabled && state.next_run && !state.running ? '. Next pass ' + when(state.next_run) : ''),
            el('div', { style: 'display:flex; gap:8px;' }, [
                el('button', { class: 'btn-secondary', text: 'Test connection', onclick: testConnection }),
                el('button', { class: 'btn-primary', text: 'Sync now', disabled: !st.enabled || state.running, onclick: syncNow }),
            ])));
        p.appendChild(row('Synced accounts', String(state.synced_accounts || 0) + ' account(s) are managed by the directory'));
        if (state.state_problem) p.appendChild(el('div', { class: 'status-message error', style: 'display:block', text: state.state_problem }));
        if (!last) {
            p.appendChild(row('Last pass', 'none yet'));
            return;
        }
        const result = { ok: 'completed', paused: 'completed, with the changes held (see above)', failed: 'FAILED: nothing more was changed',
            held: 'held: the address changed, nothing was read (see above)' }[last.result] || last.result;
        p.appendChild(row('Last pass', when(last.finished || last.started) + ' (' + (last.trigger || '') + '), ' +
            Math.round((last.duration_ms || 0) / 100) / 10 + ' s: ' + result));
        if (last.error) p.appendChild(el('div', { class: 'status-message error', style: 'display:block', text: last.error }));
        if (last.note) p.appendChild(el('div', { class: 'status-message warning', style: 'display:block', text: last.note }));
        const names = {
            read: 'read from the directory', created: 'created', renamed: 'renamed', moved: 'moved', names: 'display names updated',
            enabled: 'enabled', disabled: 'disabled', deleted: 'deleted', relinked: 'relinked', agency_names: 'agencies renamed',
            missing: 'missing from the directory', missing_new: 'newly missing', held: 'held by the guard',
            waiting: 'waiting for an agency decision', skipped: 'skipped', over_limit: 'over a user limit', out_of_scope: 'out of scope',
            moves_pending: 'moves waiting for you', create_deferred: 'new accounts left for the next pass',
            pending_agency: 'synced accounts whose new agency waits for you', hand_linked: 'already linked by hand',
            local_name: 'not created: a local account has the login name',
            out_of_scope_synced: 'synced accounts now out of scope', agencies_not_recorded: 'agencies not recorded (too many wait)',
        };
        const parts = Object.keys(last.counts || {}).filter(k => last.counts[k]).sort()
            .map(k => last.counts[k] + ' ' + (names[k] || k));
        p.appendChild(row('Counts', parts.join(', ') || 'nothing to do'));
        const oos = last.out_of_scope || {};
        const oosNames = { not_internal: 'service or external accounts', integration: 'integration accounts', mutual_aid: 'mutual-aid users',
            no_agency_id: 'without agency_id', bad_agency_id: 'with a bad agency_id', outside_path: 'outside the user path',
            bad_record: 'incomplete records', too_long: 'records with a field too long' };
        const oosParts = Object.keys(oos).sort().map(k => oos[k] + ' ' + (oosNames[k] || k));
        if (oosParts.length) p.appendChild(row('Not synced (by design)', oosParts.join(', ')));
        if (state.failing_since) p.appendChild(row('Failing since', when(state.failing_since)));
    }

    const PORTAL_ADMINS_TEXT = 'On: a person who is an agency admin in TAK Portal signs in to this dashboard through single sign-on as agency admin ' +
        'of the same agency, once you have approved or linked that agency below. TAK Portal then decides who administers each synced agency here.';
    const PORTAL_ADMINS_CONFIRM = 'Let TAK Portal decide who administers each synced agency?\n\n' +
        'Everyone who is an agency admin in TAK Portal, now or later, gets the agency admin role here for every agency you have approved or linked. ' +
        'Removing them there ends it here.';

    function renderSettings() {
        const p = panel('dsync-settings-panel', 'Settings');
        const st = state.settings || {};
        const locked = new Set(st.locked || []);
        const lockTip = 'Set on the server (MESHRELAY_DIRECTORY_* or config.json)';
        const fromServer = st.token_source === 'environment' || st.token_source === 'token_file';
        const input = (id, type, value, extra) => el('input', Object.assign({ id, type, value: value === undefined ? '' : value,
            style: 'margin-bottom:0; width: 320px;' }, extra || {}));

        const envOff = st.enabled_env === 'off';
        p.appendChild(row('Enabled', envOff ? 'Kept off by MESHRELAY_DIRECTORY_SYNC=0 on this server.'
            : st.enabled_env === 'on' ? 'Kept on by MESHRELAY_DIRECTORY_SYNC=1 on this server.' : 'Off leaves every account as it is.',
            el('input', { id: 'dsync-enabled', type: 'checkbox', checked: !!st.enabled, disabled: locked.has('enabled'),
                title: locked.has('enabled') ? lockTip : null, style: 'width:auto;' })));
        // No address yet: the single sign-on's host is offered. It is sent
        // only when the field is edited or "Use this address" is pressed,
        // never with other settings.
        const suggested = !st.authentik_url && st.suggested_url && !locked.has('authentik_url') ? st.suggested_url : '';
        urlEdited = false;
        const urlInput = input('dsync-url', 'text', st.authentik_url || '', { placeholder: suggested || 'https://auth.example.org',
            disabled: locked.has('authentik_url'), title: locked.has('authentik_url') ? lockTip : null });
        urlInput.addEventListener('input', () => { urlEdited = true; });
        const useSuggested = suggested ? el('button', { class: 'btn-secondary', text: 'Use this address', style: 'margin-left:8px;',
            onclick: () => { urlInput.value = suggested; urlEdited = true; urlInput.focus(); } }) : null;
        p.appendChild(row('Authentik address', 'https://, or http:// on this machine only. A new address needs the token entered again.' +
            (suggested ? ' Suggested from the single sign-on settings: ' + suggested + ' (Use this address, then save it with the token).' : '') +
            (st.connection_source === 'installer' ? ' Set up by the installer.' : ''),
            el('div', { style: 'display:flex; align-items:center;' }, [urlInput, useSuggested])));
        const tokenDesc = st.token_set
            ? 'Set (' + ({ environment: 'from MESHRELAY_DIRECTORY_TOKEN', token_file: 'from token_file ' + (st.token_file || ''), dashboard: 'entered here, kept in the data folder' }[st.token_source] || st.token_source) + '). It is never shown.'
            : 'Not set. A view-only token: an Authentik service account allowed only to view users (and groups).';
        p.appendChild(row('API token', tokenDesc + (st.token_problem ? ' Problem: ' + st.token_problem : ''),
            input('dsync-token', 'password', '', { placeholder: fromServer ? 'set on the server' : 'paste a new token to replace it', autocomplete: 'off',
                disabled: fromServer, title: fromServer ? lockTip : null })));
        p.appendChild(row('Interval (seconds)', 'Between passes; at least 30.',
            input('dsync-interval', 'number', st.interval_s, { min: 30, style: 'margin-bottom:0; width:120px;' })));
        p.appendChild(row('Mass-change guard', 'Disables, moves and renames are counted over 24 hours, deletes over the delete period. When a pass would take them past the larger of these (a share of the synced accounts, or a count), it makes none of them and waits for you.',
            el('div', { style: 'display:flex; gap:8px; align-items:center;' }, [
                input('dsync-pct', 'number', st.mass_change_percent, { min: 1, max: 100, style: 'margin-bottom:0; width:80px;' }), '%',
                input('dsync-min', 'number', st.mass_change_min, { min: 1, style: 'margin-bottom:0; width:80px;' }), 'accounts',
            ])));
        p.appendChild(row('Delete after (days)', 'A user gone from the directory is disabled at once and deleted after this many days. 0 = never delete.',
            input('dsync-delete', 'number', st.delete_after_days, { min: 0, style: 'margin-bottom:0; width:120px;' })));
        p.appendChild(row('User path (optional)', 'Read only users in this Authentik path, e.g. users/takportal.',
            input('dsync-path', 'text', st.user_path, { placeholder: 'all users' })));
        // The callsign offered to the phones of accounts the directory
        // manages (phone_callsign.go). The login name never changes.
        const csSelect = el('select', { id: 'dsync-phone-cs', style: 'margin-bottom:0; width: 320px;' }, [
            el('option', { value: 'login', text: 'Login name' }),
            el('option', { value: 'agency_name', text: 'AGENCY-NAME (for example ACFD-JSMITH)' }),
        ]);
        csSelect.value = st.phone_callsigns === 'agency_name' ? 'agency_name' : 'login';
        p.appendChild(row('Phone callsigns', 'Login name: phones keep using the login name as their callsign. AGENCY-NAME: at sign-in the server offers each account ' +
            'the directory manages a callsign made of its agency\'s abbreviation and its login name in capitals; apps that know it use it, older apps keep ' +
            'their callsign. The login name does not change. The Users page shows the callsign, or why an account has none.', csSelect));
        // TAK Portal agency admins (tak_portal_admins.go): off unless a super
        // admin ticks it, after a confirmation.
        const pa = el('input', { id: 'dsync-portal-admins', type: 'checkbox', checked: !!st.takportal_agency_admins, style: 'width:auto;' });
        pa.addEventListener('change', () => { if (pa.checked && !st.takportal_agency_admins && !confirm(PORTAL_ADMINS_CONFIRM)) pa.checked = false; });
        p.appendChild(row('TAK Portal agency admins are MeshRelay agency admins', PORTAL_ADMINS_TEXT, pa));
        if (st.takportal_agency_admins) {
            const note = !st.enabled ? 'The sync is off, so nobody gets the role this way.'
                : !st.sso_configured ? 'Single sign-on is not set up on this server, so nobody can sign in this way yet.'
                : state.portal_admins_problem ? state.portal_admins_problem + '.'
                : !state.portal_admins_read ? 'The agency admins have not been read yet: they are with the next pass.' : '';
            if (note) p.appendChild(el('div', { id: 'dsync-portal-admins-note', class: 'status-message warning', style: 'display:block', text: note }));
        }
        if (st.ca_file) p.appendChild(row('Private CA', 'ca_file ' + st.ca_file + ' (set in config.json)'));
        p.appendChild(el('div', { class: 'modal-actions' }, [
            el('button', { class: 'btn-primary', text: 'Save settings', onclick: saveSettings }),
            st.token_set && st.token_source === 'dashboard'
                ? el('button', { class: 'btn-secondary', text: 'Remove the token', onclick: clearToken }) : null,
        ]));
    }

    function numberOf(id) {
        const v = document.getElementById(id).value;
        return v === '' ? undefined : parseInt(v, 10);
    }

    function saveSettings() {
        const st = state.settings || {};
        const body = {
            interval_s: numberOf('dsync-interval'),
            mass_change_percent: numberOf('dsync-pct'),
            mass_change_min: numberOf('dsync-min'),
            delete_after_days: numberOf('dsync-delete'),
            user_path: document.getElementById('dsync-path').value.trim(),
            phone_callsigns: document.getElementById('dsync-phone-cs').value,
            takportal_agency_admins: document.getElementById('dsync-portal-admins').checked,
        };
        const en = document.getElementById('dsync-enabled');
        if (!en.disabled) body.enabled = en.checked;
        if (body.enabled && !st.enabled && !confirmFirstEnable()) return;
        const url = document.getElementById('dsync-url');
        if (!url.disabled && urlEdited && url.value.trim() !== (st.authentik_url || '')) body.authentik_url = url.value.trim();
        const tok = document.getElementById('dsync-token');
        if (!tok.disabled && tok.value.trim()) body.token = tok.value.trim();
        api('PUT', '/api/directory-sync/settings', body)
            .then(() => { say('Settings saved'); load(); })
            .catch(e => say(e.message, 'error'));
    }

    function clearToken() {
        if (!confirm('Remove the stored API token? The sync stops reading the directory until a new one is entered.')) return;
        api('PUT', '/api/directory-sync/settings', { clear_token: true })
            .then(() => { say('Token removed'); load(); })
            .catch(e => say(e.message, 'error'));
    }

    function testConnection() {
        say('Reading the first page...', 'warning');
        api('POST', '/api/directory-sync/test', {}).then(d => {
            const f = d.first_page || {};
            const oos = Object.keys(f.out_of_scope || {}).map(k => f.out_of_scope[k] + ' ' + k.replace(/_/g, ' ')).join(', ');
            say('Connected. The directory holds ' + d.users + ' user(s) in ' + d.pages + ' page(s). On page 1: ' + f.in_scope +
                ' in scope from ' + f.agencies + ' agency(ies)' + (oos ? '; not synced: ' + oos : '') + '. Nothing was changed.');
        }).catch(e => say(e.message, 'error'));
    }

    function syncNow() {
        api('POST', '/api/directory-sync/run', {}).then(() => { say('Pass started'); setTimeout(load, 500); })
            .catch(e => say(e.message, 'error'));
    }

    // --- agencies ----------------------------------------------------------------

    function renderAgencies() {
        const p = panel('dsync-agencies-panel', 'Agencies from the directory');
        p.appendChild(el('p', { class: 'modal-hint', text: 'Nothing is created for an agency until you approve it (a new MeshRelay agency), link it to an existing one, or ignore it.' }));
        const list = state.agencies || [];
        if (!list.length) {
            p.appendChild(el('div', { class: 'settings-description', text: 'None seen yet.' }));
            return;
        }
        const waiting = list.filter(a => a.state === 'pending');
        if (waiting.length >= 2) {
            p.appendChild(el('div', { class: 'modal-actions', style: 'justify-content:flex-start; margin: 0 0 12px;' }, [
                el('button', { id: 'dsync-approve-all-btn', class: 'btn-primary', text: 'Approve all (' + waiting.length + ')',
                    onclick: () => openApproveAll(waiting) }),
            ]));
        }
        const options = state.meshrelay_agencies || [];
        const tbody = el('tbody');
        list.forEach(a => {
            const actions = el('td', { class: 'nowrap' });
            if (a.state === 'linked') {
                actions.appendChild(el('label', { title: 'The MeshRelay agency name follows the directory', style: 'display:inline-flex; gap:6px; align-items:center;' }, [
                    el('input', { type: 'checkbox', checked: !!a.follow_name, style: 'width:auto; margin:0;',
                        onchange: ev => setFollow(a.agency_id, ev.target.checked) }),
                    'Follow the directory\'s name',
                ]));
            } else {
                actions.appendChild(el('button', { class: 'btn-action edit', text: 'Approve', onclick: () => approveAgency(a) }));
                const sel = el('select', { style: 'margin:0 4px; width:auto;' }, [el('option', { value: '', text: 'Link to...' })]
                    .concat(options.filter(o => !o.linked_to).map(o => el('option', { value: o.id, text: o.name + ' (' + o.id + ')' }))));
                actions.appendChild(sel);
                actions.appendChild(el('button', { class: 'btn-action edit', text: 'Link', onclick: () => linkAgency(a, sel.value) }));
                actions.appendChild(a.state === 'ignored'
                    ? el('button', { class: 'btn-action edit', text: 'Stop ignoring', onclick: () => agencyState(a, 'restore') })
                    : el('button', { class: 'btn-action delete', text: 'Ignore', onclick: () => agencyState(a, 'ignore') }));
            }
            tbody.appendChild(el('tr', {}, [
                el('td', { text: a.name || a.agency_id, title: 'TAK Portal agency ' + a.agency_id }),
                el('td', { text: a.abbreviation || '' }),
                el('td', { text: String(a.users || 0) }),
                el('td', { text: ({ pending: 'Waiting for you', linked: 'Linked', ignored: 'Ignored' }[a.state] || a.state) +
                    (a.portal_admins ? ', ' + a.portal_admins + ' agency admin' + (a.portal_admins === 1 ? '' : 's') + ' in TAK Portal' : '') }),
                el('td', { text: a.meshrelay_agency || '' }),
                actions,
            ]));
        });
        p.appendChild(el('table', { class: 'data-table' }, [
            el('thead', {}, [el('tr', {}, ['Name', 'Abbreviation', 'Users', 'State', 'MeshRelay agency', ''].map(h => el('th', { text: h })))]),
            tbody,
        ]));
    }

    function approveAgency(a) {
        const id = prompt('Create a new MeshRelay agency for "' + (a.name || a.agency_id) + '" (' + (a.users || 0) + ' user(s)).\n\n' +
            'Agency ID (letters, digits, - _ .), or leave empty to have one chosen:', '');
        if (id === null) return;
        api('POST', '/api/directory-sync/agencies/' + encodeURIComponent(a.agency_id) + '/approve', { id: id.trim() })
            .then(d => { say('Agency ' + d.agency + ' created (max ' + d.max_users + ' users); its users are created on the next pass'); load(); })
            .catch(e => say(e.message, 'error'));
    }

    // --- Approve all ----------------------------------------------------------------
    // One window for every waiting agency: name, users and an editable
    // Agency ID (prefilled with the server's proposal), a tick to leave one
    // out. One request; the server checks the whole list and changes nothing
    // if a row is refused, and the refusals are shown by their rows.

    let approveRows = [];

    function approveAllMsg(text, type) {
        const m = document.getElementById('dsync-approve-all-msg');
        m.textContent = text || '';
        m.className = 'status-message ' + (type || 'error');
        m.style.display = text ? 'block' : 'none';
    }

    function openApproveAll(waiting) {
        const tbody = document.getElementById('dsync-approve-all-rows');
        tbody.textContent = '';
        approveAllMsg('');
        approveRows = waiting.map(a => {
            const tick = el('input', { type: 'checkbox', checked: true, title: 'Untick to leave this agency waiting' });
            const idInput = el('input', { type: 'text', value: a.proposed_id || '', maxlength: 64, autocomplete: 'off',
                spellcheck: 'false', placeholder: 'chosen by the server' });
            const err = el('div', { class: 'dsync-row-error', hidden: true });
            const tr = el('tr', {}, [
                el('td', {}, [tick]),
                el('td', { text: a.name || a.agency_id, title: 'TAK Portal agency ' + a.agency_id }),
                el('td', { text: String(a.users || 0) }),
                el('td', {}, [idInput, err]),
            ]);
            tick.addEventListener('change', () => { tr.classList.toggle('dsync-skip', !tick.checked); idInput.disabled = !tick.checked; });
            tbody.appendChild(tr);
            return { a, tick, idInput, err };
        });
        const ok = document.getElementById('dsync-approve-all-ok');
        ok.disabled = false;
        ok.onclick = submitApproveAll;
        showModal('dsyncApproveAllModal');
    }

    function submitApproveAll() {
        approveRows.forEach(r => { r.err.hidden = true; r.err.textContent = ''; });
        approveAllMsg('');
        const sent = approveRows.filter(r => r.tick.checked);
        if (!sent.length) { approveAllMsg('Tick at least one agency', 'warning'); return; }
        const body = { agencies: sent.map(r => ({ directory_id: r.a.agency_id, id: r.idInput.value.trim() })) };
        const ok = document.getElementById('dsync-approve-all-ok');
        ok.disabled = true;
        fetch('/api/directory-sync/agencies/approve-all', {
            method: 'POST', credentials: 'same-origin', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body),
        }).then(r => r.text().then(t => {
            let d = {};
            try { d = t ? JSON.parse(t) : {}; } catch (e) { d = { error: 'unexpected answer (' + r.status + ')' }; }
            return { okay: r.ok, d };
        })).then(({ okay, d }) => {
            ok.disabled = false;
            if (okay) {
                closeModal('dsyncApproveAllModal');
                const n = (d.approved || []).length;
                say(n + ' agenc' + (n === 1 ? 'y' : 'ies') + ' created; their users are created on the next pass');
                load();
                return;
            }
            (d.items || []).forEach(it => {
                const r = Number.isInteger(it.index) && sent[it.index] && sent[it.index].a.agency_id === it.directory_id
                    ? sent[it.index] : sent.find(x => x.a.agency_id === it.directory_id);
                if (!r) return;
                r.err.textContent = String(it.error || 'refused');
                r.err.hidden = false;
            });
            approveAllMsg(d.error || 'Not approved');
            // Some were created before a failure: the page shows them.
            if ((d.approved || []).length) load();
        }).catch(e => { ok.disabled = false; approveAllMsg(e.message); });
    }

    function linkAgency(a, target) {
        if (!target) { say('Choose the MeshRelay agency to link to', 'warning'); return; }
        if (!confirm('Link "' + (a.name || a.agency_id) + '" to MeshRelay agency ' + target + '? Its directory users are created there; ' +
            'accounts already in that agency are not touched.')) return;
        api('POST', '/api/directory-sync/agencies/' + encodeURIComponent(a.agency_id) + '/link', { agency: target })
            .then(() => { say('Linked'); load(); })
            .catch(e => say(e.message, 'error'));
    }

    function agencyState(a, action) {
        api('POST', '/api/directory-sync/agencies/' + encodeURIComponent(a.agency_id) + '/' + action, {})
            .then(() => load())
            .catch(e => say(e.message, 'error'));
    }

    function setFollow(id, on) {
        api('PUT', '/api/directory-sync/agencies/' + encodeURIComponent(id) + '/follow-name', { follow_name: on })
            .then(() => say(on ? 'The agency name follows the directory' : 'The agency name is kept as it is'))
            .catch(e => { say(e.message, 'error'); load(); });
    }

    // --- the paused mass change ---------------------------------------------------

    // The address in effect is not the one the sync last read: held until
    // a super admin confirms it.
    function renderAddress() {
        const p = document.getElementById('dsync-address-panel');
        const ac = state.address_changed;
        p.hidden = !ac;
        if (!ac) return;
        panel('dsync-address-panel', 'The directory address changed');
        p.appendChild(el('p', { class: 'modal-hint', text: 'The sync last read ' + ac.from + '. The address in effect now is ' + (ac.to || 'not set') +
            ' (set on the server or in config.json). Nothing is read until you confirm that the sync may read this address.' }));
        p.appendChild(el('div', { class: 'modal-actions' }, [
            el('button', { class: 'btn-primary', text: 'Read the new address', disabled: !ac.to, onclick: () => {
                if (!confirm('Let the directory sync read ' + ac.to + ' from now on?')) return;
                api('POST', '/api/directory-sync/address/confirm', { address: ac.to })
                    .then(() => { say('Address confirmed'); load(); })
                    .catch(e => say(e.message, 'error'));
            } }),
        ]));
    }

    function renderPaused() {
        const p = document.getElementById('dsync-paused-panel');
        const pz = state.paused;
        p.hidden = !pz;
        if (!pz) return;
        if (pz.reason === 'restarted') {
            panel('dsync-paused-panel', 'The sync started again: ' + pz.count + ' change(s) wait for you');
            p.appendChild(el('p', { class: 'modal-hint', text: 'The directory sync\'s own file (directory_sync.json) was missing and was started again. ' +
                'The accounts the directory manages stay its own, and agencies linked here were found again from their external IDs. ' +
                'Agency approvals, ignored agencies, pending moves and names that follow the directory must be decided again. ' +
                'This first pass made none of the changes below (new accounts included). Paused since ' + when(pz.since) +
                (pz.kept_by ? '; kept paused by ' + pz.kept_by + ' ' + when(pz.kept_at) : '') + '.' }));
            if (pz.unlinked) {
                p.appendChild(el('div', { class: 'status-message warning', style: 'display:block', text: pz.unlinked +
                    ' managed account(s) are in directory agencies not linked here. Link those agencies below: until then those accounts stay as they are (for 7 days, then they are disabled until the agency is decided).' }));
            }
            const ul = el('ul', { style: 'max-height: 240px; overflow:auto; margin: 0 0 12px 18px;' });
            (pz.changes || []).slice(0, 500).forEach(c => ul.appendChild(el('li', { text: c })));
            p.appendChild(ul);
            p.appendChild(el('div', { class: 'modal-actions' }, [
                el('button', { class: 'btn-danger', text: 'Apply this once', onclick: () => applyOnce(pz) }),
                el('button', { class: 'btn-secondary', text: 'Keep paused', onclick: keepPaused }),
            ]));
            return;
        }
        panel('dsync-paused-panel', 'Paused: ' + pz.count + ' change(s) wait for you');
        const recent = (pz.recent || 0) + (pz.recent_deletes || 0);
        p.appendChild(el('p', { class: 'modal-hint', text: 'A pass would disable, delete, move or rename ' + pz.count + ' account(s)' +
            (recent ? ' after ' + recent + ' such change(s) already made recently' : '') + ', more than the guard allows (' +
            pz.threshold + ' of ' + pz.base + ' synced accounts). None of these were made; new accounts and display names still are. Paused since ' +
            when(pz.since) + (pz.kept_by ? '; kept paused by ' + pz.kept_by + ' ' + when(pz.kept_at) : '') + '.' }));
        const ul = el('ul', { style: 'max-height: 240px; overflow:auto; margin: 0 0 12px 18px;' });
        (pz.changes || []).slice(0, 500).forEach(c => ul.appendChild(el('li', { text: c })));
        p.appendChild(ul);
        if ((pz.changes || []).length > 500) p.appendChild(el('div', { class: 'settings-description', text: 'and ' + (pz.changes.length - 500) + ' more' }));
        p.appendChild(el('div', { class: 'modal-actions' }, [
            el('button', { class: 'btn-danger', text: 'Apply this once', onclick: () => applyOnce(pz) }),
            el('button', { class: 'btn-secondary', text: 'Keep paused', onclick: keepPaused }),
        ]));
    }

    function applyOnce(pz) {
        const typed = prompt('Apply these ' + pz.count + ' change(s) once? Accounts are disabled, deleted or moved as listed. ' +
            'If the directory changes before the pass, nothing is applied and you are asked again.\n\nType APPLY to confirm.');
        if (typed === null) return;
        api('POST', '/api/directory-sync/paused/apply', { confirm: typed.trim(), hash: pz.hash })
            .then(() => { say('Approved: the pass is running'); setTimeout(load, 800); })
            .catch(e => say(e.message, 'error'));
    }

    function keepPaused() {
        api('POST', '/api/directory-sync/paused/keep', {}).then(() => { say('Kept paused'); load(); })
            .catch(e => say(e.message, 'error'));
    }

    // --- pending moves --------------------------------------------------------------

    function renderMoves() {
        const p = document.getElementById('dsync-moves-panel');
        const moves = state.moves || [];
        p.hidden = !moves.length;
        if (!moves.length) return;
        const waiting = moves.filter(m => m.state === 'pending').length;
        panel('dsync-moves-panel', 'Moves to another agency' + (waiting ? ': ' + waiting + ' wait for you' : ''));
        p.appendChild(el('p', { class: 'modal-hint', text: 'The directory puts these synced accounts in another agency. ' +
            'An account is never moved without your approval: until then it stays where it is, enabled. A refused move stays refused until its agency changes in the directory again.' }));
        const tbody = el('tbody');
        moves.forEach(m => {
            const actions = el('td', { class: 'nowrap' });
            if (m.state !== 'approved') actions.appendChild(el('button', { class: 'btn-action edit', text: 'Approve', onclick: () => decideMove(m, 'approve') }));
            if (m.state !== 'refused') actions.appendChild(el('button', { class: 'btn-action delete', text: 'Refuse', onclick: () => decideMove(m, 'refuse') }));
            const st = { pending: 'Waiting for you', approved: 'Approved (next pass)', refused: 'Refused' }[m.state] || m.state;
            tbody.appendChild(el('tr', {}, [
                el('td', { text: m.username + (m.new_username && m.new_username !== m.username ? ' (directory: ' + m.new_username + ')' : '') }),
                el('td', { text: m.from }),
                el('td', { text: m.to + (m.to_name ? ' (' + m.to_name + ')' : '') }),
                el('td', { text: when(m.since) }),
                el('td', { text: st + (m.decided_by ? ', by ' + m.decided_by : '') }),
                actions,
            ]));
        });
        p.appendChild(el('table', { class: 'data-table' }, [
            el('thead', {}, [el('tr', {}, ['Account', 'Agency now', 'Directory puts it in', 'Since', 'State', ''].map(h => el('th', { text: h })))]),
            tbody,
        ]));
    }

    function decideMove(m, action) {
        const q = action === 'approve'
            ? 'Move ' + m.username + ' from agency ' + m.from + ' to ' + m.to + '? Its phones connect again in the new agency.'
            : 'Refuse moving ' + m.username + ' to ' + m.to + '? It stays in ' + m.from + '.';
        if (!confirm(q)) return;
        const body = action === 'approve' ? { new_username: m.new_username } : {};
        api('POST', '/api/directory-sync/moves/' + encodeURIComponent(m.ext) + '/' + action, body)
            .then(() => { say(action === 'approve' ? 'Approved: the next pass moves it' : 'Refused'); load(); })
            .catch(e => say(e.message, 'error'));
    }

    // --- accounts linked by hand -------------------------------------------------------

    function renderHandLinks() {
        const p = document.getElementById('dsync-handlinks-panel');
        const list = state.hand_links || [];
        p.hidden = !list.length;
        if (!list.length) return;
        panel('dsync-handlinks-panel', 'Directory users already linked by hand: ' + list.length);
        p.appendChild(el('p', { class: 'modal-hint', text: 'A super admin linked these accounts by hand (external ID) to the person\'s single sign-on identity. ' +
            'The sync leaves them alone and creates nothing for these directory users. Let the directory manage an account only if it is the same person: ' +
            'from the next pass on, the directory renames it, asks you before moving it, and disables or deletes it like the accounts it created.' }));
        const tbody = el('tbody');
        list.forEach(e => {
            tbody.appendChild(el('tr', {}, [
                el('td', { text: e.username + ' [' + e.agency + ']' }),
                el('td', { text: e.external_source }),
                el('td', { text: e.dir_username + (e.dir_name ? ' (' + e.dir_name + ')' : '') }),
                el('td', { text: e.dir_agency || '' }),
                el('td', { class: 'nowrap' }, [el('button', { class: 'btn-action edit', text: 'Let the directory manage this account', onclick: () => handOver(e) })]),
            ]));
        });
        p.appendChild(el('table', { class: 'data-table' }, [
            el('thead', {}, [el('tr', {}, ['Account here', 'Linked as', 'Directory user', 'Directory agency', ''].map(h => el('th', { text: h })))]),
            tbody,
        ]));
    }

    function handOver(e) {
        if (!confirm('Let the directory manage ' + e.username + ' [' + e.agency + ']? It becomes the account of directory user ' + e.dir_username +
            ': the directory renames it, and disables or deletes it when the person is deactivated or removed there.')) return;
        api('POST', '/api/directory-sync/hand-links/handover', { ext: e.ext, agency: e.agency, username: e.username })
            .then(() => { say('The directory manages ' + e.username + ' from the next pass on'); load(); })
            .catch(err => say(err.message, 'error'));
    }

    // --- skipped users ---------------------------------------------------------------

    function loadSkipped() {
        const q = '?page=' + skippedPage + (skippedKind ? '&kind=' + encodeURIComponent(skippedKind) : '');
        api('GET', '/api/directory-sync/skipped' + q).then(renderSkipped).catch(() => {});
    }

    function renderSkipped(d) {
        const p = panel('dsync-skipped-panel', 'Users not synced in the last pass');
        const by = d.by_kind || {};
        const kinds = [['', 'All'], ['skipped', 'Skipped (a conflict or a limit)'], ['waiting', 'Waiting for an agency decision'], ['out_of_scope', 'Not synced by design']];
        const sel = el('select', { style: 'width:auto;', onchange: ev => { skippedKind = ev.target.value; skippedPage = 1; loadSkipped(); } },
            kinds.map(([v, t]) => el('option', { value: v, text: t + (v && by[v] ? ' (' + by[v] + ')' : ''), selected: v === skippedKind })));
        p.appendChild(sel);
        if (!d.items || !d.items.length) {
            p.appendChild(el('div', { class: 'settings-description', text: 'None.' }));
            return;
        }
        const tbody = el('tbody');
        d.items.forEach(e => tbody.appendChild(el('tr', {}, [
            el('td', { text: e.username }), el('td', { text: e.name || '' }), el('td', { text: e.agency || '' }), el('td', { text: e.reason }),
        ])));
        p.appendChild(el('table', { class: 'data-table' }, [
            el('thead', {}, [el('tr', {}, ['Username', 'Name', 'Directory agency', 'Why'].map(h => el('th', { text: h })))]),
            tbody,
        ]));
        if (d.pages > 1) {
            p.appendChild(el('div', { class: 'modal-actions' }, [
                el('button', { class: 'btn-secondary', text: 'Previous', disabled: d.page <= 1, onclick: () => { skippedPage--; loadSkipped(); } }),
                el('span', { text: 'Page ' + d.page + ' of ' + d.pages + ' (' + d.total + ')' }),
                el('button', { class: 'btn-secondary', text: 'Next', disabled: d.page >= d.pages, onclick: () => { skippedPage++; loadSkipped(); } }),
            ]));
        }
    }

    window.dirSyncLoad = load;
    // A notice's link (notices.js): the Directory sync page, at the list of
    // users not synced, filtered to one kind.
    window.dirSyncShowSkipped = function (kind) {
        skippedKind = kind || '';
        skippedPage = 1;
        navigateTo('directory-sync');
        const p = document.getElementById('dsync-skipped-panel');
        if (p) p.scrollIntoView({ behavior: 'smooth', block: 'start' });
    };
})();
