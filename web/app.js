// WebSocket connection
let ws = null;
let reconnectInterval = null;
let reconnectAttempts = 0;
let dashboardStarted = false; // startDashboard() has run its one-time start-up

// Currently editing user
let editingUsername = '';

// Current session info
let currentRole = '';
let currentAgencyId = '';
let currentUsername = ''; // the signed-in dashboard account (identity: no Disable on oneself)
let pttPort = 5000;
// The longest setup invite this server allows, in hours (/api/session).
let setupInviteMaxHours = 72;
let agenciesList = []; // cached for dropdowns
let connectedClients = []; // updated by WebSocket for online status
let allUsers = []; // full user list for pagination
let currentUsersPage = 1;
const USERS_PER_PAGE = 10;
let lastStats = {}; // cache latest stats for system health panel
let networkChart = null;
let activityChart = null;
let lastHealth = null;

// --- Sidebar Collapse ---

function toggleSidebar() {
    const sidebar = document.getElementById('sidebar');
    sidebar.classList.toggle('collapsed');
}

// --- Page Navigation ---

// --- Mobile drawer (phone widths only; see style.css "Mobile (phone) layout") ---
function openDrawer(open) {
    const sb = document.getElementById('sidebar');
    const bd = document.getElementById('sidebar-backdrop');
    if (!sb) return;
    sb.classList.toggle('open', open);
    if (bd) bd.classList.toggle('open', open);
}
document.addEventListener('DOMContentLoaded', () => {
    // Give every data table its own horizontal scroll box so a wide table
    // scrolls inside its card on a phone instead of widening the page.
    document.querySelectorAll('table.data-table').forEach(t => {
        if (t.parentElement.classList.contains('table-scroll')) return;
        const w = document.createElement('div');
        w.className = 'table-scroll';
        t.parentNode.insertBefore(w, t);
        w.appendChild(t);
    });
    const btn = document.getElementById('mobile-menu-btn');
    const bd = document.getElementById('sidebar-backdrop');
    if (btn) btn.addEventListener('click', () => openDrawer(!document.getElementById('sidebar').classList.contains('open')));
    if (bd) bd.addEventListener('click', () => openDrawer(false));
});

function navigateTo(pageName) {
    openDrawer(false);
    const nav = document.querySelector('.nav-item[data-page="' + pageName + '"] .nav-label');
    const title = document.getElementById('mobile-bar-title');
    if (title) title.textContent = nav ? nav.textContent.trim() : 'MeshRelay';
    // Update nav items
    document.querySelectorAll('.nav-item').forEach(item => {
        item.classList.toggle('active', item.dataset.page === pageName);
    });

    // Update pages
    document.querySelectorAll('.page').forEach(page => {
        page.classList.toggle('active', page.id === 'page-' + pageName);
    });

    // Refresh data when switching to certain pages
    if (pageName === 'agencies') {
        fetchAgencies();
    } else if (pageName === 'users') {
        fetchUsers();
    } else if (pageName === 'mutual-aid') {
        // Super admins keep the drag-and-drop builder (they can patch any two
        // agencies). Agency admins get discovery + request/approve instead.
        if (currentRole === 'super_admin') {
            document.getElementById('ma-agency-view').style.display = 'none';
            document.getElementById('ma-superadmin-view').style.display = '';
            fetchMutualAid();
        } else {
            document.getElementById('ma-superadmin-view').style.display = 'none';
            document.getElementById('ma-agency-view').style.display = '';
            fetchAgencyMutualAid();
        }
        fetchAdhocGroups();
    } else if (pageName === 'maps') {
        initMapsPage();
    } else if (pageName === 'channels') {
        fetchAgencyChannels();
    } else if (pageName === 'emergency') {
        fetchAgencyEmergency();
    } else if (pageName === 'handsets') {
        initHandsetsPage();
    } else if (pageName === 'guest-events') {
        fetchGuestEvents();
    } else if (pageName === 'zello-bridges') {
        // super_admin manages every bridge on the server; an agency admin sees
        // only the bridges it owns or has been granted.
        if (currentRole === 'super_admin') {
            document.getElementById('zb-agency-view').style.display = 'none';
            document.getElementById('zb-superadmin-view').style.display = '';
            fetch('/api/agencies').then(r => r.json()).then(a => { agenciesList = a || []; }).catch(() => {});
            fetchZelloBridges();
        } else {
            document.getElementById('zb-superadmin-view').style.display = 'none';
            document.getElementById('zb-agency-view').style.display = '';
            fetchAgencyZelloBridges();
        }
    } else if (pageName === 'lmr-bridges') {
        if (currentRole === 'super_admin') {
            document.getElementById('lmr-agency-view').style.display = 'none';
            document.getElementById('lmr-superadmin-view').style.display = '';
            fetchLmrBridges();
        } else {
            document.getElementById('lmr-superadmin-view').style.display = 'none';
            document.getElementById('lmr-agency-view').style.display = '';
            fetchAgencyLmrBridges();
        }
    } else if (pageName === 'shared-channels') {
        dirInitForm();
        fetchDirChannels();
    } else if (pageName === 'activity') {
        fetchActivityPage();
    } else if (pageName === 'directory-sync') {
        if (window.dirSyncLoad) window.dirSyncLoad(); // directory_sync.js
    } else if (pageName === 'settings') {
        fetchVersionInfo();
        if (currentRole === 'super_admin') { initMigrationPanel(); fetchMinVersions(); }
        if (currentRole === 'super_admin' || currentRole === 'agency_admin') initFloorControlPanel();
    }
}

// --- Server capacity (max_clients) -----------------------------------------
// Super admin only: the server sends units_online and max_clients in the
// stats of a server-wide session. Warning at 80%, error at the limit.

function capacityLevel(online, max) {
    if (!max || max <= 0) return 'none';
    if (online >= max) return 'full';
    if (online * 100 >= max * 80) return 'high';
    return 'ok';
}

function updateCapacity(stats) {
    if (!stats || stats.max_clients === undefined) return;
    const online = stats.units_online || 0, max = stats.max_clients || 0;
    const level = capacityLevel(online, max);
    const text = max > 0 ? `${online} of ${max} units online` : `${online} units online (no limit set)`;
    const sub = document.getElementById('total-clients-sublabel');
    if (sub) {
        sub.textContent = max > 0 ? `${online} of ${max} units` + (level === 'full' ? ': limit reached' : '') : 'Live connections';
        sub.className = 'stat-sublabel' + (level === 'full' ? ' capacity-full' : level === 'high' ? ' capacity-high' : '');
    }
    const usage = document.getElementById('capacity-usage');
    if (usage) {
        usage.textContent = text + (level === 'full' ? '. The limit is reached: new units are refused.'
            : level === 'high' ? '. Over 80% of the limit.' : '');
        usage.className = 'settings-description' + (level === 'full' ? ' capacity-full' : level === 'high' ? ' capacity-high' : '');
    }
    const fill = document.getElementById('capacity-meter-fill');
    if (fill) {
        fill.style.width = (max > 0 ? Math.min(100, Math.round(online * 100 / max)) : 0) + '%';
        fill.className = 'capacity-meter-fill' + (level === 'full' ? ' capacity-full' : level === 'high' ? ' capacity-high' : '');
    }
    const input = document.getElementById('capacity-max');
    if (input && document.activeElement !== input && !input.dataset.edited) input.value = max > 0 ? max : '';
}

function saveCapacity() {
    const input = document.getElementById('capacity-max');
    const raw = String(input.value || '').trim();
    if (raw !== '' && !/^\d+$/.test(raw)) {
        showStatus('capacity-status', 'Enter a whole number, or leave it blank for no limit.', 'error');
        return;
    }
    const max = raw === '' ? 0 : parseInt(raw, 10);
    fetch('/api/config', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ max_clients: max })
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('capacity-status', data.error, 'error'); return; }
        delete input.dataset.edited;
        showStatus('capacity-status', max > 0 ? `Limit set to ${max} units.` : 'No limit set.', 'success');
        lastStats.max_clients = max;
        updateCapacity(lastStats);
    })
    .catch(err => showStatus('capacity-status', 'Failed to save: ' + err.message, 'error'));
}

// --- Minimum app versions (Settings > Server Capacity) --------------------------
// min_client_versions {"android": "4.4.0", "ios": "1.2.0"} and
// refuse_unversioned_clients, through /api/config (super admin).

function fetchMinVersions() {
    fetch('/api/config').then(r => r.json()).then(cfg => {
        const m = (cfg && cfg.min_client_versions) || {};
        const a = document.getElementById('minver-android'), i = document.getElementById('minver-ios');
        const u = document.getElementById('minver-unversioned');
        if (a) a.value = m.android || '';
        if (i) i.value = m.ios || '';
        if (u) u.checked = !!(cfg && cfg.refuse_unversioned_clients);
    }).catch(() => {});
}

function saveMinVersions() {
    const android = String(document.getElementById('minver-android').value || '').trim();
    const ios = String(document.getElementById('minver-ios').value || '').trim();
    const unversioned = document.getElementById('minver-unversioned').checked;
    for (const v of [android, ios]) {
        if (v !== '' && !/^\d+(\.\d+){0,3}$/.test(v)) {
            showStatus('capacity-status', 'Enter versions as numbers such as 4.4.0, or leave them blank.', 'error');
            return;
        }
    }
    fetch('/api/config', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ min_client_versions: { android, ios }, refuse_unversioned_clients: unversioned })
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('capacity-status', data.error, 'error'); return; }
        const parts = [];
        if (android) parts.push('Android ' + android);
        if (ios) parts.push('iOS ' + ios);
        showStatus('capacity-status', parts.length ? 'Minimum app versions: ' + parts.join(', ') + '.' : 'No minimum app version.', 'success');
    })
    .catch(err => showStatus('capacity-status', 'Failed to save: ' + err.message, 'error'));
}

// --- Talk floor control (Settings) -----------------------------------------
// One-talker-per-channel arbitration is an agency setting. Agency admins see
// their own agency; super admins pick one from the dropdown.

function initFloorControlPanel() {
    if (typeof initSelfEnrollPanel === 'function') initSelfEnrollPanel(); // enroll-settings.js
    const sel = document.getElementById('floor-control-agency');
    const guestSel = document.getElementById('guest-invites-agency');
    const recSel = document.getElementById('recording-agency');
    const takSel = document.getElementById('tak-agency');
    if (currentRole === 'super_admin' && sel) {
        fetch('/api/agencies').then(r => r.json()).then(agencies => {
            agenciesList = agencies || [];
            const options = agenciesList.map(a =>
                `<option value="${escapeHtml(a.id)}">${escapeHtml(a.name)}</option>`).join('');
            [sel, guestSel, recSel, takSel].forEach(el => {
                if (!el) return;
                const current = el.value;
                el.innerHTML = options;
                if (current && agenciesList.some(a => a.id === current)) el.value = current;
            });
            fetchFloorControl();
            fetchGuestInvites();
            fetchRecordingSetting();
            fetchTranscription();
            fetchTak();
            fetchTakMaster();
        }).catch(() => { fetchFloorControl(); fetchGuestInvites(); fetchRecordingSetting(); fetchTak(); fetchTakMaster(); });
    } else {
        fetchFloorControl();
        fetchGuestInvites();
        fetchRecordingSetting();
        fetchTak();
    }
}

// --- TAK Server (Settings) ---------------------------------------------------

function takAgencyId() {
    const sel = document.getElementById('tak-agency');
    return (currentRole === 'super_admin' && sel && sel.value) ? sel.value : '';
}

function renderTakState(d) {
    const el = document.getElementById('tak-state');
    if (!el) return;
    if (!d.configured) { el.textContent = 'Not configured'; return; }
    const exp = d.cert_expires ? ` · certificate valid until ${new Date(d.cert_expires).toLocaleDateString()}` : '';
    const states = {
        connected: `Connected — ${d.tak_users || 0} TAK user${d.tak_users === 1 ? '' : 's'} seen`,
        connecting: 'Connecting…', disabled: 'Off', error: `Not connected: ${d.error || 'error'} (retrying)`,
    };
    el.textContent = (states[d.status] || d.status) + exp;
    el.style.color = d.status === 'connected' ? '#3FB950' : d.status === 'error' ? '#F85149' : '';
}

// The TAK server's identity: the recorded key, and a changed one waiting
// for an admin (tak_trust.go on the server). kind: 'agency' or 'master'.
function renderTakTrust(d, elId, kind) {
    const el = document.getElementById(elId);
    if (!el) return;
    const fp = s => String(s || '').replace(/(..)(?!$)/g, '$1:').toUpperCase();
    if (!d.configured || (!d.server_pin && !d.server_pin_pending)) { el.style.display = 'none'; el.innerHTML = ''; return; }
    el.style.display = '';
    if (d.server_pin_pending) {
        el.innerHTML = `<div class="status-message error" style="display:block;">
            The TAK server presented a different certificate, not signed by its CA as a server certificate, so the link is
            refused. Trust it only if you know the TAK server's certificate was replaced.
            <div class="tak-fp">New key (SHA-256): <code>${escapeHtml(fp(d.server_pin_pending))}</code></div>
            <div class="tak-fp">Before: <code>${escapeHtml(fp(d.server_pin))}</code></div>
            <button class="btn-secondary" style="margin-top:8px;" onclick="trustTakCertificate(${jsArg(kind)}, ${jsArg(d.server_pin_pending)})">Trust new certificate</button>
        </div>`;
        return;
    }
    const how = d.server_trust === 'ca' ? 'signed by the TAK server\'s CA' : d.server_trust ? 'pinned at the first connection' : 'recorded';
    el.innerHTML = `<div class="settings-description tak-fp">TAK server key (SHA-256, ${escapeHtml(how)}): <code>${escapeHtml(fp(d.server_pin))}</code></div>`;
}

function trustTakCertificate(kind, pin) {
    const body = { accept_server_pin: pin };
    let url = '/api/tak-master', msgEl = 'takm-status-msg';
    if (kind === 'agency') {
        url = '/api/my-agency/tak';
        msgEl = 'tak-status-msg';
        const agency = takAgencyId();
        if (agency) body.agency_id = agency;
    }
    fetch(url, { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
        .then(r => r.json())
        .then(d => {
            if (d.error) { showStatus(msgEl, d.error, 'error'); return; }
            showStatus(msgEl, 'New TAK server certificate trusted', 'success');
            if (kind === 'agency') { renderTakState(d); renderTakTrust(d, 'tak-trust', 'agency'); }
            else fetchTakMaster();
        })
        .catch(err => showStatus(msgEl, 'Failed: ' + err.message, 'error'));
}

function fetchTak() {
    const host = document.getElementById('tak-host');
    if (!host) return;
    const agency = takAgencyId();
    fetch('/api/my-agency/tak' + (agency ? '?agency=' + encodeURIComponent(agency) : ''))
        .then(r => r.json())
        .then(d => {
            if (d.error && d.configured === undefined) { /* a connection error is shown in the status below */ showStatus('tak-status-msg', d.error, 'error'); return; }
            host.value = d.host || '';
            document.getElementById('tak-stream-port').value = d.stream_port || 8089;
            document.getElementById('tak-enroll-port').value = d.enroll_port || 8446;
            document.getElementById('tak-api-port').value = d.api_port || 8443;
            const gs = document.getElementById('tak-groups-section');
            gs.style.display = d.enrolled ? 'block' : 'none';
            if (d.enrolled && d.status === 'connected') loadTakGroups();
            else if (d.enrolled) document.getElementById('tak-groups-list').innerHTML =
                '<span style="color:#8B949E;font-size:12px;">Groups load once the connection is up.</span>';
            document.getElementById('tak-username').value = d.username || '';
            document.getElementById('tak-password').value = '';
            document.getElementById('tak-callsign').value = d.callsign || 'MeshRelay Dispatch';
            document.getElementById('tak-enabled').checked = d.configured ? !!d.enabled : true;
            document.getElementById('tak-password').placeholder = d.enrolled ? 'only to re-enroll' : 'needed to enroll';
            renderTakState(d);
            renderTakTrust(d, 'tak-trust', 'agency');
            renderTakShare(d);
            renderTakPositions(d.positions);
        })
        .catch(err => showStatus('tak-status-msg', 'Failed to load: ' + err.message, 'error'));
}

// "Send MeshRelay positions to TAK" (tak_positions.go on the server): the
// switch, what to include, the team colour, listing as TAK contacts, and the
// real counters.
function renderTakPositions(p) {
    const box = document.getElementById('tak-pos-enabled');
    if (!box || !p) return;
    box.checked = !!p.enabled;
    document.getElementById('tak-pos-guests').checked = p.include_guests !== false;
    document.getElementById('tak-pos-app').checked = p.include_app !== false;
    document.getElementById('tak-pos-contacts').checked = !!p.contacts;
    document.getElementById('tak-pos-dircs').checked = !!p.directory_callsign;
    const sel = document.getElementById('tak-pos-color');
    sel.innerHTML = (p.colors || []).map(c => `<option value="${escapeHtml(c)}">${escapeHtml(c)}</option>`).join('');
    sel.value = p.color || 'Cyan';
    document.querySelectorAll('.tak-pos-options input, .tak-pos-options select').forEach(el => { el.disabled = !p.enabled; });
    const el = document.getElementById('tak-pos-state');
    const via = p.via || [];
    let text = 'Off';
    if (p.enabled) {
        const where = via.length === 2 ? 'this agency\'s TAK connection and the master TAK server'
            : via[0] === 'master' ? 'the master TAK server' : via[0] === 'own' ? 'this agency\'s TAK connection' : '';
        if (!where) text = 'On, but no TAK connection carries them: set up a TAK connection or share with the master TAK server';
        else if (p.last_sent) text = `Positions sent: ${p.units} unit${p.units === 1 ? '' : 's'}, last at ${new Date(p.last_sent).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })} (through ${where})`;
        else text = `On: nothing sent yet (through ${where})`;
    }
    el.textContent = text;
    el.style.color = p.enabled && p.last_sent ? '#3FB950' : '';
}

function saveTakPositions() {
    const body = {
        enabled: document.getElementById('tak-pos-enabled').checked,
        include_guests: document.getElementById('tak-pos-guests').checked,
        include_app: document.getElementById('tak-pos-app').checked,
        color: document.getElementById('tak-pos-color').value,
        contacts: document.getElementById('tak-pos-contacts').checked,
        directory_callsign: document.getElementById('tak-pos-dircs').checked,
    };
    const agency = takAgencyId();
    if (agency) body.agency_id = agency;
    fetch('/api/my-agency/tak/positions', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
        .then(r => r.json())
        .then(d => {
            if (d.error) { showStatus('tak-status-msg', d.error, 'error'); fetchTak(); return; }
            renderTakPositions(d.positions);
            showStatus('tak-status-msg', body.enabled ? 'MeshRelay positions are sent to TAK' : 'MeshRelay positions are not sent to TAK', 'success');
        })
        .catch(err => { showStatus('tak-status-msg', 'Failed: ' + err.message, 'error'); fetchTak(); });
}

// TAK groups with a choice per direction. TAK lists each group once per
// direction: "Send to" is its IN side (where what the connection sends
// goes), "Listen to" its OUT side (what the connection receives).
function renderTakGroupRows(list, groups) {
    list.classList.add('tak-groups-dir');
    list.innerHTML = groups.map(g => {
        const send = g.active_in !== undefined ? g.active_in : g.active;
        const listen = g.active_out !== undefined ? g.active_out : g.active;
        return `<div class="tak-group-row" data-group="${escapeHtml(g.name)}">
            <span class="tg-name">${escapeHtml(g.name)}${g.description ? `<small>${escapeHtml(g.description)}</small>` : ''}</span>
            <label><input type="checkbox" class="tg-send" ${send ? 'checked' : ''}> Send to</label>
            <label><input type="checkbox" class="tg-listen" ${listen ? 'checked' : ''}> Listen to</label>
        </div>`;
    }).join('');
}

function takGroupChoice(listId) {
    const rows = [...document.querySelectorAll('#' + listId + ' .tak-group-row')];
    return {
        groups: rows.filter(r => r.querySelector('.tg-listen').checked).map(r => r.dataset.group),
        send_groups: rows.filter(r => r.querySelector('.tg-send').checked).map(r => r.dataset.group),
    };
}

// The agency's "Share with the master TAK server" switch, the master's
// status, and the same-server note. No master set up: the switch is hidden
// (unless it is still on, so it can be switched off).
const TAK_MASTER_STATES = { connected: 'connected', connecting: 'connecting…', disabled: 'switched off', error: 'not connected (retrying)' };
let takShareLocked = false;
function renderTakShare(d) {
    const master = d.master || {};
    const sw = document.getElementById('tak-share-switch');
    if (!sw) return;
    const box = document.getElementById('tak-share-master');
    box.checked = !!d.share_master;
    // The home agency always takes part: shown on, cannot be switched off.
    takShareLocked = !!d.master_home;
    box.disabled = takShareLocked;
    sw.title = d.master_home ? 'The home agency always shares with the master TAK server' : '';
    sw.style.display = (master.configured || d.share_master) ? '' : 'none';
    document.getElementById('tak-share-home').style.display = d.master_home ? '' : 'none';
    const routing = document.getElementById('tak-share-routing');
    if (master.configured && master.home_agency_name) {
        routing.textContent = 'Replies from TAK users come back to the agency that wrote to them. Messages from TAK users nobody has written to go to '
            + master.home_agency_name + '\'s console.';
        routing.style.display = '';
    } else {
        routing.style.display = 'none';
    }
    const state = document.getElementById('tak-share-state');
    state.textContent = master.configured
        ? 'Master TAK server: ' + (TAK_MASTER_STATES[master.status] || master.status || 'unknown')
        : 'Master TAK server: not set up';
    state.style.color = master.status === 'connected' ? '#3FB950' : master.status === 'error' ? '#F85149' : '';
    document.getElementById('tak-share-same').style.display = d.same_server_as_master ? '' : 'none';
}

function saveTakShareMaster() {
    const box = document.getElementById('tak-share-master');
    const body = { share: box.checked };
    const agency = takAgencyId();
    if (agency) body.agency_id = agency;
    box.disabled = true;
    fetch('/api/my-agency/tak/share-master', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
        .then(r => r.json())
        .then(d => {
            if (d.error) { showStatus('tak-status-msg', d.error, 'error'); box.checked = !body.share; return; }
            renderTakShare(d);
            showStatus('tak-status-msg', body.share ? 'Sharing with the master TAK server' : 'No longer sharing with the master TAK server', 'success');
            if (currentRole === 'super_admin') fetchTakMaster();
        })
        .catch(err => { box.checked = !body.share; showStatus('tak-status-msg', 'Failed: ' + err.message, 'error'); })
        .finally(() => { box.disabled = takShareLocked; });
}

// --- Master TAK server (Settings, super admin) ---------------------------------

function renderTakMasterState(d) {
    const el = document.getElementById('takm-state');
    if (!el) return;
    if (!d.configured) { el.textContent = 'Not configured'; el.style.color = ''; return; }
    const exp = d.cert_expires ? ` · certificate valid until ${new Date(d.cert_expires).toLocaleDateString()}` : '';
    const states = {
        connected: `Connected — ${d.tak_users || 0} TAK user${d.tak_users === 1 ? '' : 's'} seen`,
        connecting: 'Connecting…', disabled: 'Off', error: `Not connected: ${d.error || 'error'} (retrying)`,
    };
    el.textContent = (states[d.status] || d.status) + exp;
    el.style.color = d.status === 'connected' ? '#3FB950' : d.status === 'error' ? '#F85149' : '';
}

function renderTakMasterSharing(d) {
    const el = document.getElementById('takm-sharing');
    if (!el) return;
    const list = d.sharing || [];
    if (!list.length) { el.textContent = 'None. An agency admin switches sharing on in the agency\'s TAK settings.'; return; }
    el.innerHTML = list.map(a => `<div>${escapeHtml(a.name || a.agency_id)}${a.home
        ? ' <span style="color:#8B949E;">· home agency (always takes part)</span>' : ''}${a.same_server
        ? ' <span style="color:#8B949E;">· own TAK connection goes to this same server (sent once)</span>' : ''}</div>`).join('');
}

// The home agency selector: the agencies, with the one in effect selected.
function renderTakMasterHome(d) {
    const row = document.getElementById('takm-home-row');
    if (!row) return;
    row.style.display = d.configured ? '' : 'none';
    const sel = document.getElementById('takm-home');
    const eff = d.effective_home_agency || '';
    sel.innerHTML = (d.agencies || []).map(a => `<option value="${escapeHtml(a.id)}">${escapeHtml(a.name || a.id)}</option>`).join('');
    sel.value = eff;
    const name = ((d.agencies || []).find(a => a.id === eff) || {}).name || eff;
    document.getElementById('takm-home-state').textContent = eff
        ? 'In effect: ' + name + (d.home_agency_how === 'fallback' ? ' (not chosen yet: the default agency, or the first one)' : '')
        : 'No agencies';
}

function saveTakMasterHome() {
    const sel = document.getElementById('takm-home');
    sel.disabled = true;
    fetch('/api/tak-master/home', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ agency_id: sel.value }) })
        .then(r => r.json())
        .then(d => {
            if (d.error) { showStatus('takm-status-msg', d.error, 'error'); fetchTakMaster(); return; }
            renderTakMasterHome(d);
            renderTakMasterSharing(d);
            showStatus('takm-status-msg', 'Home agency saved', 'success');
            fetchTak();
        })
        .catch(err => showStatus('takm-status-msg', 'Failed: ' + err.message, 'error'))
        .finally(() => { sel.disabled = false; });
}

function fetchTakMaster() {
    const host = document.getElementById('takm-host');
    if (!host || currentRole !== 'super_admin') return;
    fetch('/api/tak-master')
        .then(r => r.json())
        .then(d => {
            if (d.error && d.configured === undefined) { /* a connection error is shown in the status below */ showStatus('takm-status-msg', d.error, 'error'); return; }
            host.value = d.host || '';
            document.getElementById('takm-stream-port').value = d.stream_port || 8089;
            document.getElementById('takm-enroll-port').value = d.enroll_port || 8446;
            document.getElementById('takm-api-port').value = d.api_port || 8443;
            document.getElementById('takm-username').value = d.username || '';
            document.getElementById('takm-password').value = '';
            document.getElementById('takm-password').placeholder = d.enrolled ? 'only to re-enroll' : 'needed to enroll';
            document.getElementById('takm-callsign').value = d.callsign || 'MeshRelay';
            const color = document.getElementById('takm-color');
            color.innerHTML = (d.colors || []).map(c => `<option value="${escapeHtml(c)}">${escapeHtml(c)}</option>`).join('');
            color.value = d.color || 'Cyan';
            document.getElementById('takm-enabled').checked = d.configured ? !!d.enabled : true;
            const gs = document.getElementById('takm-groups-section');
            gs.style.display = d.enrolled ? 'block' : 'none';
            if (d.enrolled && d.status === 'connected') loadTakMasterGroups();
            else if (d.enrolled) document.getElementById('takm-groups-list').innerHTML =
                '<span style="color:#8B949E;font-size:12px;">Groups load once the connection is up.</span>';
            renderTakMasterState(d);
            renderTakTrust(d, 'takm-trust', 'master');
            renderTakMasterSharing(d);
            renderTakMasterHome(d);
        })
        .catch(err => showStatus('takm-status-msg', 'Failed to load: ' + err.message, 'error'));
}

function saveTakMaster(trustFingerprint) {
    const body = {
        host: document.getElementById('takm-host').value.trim(),
        stream_port: parseInt(document.getElementById('takm-stream-port').value, 10) || 8089,
        enroll_port: parseInt(document.getElementById('takm-enroll-port').value, 10) || 8446,
        api_port: parseInt(document.getElementById('takm-api-port').value, 10) || 8443,
        username: document.getElementById('takm-username').value.trim(),
        password: document.getElementById('takm-password').value,
        callsign: document.getElementById('takm-callsign').value.trim(),
        color: document.getElementById('takm-color').value,
        enabled: document.getElementById('takm-enabled').checked,
    };
    if (trustFingerprint) body.trust_fingerprint = trustFingerprint;
    const btn = document.getElementById('takm-save-btn');
    btn.disabled = true; btn.textContent = body.password ? 'Enrolling…' : 'Saving…';
    fetch('/api/tak-master', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
        .then(r => r.json())
        .then(d => {
            if (d.needs_trust && d.certificate) {
                // Nothing has been sent yet: confirm the exact certificate,
                // then the password goes only to it (as for an agency link).
                const c = d.certificate;
                const fp = (c.fingerprint || '').toUpperCase().match(/.{1,2}/g).join(':');
                const okToTrust = confirm('Confirm the TAK server\'s certificate before your password is sent.\n\n'
                    + 'Server: ' + body.host + ':' + body.enroll_port + '\n'
                    + 'Issued to: ' + c.subject + '\nIssued by: ' + c.issuer + '\nExpires: ' + new Date(c.not_after).toLocaleDateString() + '\n\n'
                    + 'SHA-256 fingerprint:\n' + fp + '\n\n'
                    + 'If you can, compare the fingerprint with the TAK server administrator. Continue only if this is your TAK server.');
                if (okToTrust) { saveTakMaster(c.fingerprint); } else { showStatus('takm-status-msg', 'Not connected: certificate not confirmed', 'error'); }
                return;
            }
            if (d.error) { showStatus('takm-status-msg', d.error, 'error'); return; }
            document.getElementById('takm-password').value = '';
            renderTakMasterState(d);
            renderTakTrust(d, 'takm-trust', 'master');
            renderTakMasterSharing(d);
            renderTakMasterHome(d);
            showStatus('takm-status-msg', d.status === 'connected' ? 'Connected to the master TAK Server' : 'Saved', d.status === 'error' ? 'error' : 'success');
            setTimeout(() => { fetchTakMaster(); fetchTak(); }, 4000);
        })
        .catch(err => showStatus('takm-status-msg', 'Failed: ' + err.message, 'error'))
        .finally(() => { btn.disabled = false; btn.textContent = 'Save & Connect'; });
}

function removeTakMaster() {
    if (!confirm('Disconnect from the master TAK Server and forget its certificate? Markers and alerts it carries are withdrawn.')) return;
    fetch('/api/tak-master', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ remove: true }) })
        .then(r => r.json())
        .then(d => {
            if (d.error) { showStatus('takm-status-msg', d.error, 'error'); return; }
            fetchTakMaster(); fetchTak();
            showStatus('takm-status-msg', 'Master TAK connection removed', 'success');
        })
        .catch(err => showStatus('takm-status-msg', 'Failed: ' + err.message, 'error'));
}

function loadTakMasterGroups() {
    const list = document.getElementById('takm-groups-list');
    list.innerHTML = '<span style="color:#8B949E;font-size:12px;">Loading…</span>';
    const latest = latestLoad('tak-master-groups');
    fetch('/api/tak-master/groups')
        .then(r => r.json())
        .then(d => {
            if (!latest()) return;
            if (d.error) { list.innerHTML = `<span style="color:#F85149;font-size:12px;">${escapeHtml(d.error)}</span>`; return; }
            const groups = d.groups || [];
            if (!groups.length) { list.innerHTML = '<span style="color:#8B949E;font-size:12px;">This TAK account is not in any groups.</span>'; return; }
            renderTakGroupRows(list, groups);
        })
        .catch(err => { if (latest()) list.innerHTML = `<span style="color:#F85149;font-size:12px;">${escapeHtml(err.message)}</span>`; });
}

function saveTakMasterGroups() {
    const body = takGroupChoice('takm-groups-list');
    const btn = document.getElementById('takm-groups-save');
    btn.disabled = true;
    fetch('/api/tak-master/groups', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
        .then(r => r.json())
        .then(d => {
            if (d.error) { showStatus('takm-status-msg', d.error, 'error'); return; }
            showStatus('takm-status-msg', `The master connection listens to ${body.groups.join(', ')} and sends to ${body.send_groups.join(', ')}`, 'success');
            loadTakMasterGroups();
        })
        .catch(err => showStatus('takm-status-msg', 'Failed: ' + err.message, 'error'))
        .finally(() => { btn.disabled = false; });
}

function saveTak(trustFingerprint) {
    const body = {
        host: document.getElementById('tak-host').value.trim(),
        stream_port: parseInt(document.getElementById('tak-stream-port').value, 10) || 8089,
        enroll_port: parseInt(document.getElementById('tak-enroll-port').value, 10) || 8446,
        api_port: parseInt(document.getElementById('tak-api-port').value, 10) || 8443,
        username: document.getElementById('tak-username').value.trim(),
        password: document.getElementById('tak-password').value,
        callsign: document.getElementById('tak-callsign').value.trim(),
        enabled: document.getElementById('tak-enabled').checked,
    };
    const agency = takAgencyId();
    if (agency) body.agency_id = agency;
    const btn = document.getElementById('tak-save-btn');
    btn.disabled = true; btn.textContent = body.password ? 'Enrolling…' : 'Saving…';
    if (trustFingerprint) body.trust_fingerprint = trustFingerprint;
    fetch('/api/my-agency/tak', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
        .then(r => r.json())
        .then(d => {
            if (d.needs_trust && d.certificate) {
                // The TAK server's certificate is not publicly trusted (normal
                // for TAK). Nothing has been sent yet: the admin confirms the
                // exact certificate, then the password goes only to it.
                const c = d.certificate;
                const fp = (c.fingerprint || '').toUpperCase().match(/.{1,2}/g).join(':');
                const okToTrust = confirm('Confirm the TAK server\'s certificate before your password is sent.\n\n'
                    + 'Server: ' + body.host + ':' + body.enroll_port + '\n'
                    + 'Issued to: ' + c.subject + '\nIssued by: ' + c.issuer + '\nExpires: ' + new Date(c.not_after).toLocaleDateString() + '\n\n'
                    + 'SHA-256 fingerprint:\n' + fp + '\n\n'
                    + 'If you can, compare the fingerprint with the TAK server administrator. Continue only if this is your TAK server.');
                if (okToTrust) { saveTak(c.fingerprint); } else { showStatus('tak-status-msg', 'Not connected: certificate not confirmed', 'error'); }
                return;
            }
            if (d.error) { showStatus('tak-status-msg', d.error, 'error'); return; }
            document.getElementById('tak-password').value = '';
            renderTakState(d);
            showStatus('tak-status-msg', d.status === 'connected' ? 'Connected to TAK Server' : 'Saved', d.status === 'error' ? 'error' : 'success');
            setTimeout(fetchTak, 4000);
        })
        .catch(err => showStatus('tak-status-msg', 'Failed: ' + err.message, 'error'))
        .finally(() => { btn.disabled = false; btn.textContent = 'Save & Connect'; });
}

function loadTakGroups() {
    const list = document.getElementById('tak-groups-list');
    const agency = takAgencyId();
    list.innerHTML = '<span style="color:#8B949E;font-size:12px;">Loading…</span>';
    const latest = latestLoad('tak-groups');
    fetch('/api/my-agency/tak/groups' + (agency ? '?agency=' + encodeURIComponent(agency) : ''))
        .then(r => r.json())
        .then(d => {
            if (!latest()) return;
            if (d.error) { list.innerHTML = `<span style="color:#F85149;font-size:12px;">${escapeHtml(d.error)}</span>`; return; }
            const groups = d.groups || [];
            if (!groups.length) { list.innerHTML = '<span style="color:#8B949E;font-size:12px;">This TAK account is not in any groups.</span>'; return; }
            renderTakGroupRows(list, groups);
        })
        .catch(err => { if (latest()) list.innerHTML = `<span style="color:#F85149;font-size:12px;">${escapeHtml(err.message)}</span>`; });
}

function saveTakGroups() {
    const body = takGroupChoice('tak-groups-list');
    const agency = takAgencyId();
    if (agency) body.agency_id = agency;
    const btn = document.getElementById('tak-groups-save');
    btn.disabled = true;
    fetch('/api/my-agency/tak/groups', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
        .then(r => r.json())
        .then(d => {
            if (d.error) { showStatus('tak-status-msg', d.error, 'error'); return; }
            showStatus('tak-status-msg', `Dispatch listens to ${body.groups.join(', ')} and sends to ${body.send_groups.join(', ')}`, 'success');
            loadTakGroups();
        })
        .catch(err => showStatus('tak-status-msg', 'Failed: ' + err.message, 'error'))
        .finally(() => { btn.disabled = false; });
}

function removeTak() {
    if (!confirm('Disconnect from the TAK Server and forget its certificate?')) return;
    const body = { remove: true };
    const agency = takAgencyId();
    if (agency) body.agency_id = agency;
    fetch('/api/my-agency/tak', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
        .then(r => r.json()).then(d => { renderTakState(d); fetchTak(); showStatus('tak-status-msg', 'TAK connection removed', 'success'); });
}

// --- Radio recording (Settings) ----------------------------------------------

function recordingAgencyId() {
    const sel = document.getElementById('recording-agency');
    return (currentRole === 'super_admin' && sel && sel.value) ? sel.value : '';
}

function fetchRecordingSetting() {
    const toggle = document.getElementById('recording-toggle');
    if (!toggle) return;
    const agency = recordingAgencyId();
    fetch('/api/my-agency/recording' + (agency ? '?agency=' + encodeURIComponent(agency) : ''))
        .then(r => r.json())
        .then(data => {
            if (data.error) { showStatus('recording-status', data.error, 'error'); return; }
            toggle.checked = !!data.enabled;
            document.getElementById('recording-retention').textContent = data.retention_days;
            const ri = document.getElementById('recording-retention-input');
            if (ri) {
                ri.value = data.agency_retention_days || '';
                ri.placeholder = data.server_retention_days;
                document.getElementById('recording-server-retention').textContent = data.server_retention_days;
            }
            const tr = document.getElementById('transcribe-toggle');
            if (tr) {
                tr.checked = !!data.transcribe;
                tr.disabled = !data.enabled || (!data.transcription_available && !data.transcribe);
                document.getElementById('transcribe-unavailable').style.display = data.transcription_available ? 'none' : 'inline';
                document.getElementById('transcribe-words-row').style.display = data.transcribe ? 'flex' : 'none';
                document.getElementById('transcribe-words').value = data.transcribe_words || '';
            }
        })
        .catch(err => showStatus('recording-status', 'Failed to load: ' + err.message, 'error'));
}

function saveRecordingSetting() {
    const toggle = document.getElementById('recording-toggle');
    const body = { enabled: toggle.checked };
    const agency = recordingAgencyId();
    if (agency) body.agency_id = agency;
    fetch('/api/my-agency/recording', {
        method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('recording-status', data.error, 'error'); fetchRecordingSetting(); return; }
        showStatus('recording-status', toggle.checked ? 'Radio traffic is being recorded' : 'Recording is off for this agency', 'success');
        fetchRecordingSetting();
    })
    .catch(err => { showStatus('recording-status', 'Failed to save: ' + err.message, 'error'); fetchRecordingSetting(); });
}

function putRecordingSetting(body, okMsg) {
    const agency = recordingAgencyId();
    if (agency) body.agency_id = agency;
    return fetch('/api/my-agency/recording', {
        method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('recording-status', data.error, 'error'); }
        else showStatus('recording-status', okMsg, 'success');
        fetchRecordingSetting();
    })
    .catch(err => { showStatus('recording-status', 'Failed to save: ' + err.message, 'error'); fetchRecordingSetting(); });
}

function saveRecordingRetention() {
    const raw = document.getElementById('recording-retention-input').value.trim();
    const days = raw === '' ? 0 : parseInt(raw, 10);
    if (raw !== '' && (!Number.isInteger(days) || days < 1 || days > 3650)) {
        showStatus('recording-status', 'Enter a number of days from 1 to 3650, or leave it blank for the server default', 'error');
        return;
    }
    if (days && !confirm(`Recordings older than ${days} days will be deleted now and from then on. Continue?`)) return;
    putRecordingSetting({ retention_days: days }, days ? `Recordings are kept for ${days} days` : 'Recordings use the server default');
}

function saveTranscribeSetting() {
    const on = document.getElementById('transcribe-toggle').checked;
    putRecordingSetting({ transcribe: on }, on ? 'Recordings will be transcribed' : 'Transcription is off for this agency');
}

function saveTranscribeWords() {
    putRecordingSetting({ transcribe_words: document.getElementById('transcribe-words').value }, 'Word list saved');
}

// --- Transcription engine (Settings, super admin) ----------------------------

let transcriptionPoll = null;
function fetchTranscription() {
    const sel = document.getElementById('transcription-model');
    if (!sel || currentRole !== 'super_admin') return;
    fetch('/api/transcription').then(r => r.json()).then(st => {
        if (st.error) return;
        const prev = sel.value;
        sel.innerHTML = st.models.map(m =>
            `<option value="${escapeHtml(m.name)}">${escapeHtml(m.label)} (${m.size_mb} MB download, ~${m.ram_mb} MB memory)</option>`).join('');
        sel.value = prev || st.model || 'base.en';
        const inst = st.install || {};
        const busy = !!inst.in_progress;
        const sum = document.getElementById('transcription-summary');
        if (st.installed) {
            const m = st.models.find(x => x.name === st.model);
            let speed = '';
            if (st.last_ms && st.last_audio_ms) speed = ` Last transmission: ${(st.last_audio_ms / 1000).toFixed(1)} s of audio in ${(st.last_ms / 1000).toFixed(1)} s.`;
            sum.innerHTML = `<strong>Installed</strong> — model ${escapeHtml(m ? m.label : st.model)}, ${st.threads} of ${st.cpus} CPU cores (${escapeHtml(st.arch)}).
                Since the server started: ${st.transcribed} transcribed, ${st.no_speech} without speech, ${st.failed} failed${st.queue ? ', ' + st.queue + ' waiting' : ''}.${speed}`;
        } else {
            sum.textContent = `Not installed. Choose a model and press Install (${st.cpus} CPU cores, ${st.arch}). Base suits most servers; Tiny for a Raspberry Pi or a busy server.`;
        }
        document.getElementById('transcription-install-btn').textContent = st.installed ? 'Change model' : 'Install';
        document.getElementById('transcription-install-btn').disabled = busy;
        document.getElementById('transcription-remove-btn').style.display = st.installed && !busy ? '' : 'none';
        const prog = document.getElementById('transcription-progress');
        prog.style.display = (busy || inst.stage === 'error') ? 'block' : 'none';
        document.getElementById('transcription-progress-bar').style.width = (inst.progress || 0) + '%';
        document.getElementById('transcription-stage').textContent = inst.error ? 'Failed: ' + inst.error : (inst.message || '');
        clearTimeout(transcriptionPoll);
        if (busy) transcriptionPoll = setTimeout(fetchTranscription, 1000);
        else if (inst.stage === 'done') { showStatus('transcription-status-msg', inst.message, 'success'); fetchRecordingSetting(); }
    }).catch(() => {});
}

function installTranscription() {
    const model = document.getElementById('transcription-model').value;
    fetch('/api/transcription/install', {
        method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ model })
    }).then(r => r.json()).then(d => {
        if (d.error) showStatus('transcription-status-msg', d.error, 'error');
        fetchTranscription();
    }).catch(err => showStatus('transcription-status-msg', 'Failed: ' + err.message, 'error'));
}

function removeTranscription() {
    if (!confirm('Remove speech recognition from this server? Transcripts already made are kept; new recordings will not be transcribed until it is installed again.')) return;
    fetch('/api/transcription/remove', { method: 'POST' }).then(r => r.json()).then(d => {
        if (d.error) showStatus('transcription-status-msg', d.error, 'error');
        else showStatus('transcription-status-msg', 'Transcription removed', 'success');
        fetchTranscription();
        fetchRecordingSetting();
    });
}

// --- Guest invites from the app (Settings) ---------------------------------

function guestInvitesAgencyId() {
    const sel = document.getElementById('guest-invites-agency');
    return (currentRole === 'super_admin' && sel && sel.value) ? sel.value : '';
}

function fetchGuestInvites() {
    const toggle = document.getElementById('guest-invites-toggle');
    if (!toggle) return;
    const agency = guestInvitesAgencyId();
    fetch('/api/my-agency/guest-invites' + (agency ? '?agency=' + encodeURIComponent(agency) : ''))
        .then(r => r.json())
        .then(data => {
            if (data.error) { showStatus('guest-invites-status', data.error, 'error'); return; }
            toggle.checked = !!data.enabled;
            const count = document.getElementById('guest-invites-count');
            if (count) count.textContent = data.active_guests
                ? `Active guests right now: ${data.active_guests}.` : '';
        })
        .catch(err => showStatus('guest-invites-status', 'Failed to load: ' + err.message, 'error'));
}

function saveGuestInvites() {
    const toggle = document.getElementById('guest-invites-toggle');
    const body = { enabled: toggle.checked };
    const agency = guestInvitesAgencyId();
    if (agency) body.agency_id = agency;
    fetch('/api/my-agency/guest-invites', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('guest-invites-status', data.error, 'error'); fetchGuestInvites(); return; }
        showStatus('guest-invites-status', toggle.checked
            ? 'Members can invite guests from the app'
            : 'Guest invites are off (existing guests keep access until they expire)', 'success');
    })
    .catch(err => { showStatus('guest-invites-status', 'Failed to save: ' + err.message, 'error'); fetchGuestInvites(); });
}

function floorControlAgencyQuery() {
    const sel = document.getElementById('floor-control-agency');
    return (currentRole === 'super_admin' && sel && sel.value) ? '?agency=' + encodeURIComponent(sel.value) : '';
}

// Policy value <-> API fields.
function floorPolicyOf(data) {
    if (!data.floor_control) return 'open';
    return data.queue_when_busy ? 'queue' : 'busy';
}
function floorPolicyBody(policy) {
    return { floor_control: policy !== 'open', queue_when_busy: policy === 'queue' };
}
const FLOOR_POLICY_TEXT = {
    open: 'Open PTT: simultaneous talkers are mixed together',
    busy: 'Busy tone: one talker per channel, a second press is refused',
    queue: 'Queue and replay: a second talker is recorded and played after the current one'
};

function fetchFloorControl() {
    const sel = document.getElementById('floor-control-policy');
    if (!sel) return;
    fetch('/api/my-agency/floor-control' + floorControlAgencyQuery())
        .then(r => r.json())
        .then(data => {
            if (data.error) { showStatus('floor-control-status', data.error, 'error'); return; }
            sel.value = floorPolicyOf(data);
            sel.disabled = !!data.from_config;
            if (data.from_config) {
                showStatus('floor-control-status',
                    'Set by floor_control_agencies in the server config file; remove it there to control it here.', 'error');
            }
        })
        .catch(err => showStatus('floor-control-status', 'Failed to load: ' + err.message, 'error'));
}

function saveFloorControl() {
    const sel = document.getElementById('floor-control-policy');
    const agencySel = document.getElementById('floor-control-agency');
    const body = floorPolicyBody(sel.value);
    if (currentRole === 'super_admin' && agencySel && agencySel.value) body.agency_id = agencySel.value;
    fetch('/api/my-agency/floor-control', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('floor-control-status', data.error, 'error'); fetchFloorControl(); return; }
        showStatus('floor-control-status', FLOOR_POLICY_TEXT[sel.value], 'success');
    })
    .catch(err => { showStatus('floor-control-status', 'Failed to save: ' + err.message, 'error'); fetchFloorControl(); });
}

// Agencies table policy select (super admin).
function setAgencyFloorControl(agencyId, policy, el) {
    const body = floorPolicyBody(policy);
    body.agency_id = agencyId;
    fetch('/api/my-agency/floor-control', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('agency-status', data.error, 'error'); fetchAgencies(); return; }
        showStatus('agency-status', `${agencyId}: ${FLOOR_POLICY_TEXT[policy]}`, 'success');
    })
    .catch(err => { showStatus('agency-status', 'Failed to save: ' + err.message, 'error'); fetchAgencies(); });
}

// Connect to WebSocket
function connectWebSocket() {
    const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
    const wsUrl = `${protocol}//${window.location.host}/ws`
        + (currentAgencyId ? `?session_agency=${encodeURIComponent(currentAgencyId)}` : '');

    ws = new WebSocket(wsUrl);

    ws.onopen = () => {
        console.log('WebSocket connected');
        updateConnectionStatus(true);
        addLog('Connected to server', 'success');
        reconnectAttempts = 0;

        if (reconnectInterval) {
            clearInterval(reconnectInterval);
            reconnectInterval = null;
        }
    };

    ws.onmessage = (event) => {
        const message = JSON.parse(event.data);
        if (message.type === 'update') {
            updateDashboard(message.data);
            maCheckRevision(message.data);
        }
    };

    ws.onclose = () => {
        console.log('WebSocket disconnected');
        updateConnectionStatus(false);
        addLog('Disconnected from server', 'warning');

        // The server refuses /ws until a forced password change is done:
        // don't retry (and never reload, which would wipe the form) while it
        // is showing. changeAdminPassword() reconnects afterwards.
        if (forcedPasswordChangeShowing()) {
            stopReconnecting();
            return;
        }

        reloadIfAgencyChanged();

        // Attempt to reconnect every 3 seconds, reload page after 5 failures
        if (!reconnectInterval) {
            reconnectInterval = setInterval(() => {
                if (forcedPasswordChangeShowing()) {
                    stopReconnecting();
                    return;
                }
                reconnectAttempts++;
                if (reconnectAttempts > 5) {
                    clearInterval(reconnectInterval);
                    reconnectInterval = null;
                    location.reload();
                    return;
                }
                connectWebSocket();
            }, 3000);
        }
    };

    ws.onerror = (error) => {
        console.error('WebSocket error:', error);
        addLog('Connection error', 'error');
    };
}

function stopReconnecting() {
    if (reconnectInterval) {
        clearInterval(reconnectInterval);
        reconnectInterval = null;
    }
    reconnectAttempts = 0;
}

// Update connection status indicator
function updateConnectionStatus(connected) {
    const indicator = document.getElementById('status-indicator');
    const text = document.getElementById('status-text');

    if (connected) {
        indicator.classList.add('connected');
        text.textContent = 'Connected';
    } else {
        indicator.classList.remove('connected');
        text.textContent = 'Disconnected';
    }
    const mb = document.getElementById('mobile-bar-status');
    if (mb) { mb.classList.toggle('connected', connected); mb.classList.toggle('disconnected', !connected); }
}

// Update all dashboard elements
function updateDashboard(data) {
    // For agency admins, filter WebSocket data to their agency only
    if (currentRole === 'agency_admin' && currentAgencyId) {
        if (data.clients) {
            data.clients = data.clients.filter(c => c.agency_id === currentAgencyId);
        }
        if (data.channels) {
            data.channels = data.channels.filter(c => c.agency_id === currentAgencyId);
        }
        if (data.stats) {
            data.stats.total_clients = data.clients ? data.clients.length : 0;
        }
        if (data.activity) {
            data.activity = data.activity.filter(e => e.agency_id === currentAgencyId);
        }
    }
    connectedClients = data.clients || [];
    lastStats = data.stats || {};
    updateStats(data.stats);
    updateChannels(data.channels);
    updateClients(data.clients);
    updateUsersPageStats();
    const ocm = document.getElementById('onlineClientsModal');
    if (ocm && ocm.classList.contains('active')) renderOnlineClientsModal();

    // Network activity chart
    if (data.network_timeseries) {
        updateNetworkChart(data.network_timeseries);
    }

    // System health from server
    if (data.health) {
        updateHealthFromServer(data.health);
    }

    // Activity feed
    if (data.activity) {
        updateActivityFeed(data.activity);
        updateActivityChart(data.activity);
    }
}

// Update statistics cards
function updateStats(stats) {
    document.getElementById('total-clients').textContent = stats.total_clients || 0;
    updateCapacity(stats);
    document.getElementById('uptime').textContent = formatUptime(stats.uptime_seconds || 0);
    document.getElementById('packets-sent').textContent = formatNumber(stats.packets_sent || 0);
    document.getElementById('packets-received').textContent = formatNumber(stats.packets_received || 0);
}

// Update channels list
function updateChannels(channels) {
    const channelList = document.getElementById('channel-list');
    const topCount = document.getElementById('top-channels-count');

    // Sort channels by ID
    if (channels) channels.sort((a, b) => a.id - b.id);

    // Only show channels with clients
    const activeChannels = channels ? channels.filter(ch => ch.client_count > 0) : [];

    // Update top info count
    if (topCount) topCount.textContent = activeChannels.length;

    if (activeChannels.length === 0) {
        channelList.innerHTML = '<div class="empty-state"><div class="empty-state-icon">&#x1F4E1;</div><div>No active channels</div></div>';
        return;
    }

    channelList.innerHTML = activeChannels.map(channel => {
        const agencyLabel = currentRole === 'super_admin' && channel.agency_id ? ` <span class="agency-badge">${escapeHtml(channel.agency_id)}</span>` : '';
        return `
            <div class="channel-item">
                <div class="channel-name">${escapeHtml(channel.label || ('Channel ' + channel.id))}${agencyLabel}</div>
                <div class="channel-count">${escapeHtml(channel.client_count)} ${channel.client_count === 1 ? 'client' : 'clients'}</div>
            </div>
        `;
    }).join('');
}

// Update clients list
// "Secure" = the phone verifies this server and every packet is encrypted
// and checked. Every phone signs in that way (the older sign-in protocol was
// removed from the server); older servers also showed "Older protocol".
function protocolBadge(c) {
    if (c.console || !c.secure) return '';
    return ' <span class="guest-badge" style="background:rgba(63,185,80,0.15);color:#3FB950;border-color:rgba(63,185,80,0.35)" title="Secure protocol: the phone verifies this server and every packet is encrypted and checked">Secure</span>';
}

// The server's identity key: put in every enrollment QR so a phone knows the
// real server from its first connection.
let serverIdentity = null;
function fetchServerIdentity() {
    return fetch('/api/server-identity').then(r => r.ok ? r.json() : null)
        .then(d => { if (d && d.public_key) serverIdentity = d; return serverIdentity; })
        .catch(() => null);
}

function updateClients(clients) {
    const clientList = document.getElementById('client-list');
    const topCount = document.getElementById('top-clients-count');

    if (topCount) topCount.textContent = clients ? clients.length : 0;

    if (!clients || clients.length === 0) {
        clientList.innerHTML = '<div class="empty-state"><div class="empty-state-icon">&#x1F465;</div><div>No connected clients</div></div>';
        return;
    }

    // Sort clients by connection time (newest first)
    clients.sort((a, b) => new Date(b.connected_at) - new Date(a.connected_at));

    clientList.innerHTML = clients.map(client => {
        const connectedTime = timeSince(new Date(client.connected_at));
        const agencyLabel = currentRole === 'super_admin' && client.agency_id ? ` <span class="agency-badge">${escapeHtml(client.agency_id)}</span>` : '';
        return `
            <div class="client-item">
                <div class="client-username">
                    ${escapeHtml(client.username)}${agencyLabel}
                    <span class="client-channel">${client.channel < 0 ? 'No channel' : 'Ch ' + escapeHtml(client.channel)}</span>${protocolBadge(client)}
                </div>
                <div class="client-info">
                    Connected ${escapeHtml(connectedTime)}
                </div>
            </div>
        `;
    }).join('');
}

// Add log entry
function addLog(message, type = 'info') {
    const logContainer = document.getElementById('log-container');
    const time = new Date().toLocaleTimeString();

    const logEntry = document.createElement('div');
    logEntry.className = `log-entry ${type}`;
    logEntry.innerHTML = `<span class="log-time">${time}</span>${escapeHtml(message)}`;

    logContainer.appendChild(logEntry);
    logContainer.scrollTop = logContainer.scrollHeight;

    // Keep only last 100 log entries
    while (logContainer.children.length > 100) {
        logContainer.removeChild(logContainer.firstChild);
    }
}

// Helper Functions

function formatUptime(seconds) {
    const hours = Math.floor(seconds / 3600);
    const minutes = Math.floor((seconds % 3600) / 60);

    if (hours > 0) {
        return `${hours}h ${minutes}m`;
    } else {
        return `${minutes}m`;
    }
}

function formatNumber(num) {
    if (num >= 1000000) {
        return (num / 1000000).toFixed(1) + 'M';
    } else if (num >= 1000) {
        return (num / 1000).toFixed(1) + 'K';
    } else {
        return num.toString();
    }
}

function timeSince(date) {
    const seconds = Math.floor((new Date() - date) / 1000);

    const intervals = {
        year: 31536000,
        month: 2592000,
        week: 604800,
        day: 86400,
        hour: 3600,
        minute: 60
    };

    for (const [name, secondsInInterval] of Object.entries(intervals)) {
        const interval = Math.floor(seconds / secondsInInterval);
        if (interval >= 1) {
            return `${interval} ${name}${interval !== 1 ? 's' : ''} ago`;
        }
    }

    return 'just now';
}

// Escape text for HTML element content AND attribute values (both quote
// styles). The old textContent/innerHTML trick left " and ' alone, so a name
// could break out of an attribute.
function escapeHtml(text) {
    return String(text == null ? '' : text)
        .replace(/&/g, '&amp;')
        .replace(/</g, '&lt;')
        .replace(/>/g, '&gt;')
        .replace(/"/g, '&quot;')
        .replace(/'/g, '&#39;');
}

// Encode a value as a JavaScript literal for an inline handler written in a
// DOUBLE-quoted attribute, e.g. onclick="fn(${jsArg(name)})". JSON.stringify
// produces a valid JS literal; escapeAttr then protects the attribute. The
// browser decodes the entities before running the handler, so the function
// receives the original value exactly. Never wrap the result in quotes, and
// never use it inside a single-quoted attribute.
function jsArg(v) {
    return escapeAttr(JSON.stringify(v === undefined ? null : v));
}

// Avatar color based on username hash
const avatarColors = ['#1F6FEB', '#3B82F6', '#10B981', '#F59E0B', '#EC4899', '#06B6D4'];

function getAvatarColor(username) {
    let hash = 0;
    for (let i = 0; i < username.length; i++) {
        hash = username.charCodeAt(i) + ((hash << 5) - hash);
    }
    return avatarColors[Math.abs(hash) % avatarColors.length];
}

// Online = a live connection signed in with this ACCOUNT. The callsign a phone
// joins under can differ from its login account (login "Unit1", callsign
// "Medic4"), so match the connection's account, not just its callsign.
function isUserOnline(user) {
    if (typeof user === 'string') user = { username: user };
    return connectedClients.some(c =>
        (c.account || c.username) === user.username &&
        (!user.agency_id || !c.agency_id || c.agency_id === user.agency_id));
}

// --- Users table: sort, group, filter --------------------------------------
// Column headers sort (click again to reverse); "Group by" stacks users under
// headers (online/offline, agency, role, guests) that can be collapsed; the
// stat cards filter (all / online / offline / new). Choices are remembered.

function loadPref(key, fallback) {
    try { const v = localStorage.getItem(key); return v === null ? fallback : JSON.parse(v); } catch (e) { return fallback; }
}
function savePref(key, value) {
    try { localStorage.setItem(key, JSON.stringify(value)); } catch (e) {}
}

let usersSort = loadPref('usersSortV2', { key: 'name', dir: 1 });
let usersGroup = loadPref('usersGroup', 'none');
let usersFilter = 'all';               // per visit: all | online | offline | new
const collapsedUserGroups = new Set();

const USER_SORT_DEFAULT_DIR = { last_login: -1, created: -1, status: -1 };

function sortUsersBy(key) {
    if (usersSort.key === key) usersSort = { key, dir: -usersSort.dir };
    else usersSort = { key, dir: USER_SORT_DEFAULT_DIR[key] || 1 };
    savePref('usersSortV2', usersSort);
    currentUsersPage = 1;
    renderUsersPage();
}

function setUsersGroup(value) {
    usersGroup = value;
    savePref('usersGroup', value);
    collapsedUserGroups.clear();
    currentUsersPage = 1;
    renderUsersPage();
}

function setUsersFilter(value) {
    usersFilter = (usersFilter === value) ? 'all' : value;
    currentUsersPage = 1;
    renderUsersPage();
}

function toggleUserGroup(id) {
    if (collapsedUserGroups.has(id)) collapsedUserGroups.delete(id); else collapsedUserGroups.add(id);
    renderUsersPage();
}

function userTime(v) { const n = v ? Date.parse(v) : NaN; return isNaN(n) ? 0 : n; }
function userLabel(u) { return (u.name || u.username || '').toLowerCase(); }
const ROLE_ORDER = { super_admin: 0, admin: 1, dispatch: 2, user: 3 };

function sortUsers(list) {
    const { key, dir } = usersSort;
    const cmpText = (x, y) => x.localeCompare(y, undefined, { sensitivity: 'base', numeric: true });
    const value = {
        name: u => userLabel(u),
        username: u => (u.username || '').toLowerCase(),
        status: u => (isUserOnline(u) ? 1 : 0),
        agency: u => (u.agency_id || 'default').toLowerCase(),
        role: u => ROLE_ORDER[shownRole(u)] ?? 9,
        last_login: u => (isUserOnline(u) ? Date.now() + 1 : userTime(u.last_login)),
        created: u => userTime(u.created_at),
    }[key] || (u => userLabel(u));
    return list.slice().sort((a, b) => {
        const va = value(a), vb = value(b);
        const c = (typeof va === 'string') ? cmpText(va, vb) : (va - vb);
        return (c * dir) || cmpText(userLabel(a), userLabel(b));
    });
}

// The role the Users page shows: a directory person chosen as a dispatcher
// (sso_dispatch.go) has the account role "user" and the console.
function shownRole(u) {
    return u.sso_dispatch ? 'dispatch' : (u.role || 'user');
}

// Group key + label for the current grouping, or null when not grouping.
function userGroupOf(u) {
    switch (usersGroup) {
        case 'status': return isUserOnline(u) ? { id: 'online', label: 'Online', order: 0 } : { id: 'offline', label: 'Offline', order: 1 };
        case 'agency': {
            const a = u.agency_id || 'default';
            const ag = (typeof agenciesList !== 'undefined' && agenciesList || []).find(x => x.id === a);
            return { id: 'agency:' + a, label: ag && ag.name && ag.name !== a ? `${ag.name} (${a})` : a, order: a.toLowerCase() };
        }
        case 'role': {
            const r = shownRole(u);
            const names = { super_admin: 'Super Admins', admin: 'Admins', dispatch: 'Dispatch', user: 'Users' };
            return { id: 'role:' + r, label: names[r] || r, order: ROLE_ORDER[r] ?? 9 };
        }
        case 'guest': return u.guest_expires_at ? { id: 'guest', label: 'Guests', order: 1 } : { id: 'member', label: 'Members', order: 0 };
        default: return null;
    }
}

// --- Online clients popup ---------------------------------------------------

function showOnlineClientsModal() {
    renderOnlineClientsModal();
    showModal('onlineClientsModal');
}

function renderOnlineClientsModal() {
    const list = document.getElementById('online-clients-list');
    const count = document.getElementById('online-clients-count');
    if (!list) return;
    const clients = (connectedClients || []).slice()
        .sort((a, b) => (a.username || '').localeCompare(b.username || '', undefined, { sensitivity: 'base' }));
    if (count) count.textContent = `(${clients.length})`;
    if (clients.length === 0) {
        list.innerHTML = '<div class="empty-state"><div>No one is connected</div></div>';
        return;
    }
    list.innerHTML = clients.map(c => {
        const agency = currentRole === 'super_admin' && c.agency_id ? ` <span class="agency-badge">${escapeHtml(c.agency_id)}</span>` : '';
        const account = c.account && c.account !== c.username ? ` · signed in as <strong>${escapeHtml(c.account)}</strong>` : '';
        const since = c.connected_at ? timeSince(new Date(c.connected_at)) : '';
        return `
            <div class="client-item">
                <div class="client-username">${statusDotHtml(true)} ${escapeHtml(c.username)}${agency}
                    <span class="client-channel">${c.channel < 0 ? 'No channel' : 'Ch ' + escapeHtml(String(c.channel))}</span>${protocolBadge(c)}</div>
                <div class="client-info">${since ? 'Connected ' + escapeHtml(since) : ''}${account}</div>
            </div>`;
    }).join('');
}

function statusDotHtml(online) {
    return online ? '<span class="status-dot-online"></span>' : '<span class="status-dot-offline"></span>';
}

function filterUsersTable() {
    currentUsersPage = 1;
    renderUsersPage();
}

// (Top Info tabs removed — now side-by-side columns)

// --- Modal Management ---

function showModal(id) {
    document.getElementById(id).classList.add('active');
}

function closeModal(id) {
    document.getElementById(id).classList.remove('active');
}

// Close modal on backdrop click (except forced password change — that one is non-dismissible)
document.addEventListener('click', (e) => {
    if (e.target.classList.contains('modal') && e.target.id !== 'changeAdminPasswordModal') {
        e.target.classList.remove('active');
    }
});

// --- Status Messages ---

function showStatus(elementId, message, type) {
    const el = document.getElementById(elementId);
    if (!el) return;
    el.textContent = message;
    el.className = `status-message ${type}`;
    el.style.display = 'block';

    // Auto-hide after 5 seconds
    setTimeout(() => {
        el.style.display = 'none';
    }, 5000);
}

// --- User Management ---

function fetchUsers() {
    let url = '/api/users';
    if (currentRole === 'super_admin') {
        const filter = document.getElementById('users-agency-filter');
        if (filter && filter.value) {
            url += '?agency=' + encodeURIComponent(filter.value);
        }
    }
    const latest = latestLoad('users');
    fetch(url)
        .then(r => r.json())
        .then(users => {
            if (!latest()) return;
            allUsers = users || [];
            currentUsersPage = 1;
            renderUsersPage();
        })
        .catch(err => console.error('Error fetching users:', err));
}

function getFilteredUsers() {
    const query = (document.getElementById('users-search').value || '').toLowerCase();
    const weekAgo = Date.now() - 7 * 86400000;
    let list = allUsers;
    if (usersFilter === 'online') list = list.filter(u => isUserOnline(u));
    else if (usersFilter === 'offline') list = list.filter(u => !isUserOnline(u));
    else if (usersFilter === 'new') list = list.filter(u => userTime(u.created_at) > weekAgo);
    else if (usersFilter === 'disabled') list = list.filter(u => u.disabled);
    if (query) list = list.filter(u => u.username.toLowerCase().includes(query) || (u.name || '').toLowerCase().includes(query) || (u.agency_id || '').toLowerCase().includes(query));
    return sortUsers(list);
}

// Rows to show: users, with group headers in front of each group when grouping.
function getUserTableItems() {
    const users = getFilteredUsers();
    if (usersGroup === 'none') return users.map(u => ({ type: 'user', user: u }));
    const groups = new Map();
    for (const u of users) {
        const g = userGroupOf(u);
        if (!groups.has(g.id)) groups.set(g.id, { ...g, users: [] });
        groups.get(g.id).users.push(u);
    }
    const ordered = [...groups.values()].sort((x, y) =>
        typeof x.order === 'string' ? x.order.localeCompare(y.order) : x.order - y.order);
    const items = [];
    for (const g of ordered) {
        const collapsed = collapsedUserGroups.has(g.id);
        const online = g.users.filter(u => isUserOnline(u)).length;
        items.push({ type: 'group', group: g, collapsed, online });
        if (!collapsed) g.users.forEach(u => items.push({ type: 'user', user: u }));
    }
    return items;
}

function renderUsersPage() {
    const groupSel = document.getElementById('users-group');
    if (groupSel && groupSel.value !== usersGroup) groupSel.value = usersGroup;
    const items = getUserTableItems();
    const total = items.length;
    const totalPages = Math.max(1, Math.ceil(total / USERS_PER_PAGE));

    if (currentUsersPage > totalPages) currentUsersPage = totalPages;

    const start = (currentUsersPage - 1) * USERS_PER_PAGE;
    let pageItems = items.slice(start, start + USERS_PER_PAGE);
    // A page that starts mid-group repeats that group's header.
    if (pageItems.length && pageItems[0].type === 'user' && usersGroup !== 'none') {
        for (let i = start - 1; i >= 0; i--) {
            if (items[i].type === 'group') { pageItems = [{ ...items[i], continued: true }, ...pageItems]; break; }
        }
    }

    renderUsersHeader();
    renderUsersTable(pageItems);
    renderPagination(getFilteredUsers().length, totalPages, total);
    updateUsersPageStats();
}

// Sort arrows on the clickable headers.
function renderUsersHeader() {
    document.querySelectorAll('#users-data-table th[data-sort]').forEach(th => {
        const key = th.getAttribute('data-sort');
        const arrow = th.querySelector('.sort-arrow');
        const active = usersSort.key === key;
        th.classList.toggle('sorted', active);
        if (arrow) arrow.textContent = active ? (usersSort.dir > 0 ? '▲' : '▼') : '';
    });
}

function shortDateTime(v) {
    const d = new Date(v);
    if (isNaN(d)) return '';
    return d.toLocaleDateString(undefined, { month: 'short', day: 'numeric', year: 'numeric' });
}

function renderUsersTable(items) {
    const users = items;
    const tbody = document.getElementById('users-table-body');
    const emptyState = document.getElementById('users-empty');
    const table = document.getElementById('users-data-table');
    const pagination = document.getElementById('users-pagination');

    if (!allUsers || allUsers.length === 0) {
        tbody.innerHTML = '';
        if (table) table.style.display = 'none';
        if (pagination) pagination.style.display = 'none';
        emptyState.style.display = 'block';
        return;
    }

    if (table) table.style.display = 'table';
    emptyState.style.display = 'none';

    if (!users || users.length === 0) {
        tbody.innerHTML = '<tr><td colspan="10" style="text-align: center; color: #8B949E; padding: 30px;">No matching users</td></tr>';
        return;
    }

    // The directory callsign column: only when the directory manages
    // accounts here.
    const anyDir = allUsers.some(u => u.directory === true);
    const dirCsTh = document.getElementById('users-dircs-th');
    if (dirCsTh) dirCsTh.style.display = anyDir ? '' : 'none';
    const colCount = Array.from(document.querySelectorAll('#users-data-table thead th')).filter(th => th.style.display !== 'none').length -
        (currentRole === 'super_admin' ? 0 : 1);
    tbody.innerHTML = users.map(item => {
        if (item.type === 'group') {
            const g = item.group;
            const n = g.users.length;
            return `
            <tr class="user-group-row" onclick="toggleUserGroup(${jsArg(g.id)})">
                <td colspan="${colCount}">
                    <span class="group-caret">${item.collapsed ? '▸' : '▾'}</span>
                    <span class="group-label">${escapeHtml(g.label)}</span>
                    <span class="group-count">${n} ${n === 1 ? 'user' : 'users'}${usersGroup !== 'status' ? ` · ${item.online} online` : ''}${item.continued ? ' (continued)' : ''}</span>
                </td>
            </tr>`;
        }
        const user = item.user;
        const created = user.created_at
            ? `<span title="${escapeHtml(new Date(user.created_at).toLocaleString())}">${escapeHtml(shortDateTime(user.created_at))}</span>`
            : 'Unknown';
        const online = isUserOnline(user);
        const lastLogin = online
            ? '<span style="color:#3FB950;">Online now</span>'
            : (user.last_login
                ? `<span title="${escapeHtml(new Date(user.last_login).toLocaleString())}">${escapeHtml(timeSince(new Date(user.last_login)))}</span>`
                : '<span style="color:#8B949E;">Never</span>');
        const safeName = escapeHtml(user.name || '');
        const safeUsername = escapeHtml(user.username);
        const safeAgency = escapeHtml(user.agency_id || 'default');
        const agencyCol = currentRole === 'super_admin' ? `<td><span class="agency-badge">${safeAgency}</span></td>` : '';
        const role = user.role || 'user';
        const superAdminOpt = currentRole === 'super_admin' ? `<option value="super_admin" ${role === 'super_admin' ? 'selected' : ''}>Super Admin</option>` : '';
        const initial = (user.name || user.username).charAt(0).toUpperCase();
        const avatarColor = getAvatarColor(user.username);
        const statusDot = online ? '<span class="status-dot-online"></span>' : '<span class="status-dot-offline"></span>';
        // Dispatch users are web-only — show badge instead of editable role dropdown; no QR/Edit
        const isDispatch = role === 'dispatch';
        // Guests invited from the app: who invited them and when they expire.
        const guestLeft = user.guest_expires_at ? Date.parse(user.guest_expires_at) - Date.now() : 0;
        const guestLeftText = guestLeft <= 0 ? 'expiring'
            : guestLeft < 3600000 ? `${Math.max(1, Math.round(guestLeft / 60000))}m left`
            : guestLeft < 2 * 86400000 ? `${Math.round(guestLeft / 3600000)}h left`
            : `${Math.round(guestLeft / 86400000)}d left`;
        const guestBadge = user.guest_expires_at
            ? `<div><span class="guest-badge" title="Guest of ${escapeHtml(user.invited_by || '?')} until ${escapeHtml(new Date(user.guest_expires_at).toLocaleString())}">Guest · ${guestLeftText}</span></div>`
            : '';
        // Phones enrolled by one-time QR. "older app" keys accept a copy of
        // their QR too, until "Sign out phones" removes them.
        const devs = user.devices || [];
        const legacyDevs = devs.filter(d => d.legacy).length;
        const phonesBadge = devs.length
            ? `<div><span class="guest-badge" title="${escapeHtml(devs.map(d => `Enrolled ${d.created_at ? new Date(d.created_at).toLocaleString() : '?'} from ${d.enrolled_from || '?'}${d.legacy ? ' (older app)' : ''}`).join('\n'))}">${devs.length} ${devs.length === 1 ? 'phone' : 'phones'}${legacyDevs ? ` · ${legacyDevs} older app` : ''}</span></div>`
            : '';
        // Identity (identity.go): disabled state, former login names kept
        // for enrolled phones.
        const disabledBadge = user.disabled
            ? `<div><span class="disabled-badge" title="${escapeHtml(disabledTitle(user))}">Disabled</span></div>`
            : '';
        // The phone password was made for an old login name or another
        // server key (credentials.go): it signs in nowhere until set again.
        const pwBadge = user.password_state === 'reset needed'
            ? `<div><span class="disabled-badge" title="The phone password was set under an old login name or on another server, so it no longer signs in. Set a new password (Edit). Phones enrolled by QR code keep working.">Set a new password</span></div>`
            : '';
        // Managed by the directory sync (directory_sync.go): login name,
        // agency, delete and password are the directory's.
        const dirOwned = user.directory === true;
        const dirBadge = dirOwned
            ? `<div><span class="former-badge" title="Managed by the directory (TAK Portal through Authentik): login name, display name, agency and removal follow the directory">Directory</span></div>`
            : '';
        // The radio callsign the directory holds (read-only, its own column),
        // and the callsign the server offers the account's phones, or why
        // it has none (phone_callsign.go; only with that setting on).
        const dirCallsignCell = (dirOwned && user.directory_callsign
            ? escapeHtml(user.directory_callsign)
            : '<span style="color:#8B949E;">—</span>') + phoneCallsignLine(user);
        // A pending setup invite (setup_invites.go): when it ends, who made
        // it, and Cancel. Never the code.
        const inv = user.setup_invite;
        const inviteBadge = inv && Date.parse(inv.expires_at) > Date.now()
            ? `<div class="invite-pending"><span class="invite-badge" title="${escapeHtml(`Made by ${inv.created_by || '?'}${inv.created_at ? ' on ' + new Date(inv.created_at).toLocaleString() : ''}; expires ${new Date(inv.expires_at).toLocaleString()}`)}">Invite pending, expires in ${escapeHtml(inviteLeftText(Date.parse(inv.expires_at) - Date.now()))}</span> <button class="btn-link invite-cancel" onclick="cancelSetupInvite(${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})">Cancel</button></div>`
            : '';
        const former = user.former_logins || [];
        const formerBadge = former.length
            ? `<div><span class="former-badge" title="${escapeHtml('Phones enrolled before a rename still sign in with: ' + former.map(f => f.name + (f.agency_id !== user.agency_id ? ' [' + f.agency_id + ']' : '')).join(', '))}">Formerly ${escapeHtml(former.map(f => f.name).join(', '))}</span></div>`
            : '';
        // The server marks the caller's own account (identity.go): the same
        // username in another agency is someone else.
        const self = user.self === true;
        const canToggle = !self && (currentRole === 'super_admin' || role !== 'super_admin');
        // A guest cut off only through the account that invited it: Enable
        // here would change nothing, so the button explains instead.
        const toggleBtn = !canToggle ? '' : (user.disabled && (user.disabled_by_inviter || user.inviter_missing) && !user.disabled_direct)
            ? `<button class="btn-action edit inviter-disabled-btn" title="${escapeHtml(inviterDisabledText(user))}" onclick="explainInviterDisabled(${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})">Enable…</button>`
            : user.disabled
            ? `<button class="btn-action edit" onclick="enableUser(${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})">Enable</button>`
            : `<button class="btn-action delete" onclick="showDisableUser(${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})">Disable</button>`;
        // A super admin through single sign-on and this phone account are one
        // person (sso_switch.go): the role comes from the provider's groups
        // and is not set here.
        const ssoSuper = user.sso_role === 'super_admin';
        // Dispatch is offered only for a person the directory manages: it is
        // a mark for their single sign-on, not an account role. (A local
        // dispatcher is a login of its own: Create New User.) An agency admin
        // changes only that on a directory account.
        const chosen = user.sso_dispatch;
        const canDispatch = !!chosen || (user.can_sso_dispatch === true && user.sso_role !== 'agency_admin');
        const dirLocked = dirOwned && currentRole !== 'super_admin';
        const dirLockedHint = 'Managed by the directory: only a super admin can make this person an admin';
        const dispatchOpt = !(canDispatch || dirOwned) ? ''
            : `<option value="dispatch" ${chosen ? 'selected' : ''} ${canDispatch ? '' : 'disabled title="Needs an enabled account with the role User, no password dashboard login, and single sign-on and the directory sync set up for this agency"'}>Dispatch (console access only)</option>`;
        const roleCell = isDispatch
            ? `<span class="link-status" style="background:rgba(31,111,235,0.15);color:#58A6FF;border-color:rgba(31,111,235,0.3);">Dispatch</span>`
            : ssoSuper
            ? `<span class="sso-badge sso-role" title="${escapeHtml('This person is a super admin through single sign-on. The role comes from the identity provider\'s groups and cannot be changed here: change the groups at the identity provider.')}">Super admin (single sign-on)</span>${chosen ? `
               <select class="role-select" title="Their role here once they are no longer a super admin through single sign-on" onchange="changeUserRole(this, ${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})" data-current="dispatch"><option value="user">User</option>${dispatchOpt}</select>` : ''}`
            : `<select class="role-select" ${dirLocked ? (canDispatch ? `title="${dirLockedHint}"` : `disabled title="${dirLockedHint}"`) : ''} onchange="changeUserRole(this, ${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})" data-current="${escapeHtml(shownRole(user))}">
                    <option value="user" ${role === 'user' && !chosen ? 'selected' : ''}>User</option>
                    ${dispatchOpt}
                    <option value="admin" ${role === 'admin' ? 'selected' : ''} ${dirLocked ? 'disabled' : ''}>Admin</option>
                    ${superAdminOpt}
               </select>`;
        // How the person reaches the dashboard through single sign-on (the
        // server works it out, sso_switch.go): that role, not this account's.
        const ssoBadge = user.sso_role && !ssoSuper && user.sso_role_source !== 'chosen'
            ? `<div><span class="sso-badge" title="${escapeHtml(ssoRoleTitle(user))}">${escapeHtml(ssoRoleLabel(user.sso_role, user.sso_agency + (user.sso_role_others ? ', ' + user.sso_role_others : '')))} (${user.sso_role_source === 'takportal' ? 'TAK Portal' : 'single sign-on'})</span></div>`
            : '';
        // A dispatcher through single sign-on, chosen here (sso_dispatch.go).
        const dispatchBadge = chosen
            ? `<div><span class="sso-badge" title="${escapeHtml(`Signs in to the Command console through single sign-on. Chosen by ${chosen.by || '?'}${chosen.at ? ' on ' + new Date(chosen.at).toLocaleString() : ''}.${chosen.inactive ? ' Not in effect now: ' + chosen.inactive + '.' : ''}`)}">Dispatcher (single sign-on)${chosen.inactive ? ', not in effect' : ''}</span></div>`
            : '';
        // Retire the password dashboard login so single sign-on lets the
        // person in (super admins; the server says when it applies).
        const switchBtn = user.can_switch_to_sso
            ? `<button class="btn-action edit" title="Retire this person's password dashboard login so their single sign-on is let in" onclick="switchToSSO(${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})">Switch to single sign-on</button>`
            : '';
        const actionButtons = isDispatch
            ? `${toggleBtn}${switchBtn}<button class="btn-action delete" onclick="deleteUser(${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})">Delete</button>`
            : `<button class="btn-action qr" onclick="showQRCode(${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})">QR Code</button>
               <button class="btn-action qr" title="A one-time code or link to set up a phone that is not here" onclick="showSetupInvite(${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})">Invite</button>
               <button class="btn-action edit" onclick="showEditUser(${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})">Edit</button>
               ${devs.length || online ? `<button class="btn-action edit" title="Remove this account's QR phone keys and disconnect every phone signed in to it" onclick="signOutPhones(${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})">Sign out phones</button>` : ''}
               ${toggleBtn}
               ${switchBtn}
               ${dirOwned ? `<button class="btn-action delete" disabled title="The directory owns this account: it is removed when TAK Portal removes the user">Delete</button>`
                   : `<button class="btn-action delete" onclick="deleteUser(${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})">Delete</button>`}`;
        // Dashboard sign-in locked after wrong passwords from many places
        // (super admins only): let the owner in from a new device now.
        const guardBtn = user.signin_guarded
            ? `<button class="btn-action edit" title="Wrong passwords from many addresses locked this account's dashboard sign-in for new devices. Clear it once you know the owner is signing in from a new device." onclick="clearSignInLock(${jsArg(user.username)}, ${jsArg(user.agency_id || 'default')})">Clear sign-in lock</button>`
            : '';
        return `
            <tr class="${user.disabled ? 'user-disabled' : ''}">
                <td><div class="user-avatar" style="background: ${avatarColor};">${escapeHtml(initial)}</div></td>
                <td class="user-name-cell">${safeName || '<span style="color:#8B949E;">—</span>'}</td>
                <td class="nowrap"><strong>${safeUsername}</strong>${dirBadge}${disabledBadge}${pwBadge}${guestBadge}${phonesBadge}${inviteBadge}${formerBadge}</td>
                ${anyDir ? `<td class="nowrap">${dirCallsignCell}</td>` : ''}
                <td style="text-align: center;">${statusDot}</td>
                ${agencyCol}
                <td>${roleCell}${ssoBadge}${dispatchBadge}</td>
                <td class="nowrap">${lastLogin}</td>
                <td class="nowrap">${created}</td>
                <td>
                    <div class="actions-cell">${actionButtons}${guardBtn}</div>
                </td>
            </tr>
        `;
    }).join('');
}

function renderPagination(userCount, totalPages, rowCount) {
    const pagination = document.getElementById('users-pagination');
    const info = document.getElementById('pagination-info');
    const controls = document.getElementById('pagination-controls');
    const total = rowCount === undefined ? userCount : rowCount;

    if (total <= USERS_PER_PAGE) {
        pagination.style.display = 'none';
        return;
    }

    pagination.style.display = 'flex';

    if (usersGroup === 'none') {
        const start = (currentUsersPage - 1) * USERS_PER_PAGE + 1;
        const end = Math.min(currentUsersPage * USERS_PER_PAGE, total);
        info.textContent = `Showing ${start}-${end} of ${userCount} users`;
    } else {
        info.textContent = `Page ${currentUsersPage} of ${totalPages} · ${userCount} users`;
    }

    let html = '';

    // Previous button
    html += `<button class="pagination-btn" onclick="goToUsersPage(${currentUsersPage - 1})" ${currentUsersPage === 1 ? 'disabled' : ''}>&laquo;</button>`;

    // Page numbers (show max 5 centered around current)
    let startPage = Math.max(1, currentUsersPage - 2);
    let endPage = Math.min(totalPages, startPage + 4);
    if (endPage - startPage < 4) startPage = Math.max(1, endPage - 4);

    for (let i = startPage; i <= endPage; i++) {
        html += `<button class="pagination-btn ${i === currentUsersPage ? 'active' : ''}" onclick="goToUsersPage(${i})">${i}</button>`;
    }

    // Next button
    html += `<button class="pagination-btn" onclick="goToUsersPage(${currentUsersPage + 1})" ${currentUsersPage === totalPages ? 'disabled' : ''}>&raquo;</button>`;

    controls.innerHTML = html;
}

function goToUsersPage(page) {
    const totalPages = Math.max(1, Math.ceil(getUserTableItems().length / USERS_PER_PAGE));
    if (page < 1 || page > totalPages) return;
    currentUsersPage = page;
    renderUsersPage();
}

function updateUsersPageStats() {
    const totalEl = document.getElementById('users-total');
    const onlineEl = document.getElementById('users-online');
    const offlineEl = document.getElementById('users-offline');
    const newEl = document.getElementById('users-new');
    const disabledEl = document.getElementById('users-disabled');

    if (!totalEl) return; // not on users page
    if (disabledEl) disabledEl.textContent = allUsers.filter(u => u.disabled).length;

    const total = allUsers.length;
    const online = allUsers.filter(u => isUserOnline(u)).length;
    const offline = total - online;

    // Count users created in last 7 days
    const sevenDaysAgo = new Date();
    sevenDaysAgo.setDate(sevenDaysAgo.getDate() - 7);
    const newUsers = allUsers.filter(u => u.created_at && new Date(u.created_at) > sevenDaysAgo).length;

    totalEl.textContent = total;
    onlineEl.textContent = online;
    offlineEl.textContent = offline;
    newEl.textContent = newUsers;

    document.querySelectorAll('.users-stat-card[data-filter]').forEach(card => {
        const f = card.getAttribute('data-filter');
        card.classList.toggle('active', f !== 'all' && f === usersFilter);
    });
}

// Create or remove the Zello Bridge health row so it only appears when a bridge
// is enabled (server includes the "Zello Bridge" service only in that case).
function syncZelloHealthRow(present) {
    const existing = document.getElementById('health-zello');
    if (present && !existing) {
        const services = document.querySelector('.health-services');
        if (!services) return;
        const row = document.createElement('div');
        row.className = 'health-service-row';
        row.innerHTML =
            '<span class="health-svc-dot healthy"></span>' +
            '<svg class="health-svc-icon" viewBox="0 0 24 24" style="stroke:#34D399;">' +
            '<path d="M4.5 16.5c-1.5 1.26-2 5-2 5s3.74-.5 5-2c.71-.84.7-2.13-.09-2.91a2.18 2.18 0 0 0-2.91-.09z"/>' +
            '<path d="M12 15l-3-3a22 22 0 0 1 2-3.95A12.88 12.88 0 0 1 22 2c0 2.72-.78 7.5-6 11a22.35 22.35 0 0 1-4 2z"/>' +
            '<path d="M9 12H4s.55-3.03 2-4c1.62-1.08 5 0 5 0"/></svg>' +
            '<span class="health-svc-name">Zello Bridge</span>' +
            '<span class="health-svc-status healthy" id="health-zello">Healthy</span>';
        services.appendChild(row);
    } else if (!present && existing) {
        const row = existing.parentElement;
        // Remove any open detail panel too.
        const panel = row.nextElementSibling;
        if (panel && panel.classList.contains('health-detail-panel')) panel.remove();
        row.remove();
    }
}

function updateHealthFromServer(health) {
    lastHealth = health;

    // Update Users page sidebar health panel
    const clientsEl = document.getElementById('health-clients');
    const uptimeEl = document.getElementById('health-uptime');
    const versionEl = document.getElementById('health-version');
    const sidebarVersion = document.getElementById('sidebar-version');

    if (clientsEl) clientsEl.textContent = connectedClients.length;
    if (uptimeEl) uptimeEl.textContent = formatUptime(lastStats.uptime_seconds || 0);
    if (versionEl && lastStats.version) versionEl.textContent = lastStats.version;
    if (sidebarVersion && lastStats.version) sidebarVersion.textContent = lastStats.version;

    // Dashboard system health panel — data-driven from server.
    // The Zello Bridge row is CONDITIONAL: the server only includes a service
    // named "Zello Bridge" when a bridge is enabled. Create/remove its row here.
    syncZelloHealthRow(health.services.some(s => s.name === 'Zello Bridge'));

    const serviceIds = ['health-web', 'health-db', 'health-relay', 'health-push', 'health-storage', 'health-zello'];
    health.services.forEach((svc, i) => {
        const el = document.getElementById(serviceIds[i]);
        if (!el) return;

        el.textContent = svc.status === 'healthy' ? 'Healthy' : svc.status === 'warning' ? 'Warning' : 'Error';
        el.className = 'health-svc-status ' + svc.status;

        const row = el.parentElement;
        const dot = row.querySelector('.health-svc-dot');
        if (dot) {
            dot.className = 'health-svc-dot ' + svc.status;
        }

        // Make non-healthy rows clickable to reveal the server's detail message.
        const clickable = svc.status !== 'healthy';
        row.classList.toggle('health-clickable', clickable);
        row.dataset.detail = svc.details || 'No additional information available.';
        row.dataset.status = svc.status;
        row.dataset.svcName = svc.name;

        if (clickable && !row.dataset.bound) {
            row.dataset.bound = '1';
            row.addEventListener('click', () => toggleHealthDetail(row));
        }

        // If a detail panel is already open for this row, refresh its text.
        const openPanel = row.nextElementSibling;
        if (openPanel && openPanel.classList.contains('health-detail-panel')) {
            if (clickable) {
                openPanel.querySelector('.health-detail-msg').textContent = row.dataset.detail;
            } else {
                openPanel.remove(); // it recovered — close the panel
            }
        }
    });

    // Update health ring
    const ringCircle = document.getElementById('health-ring-circle');
    const ringPct = document.getElementById('health-ring-pct');
    const ringSublabel = document.getElementById('health-ring-sublabel');
    if (ringCircle) {
        const pct = health.overall_percent;
        const circumference = 2 * Math.PI * 15.5; // ~97.4
        const offset = circumference - (pct / 100) * circumference;
        ringCircle.style.strokeDashoffset = offset;
        ringCircle.style.stroke = pct >= 80 ? '#34D399' : pct >= 50 ? '#FBBF24' : '#F87171';
        if (ringPct) ringPct.textContent = pct + '%';
        if (ringSublabel) ringSublabel.textContent = `${health.healthy_count} of ${health.total_count} services healthy`;
    }
}

// Toggle an inline detail panel below a health row, showing the server's
// diagnostic message for a warning/error service.
function toggleHealthDetail(row) {
    const existing = row.nextElementSibling;
    if (existing && existing.classList.contains('health-detail-panel')) {
        existing.remove();
        row.classList.remove('health-detail-open');
        return;
    }
    // Close any other open panels first (accordion behavior).
    document.querySelectorAll('.health-detail-panel').forEach(p => p.remove());
    document.querySelectorAll('.health-service-row.health-detail-open')
        .forEach(r => r.classList.remove('health-detail-open'));

    const status = row.dataset.status || 'warning';
    const panel = document.createElement('div');
    panel.className = 'health-detail-panel ' + status;
    panel.innerHTML =
        '<div class="health-detail-title">' +
            (status === 'error' ? '&#9888; Error' : '&#9888; Warning') +
            ' &mdash; ' + escapeHtml(row.dataset.svcName || '') +
        '</div>' +
        '<div class="health-detail-msg">' + escapeHtml(row.dataset.detail || '') + '</div>';
    row.after(panel);
    row.classList.add('health-detail-open');
}

// --- Network Activity Chart ---

function initNetworkChart() {
    const canvas = document.getElementById('network-chart');
    if (!canvas) return;

    networkChart = new Chart(canvas, {
        type: 'line',
        data: {
            labels: [],
            datasets: [
                {
                    label: 'Packets Sent',
                    data: [],
                    borderColor: '#60A5FA',
                    backgroundColor: 'rgba(96, 165, 250, 0.1)',
                    borderWidth: 2,
                    fill: true,
                    tension: 0.3,
                    pointRadius: 0,
                    pointHitRadius: 10,
                },
                {
                    label: 'Packets Received',
                    data: [],
                    borderColor: '#A78BFA',                  // purple kept for this chart
                    backgroundColor: 'rgba(167, 139, 250, 0.1)',
                    borderWidth: 2,
                    fill: true,
                    tension: 0.3,
                    pointRadius: 0,
                    pointHitRadius: 10,
                }
            ]
        },
        options: {
            responsive: true,
            maintainAspectRatio: false,
            animation: { duration: 300 },
            plugins: {
                legend: { display: false },
                tooltip: {
                    mode: 'index',
                    intersect: false,
                    backgroundColor: '#151B23',
                    borderColor: '#1E2733',
                    borderWidth: 1,
                    titleColor: '#E6EDF3',
                    bodyColor: '#8B949E',
                }
            },
            scales: {
                x: {
                    grid: { color: 'rgba(30, 39, 51, 0.5)', drawBorder: false },
                    ticks: { color: '#4D5562', font: { size: 10 }, maxTicksLimit: 10 }
                },
                y: {
                    beginAtZero: true,
                    grid: { color: 'rgba(30, 39, 51, 0.5)', drawBorder: false },
                    ticks: { color: '#4D5562', font: { size: 10 } }
                }
            },
            interaction: { mode: 'nearest', axis: 'x', intersect: false }
        }
    });
}

function updateNetworkChart(timeseries) {
    if (!timeseries || timeseries.length === 0) return;

    if (!networkChart) initNetworkChart();
    if (!networkChart) return;

    const labels = timeseries.map(p => {
        const d = new Date(p.timestamp);
        return d.toLocaleTimeString('en-US', { hour: 'numeric', minute: '2-digit', hour12: false });
    });

    networkChart.data.labels = labels;
    networkChart.data.datasets[0].data = timeseries.map(p => p.packets_sent);
    networkChart.data.datasets[1].data = timeseries.map(p => p.packets_received);
    networkChart.update('none');
}

// --- Activity Overview Chart (Users sidebar) ---

function initActivityChart() {
    const canvas = document.getElementById('activity-chart');
    if (!canvas) return;

    activityChart = new Chart(canvas, {
        type: 'bar',
        data: {
            labels: [],
            datasets: [{
                label: 'Events',
                data: [],
                backgroundColor: 'rgba(31, 111, 235, 0.6)',
                borderColor: '#1F6FEB',
                borderWidth: 1,
                borderRadius: 4,
            }]
        },
        options: {
            responsive: true,
            maintainAspectRatio: false,
            animation: { duration: 300 },
            plugins: { legend: { display: false } },
            scales: {
                x: {
                    grid: { display: false },
                    ticks: { color: '#4D5562', font: { size: 9 } }
                },
                y: {
                    beginAtZero: true,
                    grid: { color: 'rgba(30, 39, 51, 0.5)', drawBorder: false },
                    ticks: { color: '#4D5562', font: { size: 9 }, stepSize: 1 }
                }
            }
        }
    });
}

function updateActivityChart(events) {
    if (!events || events.length === 0) return;

    if (!activityChart) initActivityChart();
    if (!activityChart) return;

    // Aggregate events by day (last 7 days)
    const dayCounts = {};
    const now = new Date();
    for (let i = 6; i >= 0; i--) {
        const d = new Date(now);
        d.setDate(d.getDate() - i);
        const key = d.toISOString().split('T')[0];
        dayCounts[key] = 0;
    }

    events.forEach(e => {
        const day = e.timestamp.split('T')[0];
        if (day in dayCounts) dayCounts[day]++;
    });

    const labels = Object.keys(dayCounts).map(d => {
        const parts = d.split('-');
        return parts[1] + '/' + parts[2];
    });

    activityChart.data.labels = labels;
    activityChart.data.datasets[0].data = Object.values(dayCounts);
    activityChart.update('none');
}

// --- Recent Activity Feed ---

function updateActivityFeed(events) {
    const feed = document.getElementById('recent-activity-feed');
    if (!feed) return;

    if (!events || events.length === 0) {
        feed.innerHTML = '<div class="activity-empty">No recent activity</div>';
        return;
    }

    // Show up to 10 most recent events
    const items = events.slice(0, 10);

    feed.innerHTML = items.map(event => {
        const dotClass = getEventDotClass(event.type);
        const text = formatEventText(event);
        const timeAgo = formatEventTime(event.timestamp);

        return `<div class="activity-item">
            <div class="activity-dot ${dotClass}"></div>
            <div class="activity-item-content">
                <div class="activity-item-text">${text}</div>
                <div class="activity-item-time">${timeAgo}</div>
            </div>
        </div>`;
    }).join('');
}

function getEventDotClass(type) {
    switch (type) {
        case 'client_connect': return 'connect';
        case 'client_disconnect': return 'disconnect';
        case 'channel_switch': return 'switch';
        case 'user_created':
        case 'user_deleted': return 'user';
        case 'admin_peer_action': return 'disconnect';
        case 'admin_login': return 'admin';
        case 'auth_toggle': return 'auth';
        default: return 'admin';
    }
}

function formatEventText(event) {
    const user = escapeHtml(event.username || 'System');
    switch (event.type) {
        case 'client_connect': return `<strong>${user}</strong> connected — ${escapeHtml(event.details)}`;
        case 'client_disconnect': return `<strong>${user}</strong> disconnected — ${escapeHtml(event.details)}`;
        case 'channel_switch': return `<strong>${user}</strong> ${escapeHtml(event.details)}`;
        case 'user_created': return `User <strong>${user}</strong> created${event.details ? ' — ' + escapeHtml(event.details) : ''}`;
        case 'user_deleted': return `User <strong>${user}</strong> deleted${event.details ? ' — ' + escapeHtml(event.details) : ''}`;
        case 'admin_peer_action': return `<strong>Admin action:</strong> ${escapeHtml(event.details)}`;
        case 'admin_login': return `<strong>${user}</strong> logged into dashboard`;
        case 'auth_toggle': return escapeHtml(event.details);
        default: return `${user}: ${escapeHtml(event.details)}`;
    }
}

function formatEventTime(timestamp) {
    const now = new Date();
    const then = new Date(timestamp);
    const seconds = Math.floor((now - then) / 1000);

    if (seconds < 60) return 'just now';
    if (seconds < 3600) return Math.floor(seconds / 60) + 'm ago';
    if (seconds < 86400) return Math.floor(seconds / 3600) + 'h ago';
    return Math.floor(seconds / 86400) + 'd ago';
}

function fetchActivityPage() {
    fetch('/api/activity')
    .then(r => r.json())
    .then(events => {
        const feed = document.getElementById('activity-page-feed');
        if (!feed) return;
        if (!events || events.length === 0) {
            feed.innerHTML = '<div style="text-align: center; color: #8B949E; padding: 30px;">No activity recorded yet</div>';
            return;
        }
        feed.innerHTML = events.map(event => {
            const dotClass = getEventDotClass(event.type);
            const text = formatEventText(event);
            const timeAgo = formatEventTime(event.timestamp);
            return `<div class="activity-item">
                <div class="activity-dot ${dotClass}"></div>
                <div class="activity-item-content">
                    <div class="activity-item-text">${text}</div>
                    <div class="activity-item-time">${timeAgo}</div>
                </div>
            </div>`;
        }).join('');
    })
    .catch(() => {});
}

// --- Server Time ---

function updateServerTime() {
    const el = document.getElementById('server-time');
    if (el) {
        el.textContent = new Date().toLocaleTimeString('en-US', { hour: 'numeric', minute: '2-digit', second: '2-digit', hour12: true });
    }
}
setInterval(updateServerTime, 1000);
updateServerTime();

// --- Create User ---

function showCreateUserModal() {
    document.getElementById('newUserName').value = '';
    document.getElementById('newUsername').value = '';
    document.getElementById('newPassword').value = '';
    document.getElementById('newUserRole').value = 'user';
    // Populate agency dropdown for super admins
    if (currentRole === 'super_admin') {
        populateAgencyDropdown('newUserAgency');
    }
    // Show/hide super_admin option based on role. Hiding an <option> via CSS
    // is unreliable in native selects, so add/remove the option outright.
    const roleSelect = document.getElementById('newUserRole');
    const superAdminOption = roleSelect.querySelector('option[value="super_admin"]');
    if (currentRole === 'super_admin') {
        if (!superAdminOption) {
            const opt = document.createElement('option');
            opt.value = 'super_admin';
            opt.textContent = 'Super Admin';
            opt.className = 'super-admin-only';
            roleSelect.appendChild(opt);
        }
    } else if (superAdminOption) {
        superAdminOption.remove();
    }
    showModal('createUserModal');
    document.getElementById('newUserName').focus();
}

function createUser() {
    const nameEl = document.getElementById('newUserName');
    const usernameEl = document.getElementById('newUsername');
    const passwordEl = document.getElementById('newPassword');
    const name = nameEl.value.trim();
    const username = usernameEl.value.trim();
    const password = passwordEl.value;

    if (!username || !password) {
        showStatus('user-status', 'Username and password are required', 'warning');
        return;
    }

    const body = { username, password };
    if (name) body.name = name;
    if (currentRole === 'super_admin') {
        const agencySelect = document.getElementById('newUserAgency');
        if (agencySelect && agencySelect.value) {
            body.agency_id = agencySelect.value;
        }
    }
    const roleSelect = document.getElementById('newUserRole');
    if (roleSelect && roleSelect.value) {
        body.role = roleSelect.value;
    }

    fetch('/api/users', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.text().then(text => ({ status: r.status, ok: r.ok, body: text })))
    .then(({ status, ok, body }) => {
        let data;
        try {
            data = JSON.parse(body);
        } catch (e) {
            throw new Error(`Server returned invalid JSON (${status}): ${body.substring(0, 100)}`);
        }

        if (!ok) {
            throw new Error(data.error || `Server error (${status})`);
        }

        closeModal('createUserModal');
        showStatus('user-status', `User "${username}" created successfully`, 'success');
        addLog(`User "${username}" created`, 'success');
        fetchUsers();

        // Show QR code with enrollment token (not the real password)
        const agencyForQr = data.agency_id || currentAgencyId || '';
        const enrollToken = data.enrollment_token || '';
        if (enrollToken) {
            showQRCodeWithEnrollment(username, enrollToken, agencyForQr);
        } else {
            showQRCode(username, agencyForQr);
        }
    })
    .catch(err => {
        showStatus('user-status', `Failed to create user: ${err.message}`, 'error');
        addLog(`Failed to create user: ${err.message}`, 'error');
    });
}

// --- Bulk user upload (CSV) ---

// Download the CSV template the server accepts.
function downloadUserTemplate() {
    window.location.href = '/api/users/template';
}

// Called when a CSV file is chosen for bulk upload.
function handleBulkUsersFile(input) {
    const file = input.files && input.files[0];
    if (!file) return;
    const form = new FormData();
    form.append('file', file);
    showStatus('user-status', `Uploading "${file.name}"…`, 'info');
    fetch('/api/users/bulk', { method: 'POST', body: form })
        .then(r => r.text().then(text => ({ ok: r.ok, status: r.status, body: text })))
        .then(({ ok, status, body }) => {
            let data;
            try { data = JSON.parse(body); }
            catch (e) { throw new Error(`Server returned invalid JSON (${status}): ${body.substring(0, 120)}`); }
            if (!ok) throw new Error(data.error || `Server error (${status})`);

            const { created = 0, skipped = 0, failed = 0, results = [] } = data;
            const kind = failed > 0 ? 'warning' : 'success';
            showStatus('user-status',
                `Bulk upload: ${created} created, ${skipped} skipped, ${failed} failed`, kind);
            addLog(`Bulk user upload: ${created} created, ${skipped} skipped, ${failed} failed`, kind);

            // Surface the specific problem rows so the admin can fix them.
            results.filter(r => r.status !== 'created').forEach(r => {
                addLog(`  row ${r.line} (${r.username || '—'}): ${r.status}${r.detail ? ' — ' + r.detail : ''}`,
                    r.status === 'error' ? 'error' : 'warning');
            });
            fetchUsers();
        })
        .catch(err => {
            showStatus('user-status', `Bulk upload failed: ${err.message}`, 'error');
            addLog(`Bulk upload failed: ${err.message}`, 'error');
        })
        .finally(() => { input.value = ''; }); // allow re-selecting the same file
}

// --- Edit User ---

var editingAgency = '';
var editingUserData = null;

function showEditUser(username, agency) {
    editingUsername = username;
    editingAgency = agency || '';

    // Find the user data from allUsers
    editingUserData = allUsers ? allUsers.find(u => u.username === username && (u.agency_id || 'default') === (agency || 'default')) : null;

    document.getElementById('editUserTitle').textContent = username;
    document.getElementById('editName').value = editingUserData ? (editingUserData.name || '') : '';
    document.getElementById('editUsername').value = username;
    document.getElementById('editNewPassword').value = '';
    // An LMR gateway login and guests keep their name (the server refuses).
    const fixedName = editingUserData && (editingUserData.lmr_gateway || editingUserData.guest_expires_at);
    document.getElementById('editUsername').disabled = !!fixedName;
    document.getElementById('editUsername').title = fixedName
        ? (editingUserData.lmr_gateway ? 'The gateway login of an LMR bridge cannot be renamed' : 'Guest accounts cannot be renamed') : '';
    renderEditIdentity();

    // Populate agency dropdown for super admins
    if (currentRole === 'super_admin') {
        populateAgencyDropdown('editAgency');
        document.getElementById('editAgency').value = agency || 'default';
    }
    // The directory owns login name, display name, agency and password of a
    // synced account.
    const dirOwned = !!(editingUserData && editingUserData.directory);
    const dirTip = dirOwned ? 'The directory (TAK Portal) owns this: change it there and the sync follows' : '';
    if (dirOwned) {
        document.getElementById('editUsername').disabled = true;
        document.getElementById('editUsername').title = dirTip;
    }
    document.getElementById('editName').readOnly = dirOwned;
    document.getElementById('editName').title = dirTip;
    // The radio callsign the directory holds for the person (read-only).
    const dirCs = document.getElementById('editDirCallsign');
    dirCs.style.display = dirOwned ? '' : 'none';
    dirCs.value = dirOwned ? (editingUserData.directory_callsign || '') : '';
    // The callsign the server offers the account's phones (read-only).
    const phoneCs = document.getElementById('editPhoneCallsign');
    const phoneCsText = dirOwned ? phoneCallsignText(editingUserData) : '';
    phoneCs.style.display = phoneCsText ? '' : 'none';
    phoneCs.value = phoneCsText;
    showEditCallsign();
    document.getElementById('editAgency').disabled = dirOwned;
    document.getElementById('editAgency').title = dirTip;
    document.getElementById('editNewPassword').disabled = dirOwned;
    document.getElementById('editNewPassword').title = dirOwned ? 'No password: phones sign in with the key from a one-time QR code' : '';

    showModal('editUserModal');
    if (!dirOwned) document.getElementById('editName').focus();
}

// phoneCallsignText: the phone callsign the server offers a directory
// account ("Phone callsign: ACFD-JSMITH"), why it has none, or '' when the
// setting is off. Plain text: callers escape it.
function phoneCallsignText(user) {
    if (!user) return '';
    if (user.phone_callsign) return 'Phone callsign: ' + user.phone_callsign + (user.custom_callsign === user.phone_callsign ? ' (custom)' : '');
    if (user.phone_callsign_none) return 'Phone callsign: login name (' + user.phone_callsign_none + ')';
    return '';
}

// phoneCallsignLine: phoneCallsignText as a second line of the Users
// page's Directory callsign cell (escaped).
function phoneCallsignLine(user) {
    const t = phoneCallsignText(user);
    if (!t) return '';
    const tip = user.phone_callsign
        ? 'Offered to this account\'s phones at sign-in; apps that know it use it as their callsign. The login name does not change.'
        : 'No callsign is offered: phones keep their own callsign (usually the login name).';
    return `<div class="phone-callsign" title="${escapeHtml(tip)}" style="font-size:12px; color:${user.phone_callsign ? '#58A6FF' : '#8B949E'};">${escapeHtml(t)}</div>`;
}

// --- Custom callsign (custom_callsign.go) ---

// postCallsign sets (or, preview, tries) an account's custom callsign; ''
// is the automatic one.
function postCallsign(agency, username, callsign, preview) {
    const body = { username, callsign, preview };
    if (currentRole === 'super_admin') body.agency_id = agency;
    return fetch('/api/my-agency/callsign', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    }).then(r => r.json().then(data => {
        if (!r.ok || data.error) throw new Error(data.error || `Server error (${r.status})`);
        return data;
    }));
}

function showEditCallsign() {
    const u = editingUserData;
    // Guests, gateway logins and dashboard-only dispatchers have none.
    const can = !!u && !u.guest_expires_at && !u.lmr_gateway && u.role !== 'dispatch';
    document.getElementById('editCallsignBox').style.display = can ? '' : 'none';
    document.getElementById('editCallsignMode').value = can && u.custom_callsign ? 'custom' : 'auto';
    document.getElementById('editCallsign').value = (can && u.custom_callsign) || '';
    editCallsignModeChanged();
}

function editCallsignModeChanged() {
    const u = editingUserData || {};
    const custom = document.getElementById('editCallsignMode').value === 'custom';
    document.getElementById('editCallsign').style.display = custom ? '' : 'none';
    const auto = u.custom_callsign ? u.callsign_automatic : u.phone_callsign;
    document.getElementById('editCallsignHint').textContent = custom
        ? (u.custom_callsign_why ? `Not in use: ${u.custom_callsign_why}. ` : '')
          + `Letters A-Z, digits and -. Every phone signed in with this login gets it, so use it for a login with one phone. Automatic would be ${auto || 'the login name'}.`
        : `Automatic: ${auto || 'the login name, or what was typed on the phone'}.`;
}

// editedCallsign: the callsign chosen in the Edit dialog ('' automatic), or
// null when it was not changed.
function editedCallsign() {
    if (document.getElementById('editCallsignBox').style.display === 'none') return null;
    const cs = document.getElementById('editCallsignMode').value === 'custom'
        ? document.getElementById('editCallsign').value.trim().toUpperCase() : '';
    return cs === ((editingUserData && editingUserData.custom_callsign) || '') ? null : cs;
}

function saveUserEdits() {
    const name = document.getElementById('editName').value.trim();
    const newUsername = document.getElementById('editUsername').value.trim();
    const password = document.getElementById('editNewPassword').value;

    if (!newUsername) {
        showStatus('user-status', 'Username cannot be empty', 'warning');
        return;
    }
    const callsign = editedCallsign();
    if (document.getElementById('editCallsignBox').style.display !== 'none' && document.getElementById('editCallsignMode').value === 'custom'
        && !document.getElementById('editCallsign').value.trim()) {
        document.getElementById('editCallsignHint').textContent = 'Type a callsign, or choose Automatic.';
        return;
    }

    const body = {};
    // A synced account's display name is the directory's (the server
    // refuses a change).
    if (!(editingUserData && editingUserData.directory)) {
        body.name = name;
    }
    if (newUsername !== editingUsername) {
        body.new_username = newUsername;
    }
    if (currentRole === 'super_admin') {
        const newAgency = document.getElementById('editAgency').value;
        if (newAgency && newAgency !== editingAgency) {
            body.new_agency_id = newAgency;
        }
    }
    if (password) {
        body.password = password;
    }
    // A move with a rename: the phones keep joining under the old name, which
    // may be another account's in the new agency (identity.go).
    const clash = moveCallsignClash(editingUsername, body.new_username, body.new_agency_id);
    if (clash && !confirm(clash + '\n\nMove anyway?')) return;

    const agencyParam = editingAgency ? `?agency=${encodeURIComponent(editingAgency)}` : '';
    // The callsign first: a refusal keeps the dialog open with the reason and
    // nothing else is saved.
    const target = editingUserData;
    let callsignSaved = '';
    const first = callsign === null ? Promise.resolve()
        : postCallsign(editingAgency, editingUsername, callsign, false).then(() => { if (target) target.custom_callsign = callsign; callsignSaved = 'The callsign was saved, the rest was not: '; });
    first.then(() => fetch(`/api/users/${encodeURIComponent(editingUsername)}${agencyParam}`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    }), err => {
        document.getElementById('editCallsignHint').textContent = err.message;
        throw err;
    })
    .then(r => r.text().then(text => ({ status: r.status, ok: r.ok, body: text })))
    .then(({ status, ok, body }) => {
        let data;
        try {
            data = JSON.parse(body);
        } catch (e) {
            throw new Error(`Server returned invalid JSON (${status}): ${body.substring(0, 100)}`);
        }

        if (!ok) {
            throw new Error(data.error || `Server error (${status})`);
        }

        closeModal('editUserModal');
        if (data.warning) {
            showStatus('user-status', `User "${editingUsername}" updated. ${data.warning}`, 'warning');
            addLog(`User "${editingUsername}" updated. ${data.warning}`, 'warning');
        } else {
            showStatus('user-status', `User "${editingUsername}" updated`, 'success');
            addLog(`User "${editingUsername}" updated`, 'success');
        }
        fetchUsers();
    })
    .catch(err => {
        showStatus('user-status', `Failed to update user: ${callsignSaved}${err.message}`, 'error');
        addLog(`Failed to update user: ${callsignSaved}${err.message}`, 'error');
    });
}

// --- Identity: disabled state, former logins, external IDs (identity.go) ---

// moveCallsignClash: the warning for moving oldName to newAgency as newName
// when oldName is another account's name there ('' when there is nothing to
// say). Its phones still join under oldName; the server refuses that there
// and tells them the new name.
function moveCallsignClash(oldName, newName, newAgency) {
    if (!newAgency || !newName || newName.toLowerCase() === oldName.toLowerCase()) return '';
    const other = (allUsers || []).find(u => (u.agency_id || 'default') === newAgency && u.role !== 'dispatch'
        && u.username.toLowerCase() === oldName.toLowerCase());
    if (!other) return '';
    return `"${oldName}" is the name of another account in ${newAgency}. Phones of this account that still join as "${oldName}" are refused there and told to use "${newName}" (an admin can also change their callsign).`;
}

function disabledTitle(u) {
    // Cut off through the account that invited this guest (identity.go).
    const viaInviter = u.disabled_by_inviter ? `inviter ${u.disabled_by_inviter} is disabled`
        : u.inviter_missing ? `the account that invited it no longer exists` : '';
    if (viaInviter && !u.disabled_direct) return 'Disabled: ' + viaInviter;
    const parts = ['Disabled'];
    if (u.disabled_at) parts.push(new Date(u.disabled_at).toLocaleString());
    if (u.disabled_by) parts.push('by ' + u.disabled_by);
    let t = parts.join(' ');
    if (u.disabled_reason) t += ': ' + u.disabled_reason;
    if (viaInviter) t += '; also ' + viaInviter;
    return t;
}

function inviterDisabledText(u) {
    if (u.inviter_missing && !u.disabled_by_inviter) {
        return `"${u.username}" is a guest whose inviter no longer exists, so nobody is responsible for it: it cannot sign in, and the server removes it.`;
    }
    const inv = u.disabled_by_inviter + (u.disabled_by_inviter_agency && u.disabled_by_inviter_agency !== (u.agency_id || 'default') ? ` [${u.disabled_by_inviter_agency}]` : '');
    return `"${u.username}" is a guest invited by ${inv}, and ${inv} is disabled. Its guests are cut off until ${inv} is enabled again: enable ${inv} to let this guest back in (unless it expires first).`;
}

function explainInviterDisabled(username, agency) {
    const u = (allUsers || []).find(x => x.username === username && (x.agency_id || 'default') === (agency || 'default'));
    if (u) alert(inviterDisabledText(u));
}

// The identity part of the Edit modal. Every value is escaped.
function renderEditIdentity() {
    const box = document.getElementById('editIdentity');
    if (!box) return;
    const u = editingUserData;
    if (!u) { box.innerHTML = ''; return; }
    let html = '';
    if (u.disabled) {
        html += `<div class="identity-label">Status</div><div class="identity-row"><span><span class="disabled-badge">Disabled</span> ${escapeHtml(disabledTitle(u).replace(/^Disabled ?/, ''))}</span></div>`;
    }
    const former = u.former_logins || [];
    if (former.length) {
        html += '<div class="identity-label">Former login names (still accepted for phones enrolled under them)</div>';
        html += former.map(f => `<div class="identity-row"><span><strong>${escapeHtml(f.name)}</strong>${f.agency_id !== u.agency_id ? ' [' + escapeHtml(f.agency_id) + ']' : ''} · ${escapeHtml(String(f.phones || 0))} ${f.phones === 1 ? 'phone' : 'phones'}${f.changed_at ? ' · since ' + escapeHtml(shortDateTime(f.changed_at)) : ''}</span>
            <button class="btn-action delete" onclick="releaseFormerLogin(${jsArg(u.username)}, ${jsArg(u.agency_id || 'default')}, ${jsArg(f.agency_id)}, ${jsArg(f.name)})">Release</button></div>`).join('');
    }
    if (u.external_id || currentRole === 'super_admin') {
        html += '<div class="identity-label">External ID</div><div class="identity-row">';
        html += u.external_id
            ? `<span class="ext-id">${escapeHtml(u.external_source)}/${escapeHtml(u.external_id)}</span>`
            : '<span style="color:#8B949E;">None</span>';
        if (currentRole === 'super_admin') {
            html += `<button class="btn-action edit" onclick="showExternalIdModal('user', ${jsArg(u.username)}, ${jsArg(u.agency_id || 'default')}, ${jsArg(u.external_source || '')}, ${jsArg(u.external_id || '')})">Change</button>`;
        }
        html += '</div>';
    }
    box.innerHTML = html;
}

let disablingUser = null;

function showDisableUser(username, agency) {
    disablingUser = { username, agency };
    const u = (allUsers || []).find(x => x.username === username && (x.agency_id || 'default') === (agency || 'default'));
    document.getElementById('disableUserTitle').textContent = username;
    document.getElementById('disableUserReason').value = '';
    const gw = document.getElementById('disableUserGateway');
    if (u && u.lmr_gateway) {
        gw.textContent = `This is the gateway login of the LMR bridge "${u.lmr_gateway}": the bridge stops until the account is enabled again.`;
        gw.style.display = '';
    } else {
        gw.textContent = '';
        gw.style.display = 'none';
    }
    // Guests it invited from the app are cut off with it (identity.go).
    const gu = document.getElementById('disableUserGuests');
    const n = (u && u.invited_guests) || 0;
    const unused = (u && u.unused_guest_invites) || 0;
    if (gu) {
        const parts = [];
        if (n) parts.push(`${n} ${n === 1 ? 'guest' : 'guests'} this account invited from the app will also be cut off until it is enabled again.`);
        if (unused) parts.push(`${unused} guest ${unused === 1 ? 'invite' : 'invites'} nobody has used yet ${unused === 1 ? 'is' : 'are'} cancelled.`);
        gu.textContent = parts.join(' ');
        gu.style.display = parts.length ? '' : 'none';
    }
    showModal('disableUserModal');
    document.getElementById('disableUserReason').focus();
}

function identityPost(url, body) {
    return fetch(url, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body || {})
    }).then(r => r.json().catch(() => ({})).then(data => {
        if (!r.ok) throw new Error(data.error || `Server error (${r.status})`);
        return data;
    }));
}

function confirmDisableUser() {
    if (!disablingUser) return;
    const { username, agency } = disablingUser;
    const reason = document.getElementById('disableUserReason').value.trim();
    identityPost(`/api/users/${encodeURIComponent(username)}/disable?agency=${encodeURIComponent(agency)}`, { reason })
        .then(data => {
            closeModal('disableUserModal');
            const g = data.guests ? ` (${data.guests} invited ${data.guests === 1 ? 'guest' : 'guests'} cut off too)` : '';
            showStatus('user-status', `User "${username}" disabled${g}`, 'success');
            addLog(`User "${username}" disabled${g}`, 'success');
            fetchUsers();
        })
        .catch(err => showStatus('user-status', `Failed to disable user: ${err.message}`, 'error'));
}

function enableUser(username, agency) {
    if (!confirm(`Enable "${username}" again?\n\nIts phones sign in again with the keys they have; no new QR code is needed.`)) return;
    identityPost(`/api/users/${encodeURIComponent(username)}/enable?agency=${encodeURIComponent(agency)}`)
        .then(data => {
            let msg = `User "${username}" enabled`;
            if (data.guests) msg += ` (${data.guests} invited ${data.guests === 1 ? 'guest' : 'guests'} can sign in again)`;
            if (data.still_disabled_by_inviter) msg += `, but it stays cut off while its inviter ${data.still_disabled_by_inviter} is disabled`;
            showStatus('user-status', msg, data.still_disabled_by_inviter ? 'error' : 'success');
            addLog(msg, 'success');
            fetchUsers();
        })
        .catch(err => showStatus('user-status', `Failed to enable user: ${err.message}`, 'error'));
}

function releaseFormerLogin(username, agency, formerAgency, formerName) {
    if (!confirm(`Release the former login name "${formerName}"?\n\nPhones that still sign in with it are signed out and need a new QR code, and the name can be given to another account.`)) return;
    identityPost(`/api/users/${encodeURIComponent(username)}/former-logins/release?agency=${encodeURIComponent(agency)}`, { agency_id: formerAgency, name: formerName })
        .then(data => {
            closeModal('editUserModal');
            showStatus('user-status', `Released "${formerName}" (${data.phones_removed || 0} phone(s) signed out)`, 'success');
            fetchUsers();
        })
        .catch(err => showStatus('user-status', `Failed to release: ${err.message}`, 'error'));
}

let externalIdTarget = null;

function showExternalIdModal(kind, id, agency, source, value) {
    externalIdTarget = { kind, id, agency };
    document.getElementById('externalIdTitle').textContent = kind === 'agency' ? `Agency ${id}` : `User ${id} (${agency})`;
    document.getElementById('externalIdSource').value = source || '';
    document.getElementById('externalIdValue').value = value || '';
    showModal('externalIdModal');
}

function saveExternalId() {
    const t = externalIdTarget;
    if (!t) return;
    const body = {
        external_source: document.getElementById('externalIdSource').value.trim(),
        external_id: document.getElementById('externalIdValue').value.trim()
    };
    const url = t.kind === 'agency'
        ? `/api/agencies/${encodeURIComponent(t.id)}/external-id`
        : `/api/users/${encodeURIComponent(t.id)}/external-id?agency=${encodeURIComponent(t.agency)}`;
    const statusId = t.kind === 'agency' ? 'agency-status' : 'user-status';
    fetch(url, { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
        .then(r => r.json().catch(() => ({})).then(data => { if (!r.ok) throw new Error(data.error || `Server error (${r.status})`); return data; }))
        .then(() => {
            closeModal('externalIdModal');
            showStatus(statusId, body.external_id ? 'External ID saved' : 'External ID removed', 'success');
            if (t.kind === 'agency') fetchAgencies();
            else { closeModal('editUserModal'); fetchUsers(); }
        })
        .catch(err => showStatus(statusId, `Failed to save external ID: ${err.message}`, 'error'));
}

// --- Sign out phones ---

function signOutPhones(username, agency) {
    if (!confirm(`Sign out every phone using "${username}"?\n\nPhones enrolled by QR code lose their key and need a new QR code. Phones signed in with the password are disconnected and must sign in again. The password itself keeps working — reset it too if it may have been shared.`)) return;
    const agencyParam = agency ? `?agency=${encodeURIComponent(agency)}` : '';
    fetch(`/api/users/${encodeURIComponent(username)}/sign-out-phones${agencyParam}`, { method: 'POST' })
    .then(r => r.json().then(data => ({ ok: r.ok, data })))
    .then(({ ok, data }) => {
        if (!ok) throw new Error(data.error || 'Failed');
        showStatus('user-status', `Signed out phones for "${username}"`, 'success');
        addLog(`Signed out phones for "${username}" (${data.removed || 0} QR key(s) removed)`, 'success');
        fetchUsers();
    })
    .catch(err => showStatus('user-status', `Failed to sign out phones: ${err.message}`, 'error'));
}

// clearSignInLock (super admin): the dashboard sign-in of this account was
// locked for new devices after wrong passwords from many addresses.
function clearSignInLock(username, agency) {
    if (!confirm(`Clear the dashboard sign-in lock of "${username}"?\n\nDo this when the owner needs to sign in from a new device now. Addresses that sent the wrong passwords stay locked.`)) return;
    const agencyParam = agency ? `?agency=${encodeURIComponent(agency)}` : '';
    fetch(`/api/users/${encodeURIComponent(username)}/clear-signin-lock${agencyParam}`, { method: 'POST' })
    .then(r => r.json().then(data => ({ ok: r.ok, data })))
    .then(({ ok, data }) => {
        if (!ok) throw new Error(data.error || 'Failed');
        showStatus('user-status', `Sign-in lock cleared for "${username}"`, 'success');
        fetchUsers();
    })
    .catch(err => showStatus('user-status', `Failed to clear the sign-in lock: ${err.message}`, 'error'));
}

// --- Delete User ---

// deleteUserPrompt is the Delete confirmation: the guests the account
// invited from the app are deleted with it (identity.go).
function deleteUserPrompt(u, username) {
    let msg = `Delete user "${username}"? This cannot be undone.`;
    const n = (u && u.invited_guests) || 0;
    const unused = (u && u.unused_guest_invites) || 0;
    const parts = [];
    if (n) parts.push(`${n} ${n === 1 ? 'guest' : 'guests'} it invited from the app ${n === 1 ? 'is' : 'are'} deleted too and signed out.`);
    if (unused) parts.push(`${unused} guest ${unused === 1 ? 'invite' : 'invites'} nobody has used yet ${unused === 1 ? 'is' : 'are'} cancelled.`);
    if (parts.length) msg += '\n\n' + parts.join(' ');
    return msg;
}

function deleteUser(username, agency) {
    const u = (allUsers || []).find(x => x.username === username && (x.agency_id || 'default') === (agency || 'default'));
    if (!confirm(deleteUserPrompt(u, username))) return;

    const agencyParam = agency ? `?agency=${encodeURIComponent(agency)}` : '';
    fetch(`/api/users/${encodeURIComponent(username)}${agencyParam}`, { method: 'DELETE' })
    .then(r => {
        if (!r.ok) {
            return r.text().then(text => {
                try {
                    const d = JSON.parse(text);
                    throw new Error(d.error || 'Failed');
                } catch (e) {
                    if (e.message && e.message !== 'Failed') throw e;
                    throw new Error(`Server error (${r.status})`);
                }
            });
        }
        return r.json();
    })
    .then(data => {
        const g = data && data.guests_removed ? ` (${data.guests_removed} invited ${data.guests_removed === 1 ? 'guest' : 'guests'} deleted too)` : '';
        showStatus('user-status', `User "${username}" deleted${g}`, 'success');
        addLog(`User "${username}" deleted${g}`, 'success');
        fetchUsers();
    })
    .catch(err => {
        showStatus('user-status', `Failed to delete user: ${err.message}`, 'error');
        addLog(`Failed to delete user: ${err.message}`, 'error');
    });
}

// --- Single sign-on (sso_switch.go) ---

// Where a role through single sign-on comes from: TAK Portal's agency admins
// (tak_portal_admins.go) or the provider's MeshRelay groups.
function ssoRoleTitle(user) {
    if (user.sso_role_others) {
        return 'This person is an agency admin of several agencies through single sign-on, works in one at a time and changes over with the agency switcher. '
            + 'The role follows TAK Portal or the identity provider\'s groups, not the role set here.';
    }
    return user.sso_role_source === 'takportal'
        ? 'This person is an agency admin of this agency in TAK Portal and signs in to the dashboard through single sign-on. The role follows TAK Portal, not the role set here.'
        : 'This person signs in to the dashboard through single sign-on. The role comes from the identity provider\'s groups, not from the role set here.';
}

function ssoRoleLabel(role, agency) {
    if (role === 'super_admin') return 'Super admin';
    if (role === 'agency_admin') return `Agency admin of ${agency}`;
    if (role === 'dispatch') return `Dispatch for ${agency}`;
    return role;
}

// The Role list of a row. It goes back to the role the server gave until the
// change is made: a cancelled or refused one never stays on the page.
function changeUserRole(select, username, agency) {
    const role = select.value, was = select.dataset.current;
    select.value = was;
    if (role === was) return;
    if (role === 'dispatch') return setSSODispatch(username, agency, true);
    if (was === 'dispatch') {
        if (role === 'user') return setSSODispatch(username, agency, false);
        if (!confirm(`"${username}" is a dispatcher through single sign-on now.\n\nWith the new role they are an admin instead: their open console closes, and they sign in with a dashboard password you choose next.`)) return;
    }
    updateUserRole(username, role, agency);
}

function setSSODispatch(username, agency, on) {
    if (!confirm(on
        ? `Make "${username}" a dispatcher of ${agency}?\n\nThey sign in with their single sign-on (TAK Portal) account and get the Command console of this agency: its map, channels, messages and recordings. They get no dashboard.`
        : `Remove "${username}" as a dispatcher of ${agency}?\n\nTheir open console closes now. They are a plain user again: the phone keeps working, no console and no dashboard.`)) return;
    fetch(`/api/users/${encodeURIComponent(username)}/sso-dispatch?agency=${encodeURIComponent(agency)}`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ dispatcher: on })
    }).then(r => r.json().catch(() => ({})).then(data => {
        if (!r.ok) throw new Error(data.error || `Server error (${r.status})`);
        showStatus('user-status', on ? `"${username}" is a dispatcher now and signs in through single sign-on` : `"${username}" is no longer a dispatcher`, 'success');
        fetchUsers();
    })).catch(err => {
        showStatus('user-status', `Not changed: ${err.message}`, 'error');
        fetchUsers();
    });
}

function switchToSSO(username, agency) {
    if (!confirm(`Switch "${username}" to single sign-on?\n\n`
        + 'Their password dashboard login is removed and every dashboard session signed in with it ends now. '
        + 'From their next single sign-on they reach the dashboard with the role their identity provider groups give. '
        + 'The password no longer opens the dashboard (their phone account and phone password are not changed).\n\n'
        + 'Do this only when you know the single sign-on account of that name is this person.')) return;
    identityPost(`/api/users/${encodeURIComponent(username)}/switch-to-sso?agency=${encodeURIComponent(agency)}`, {})
        .then(() => {
            showStatus('user-status', `"${username}" now signs in to the dashboard through single sign-on`, 'success');
            addLog(`Password dashboard login of "${username}" retired: single sign-on from now on`, 'success');
            fetchUsers();
        })
        .catch(err => showStatus('user-status', `Failed to switch to single sign-on: ${err.message}`, 'error'));
}

// --- Update User Role ---

function updateUserRole(username, newRole, agency, dashboardPassword) {
    const agencyParam = agency ? `?agency=${encodeURIComponent(agency)}` : '';
    const body = { role: newRole };
    if (dashboardPassword) body.password = dashboardPassword;
    fetch(`/api/users/${encodeURIComponent(username)}/role${agencyParam}`, {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.json().then(data => ({ ok: r.ok, data })))
    .then(({ ok, data }) => {
        if (!ok && data.error === 'needs_dashboard_password') {
            // First dashboard login for this account: the admin chooses its
            // password (never copied from the app or a QR code).
            const pw = prompt(`"${username}" has no dashboard login yet.\n\nEnter a dashboard password for them (at least 12 characters):`);
            if (!pw) { fetchUsers(); return null; }
            updateUserRole(username, newRole, agency, pw);
            return null;
        }
        if (!ok) throw new Error(data.error || 'Failed');
        const roleLabel = newRole === 'super_admin' ? 'Super Admin' : newRole === 'admin' ? 'Admin' : 'User';
        if (data.sso) {
            // Linked to the person's single sign-on login: no password.
            showStatus('user-status', `Role updated to "${roleLabel}" for "${username}". They sign in to the dashboard through single sign-on, so no dashboard password was set.`, 'success');
            addLog(`Role updated for "${username}" to ${roleLabel} (single sign-on)`, 'success');
            fetchUsers();
            return;
        }
        showStatus('user-status', `Role updated to "${roleLabel}" for "${username}"`, 'success');
        addLog(`Role updated for "${username}" to ${roleLabel}`, 'success');
        fetchUsers();
    })
    .catch(err => {
        showStatus('user-status', `Failed to update role: ${err.message}`, 'error');
        addLog(`Failed to update role: ${err.message}`, 'error');
        fetchUsers();
    });
}

// --- QR Code ---

let qrExpiryInterval = null;

function showQRCode(username, agencyId) {
    // Generate a fresh enrollment token for existing user
    const agency = agencyId || currentAgencyId || '';
    const agencyParam = agency ? `?agency=${encodeURIComponent(agency)}` : '';

    fetch(`/api/users/${encodeURIComponent(username)}/enroll${agencyParam}`, {
        method: 'POST'
    })
    .then(r => r.json())
    .then(data => {
        if (data.enrollment_token) {
            showQRCodeWithEnrollment(username, data.enrollment_token, data.agency_id || agency);
        } else {
            // Fallback: show QR without enrollment token
            showQRCodeBasic(username, agency);
        }
    })
    .catch(() => {
        showQRCodeBasic(username, agency);
    });
}

function showQRCodeBasic(username, agencyId) {
    const serverUrl = window.location.hostname;
    const agency = agencyId || currentAgencyId || '';
    document.getElementById('qrCodeTitle').textContent = `QR Code for ${username}`;
    document.getElementById('qrServer').textContent = serverUrl;
    document.getElementById('qrUsername').textContent = username;
    document.getElementById('qrPassword').textContent = '(set in app)';

    const expiryEl = document.getElementById('qrExpiry');
    expiryEl.style.display = 'none';
    if (qrExpiryInterval) { clearInterval(qrExpiryInterval); qrExpiryInterval = null; }

    const container = document.getElementById('qrCodeCanvas');
    container.innerHTML = '';

    const qrObj = {
        server: serverUrl,
        port: pttPort,
        username: username
    };
    if (agency) qrObj.agency_id = agency;
    // Server identity key (older apps ignore it).
    if (serverIdentity && serverIdentity.public_key) qrObj.spk = serverIdentity.public_key;
    const fpEl = document.getElementById('qrServerKey');
    if (fpEl) fpEl.textContent = serverIdentity ? serverIdentity.fingerprint.toUpperCase().match(/.{1,4}/g).join(' ') : 'not available';
    const qrData = JSON.stringify(qrObj);

    new QRCode(container, {
        text: qrData,
        width: 256,
        height: 256,
        colorDark: '#000000',
        colorLight: '#ffffff',
        correctLevel: QRCode.CorrectLevel.L
    });

    showModal('qrCodeModal');
}

function showQRCodeWithEnrollment(username, enrollmentToken, agencyId) {
    const serverUrl = window.location.hostname;
    const agency = agencyId || currentAgencyId || '';
    document.getElementById('qrCodeTitle').textContent = `QR Enrollment for ${username}`;
    document.getElementById('qrServer').textContent = serverUrl;
    document.getElementById('qrUsername').textContent = username;
    document.getElementById('qrPassword').textContent = enrollmentToken;

    const container = document.getElementById('qrCodeCanvas');
    container.innerHTML = '';

    const qrObj = {
        server: serverUrl,
        port: pttPort,
        username: username,
        password: enrollmentToken
    };
    if (agency) qrObj.agency_id = agency;
    // Server identity key (older apps ignore it).
    if (serverIdentity && serverIdentity.public_key) qrObj.spk = serverIdentity.public_key;
    const fpEl = document.getElementById('qrServerKey');
    if (fpEl) fpEl.textContent = serverIdentity ? serverIdentity.fingerprint.toUpperCase().match(/.{1,4}/g).join(' ') : 'not available';
    const qrData = JSON.stringify(qrObj);

    new QRCode(container, {
        text: qrData,
        width: 256,
        height: 256,
        colorDark: '#000000',
        colorLight: '#ffffff',
        correctLevel: QRCode.CorrectLevel.L
    });

    // Start expiry countdown (15 minutes from now)
    startExpiryCountdown(15 * 60);
    showModal('qrCodeModal');
}

function startExpiryCountdown(seconds) {
    const expiryEl = document.getElementById('qrExpiry');
    expiryEl.style.display = 'block';
    let remaining = seconds;

    if (qrExpiryInterval) clearInterval(qrExpiryInterval);

    function updateExpiry() {
        if (remaining <= 0) {
            expiryEl.className = 'qr-expiry expired';
            expiryEl.textContent = 'Expired — generate a new QR code';
            clearInterval(qrExpiryInterval);
            qrExpiryInterval = null;
            return;
        }
        const mins = Math.floor(remaining / 60);
        const secs = remaining % 60;
        const timeStr = `${mins}:${secs.toString().padStart(2, '0')}`;

        if (remaining <= 120) {
            expiryEl.className = 'qr-expiry expiring';
            expiryEl.textContent = `One phone only · expires in ${timeStr}`;
        } else {
            expiryEl.className = 'qr-expiry active';
            expiryEl.textContent = `One phone only · expires in ${timeStr}`;
        }
        remaining--;
    }

    updateExpiry();
    qrExpiryInterval = setInterval(updateExpiry, 1000);
}

// Legacy function kept for compatibility
function showQRCodeWithData(username, password, agencyId) {
    showQRCodeWithEnrollment(username, password, agencyId);
}

// --- Setup invites (setup_invites.go, docs/SETUP_INVITES.md) ---
//
// A one-time code for a phone that is not here: sent as a link to the
// public /setup page, whose fragment (never sent to a server) carries the
// QR code's fields and, unless sent separately, the code. The code is shown
// once, in this window, and cleared when it closes.

let setupInvite = null; // { username, agency, code, expiresAt, separate, link }

function inviteLeftText(ms) {
    if (ms <= 0) return 'a moment';
    if (ms < 3600000) return `${Math.max(1, Math.round(ms / 60000))}m`;
    if (ms < 2 * 86400000) return `${Math.round(ms / 3600000)}h`;
    return `${Math.round(ms / 86400000)}d`;
}

// The choices of the Expires list: 1 hour, 24 hours, 72 hours, none past
// the server's longest (which is offered itself when it is in between).
function setupInviteHourChoices(max) {
    const out = [1, 24, 72].filter(h => h <= max);
    if (!out.includes(max) && max > 1 && max < 72) out.push(max);
    return out.sort((a, b) => a - b);
}

function showSetupInvite(username, agency) {
    setupInvite = { username, agency: agency || currentAgencyId || 'default' };
    document.getElementById('setupInviteTitle').textContent = username;
    const sel = document.getElementById('setupInviteHours');
    const choices = setupInviteHourChoices(setupInviteMaxHours);
    sel.innerHTML = choices.map(h => `<option value="${h}">${h === 1 ? '1 hour' : h + ' hours'}</option>`).join('');
    sel.value = String(choices.includes(24) ? 24 : choices[choices.length - 1]);
    document.getElementById('setupInviteSeparate').checked = false;
    document.getElementById('setupInviteError').style.display = 'none';
    document.getElementById('setupInviteCreate').disabled = false;
    document.getElementById('setupInviteForm').style.display = '';
    document.getElementById('setupInviteResult').style.display = 'none';
    showModal('setupInviteModal');
}

// closeSetupInvite clears the code from the page.
function closeSetupInvite() {
    closeModal('setupInviteModal');
    setupInvite = null;
    ['setupInviteCode', 'setupInviteExpiry', 'setupInviteCopied', 'setupSheetCode'].forEach(id => {
        const el = document.getElementById(id);
        if (el) el.textContent = '';
    });
    document.getElementById('setupInviteLink').value = '';
    document.getElementById('setupInviteEmail').setAttribute('href', '#');
    document.getElementById('setupInviteText').setAttribute('href', '#');
    const qr = document.getElementById('setupSheetQr');
    if (qr) qr.innerHTML = '';
}

// base64url of UTF-8 text, no padding.
function b64url(text) {
    const bytes = new TextEncoder().encode(text);
    let bin = '';
    bytes.forEach(b => { bin += String.fromCharCode(b); });
    return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

// The setup details: the dashboard QR code's fields (and the code).
function setupInviteFields(inv, withCode) {
    const o = { server: window.location.hostname, port: pttPort, username: inv.username };
    if (withCode) o.password = inv.code;
    if (inv.agency) o.agency_id = inv.agency;
    if (serverIdentity && serverIdentity.public_key) o.spk = serverIdentity.public_key;
    return o;
}

// The link to the /setup page; the details ride in the fragment.
function setupInviteLink(inv) {
    const o = setupInviteFields(inv, !inv.separate);
    const payload = { server: o.server, port: o.port, username: o.username };
    if (o.agency_id) payload.agency_id = o.agency_id;
    if (o.spk) payload.spk = o.spk;
    if (o.password) payload.password = o.password;
    return `${window.location.origin}/setup#v1.${b64url(JSON.stringify(payload))}`;
}

function setupInviteMessage(inv, short) {
    const when = new Date(inv.expiresAt).toLocaleString();
    const codeLine = inv.separate ? 'Your setup code comes in a separate message.' : `Setup code: ${inv.code}`;
    if (short) {
        return `MeshRelay setup for ${inv.username}: open ${inv.link} on your phone. ${codeLine} It works once and expires ${when}.`;
    }
    return [
        `You are invited to set up MeshRelay on your phone (login: ${inv.username}).`,
        '',
        '1. Install MeshRelay: https://github.com/RyanR3/MeshRelay/releases/latest',
        `2. Open this link on the phone: ${inv.link}`,
        '',
        'Or type these in MeshRelay\'s Settings:',
        `Server address: ${window.location.hostname}`,
        `Port: ${pttPort}`,
        `Agency ID: ${inv.agency}`,
        `Login username: ${inv.username}`,
        inv.separate ? 'Password: the setup code, which comes in a separate message.' : `Password (one-time setup code): ${inv.code}`,
        '',
        `The code works once, for one phone, and expires ${when}.`
    ].join('\n');
}

function createSetupInvite() {
    if (!setupInvite) return;
    const inv = setupInvite;
    const hours = parseInt(document.getElementById('setupInviteHours').value, 10);
    inv.separate = document.getElementById('setupInviteSeparate').checked;
    const btn = document.getElementById('setupInviteCreate');
    btn.disabled = true;
    const err = document.getElementById('setupInviteError');
    err.style.display = 'none';
    const ready = serverIdentity ? Promise.resolve(serverIdentity) : fetchServerIdentity();
    ready.then(() => fetch(`/api/users/${encodeURIComponent(inv.username)}/invite?agency=${encodeURIComponent(inv.agency)}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ hours })
    }))
    .then(r => r.json().then(data => ({ ok: r.ok, data })))
    .then(({ ok, data }) => {
        if (!ok || !data.code) throw new Error(data.error || 'Failed');
        if (setupInvite !== inv) return; // closed meanwhile
        inv.code = data.code;
        inv.agency = data.agency_id || inv.agency;
        inv.expiresAt = Date.parse(data.expires_at);
        inv.link = setupInviteLink(inv);
        document.getElementById('setupInviteCode').textContent = inv.code;
        document.getElementById('setupInviteLink').value = inv.link;
        document.getElementById('setupInviteLinkNote').textContent = inv.separate ? '(without the code)' : '(with the code)';
        document.getElementById('setupInviteExpiry').textContent =
            `One phone only. Expires ${new Date(inv.expiresAt).toLocaleString()} (in ${inviteLeftText(inv.expiresAt - Date.now())})`;
        const subject = 'MeshRelay phone setup';
        document.getElementById('setupInviteEmail').setAttribute('href',
            `mailto:?subject=${encodeURIComponent(subject)}&body=${encodeURIComponent(setupInviteMessage(inv, false))}`);
        document.getElementById('setupInviteText').setAttribute('href', `sms:?&body=${encodeURIComponent(setupInviteMessage(inv, true))}`);
        document.getElementById('setupInviteCopied').textContent = '';
        document.getElementById('setupInviteForm').style.display = 'none';
        document.getElementById('setupInviteResult').style.display = '';
        addLog(`Setup invite created for "${inv.username}"`, 'success');
        fetchUsers();
    })
    .catch(e => {
        err.textContent = `Invite not created: ${e.message}`;
        err.style.display = 'block';
        btn.disabled = false;
    });
}

function copySetupInvite(what) {
    if (!setupInvite || !setupInvite.code) return;
    const text = what === 'code' ? setupInvite.code : setupInvite.link;
    const said = document.getElementById('setupInviteCopied');
    const done = () => { said.textContent = what === 'code' ? 'Code copied.' : 'Link copied.'; };
    const fallback = () => {
        // Without the clipboard API (plain http): select the text and copy.
        const ta = document.createElement('textarea');
        ta.value = text;
        document.body.appendChild(ta);
        ta.select();
        let ok = false;
        try { ok = document.execCommand('copy'); } catch (e) { ok = false; }
        ta.remove();
        if (ok) done(); else said.textContent = 'Could not copy: select it and copy by hand.';
    };
    if (navigator.clipboard && window.isSecureContext) {
        navigator.clipboard.writeText(text).then(done, fallback);
    } else {
        fallback();
    }
}

// The print-styled sheet: server, username, code, QR and expiry (always
// with the code: the sheet is what the person is handed).
function printSetupSheet() {
    const inv = setupInvite;
    if (!inv || !inv.code) return;
    const f = setupInviteFields(inv, true);
    document.getElementById('setupSheetServer').textContent = f.server;
    document.getElementById('setupSheetPort').textContent = String(f.port);
    document.getElementById('setupSheetAgency').textContent = inv.agency;
    document.getElementById('setupSheetUser').textContent = inv.username;
    document.getElementById('setupSheetCode').textContent = inv.code;
    document.getElementById('setupSheetExpiry').textContent = new Date(inv.expiresAt).toLocaleString();
    const box = document.getElementById('setupSheetQr');
    box.innerHTML = '';
    const q = { server: f.server, port: f.port, username: f.username, password: f.password };
    if (f.agency_id) q.agency_id = f.agency_id;
    if (f.spk) q.spk = f.spk;
    new QRCode(box, { text: JSON.stringify(q), width: 220, height: 220, colorDark: '#000000', colorLight: '#ffffff', correctLevel: QRCode.CorrectLevel.L });
    document.body.classList.add('printing-setup-sheet');
    const after = () => { document.body.classList.remove('printing-setup-sheet'); window.removeEventListener('afterprint', after); };
    window.addEventListener('afterprint', after);
    window.print();
}

function cancelSetupInvite(username, agency) {
    if (!confirm(`Cancel the setup invite of "${username}"?\n\nIts code and link stop working at once.`)) return;
    fetch(`/api/users/${encodeURIComponent(username)}/invite?agency=${encodeURIComponent(agency || 'default')}`, { method: 'DELETE' })
    .then(r => r.json().then(data => ({ ok: r.ok, data })))
    .then(({ ok, data }) => {
        if (!ok) throw new Error(data.error || 'Failed');
        showStatus('user-status', `Setup invite of "${username}" cancelled`, 'success');
        addLog(`Setup invite of "${username}" cancelled`, 'success');
        fetchUsers();
    })
    .catch(err => showStatus('user-status', `Failed to cancel the invite: ${err.message}`, 'error'));
}

// --- Mutual Aid ---

// Lists rebuilt from a fetch. Two loads can be in flight at once (a save
// handler reloads the list while the dashboard socket or a poll asks for the
// same page), and their answers can arrive in either order: latestLoad(key)
// numbers each load and tells the caller whether it is still the newest, so
// an older answer never replaces a newer one.
const loadSeqs = {};
function latestLoad(key) {
    const n = (loadSeqs[key] || 0) + 1;
    loadSeqs[key] = n;
    return () => loadSeqs[key] === n;
}

// Builder-and-list containers (Mutual Aid and LMR bridges, super admin):
// open "new" builders stay as they are, with what was typed; everything else
// in wrap is replaced by one fresh section built from existingHtml. When no
// builder is open, addBuilder() puts an empty one above the list.
function renderBuilderList(wrap, existingHtml, addBuilder) {
    const builders = Array.from(wrap.querySelectorAll(':scope > .ma-patch-builder'));
    const section = document.createElement('div');
    section.className = 'ma-existing-section';
    section.innerHTML = existingHtml;
    wrap.replaceChildren(...builders, section);
    if (!builders.length) addBuilder();
}

// ===== Mutual Aid — drag-and-drop patch builder =====
//
// Left column lists every agency as a draggable card. Right column holds one or
// more "patch" builders: drag 2+ agencies into a builder, name it, click Create
// → POST /api/mutual-aid. Existing patches render below as read-only cards.

let maBuilderSeq = 0;                 // unique id for each new-patch builder
const maBuilders = {};                // builderId -> Set(agencyId)

// --- Ad-hoc groups (Mutual Aid page) ----------------------------------------
// GET /api/adhoc-groups lists the live ones with their units; DELETE
// /api/adhoc-groups/{agency}/{channel} dissolves one; more units
// are invited, or one taken out, with adhoc_members.go.

let adhocGroups = [];
let adhocAdd = null;   // { group, people, picked } while the dialog is open

function fetchAdhocGroups() {
    const list = document.getElementById('adhoc-list');
    if (!list || (currentRole !== 'super_admin' && currentRole !== 'agency_admin')) return;
    fetch('/api/adhoc-groups')
        .then(r => r.json())
        .then(groups => renderAdhocGroups(Array.isArray(groups) ? groups : []))
        .catch(err => { list.innerHTML = `<div class="dir-empty dir-empty-quiet">Could not load: ${escapeHtml(err.message)}</div>`; });
}

function renderAdhocGroups(groups) {
    const list = document.getElementById('adhoc-list');
    const count = document.getElementById('adhoc-count');
    if (count) count.textContent = groups.length ? `${groups.length} live` : '';
    if (!groups.length) {
        list.innerHTML = '<div class="dir-empty dir-empty-quiet">No ad-hoc groups right now.</div>';
        return;
    }
    groups.sort((a, b) => String(a.agency_id).localeCompare(String(b.agency_id)) || a.channel - b.channel);
    adhocGroups = groups;
    list.innerHTML = groups.map((g, i) => {
        const units = (g.units || []).map((u, j) => `<span class="adhoc-unit${u.invited ? ' pending' : ''}"${u.online ? '' : ' title="Not signed in now"'}>${escapeHtml(adhocUnitText(u, g))}${u.invited ? ' (invited)' : u.online ? '' : ' (offline)'}${u.creator ? '' : `<button onclick="removeAdhocUnit(${i}, ${j})">${u.invited ? 'Withdraw' : 'Remove'}</button>`}</span>`).join('');
        const since = g.created_at ? new Date(g.created_at).toLocaleString() : '';
        const sub = [mapAgencyLabel(g.agency_id), 'channel ' + g.channel,
            g.created_by ? 'started by ' + g.created_by : '', since ? 'since ' + since : ''].filter(Boolean).join(' · ');
        return `<div class="dir-row adhoc-row">
            <div class="dir-row-text">
                <span class="dir-row-name">${escapeHtml(g.name || ('Group ' + g.channel))}</span>
                <span class="dir-row-sub">${escapeHtml(sub)}</span>
                <div class="adhoc-units">${units}</div>
            </div>
            <div class="dir-row-badges"><span class="dir-badge">${escapeHtml(String(g.members || 0))} member${g.members === 1 ? '' : 's'}</span></div>
            <div class="adhoc-actions"><button class="btn-secondary adhoc-add" onclick="showAdhocAdd(${i})">Add members</button>
            <button class="btn-secondary adhoc-remove" onclick="removeAdhocGroup(${jsArg(g.agency_id)}, ${jsArg(g.channel)}, ${jsArg(g.name || '')})">Remove group</button></div>
        </div>`;
    }).join('');
}

// adhocUnitText: the callsign, with the agency when it is not the group's.
function adhocUnitText(u, g) {
    return u.username + (u.agency_id !== g.agency_id ? ` (${u.agency || u.agency_id})` : '');
}

function adhocCall(g, path, body) {
    const url = '/api/adhoc-groups/' + encodeURIComponent(g.agency_id) + '/' + encodeURIComponent(g.channel) + path;
    return fetch(url, body ? { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) } : undefined)
        .then(r => r.json().then(d => {
            if (!r.ok || d.error) throw new Error(d.error || ('Server error ' + r.status));
            return d;
        }));
}

function removeAdhocUnit(i, j) {
    const g = adhocGroups[i], u = g && (g.units || [])[j];
    if (!u) return;
    if (!u.invited && !confirm(`Take ${adhocUnitText(u, g)} out of the group "${g.name || g.channel}"?`)) return;
    adhocCall(g, '/members/remove', { id: g.id, agency_id: u.agency_id, username: u.username })
        .then(() => showStatus('adhoc-status', `${adhocUnitText(u, g)} is no longer ${u.invited ? 'invited to' : 'in'} "${g.name || g.channel}"`, 'success'))
        .catch(err => showStatus('adhoc-status', 'Could not remove: ' + err.message, 'error'))
        .then(fetchAdhocGroups);
}

function showAdhocAdd(i) {
    const g = adhocGroups[i];
    if (!g) return;
    adhocAdd = { group: g, people: null, picked: new Set() };
    document.getElementById('adhoc-add-title').textContent = `Group "${g.name || g.channel}"`;
    document.getElementById('adhoc-add-search').value = '';
    document.getElementById('adhoc-add-list').innerHTML = '';
    document.getElementById('adhoc-add-status').textContent = 'Loading units...';
    document.getElementById('adhoc-add-send').disabled = true;
    showModal('adhocAddModal');
    const target = adhocAdd;
    adhocCall(g, '/people').then(people => {
        if (adhocAdd !== target) return;
        target.people = people.map(p => ({ ...p, key: p.agency_id + ':' + p.username }));
        renderAdhocPeople();
    }).catch(err => { if (adhocAdd === target) document.getElementById('adhoc-add-status').textContent = 'Failed to load units: ' + err.message; });
}

function renderAdhocPeople() {
    if (!adhocAdd || !adhocAdd.people) return;
    const words = document.getElementById('adhoc-add-search').value.trim().toLowerCase().split(/\s+/).filter(Boolean);
    const own = adhocAdd.group.agency_id;
    const cmp = (a, b) => (b.agency_id === own) - (a.agency_id === own)
        || (a.agency || '').localeCompare(b.agency || '') || a.username.localeCompare(b.username);
    const found = adhocAdd.people.map((p, i) => ({ p, i })).filter(({ p }) => {
        const t = `${p.username} ${p.agency}`.toLowerCase();
        return words.every(w => t.includes(w));
    }).sort((a, b) => cmp(a.p, b.p));
    const shown = found.slice(0, HS_ASSIGN_SHOWN);
    document.getElementById('adhoc-add-list').innerHTML = shown.map(({ p, i }) =>
        `<label><input type="checkbox" ${adhocAdd.picked.has(p.key) ? 'checked' : ''} onchange="pickAdhocPerson(${i}, this.checked)">
            <span>${escapeHtml(p.username)} <span class="list-hint">${escapeHtml(p.agency || p.agency_id)}${p.invited ? ', invited already: sends it again' : ''}</span></span></label>`).join('')
        + (found.length > shown.length ? `<div class="list-hint">${found.length - shown.length} more: search to find them</div>` : '');
    adhocPickedText();
}

function adhocPickedText() {
    const n = adhocAdd.picked.size;
    document.getElementById('adhoc-add-status').textContent = !adhocAdd.people.length ? 'Nobody else is signed in who could be invited.'
        : n ? `${n} chosen` : 'Choose who to invite.';
    document.getElementById('adhoc-add-send').disabled = !n;
}

function pickAdhocPerson(i, on) {
    const p = adhocAdd.people[i];
    if (on) adhocAdd.picked.add(p.key); else adhocAdd.picked.delete(p.key);
    adhocPickedText();
}

function sendAdhocInvites() {
    if (!adhocAdd || !adhocAdd.picked.size) return;
    const g = adhocAdd.group, send = document.getElementById('adhoc-add-send');
    const members = adhocAdd.people.filter(p => adhocAdd.picked.has(p.key)).map(p => ({ agency_id: p.agency_id, username: p.username }));
    send.disabled = true;
    adhocCall(g, '/members', { id: g.id, members }).then(d => {
        closeModal('adhocAddModal');
        adhocAdd = null;
        const missing = d.not_online || [];
        showStatus('adhoc-status', `Invited ${d.invited} unit${d.invited === 1 ? '' : 's'} to "${g.name || g.channel}"`
            + (missing.length ? `. Not signed in any more: ${missing.join(', ')}` : ''), missing.length ? 'warning' : 'success');
        fetchAdhocGroups();
    }).catch(err => {
        send.disabled = false;
        document.getElementById('adhoc-add-status').textContent = err.message;
    });
}

function removeAdhocGroup(agency, channel, name) {
    if (!confirm(`Remove the ad-hoc group "${name || 'channel ' + channel}"? Its members are moved off channel ${channel}.`)) return;
    fetch('/api/adhoc-groups/' + encodeURIComponent(agency) + '/' + encodeURIComponent(channel), { method: 'DELETE' })
        .then(r => r.json().catch(() => ({})).then(d => {
            if (!r.ok || d.error) throw new Error(d.error || ('Server error ' + r.status));
            showStatus('adhoc-status', `Ad-hoc group "${name || channel}" removed`, 'success');
            fetchAdhocGroups();
        }))
        .catch(err => { showStatus('adhoc-status', 'Could not remove: ' + err.message, 'error'); fetchAdhocGroups(); });
}

function fetchMutualAid() {
    // Load agencies (left pool) and existing links in parallel.
    const latest = latestLoad('mutual-aid');
    Promise.all([
        fetch('/api/agencies').then(r => r.json()).catch(() => []),
        fetch('/api/mutual-aid').then(r => r.json()).catch(() => [])
    ]).then(([agencies, links]) => {
        if (!latest()) return;
        agenciesList = agencies || [];
        renderAgencyPool(agenciesList);
        renderPatches(links || []);
    }).catch(err => console.error('Failed to load mutual aid:', err));
}

function renderAgencyPool(agencies) {
    const pool = document.getElementById('ma-agency-pool');
    const countEl = document.getElementById('ma-agency-count');
    if (!pool) return;
    if (countEl) countEl.textContent = agencies.length;

    if (!agencies.length) {
        pool.innerHTML = '<div class="ma-empty">No agencies yet. Create agencies first.</div>';
        return;
    }
    pool.innerHTML = agencies.map(a => `
        <div class="ma-agency-card" draggable="true" data-agency-id="${escapeAttr(a.id)}"
             ondragstart="maDragStart(event)" ondragend="maDragEnd(event)">
            <div class="ma-agency-name">${escapeHtml(a.name)}</div>
            <div class="ma-agency-id">${escapeHtml(a.id)}</div>
        </div>`).join('');
}

function renderPatches(links) {
    const wrap = document.getElementById('ma-patches');
    if (!wrap) return;

    let existingHtml = '';
    if (links.length) {
        existingHtml = '<div class="ma-existing-label">Active Patches</div>' + links.map(link => {
            const safeId = escapeAttr(link.id);
            const names = (link.agency_names || link.agencies || []);
            const chips = (link.agencies || []).map((aid, i) =>
                `<span class="ma-chip">${escapeHtml(names[i] || aid)}</span>`).join('');
            const created = link.created_at ? new Date(link.created_at).toLocaleDateString() : '';
            return `<div class="ma-patch-card ma-patch-existing">
                <div class="ma-patch-card-head">
                    <span class="ma-patch-title">${escapeHtml(link.channel_name || ('Channel ' + link.channel))}</span>
                    <button class="ma-patch-remove" onclick="deleteMutualAidLink(${jsArg(link.id)})" title="Remove patch">&times;</button>
                </div>
                <div class="ma-patch-chips">${chips}</div>
                <div class="ma-patch-meta">Channel ${link.channel} &middot; ${(link.agencies||[]).length} agencies${created ? ' &middot; ' + created : ''}</div>
            </div>`;
        }).join('');
    }

    // Keep open builders (with what was typed), replace everything else; with
    // none open, start one empty builder so the user can begin.
    renderBuilderList(wrap, existingHtml, addPatchBuilder);
}

function addPatchBuilder() {
    const wrap = document.getElementById('ma-patches');
    if (!wrap) return;
    const id = 'mab-' + (++maBuilderSeq);
    maBuilders[id] = new Set();
    const html = `
        <div class="ma-patch-card ma-patch-builder" id="${id}">
            <input type="text" class="ma-patch-name" placeholder="Patch name (e.g. Fire Response)" />
            <div class="ma-dropzone" ondragover="maDragOver(event)" ondragleave="maDragLeave(event)"
                 ondrop="maDrop(event,'${id}')">
                <div class="ma-dropzone-hint">Drag agencies here (2 or more)</div>
                <div class="ma-dropzone-items"></div>
            </div>
            <div class="ma-patch-actions">
                <button class="btn-primary ma-create-btn" onclick="createPatch('${id}')" disabled>Create Patch</button>
                <button class="ma-patch-cancel" onclick="removeBuilder('${id}')">Clear</button>
            </div>
        </div>`;
    // Insert builders at the TOP (before existing patches).
    const existing = wrap.querySelector('.ma-existing-section, .ma-existing-label');
    if (existing) existing.insertAdjacentHTML('beforebegin', html);
    else wrap.insertAdjacentHTML('afterbegin', html);
}

function removeBuilder(id) {
    delete maBuilders[id];
    const el = document.getElementById(id);
    if (el) el.remove();
    // Always keep at least one builder available.
    const wrap = document.getElementById('ma-patches');
    if (wrap && !wrap.querySelector('.ma-patch-builder')) addPatchBuilder();
}

// --- drag handlers ---
function maDragStart(e) {
    e.dataTransfer.setData('text/plain', e.target.dataset.agencyId);
    e.dataTransfer.setData('agency-name', e.target.querySelector('.ma-agency-name').textContent);
    e.target.classList.add('ma-dragging');
    e.dataTransfer.effectAllowed = 'copy';
}
function maDragEnd(e) { e.target.classList.remove('ma-dragging'); }
function maDragOver(e) { e.preventDefault(); e.currentTarget.classList.add('ma-dropzone-over'); e.dataTransfer.dropEffect = 'copy'; }
function maDragLeave(e) { e.currentTarget.classList.remove('ma-dropzone-over'); }

function maDrop(e, builderId) {
    e.preventDefault();
    e.currentTarget.classList.remove('ma-dropzone-over');
    const agencyId = e.dataTransfer.getData('text/plain');
    const agencyName = e.dataTransfer.getData('agency-name') || agencyId;
    if (!agencyId) return;
    const set = maBuilders[builderId];
    if (!set || set.has(agencyId)) return; // no dupes
    set.add(agencyId);

    const items = document.querySelector(`#${builderId} .ma-dropzone-items`);
    const chip = document.createElement('span');
    chip.className = 'ma-chip ma-chip-removable';
    chip.dataset.agencyId = agencyId;
    chip.innerHTML = escapeHtml(agencyName) +
        ` <span class="ma-chip-x" onclick="removeFromPatch('${builderId}',${jsArg(agencyId)},this)">&times;</span>`;
    items.appendChild(chip);
    refreshBuilderState(builderId);
}

function removeFromPatch(builderId, agencyId, chipX) {
    const set = maBuilders[builderId];
    if (set) set.delete(agencyId);
    const chip = chipX.closest('.ma-chip');
    if (chip) chip.remove();
    refreshBuilderState(builderId);
}

function refreshBuilderState(builderId) {
    const el = document.getElementById(builderId);
    if (!el) return;
    const count = maBuilders[builderId] ? maBuilders[builderId].size : 0;
    const hint = el.querySelector('.ma-dropzone-hint');
    if (hint) hint.style.display = count > 0 ? 'none' : '';
    const btn = el.querySelector('.ma-create-btn');
    if (btn) {
        btn.disabled = count < 2;
        btn.textContent = count < 2 ? `Create Patch (${count}/2)` : `Create Patch (${count} agencies)`;
    }
}

function createPatch(builderId) {
    const el = document.getElementById(builderId);
    if (!el) return;
    const set = maBuilders[builderId];
    const agencies = set ? Array.from(set) : [];
    const nameInput = el.querySelector('.ma-patch-name');
    const channelName = nameInput.value.trim();

    if (agencies.length < 2) {
        showStatus('mutual-aid-status', 'Drag at least two agencies into the patch', 'warning');
        return;
    }
    if (!channelName) {
        showStatus('mutual-aid-status', 'Give the patch a name first', 'warning');
        nameInput.focus();
        return;
    }

    const btn = el.querySelector('.ma-create-btn');
    if (btn) { btn.disabled = true; btn.textContent = 'Creating…'; }

    fetch('/api/mutual-aid', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ agencies: agencies, channel_name: channelName })
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) {
            showStatus('mutual-aid-status', data.error, 'error');
            if (btn) { btn.disabled = false; refreshBuilderState(builderId); }
            return;
        }
        showStatus('mutual-aid-status', `Patch "${channelName}" created — all clients notified`, 'success');
        removeBuilder(builderId);   // clear this builder
        fetchMutualAid();           // reload existing patches
    })
    .catch(err => {
        showStatus('mutual-aid-status', 'Failed to create patch: ' + err.message, 'error');
        if (btn) { btn.disabled = false; refreshBuilderState(builderId); }
    });
}

function deleteMutualAidLink(id) {
    if (!confirm('Remove this patch? Agencies will no longer be able to communicate on this channel.')) {
        return;
    }
    fetch('/api/mutual-aid/' + id, { method: 'DELETE' })
    .then(r => r.json())
    .then(data => {
        if (data.error) {
            showStatus('mutual-aid-status', data.error, 'error');
            return;
        }
        showStatus('mutual-aid-status', 'Patch removed', 'success');
        fetchMutualAid();
    })
    .catch(err => {
        showStatus('mutual-aid-status', 'Failed to remove patch: ' + err.message, 'error');
    });
}

// Small helper for safe attribute values (single-quote / HTML safe).
function escapeAttr(s) {
    return String(s == null ? '' : s).replace(/&/g,'&amp;').replace(/'/g,'&#39;').replace(/"/g,'&quot;').replace(/</g,'&lt;').replace(/>/g,'&gt;');
}

// ===== Zello Bridges =====

let zelloBridgesPoll = null;

let zelloRenderKey = ''; // signature of the last full render (to avoid clobbering)

function fetchZelloBridges() {
    const latest = latestLoad('zello-bridges');
    Promise.all([
        fetch('/api/zello-bridges').then(r => r.json()),
        fetch('/api/users').then(r => r.json()).catch(() => [])
    ]).then(([bridges, users]) => {
        if (!latest()) return;
        lmrUsers = Array.isArray(users) ? users : [];
        renderZelloBridges(bridges);
    }).catch(err => console.error('Failed to fetch zello bridges:', err));

    // Poll every 5s while on this page. IMPORTANT: only do a full re-render when
    // the bridge SET/connection-state actually changes — otherwise a poll would
    // rebuild the cards and reset an in-progress channel dropdown selection back
    // to the server value before the user hits Apply. When nothing structural
    // changed, just refresh the status dots in place.
    if (zelloBridgesPoll) clearInterval(zelloBridgesPoll);
    zelloBridgesPoll = setInterval(() => {
        const page = document.getElementById('page-zello-bridges');
        if (!page || !page.classList.contains('active')) {
            clearInterval(zelloBridgesPoll); zelloBridgesPoll = null; return;
        }
        const latestPoll = latestLoad('zello-bridges');
        fetch('/api/zello-bridges')
            .then(r => r.json())
            .then(b => {
                if (!latestPoll() || !Array.isArray(b)) return;
                const key = b.map(x => `${x.id}:${x.status}:${x.enabled}`).join('|');
                if (key === zelloRenderKey) {
                    updateZelloStatusInPlace(b);   // no structural change → don't rebuild
                } else {
                    renderZelloBridges(b);         // connection state changed → full render
                }
            })
            .catch(() => {});
    }, 5000);
}

// Update only the status dot/label + error text on existing cards, leaving the
// channel dropdowns (and any unsaved selection) untouched.
function updateZelloStatusInPlace(bridges) {
    bridges.forEach(b => {
        const card = document.querySelector(`[data-zbid="${CSS.escape(String(b.id))}"]`);
        if (!card) return;
        const dot = zelloStatusColor(b.status);
        const dotEl = card.querySelector('.zb-dot');
        const statusEl = card.querySelector('.zb-status');
        if (dotEl) { dotEl.style.background = dot; dotEl.style.boxShadow = `0 0 6px ${dot}66`; }
        if (statusEl) { statusEl.style.color = dot; statusEl.textContent = b.enabled ? (b.status || 'disconnected') : 'disabled'; }
    });
}

function zelloStatusColor(status) {
    return status === 'connected' ? '#34D399'
         : status === 'connecting' ? '#FBBF24'
         : status === 'error' ? '#F87171' : '#6E7681';
}

function renderZelloBridges(bridges) {
    const list = document.getElementById('zello-bridges-list');
    const empty = document.getElementById('zello-bridges-empty');
    if (!list) return;
    if (!Array.isArray(bridges)) bridges = []; // guard against error objects / non-arrays
    zelloSuperList = bridges;
    if (!bridges.length) {
        list.innerHTML = '';
        if (empty) empty.style.display = 'block';
        return;
    }
    if (empty) empty.style.display = 'none';
    list.innerHTML = bridges.map(b => {
        const dot = zelloStatusColor(b.status);
        const statusLabel = b.enabled ? (b.status || 'disconnected') : 'disabled';
        const err = b.last_error ? `<div class="zb-error">${escapeHtml(b.last_error)}</div>` : '';
        const safeId = escapeAttr(b.id);
        // Channel-mapping list (one row per Zello↔Mesh pair) shown once connected.
        const connected = b.status === 'connected';
        const mappings = Array.isArray(b.mappings) ? b.mappings : [];
        const rowsHtml = mappings.map((m, idx) =>
            mappingRowHtml(safeId, idx, m.zello_channel, m.mesh_channel,
                           m.agency_id || b.agency_id, m.extra_agencies || [])).join('');
        const mapRow = connected ? `
            <div class="zb-maps" id="zbmaps-${safeId}" data-agency="${escapeAttr(b.agency_id || '')}">
                ${rowsHtml || '<div class="zb-map-empty">No channels mapped yet. Add one below.</div>'}
                <div class="zb-map-controls">
                    <button class="btn-secondary zb-addmap" onclick="addMappingRow(${jsArg(b.id)})">+ Add channel</button>
                    <button class="btn-primary zb-apply" onclick="applyZelloMapping(${jsArg(b.id)})">Apply</button>
                </div>
            </div>` : '';

        return `<div class="zb-card" data-zbid="${safeId}">
            <div class="zb-card-main">
                <div class="zb-card-head">
                    <span class="zb-dot" style="background:${dot};box-shadow:0 0 6px ${dot}66;"></span>
                    <span class="zb-name">${escapeHtml(b.name)}</span>
                    <span class="zb-status" style="color:${dot};">${escapeHtml(statusLabel)}</span>
                    <span class="zb-net">${escapeHtml(b.network)} &middot; ${escapeHtml(b.agency_id)}</span>
                </div>
                ${mapRow}
                ${zelloTxSections(b, '/api/zello-bridges/', true)}
                ${err}
            </div>
            <div class="zb-actions">
                <button class="btn-secondary zb-toggle" onclick="toggleZelloBridge(${jsArg(b.id)})">${b.enabled ? 'Disable' : 'Enable'}</button>
                <button class="btn-action" title="Guests can always listen. This decides whether they may transmit toward Zello." onclick="zelloGuests(${jsArg(b.id)}, ${b.allow_guests ? 'true' : 'false'})">Guests: ${b.allow_guests ? 'can transmit' : 'listen only'}</button>
                <button class="btn-action" onclick="editZelloBridge(${jsArg(b)})">Edit</button>
                <button class="btn-action delete" onclick="deleteZelloBridge(${jsArg(b.id)})">Delete</button>
            </div>
        </div>`;
    }).join('');

    // Remember what we rendered so the poll can tell if a rebuild is needed.
    zelloRenderKey = bridges.map(x => `${x.id}:${x.status}:${x.enabled}`).join('|');

    // After rendering, load the live Zello channel list into each connected card's
    // mapping dropdowns.
    bridges.filter(b => b.status === 'connected').forEach(b => loadCardZelloChannels(b.id));
}

// "Who can transmit" for every mapped Zello channel of a bridge (owner or
// server admin). Each channel is listen only until someone chooses otherwise.
function zelloTxSections(b, base, isSuper) {
    return (b.transmit || []).filter(t => t.zello_channel).map(t =>
        `<div class="chimg-row"><span class="lmr-atak-label">Image: ${escapeHtml(t.zello_channel)}</span>${chImgControl({ kind: 'zello', id: b.id, zello_channel: t.zello_channel }, t.image_id, t.zello_channel)}</div>` +
        lmrTxSection(Object.assign({}, t, { id: b.id }), base, isSuper, t.zello_channel)).join('');
}

// Read-only lines for an agency a Zello bridge is merely shared with: what it
// may do on each of its channels.
function zelloTxRecipientLines(b) {
    return (b.transmit || []).map(t => {
        const parts = [(t.zello_channel || 'channel') + ': ' + (t.tx_summary || 'Listen only')];
        if (t.share_all) parts.push('shared with every agency by the server admin');
        const ok = (t.tx_summary || '').indexOf('You can transmit') === 0;
        return `<div class="lmr-atak lmr-atak-readonly">${lmrAtakStateLine(ok ? true : null, parts.join(' · '))}</div>`;
    }).join('');
}

// Agency <option>s for a mapping row (from the cached agenciesList).
function mappingAgencyOptions(sel) {
    const list = Array.isArray(agenciesList) ? agenciesList : [];
    if (list.length === 0 && sel) {
        // Fallback: at least show the currently-set agency if the list isn't loaded.
        return `<option value="${escapeAttr(sel)}" selected>${escapeHtml(sel)}</option>`;
    }
    return list.map(a =>
        `<option value="${escapeAttr(a.id)}" ${a.id === sel ? 'selected' : ''}>${escapeHtml(a.name || a.id)}</option>`
    ).join('');
}

// One mapping row: Zello channel → Agency → Also shared with → Mesh channel + ×.
function mappingRowHtml(safeId, idx, zello, mesh, agency, extras) {
    const z = zello || '';
    const ex = Array.isArray(extras) ? extras : [];
    return `<div class="zb-map" data-mapidx="${idx}">
        <div class="zb-map-field">
            <label>Zello channel</label>
            <select class="zbmap-zello">
                <option value="${escapeAttr(z)}" selected>${escapeHtml(z || '— select —')}</option>
            </select>
        </div>
        <span class="zb-arrow">&#8646;</span>
        <div class="zb-map-field">
            <label>Agency</label>
            <select class="zbmap-agency" onchange="onMappingAgencyChange(this)">${mappingAgencyOptions(agency || '')}</select>
        </div>
        <div class="zb-map-field zb-share">
            <label>Also shared with</label>
            <button type="button" class="zb-share-btn" onclick="toggleSharePanel(this)"
                    data-extras="${escapeAttr(ex.join(','))}">${escapeHtml(shareLabel(ex))}</button>
            <div class="zb-share-panel hidden">${sharePanelOptions(agency || '', ex)}</div>
        </div>
        <div class="zb-map-field">
            <label>MeshRelay channel</label>
            <select class="zbmap-mesh">${meshChannelOptions(mesh)}</select>
        </div>
        <button class="zb-map-remove" title="Remove" onclick="this.closest('.zb-map').remove()">&times;</button>
    </div>`;
}

// Summary text on the picker button.
function shareLabel(extras) {
    const n = (extras || []).length;
    if (n === 0) return 'None';
    if (n === 1) {
        const a = (agenciesList || []).find(x => x.id === extras[0]);
        return a ? (a.name || a.id) : extras[0];
    }
    return `${n} agencies`;
}

// Checkbox list of every agency EXCEPT the primary (already implied).
function sharePanelOptions(primary, extras) {
    const list = Array.isArray(agenciesList) ? agenciesList : [];
    if (list.length === 0) return `<div class="zb-share-empty">No agencies loaded</div>`;
    const sel = new Set(extras || []);
    const rows = list.map(a => {
        const isPrimary = a.id === primary;
        const label = escapeHtml(a.name || a.id);
        if (isPrimary) {
            return `<label class="zb-share-opt is-primary" title="Primary agency for this mapping">
                <input type="checkbox" checked disabled> ${label} <span>(primary)</span></label>`;
        }
        return `<label class="zb-share-opt">
            <input type="checkbox" value="${escapeAttr(a.id)}" ${sel.has(a.id) ? 'checked' : ''}
                   onchange="onShareToggle(this)"> ${label}</label>`;
    }).join('');
    return rows;
}

// Open/close one picker (closing any other that's open).
function toggleSharePanel(btn) {
    const panel = btn.parentElement.querySelector('.zb-share-panel');
    const wasHidden = panel.classList.contains('hidden');
    document.querySelectorAll('.zb-share-panel').forEach(p => p.classList.add('hidden'));
    if (wasHidden) panel.classList.remove('hidden');
}

// A checkbox changed: refresh the button's summary + stored value.
function onShareToggle(cb) {
    const field = cb.closest('.zb-share');
    const btn = field.querySelector('.zb-share-btn');
    const chosen = Array.from(field.querySelectorAll('.zb-share-panel input[type=checkbox]'))
        .filter(x => x.checked && !x.disabled).map(x => x.value);
    btn.setAttribute('data-extras', chosen.join(','));
    btn.textContent = shareLabel(chosen);
    btn.classList.toggle('has-sel', chosen.length > 0);
}

// Changing the PRIMARY agency rebuilds the panel so the new primary is shown as
// implied, and drops it from the extras if it was checked there.
function onMappingAgencyChange(sel) {
    const row = sel.closest('.zb-map');
    const field = row.querySelector('.zb-share');
    const btn = field.querySelector('.zb-share-btn');
    const panel = field.querySelector('.zb-share-panel');
    const extras = (btn.getAttribute('data-extras') || '').split(',')
        .filter(v => v && v !== sel.value);
    panel.innerHTML = sharePanelOptions(sel.value, extras);
    btn.setAttribute('data-extras', extras.join(','));
    btn.textContent = shareLabel(extras);
    btn.classList.toggle('has-sel', extras.length > 0);
}

// Clicking outside closes any open picker.
document.addEventListener('click', function (e) {
    if (e.target.closest('.zb-share')) return;
    document.querySelectorAll('.zb-share-panel').forEach(p => p.classList.add('hidden'));
});

// Add a blank mapping row to a card, then populate its Zello dropdown.
// Defaults the agency to the bridge's default agency (stashed on the card).
function addMappingRow(id) {
    const wrap = document.getElementById(`zbmaps-${id}`);
    if (!wrap) return;
    const controls = wrap.querySelector('.zb-map-controls');
    const emptyMsg = wrap.querySelector('.zb-map-empty');
    if (emptyMsg) emptyMsg.remove();
    const defAgency = wrap.getAttribute('data-agency') || '';
    const tmp = document.createElement('div');
    tmp.innerHTML = mappingRowHtml(id, Date.now(), '', 10, defAgency, []);
    const row = tmp.firstElementChild;
    controls.before(row);
    if (zelloCardChannels[id]) fillZelloSelect(row.querySelector('.zbmap-zello'), zelloCardChannels[id], '');
}

// MeshRelay channel <option>s for a Zello mapping. Zello has its own block in
// the server's channel map (0-49 talkgroups, 50-98 mutual aid and ad-hoc
// groups, 99 EMERGENCY, 100-149 LMR bridges, 150-199 Zello), so a bridged
// channel arrives as a NEW named channel on clients and cannot collide with a
// talkgroup. Each server-allocated kind also has an extension block, handed out
// by the server only with extended_channels on (channel_ranges.go).
const ZELLO_CHANNEL_MIN = 150;
const ZELLO_CHANNEL_MAX = 199;
const CHANNEL_BLOCKS = {
    mutual_aid: [[50, 98], [10000, 14999]],
    lmr: [[100, 149], [15000, 19999]],
    zello: [[ZELLO_CHANNEL_MIN, ZELLO_CHANNEL_MAX], [20000, 24999]]
};
// channelKindOf: 'talkgroup', 'emergency', 'mutual_aid', 'lmr', 'zello', or ''
// (unassigned), from the number alone, both blocks of each kind.
function channelKindOf(ch) {
    if (ch >= 0 && ch < 50) return 'talkgroup';
    if (ch === 99) return 'emergency';
    for (const kind of Object.keys(CHANNEL_BLOCKS)) {
        if (CHANNEL_BLOCKS[kind].some(([lo, hi]) => ch >= lo && ch <= hi)) return kind;
    }
    return '';
}

function meshChannelOptions(sel) {
    let o = '';
    // A mapping the server put in the extension block keeps its number: list
    // it, or the select would show (and save) another channel.
    if (typeof sel === 'number' && channelKindOf(sel) === 'zello' && (sel < ZELLO_CHANNEL_MIN || sel > ZELLO_CHANNEL_MAX)) {
        o += `<option value="${sel}" selected>Bridge channel ${sel}</option>`;
    }
    for (let i = ZELLO_CHANNEL_MIN; i <= ZELLO_CHANNEL_MAX; i++) {
        o += `<option value="${i}" ${i === sel ? 'selected' : ''}>Bridge channel ${i}</option>`;
    }
    return o;
}

let zelloCardChannels = {}; // id -> cached channel names

function fillZelloSelect(sel, channels, keep) {
    if (!sel) return;
    const cur = keep !== undefined ? keep : sel.value;
    sel.innerHTML = channels.map(c =>
        `<option value="${escapeAttr(c)}" ${c === cur ? 'selected' : ''}>${escapeHtml(c)}</option>`).join('');
}

// Populate ALL mapping-row Zello dropdowns on a card from the live account list.
function loadCardZelloChannels(id) {
    const wrap = document.getElementById(`zbmaps-${id}`);
    if (!wrap) return;
    fetch(`/api/zello-bridges/${id}/channels`)
        .then(r => r.json())
        .then(data => {
            if (!data.channels) return;
            zelloCardChannels[id] = data.channels;
            document.querySelectorAll(`#zbmaps-${id} .zbmap-zello`).forEach(sel => {
                fillZelloSelect(sel, data.channels, sel.value);
            });
            // Re-fill agency dropdowns too (agenciesList may have loaded after render).
            document.querySelectorAll(`#zbmaps-${id} .zbmap-agency`).forEach(sel => {
                sel.innerHTML = mappingAgencyOptions(sel.value);
            });
            // Agencies may have loaded after the first render — rebuild each
            // share panel from its stored selection so it isn't left empty.
            document.querySelectorAll(`#zbmaps-${id} .zb-share`).forEach(field => {
                const btn = field.querySelector('.zb-share-btn');
                const panel = field.querySelector('.zb-share-panel');
                const primary = field.closest('.zb-map').querySelector('.zbmap-agency').value;
                const extras = (btn.getAttribute('data-extras') || '').split(',').filter(v => v);
                panel.innerHTML = sharePanelOptions(primary, extras);
                btn.textContent = shareLabel(extras);
                btn.classList.toggle('has-sel', extras.length > 0);
            });
        })
        .catch(() => {});
}

// legacy no-op kept for the old single-select signature callers (none now)
// Apply ALL channel mappings from a connected card (sends the full list).
function applyZelloMapping(id) {
    const rows = document.querySelectorAll(`#zbmaps-${id} .zb-map`);
    const mappings = [];
    rows.forEach(row => {
        const z = row.querySelector('.zbmap-zello');
        const m = row.querySelector('.zbmap-mesh');
        const a = row.querySelector('.zbmap-agency');
        const shareBtn = row.querySelector('.zb-share-btn');
        const extras = ((shareBtn && shareBtn.getAttribute('data-extras')) || '')
            .split(',').filter(v => v);
        if (z && z.value) mappings.push({
            zello_channel: z.value,
            mesh_channel: parseInt(m.value, 10) || 0,
            agency_id: (a && a.value) || '',
            extra_agencies: extras
        });
    });
    fetch(`/api/zello-bridges/${id}/map`, { method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify({ mappings }) })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('zello-bridges-status', data.error, 'error'); return; }
        showStatus('zello-bridges-status', `Applied ${mappings.length} channel mapping(s)`, 'success');
        setTimeout(fetchZelloBridges, 800);
    })
    .catch(err => showStatus('zello-bridges-status', 'Failed: ' + err.message, 'error'));
}

function showCreateZelloBridgeModal() {
    // Re-enable the agency picker: the agency-admin path disables it, and the
    // element is shared between both roles.
    const agencySel = document.getElementById('zbAgency');
    if (agencySel) agencySel.disabled = false;
    document.getElementById('zelloBridgeModalTitle').textContent = 'Add Zello Connection';
    document.getElementById('zbEditId').value = '';
    ['zbName','zbNetwork','zbUsername','zbPassword','zbAuthToken'].forEach(id => document.getElementById(id).value = '');
    document.getElementById('zbZelloChannel').innerHTML = '';   // hidden; mapped on the card
    document.getElementById('zbMeshChannel').value = '0';
    document.getElementById('zbEnabled').checked = true;
    document.getElementById('zbEnabled').parentElement.style.display = '';
    document.getElementById('zelloBridgeError').style.display = 'none';
    populateZbAgencies('');
    showModal('zelloBridgeModal');
}

// Fetch the account's Zello channels via the server (classic ZelloWork REST) and
// populate the dropdown, so the user picks a real channel instead of typing it.
function editZelloBridge(b) {
    // The modal is shared with the agency-admin create path, which locks this.
    const agencySel = document.getElementById('zbAgency');
    if (agencySel) agencySel.disabled = false;
    document.getElementById('zelloBridgeModalTitle').textContent = 'Edit Zello Bridge';
    document.getElementById('zbEditId').value = b.id;
    document.getElementById('zbName').value = b.name || '';
    document.getElementById('zbNetwork').value = b.network || '';
    // Preserve the current channel mapping in the hidden fields (edited on the card).
    document.getElementById('zbZelloChannel').innerHTML =
        `<option value="${escapeAttr(b.zello_channel || '')}" selected></option>`;
    document.getElementById('zbMeshChannel').value = b.mesh_channel || 0;
    document.getElementById('zbUsername').value = b.username || '';
    document.getElementById('zbPassword').value = ''; // blank = keep existing
    document.getElementById('zbAuthToken').value = ''; // blank = keep existing
    document.getElementById('zbMeshChannel').value = b.mesh_channel || 0;
    document.getElementById('zbEnabled').checked = !!b.enabled;
    document.getElementById('zbEnabled').parentElement.style.display = 'none'; // enable via toggle instead
    document.getElementById('zelloBridgeError').style.display = 'none';
    populateZbAgencies(b.agency_id || '');
    showModal('zelloBridgeModal');
}

function populateZbAgencies(selected) {
    const sel = document.getElementById('zbAgency');
    fetch('/api/agencies').then(r => r.json()).then(agencies => {
        agenciesList = agencies || [];
        sel.innerHTML = agenciesList
            .filter(a => !String(a.id).startsWith('event-'))
            .map(a => `<option value="${escapeAttr(a.id)}" ${a.id===selected?'selected':''}>${escapeHtml(a.name)} (${escapeHtml(a.id)})</option>`)
            .join('');
    }).catch(()=>{ sel.innerHTML = '<option value="">Failed to load</option>'; });
}

function saveZelloBridge() {
    const id = document.getElementById('zbEditId').value;
    const errorEl = document.getElementById('zelloBridgeError');
    const body = {
        name: document.getElementById('zbName').value.trim(),
        network: document.getElementById('zbNetwork').value.trim(),
        zello_channel: (document.getElementById('zbZelloChannel').value || '').trim(),
        username: document.getElementById('zbUsername').value.trim(),
        password: document.getElementById('zbPassword').value,
        auth_token: document.getElementById('zbAuthToken').value.trim(),
        agency_id: document.getElementById('zbAgency').value,
        mesh_channel: parseInt(document.getElementById('zbMeshChannel').value, 10) || 0,
        enabled: document.getElementById('zbEnabled').checked
    };
    // Channel is assigned on the card after connecting, so it's not required here.
    if (!body.name || !body.network || !body.agency_id) {
        errorEl.textContent = 'Name, network, and agency are required';
        errorEl.style.display = 'block';
        return;
    }
    errorEl.style.display = 'none';
    // An agency admin creates through the agency endpoint, which stamps their
    // own agency as owner; the super_admin routes stay as they were.
    const agencyMode = currentRole !== 'super_admin';
    const method = id ? 'PUT' : 'POST';
    let path;
    if (agencyMode) {
        path = id ? '/api/zello-bridges/' + id : '/api/my-agency/zello-bridges';
    } else {
        path = id ? '/api/zello-bridges/' + id : '/api/zello-bridges';
    }
    fetch(path, { method, headers: {'Content-Type':'application/json'}, body: JSON.stringify(body) })
    .then(r => r.json())
    .then(data => {
        if (data.error) { errorEl.textContent = data.error; errorEl.style.display = 'block'; return; }
        closeModal('zelloBridgeModal');
        showStatus('zello-bridges-status', id ? 'Bridge updated' : 'Bridge created', 'success');
        if (agencyMode) fetchAgencyZelloBridges(); else fetchZelloBridges();
    })
    .catch(err => { errorEl.textContent = 'Failed to save: ' + err.message; errorEl.style.display = 'block'; });
}

function toggleZelloBridge(id) {
    fetch('/api/zello-bridges/' + id + '/toggle', { method: 'POST' })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('zello-bridges-status', data.error, 'error'); return; }
        fetchZelloBridges();
    }).catch(err => showStatus('zello-bridges-status', 'Failed: ' + err.message, 'error'));
}

function zelloGuests(id, allowed) {
    if (!allowed && !confirm('Let guests transmit on this Zello bridge?')) return;
    fetch('/api/zello-bridges/' + id + '/guests', { method: 'POST' })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('zello-bridges-status', data.error, 'error'); return; }
        fetchZelloBridges();
    }).catch(err => showStatus('zello-bridges-status', 'Failed: ' + err.message, 'error'));
}

function deleteZelloBridge(id) {
    if (!confirm('Delete this Zello bridge? It will disconnect from Zello.')) return;
    fetch('/api/zello-bridges/' + id, { method: 'DELETE' })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('zello-bridges-status', data.error, 'error'); return; }
        showStatus('zello-bridges-status', 'Bridge deleted', 'success');
        fetchZelloBridges();
    }).catch(err => showStatus('zello-bridges-status', 'Failed: ' + err.message, 'error'));
}

// --- Guest Events ---

function fetchGuestEvents() {
    const latest = latestLoad('guest-events');
    fetch('/api/guest-events')
    .then(r => r.json())
    .then(events => { if (latest()) renderGuestEventsTable(events); })
    .catch(err => console.error('Failed to fetch guest events:', err));
}

function renderGuestEventsTable(events) {
    const tbody = document.getElementById('guest-events-table-body');
    const table = document.getElementById('guest-events-table');
    const empty = document.getElementById('guest-events-empty');

    if (!events || events.length === 0) {
        table.style.display = 'none';
        empty.style.display = 'block';
        return;
    }

    table.style.display = '';
    empty.style.display = 'none';

    guestEventsById = {};
    events.forEach(ev => { guestEventsById[ev.id] = ev; });
    const hasApp = (ev) => ev.app !== false && ev.type !== 'incident';
    const hasWeb = (ev) => ev.web === true || ev.type === 'incident';
    tbody.innerHTML = events.map(ev => {
        const created = new Date(ev.created_at).toLocaleDateString();
        const expiresText = ev.expires_at ? new Date(ev.expires_at).toLocaleString() : 'Never';
        const app = hasApp(ev), web = hasWeb(ev);
        const connected = app && web ? (ev.connected || 0) + (ev.web_connected || 0) : (ev.connected || 0);
        const webText = 'Web: ' + escapeHtml((ev.channel_names || ev.channels || []).join(', '));
        const channelText = app && web ? 'Ch ' + escapeHtml(ev.channel) + '<br>' + webText
            : web ? webText : 'Ch ' + escapeHtml(ev.channel);
        // An event with both kinds of access has a QR for each, labelled.
        const qrButtons = app && web
            ? `<button class="btn-action qr" onclick="showEventQR(${jsArg(ev.id)}, 'app')">App QR</button>
                <button class="btn-action qr" onclick="showEventQR(${jsArg(ev.id)}, 'web')">Web QR</button>`
            : `<button class="btn-action qr" onclick="showEventQR(${jsArg(ev.id)}, ${jsArg(web ? 'web' : 'app')})">QR Code</button>`;
        return `<tr>
            <td><strong>${escapeHtml(ev.name)}</strong></td>
            <td>${escapeHtml(ev.agency_name || ev.agency_id)} <span class="agency-badge">${escapeHtml(ev.agency_id)}</span></td>
            <td>${channelText}</td>
            <td><span class="${connected > 0 ? 'status-active' : ''}">${escapeHtml(connected)} online</span></td>
            <td>${escapeHtml(expiresText)}</td>
            <td>${escapeHtml(created)}</td>
            <td class="actions-cell">
                ${qrButtons}
                <button class="btn-action delete" onclick="deleteGuestEvent(${jsArg(ev.id)}, ${jsArg(ev.name)})">End Event</button>
            </td>
        </tr>`;
    }).join('');
}

// The events last listed, by id, for their QR buttons.
let guestEventsById = {};

// showEventQR shows one of an event's QR codes: kind 'app' (the app's
// sign-in) or 'web' (the browser page link). With both, the modal offers
// the other one.
function showEventQR(id, kind) {
    const ev = guestEventsById[id];
    if (!ev) return;
    const both = ev.app !== false && ev.type !== 'incident' && ev.web === true;
    if (kind === 'web') {
        showIncidentEventQR(ev.name, ev.web_token, ev.channel_names || [], ev.expires_at || null, both);
    } else {
        showGuestEventQR(ev.id, ev.name, ev.username, ev.token, ev.expires_at || null, ev.agency_id || '', both);
    }
    if (both) setGuestQRSwitch(kind === 'web' ? 'Show app QR' : 'Show web QR', () => showEventQR(id, kind === 'web' ? 'app' : 'web'));
}

let guestQRSwitchAction = null;
function setGuestQRSwitch(label, action) {
    const btn = document.getElementById('guestQRSwitch');
    guestQRSwitchAction = action;
    btn.textContent = label || '';
    btn.style.display = action ? '' : 'none';
}
function switchGuestQR() {
    if (guestQRSwitchAction) guestQRSwitchAction();
}

function showCreateGuestEventModal() {
    document.getElementById('guestEventName').value = '';
    document.getElementById('guestEventChannel').value = '0';
    document.getElementById('guestEventExpiry').value = '';
    document.getElementById('guestEventError').style.display = 'none';
    document.getElementById('guestEventChannelList').dataset.loaded = '';
    document.getElementById('guestEventEventCh').checked = true;
    document.getElementById('guestEventApp').checked = true;
    document.getElementById('guestEventWeb').checked = false;
    guestEventTypeChanged();
    showModal('createGuestEventModal');

    // Load agencies for the "Include Agencies" multi-select.
    const list = document.getElementById('guestEventAgencyList');
    if (list) {
        list.innerHTML = '<div style="color:#6E7681;padding:8px 0;font-size:13px;">Loading agencies…</div>';
        // Only agencies the server will let this account bridge in: all for a
        // super admin; for an agency admin, its own plus those with a
        // standing agreement or an approved mutual-aid patch.
        fetch('/api/guest-events/agencies').then(r => r.json()).then(agencies => {
            const selectable = (Array.isArray(agencies) ? agencies : [])
                .filter(a => !String(a.id).startsWith('event-'))
                .sort((a, b) => String(a.name).localeCompare(String(b.name)));
            if (!selectable.length) {
                list.innerHTML = '<div style="color:#6E7681;padding:8px 0;font-size:13px;">No agencies to include. Agencies appear here once they have a mutual-aid agreement with yours.</div>';
                return;
            }
            list.innerHTML = selectable.map(a => `
                <label class="ge-agency-item">
                    <input type="checkbox" value="${escapeAttr(a.id)}">
                    <span class="ge-agency-name">${escapeHtml(a.name)}</span>
                    <span class="agency-badge">${escapeHtml(a.id)}</span>
                </label>`).join('');
        }).catch(() => {
            list.innerHTML = '<div style="color:#F87171;padding:8px 0;font-size:13px;">Failed to load agencies</div>';
        });
    }
}

// --- Incident (web browser) events: the agency's own channels, by name ---

// The event channel's entry follows the name as it is typed.
function guestEventNameChanged() {
    const name = document.getElementById('guestEventName').value.trim();
    document.getElementById('guestEventEventChName').textContent =
        'Event channel: ' + (name || 'this event') + ' (created with this event)';
}

function guestEventTypeChanged() {
    const app = document.getElementById('guestEventApp').checked;
    const web = document.getElementById('guestEventWeb').checked;
    document.getElementById('guestEventAppFields').style.display = app ? '' : 'none';
    document.getElementById('guestEventIncidentFields').style.display = web ? '' : 'none';
    // With app guests, the channel the event creates is offered first.
    document.getElementById('guestEventEventChRow').style.display = app && web ? '' : 'none';
    guestEventNameChanged();
    if (!web) return;
    // Loaded once per opening of the window: ticking app guests on and off
    // keeps the channels already ticked.
    const list = document.getElementById('guestEventChannelList');
    if (list.dataset.loaded === '1') return;
    list.dataset.loaded = '1';
    const row = document.getElementById('guestEventIncidentAgencyRow');
    if (currentRole !== 'super_admin') {
        row.style.display = 'none';
        loadIncidentChannels();
        return;
    }
    // A server admin names the agency whose channels the event uses.
    row.style.display = '';
    const sel = document.getElementById('guestEventIncidentAgency');
    sel.innerHTML = '<option value="">Loading…</option>';
    fetch('/api/guest-events/agencies').then(r => r.json()).then(agencies => {
        const list = (Array.isArray(agencies) ? agencies : [])
            .filter(a => !String(a.id).startsWith('event-'))
            .sort((a, b) => String(a.name).localeCompare(String(b.name)));
        sel.innerHTML = '<option value="">Choose an agency</option>' + list.map(a =>
            `<option value="${escapeAttr(a.id)}">${escapeHtml(a.name)}</option>`).join('');
        loadIncidentChannels();
    }).catch(() => { sel.innerHTML = '<option value="">Failed to load agencies</option>'; });
}

function loadIncidentChannels() {
    const list = document.getElementById('guestEventChannelList');
    let url = '/api/guest-events/channels';
    if (currentRole === 'super_admin') {
        const agency = document.getElementById('guestEventIncidentAgency').value;
        if (!agency) {
            list.innerHTML = '<div style="color:#6E7681;padding:8px 0;font-size:13px;">Choose an agency to offer its channels.</div>';
            return;
        }
        url += '?agency_id=' + encodeURIComponent(agency);
    }
    list.innerHTML = '<div style="color:#6E7681;padding:8px 0;font-size:13px;">Loading channels…</div>';
    fetch(url).then(r => r.json()).then(chans => {
        if (!Array.isArray(chans) || !chans.length) {
            list.innerHTML = '<div style="color:#6E7681;padding:8px 0;font-size:13px;">No channels to offer.</div>';
            return;
        }
        list.innerHTML = chans.map(c => `
            <label class="ge-agency-item">
                <input type="checkbox" value="${escapeAttr(String(c.channel))}">
                <span class="ge-agency-name">${escapeHtml(c.name)}</span>
            </label>`).join('');
    }).catch(() => {
        list.innerHTML = '<div style="color:#F87171;padding:8px 0;font-size:13px;">Failed to load channels</div>';
    });
}

// tickedWebChannels: the web guests' channels ticked in the create window,
// numbers and names.
function tickedWebChannels() {
    const boxes = Array.from(document.querySelectorAll('#guestEventChannelList input[type="checkbox"]:checked'));
    return {
        channels: boxes.map(cb => parseInt(cb.value, 10)),
        names: boxes.map(cb => cb.parentElement.querySelector('.ge-agency-name').textContent),
    };
}

// The QR is the page link: /guest#<token>. The token is in the fragment,
// which the browser never sends to the server.
function incidentLink(token) {
    return window.location.origin + '/guest#' + token;
}

function showIncidentEventQR(name, token, channelNames, expiresAt, both) {
    const link = incidentLink(token);
    setGuestQRSwitch(null, null);
    document.getElementById('guestQRTitle').textContent = both ? `Web browser guests: ${name}` : `Incident: ${name}`;
    document.getElementById('guestQRSubtitle').textContent = 'Guests scan this with the phone camera and open the page in the browser. Up to 50 at once.';
    document.getElementById('guestQRAppDetails').style.display = 'none';
    document.getElementById('guestQRWebDetails').style.display = '';
    document.getElementById('guestQRLink').textContent = link;
    document.getElementById('guestQRChannels').textContent = (channelNames || []).join(', ');
    const expiryRow = document.getElementById('guestQRWebExpiryRow');
    if (expiresAt) {
        expiryRow.style.display = '';
        document.getElementById('guestQRWebExpiry').textContent = new Date(expiresAt).toLocaleString();
    } else {
        expiryRow.style.display = 'none';
    }
    document.getElementById('guestQRFootnote').textContent = 'Anyone with this link can join until the event ends. End the event to revoke it.';
    document.getElementById('guestQRCopy').textContent = 'Copy link';
    const container = document.getElementById('guestQRCanvas');
    container.innerHTML = '';
    new QRCode(container, {
        text: link,
        width: 256,
        height: 256,
        colorDark: '#000000',
        colorLight: '#ffffff',
        correctLevel: QRCode.CorrectLevel.L
    });
    showModal('guestEventQRModal');
}

function copyGuestLink() {
    const text = document.getElementById('guestQRLink').textContent;
    const btn = document.getElementById('guestQRCopy');
    const done = () => { btn.textContent = 'Copied'; };
    if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(text).then(done).catch(() => { window.prompt('Copy the link:', text); });
    } else {
        window.prompt('Copy the link:', text);
    }
}

function createGuestEvent() {
    const name = document.getElementById('guestEventName').value.trim();
    const channel = parseInt(document.getElementById('guestEventChannel').value, 10);
    const expiresIn = document.getElementById('guestEventExpiry').value;
    const errorEl = document.getElementById('guestEventError');
    const app = document.getElementById('guestEventApp').checked;
    const web = document.getElementById('guestEventWeb').checked;
    const fail = (msg) => { errorEl.textContent = msg; errorEl.style.display = 'block'; };

    if (!name) {
        fail('Event name is required');
        return;
    }
    if (!app && !web) {
        fail('Tick app guests, web browser guests, or both');
        return;
    }

    let body;
    if (app) {
        // Collect selected agencies to bridge into the event channel.
        const agencies = Array.from(
            document.querySelectorAll('#guestEventAgencyList input[type="checkbox"]:checked')
        ).map(cb => cb.value);
        body = { name, channel, expires_in: expiresIn, agencies };
    } else {
        body = { name, expires_in: expiresIn };
    }
    const ticked = tickedWebChannels();
    // With app guests, the web guests may have the channel the event creates.
    const eventCh = app && web && document.getElementById('guestEventEventCh').checked;
    if (web) {
        if (!eventCh && !ticked.channels.length) {
            fail('Choose at least one channel');
            return;
        }
        body.app = app;
        body.web = true;
        body.channels = ticked.channels;
        if (app) body.event_channel = eventCh;
        // An agency's channels need the agency: a server admin names it.
        if (currentRole === 'super_admin' && ticked.channels.length) {
            body.agency_id = document.getElementById('guestEventIncidentAgency').value;
            if (!body.agency_id) {
                fail('Choose the agency whose channels web guests get');
                return;
            }
        }
    }

    errorEl.style.display = 'none';

    fetch('/api/guest-events', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) {
            fail(data.error);
            return;
        }
        closeModal('createGuestEventModal');
        showStatus('guest-events-status', `Guest event "${data.name}" created`, 'success');
        fetchGuestEvents();
        // Show the QR code at once: the app one first when there are both.
        const webNames = eventCh ? [data.name].concat(ticked.names) : ticked.names;
        if (!app) {
            showIncidentEventQR(data.name, data.web_token, webNames, data.expires_at || null, false);
            return;
        }
        showGuestEventQR(data.id, data.name, data.username, data.token, data.expires_at || null, data.agency_id, web);
        if (web) {
            const showWeb = () => {
                showIncidentEventQR(data.name, data.web_token, webNames, data.expires_at || null, true);
                setGuestQRSwitch('Show app QR', showApp);
            };
            const showApp = () => {
                showGuestEventQR(data.id, data.name, data.username, data.token, data.expires_at || null, data.agency_id, true);
                setGuestQRSwitch('Show web QR', showWeb);
            };
            setGuestQRSwitch('Show web QR', showWeb);
        }
    })
    .catch(err => fail('Failed to create event: ' + err.message));
}

function showGuestEventQR(id, name, username, token, expiresAt, agencyId, both) {
    const serverUrl = window.location.hostname;
    setGuestQRSwitch(null, null);
    // The same modal shows incident events (showIncidentEventQR): back to the app layout.
    document.getElementById('guestQRSubtitle').textContent = 'Share this QR code — unlimited clients can scan it simultaneously';
    document.getElementById('guestQRAppDetails').style.display = '';
    document.getElementById('guestQRWebDetails').style.display = 'none';
    document.getElementById('guestQRFootnote').textContent = 'This QR code does not expire — delete the event to revoke access';
    document.getElementById('guestQRTitle').textContent = both ? `App guests: ${name}` : `Guest: ${name}`;
    document.getElementById('guestQRServer').textContent = serverUrl;
    document.getElementById('guestQRUsername').textContent = username;
    document.getElementById('guestQRToken').textContent = token;

    const expiryRow = document.getElementById('guestQRExpiryRow');
    if (expiresAt) {
        expiryRow.style.display = '';
        document.getElementById('guestQRExpiry').textContent = new Date(expiresAt).toLocaleString();
    } else {
        expiryRow.style.display = 'none';
    }

    const container = document.getElementById('guestQRCanvas');
    container.innerHTML = '';

    const qrObj = { server: serverUrl, port: pttPort, username: username, password: token };
    if (agencyId) qrObj.agency_id = agencyId;
    new QRCode(container, {
        text: JSON.stringify(qrObj),
        width: 256,
        height: 256,
        colorDark: '#000000',
        colorLight: '#ffffff',
        correctLevel: QRCode.CorrectLevel.L
    });

    showModal('guestEventQRModal');
}

function deleteGuestEvent(id, name) {
    if (!confirm(`End guest event "${name}"?\n\nThis will immediately kick all connected clients and revoke the QR code.`)) {
        return;
    }

    fetch('/api/guest-events/' + encodeURIComponent(id), { method: 'DELETE' })
    .then(r => r.json())
    .then(data => {
        if (data.error) {
            showStatus('guest-events-status', data.error, 'error');
            return;
        }
        showStatus('guest-events-status', `Guest event "${name}" ended — clients kicked`, 'success');
        fetchGuestEvents();
    })
    .catch(err => {
        showStatus('guest-events-status', 'Failed to end event: ' + err.message, 'error');
    });
}

// --- Session & Auth ---

function checkSession() {
    return fetch('/api/session')
        .then(r => {
            if (!r.ok) {
                window.location.href = '/login.html';
                return false;
            }
            return r.json();
        })
        .then(data => {
            if (!data) return false;
            // A forced password change comes first, for every role (the
            // console sends such a session here): the server refuses
            // everything else, so nothing else may start until it is done.
            if (data.must_change_password) {
                showForcePasswordChange();
                return false;
            }
            // Dispatch accounts use the /command console; the dashboard's
            // APIs are closed to them.
            if (data.role === 'dispatch') {
                window.location.href = '/command';
                return false;
            }
            currentRole = data.role || '';
            currentAgencyId = data.agency_id || '';
            currentUsername = data.username || '';
            pttPort = data.ptt_port || 5000;
            setupInviteMaxHours = data.setup_invite_max_hours || 72;
            applyRoleUI();
            showAgencySwitch(data.agencies);
            return true;
        })
        .catch(() => {
            window.location.href = '/login.html';
            return false;
        });
}

// --- Agency switcher (server agency_switch.go) ---
// An agency admin of several agencies works in one at a time. A switch makes
// a new session in the other agency and this page loads again from scratch;
// the browser's other tabs hear of it through localStorage and do the same.

const AGENCY_SWITCH_KEY = 'meshrelay_agency_switch';
let agencySwitchUntil = 0;      // a switch is under way (here or in another tab) until this time
let agencySwitchTimer = null;

// From the start: nothing of the previous agency stays in the page.
function loadForNewAgency() { window.location.replace('/'); }

function agencySwitching() { return Date.now() < agencySwitchUntil; }

function tellAgencySwitch(state) {
    try { localStorage.setItem(AGENCY_SWITCH_KEY, state + ' ' + Date.now()); } catch (e) {}
}

function showAgencySwitch(agencies) {
    const box = document.getElementById('agency-switch');
    const sel = document.getElementById('agency-switch-select');
    const list = Array.isArray(agencies) ? agencies : [];
    box.hidden = list.length < 2;
    if (!sel.disabled) {
        sel.textContent = '';
        list.forEach(a => {
            const o = document.createElement('option');
            o.value = a.id;
            o.textContent = a.name && a.name !== a.id ? `${a.name} (${a.id})` : a.id;
            sel.appendChild(o);
        });
        sel.value = currentAgencyId;
    }
    sel.onchange = () => switchAgency(sel.value);
    // An agency lost meanwhile leaves the list without a reload.
    if (list.length > 1 && !agencySwitchTimer) agencySwitchTimer = setInterval(refreshAgencySwitch, 60000);
}

function refreshAgencySwitch() {
    return originalFetch('/api/session', { credentials: 'same-origin', cache: 'no-store' })
        .then(r => r.ok ? r.json() : null)
        .then(data => {
            if (!data || agencySwitching()) return;
            if ((data.agency_id || '') !== currentAgencyId) { loadForNewAgency(); return; }
            showAgencySwitch(data.agencies);
        })
        .catch(() => {});
}

function reloadIfAgencyChanged() {
    if (currentRole === 'agency_admin') refreshAgencySwitch();
}

function switchAgency(id) {
    const sel = document.getElementById('agency-switch-select');
    const err = document.getElementById('agency-switch-error');
    if (!id || id === currentAgencyId) return Promise.resolve();
    err.hidden = true;
    sel.disabled = true;
    agencySwitchUntil = Date.now() + 15000;
    tellAgencySwitch('start');
    return fetch('/api/session/agency', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ agency: id })
    }).then(r => r.json().catch(() => ({})).then(data => {
        if (!r.ok) throw new Error(data.error || `HTTP ${r.status}`);
        tellAgencySwitch('done');
        loadForNewAgency();
    })).catch(e => {
        agencySwitchUntil = 0;
        tellAgencySwitch('failed');
        sel.disabled = false;
        sel.value = currentAgencyId;
        err.textContent = 'Not switched: ' + e.message;
        err.hidden = false;
        return refreshAgencySwitch();
    });
}

window.addEventListener('storage', (e) => {
    if (e.key !== AGENCY_SWITCH_KEY || !e.newValue || currentRole !== 'agency_admin') return;
    const state = e.newValue.split(' ')[0];
    if (state === 'start') agencySwitchUntil = Date.now() + 15000;
    else { agencySwitchUntil = 0; refreshAgencySwitch(); }   // loads again when the agency is another one
});

// Show/hide elements based on role
function applyRoleUI() {
    const isSuperAdmin = currentRole === 'super_admin';

    // Show/hide super-admin-only elements
    document.querySelectorAll('.super-admin-only').forEach(el => {
        el.style.display = isSuperAdmin ? '' : 'none';
    });

    // admin-only elements are visible to super_admin AND agency_admin
    const isAdmin = isSuperAdmin || currentRole === 'agency_admin';
    document.querySelectorAll('.admin-only').forEach(el => {
        el.style.display = isAdmin ? '' : 'none';
    });

    // Hide settings panels that agency admins shouldn't see
    if (!isSuperAdmin) {
        // Keep only a basic view for agency admins: the server-wide panels
        // (version, capacity) are hidden for them. Talk floor control is an
        // agency setting and is theirs to change.
        ['current-version', 'capacity-status'].forEach(id => {
            const el = document.getElementById(id);
            const panel = el && el.closest('#page-settings .panel');
            if (panel) panel.style.display = 'none';
        });
        // Hide update banners and buttons
        const dashUpdateBtn = document.getElementById('dashboard-check-updates-btn');
        if (dashUpdateBtn) dashUpdateBtn.style.display = 'none';
        const dashVersion = document.getElementById('dashboard-version');
        if (dashVersion) dashVersion.style.display = 'none';
    }

    // Settings tabs: only the groups this role has a panel in.
    settingsApplyTabs();
}

// --- Settings page tabs -------------------------------------------------------
// The Settings page shows one group of panels at a time. A tab whose panels
// are all hidden (role classes above) is hidden; with one tab left, the bar
// is. Every panel is still loaded when Settings opens (navigateTo): the other
// groups are only out of view. The last tab chosen is remembered.

let settingsTab = '';

function settingsVisibleTabs() {
    const keys = [];
    document.querySelectorAll('#settings-tabs .settings-tab').forEach(btn => {
        const key = btn.dataset.settingsTab;
        const group = document.getElementById('settings-group-' + key);
        const shown = !!group && [...group.children].some(el =>
            el.classList.contains('panel') && el.style.display !== 'none' && !el.hidden);
        btn.hidden = !shown;
        if (shown) keys.push(key);
    });
    return keys;
}

// Re-evaluated whenever the role is applied (applyRoleUI).
function settingsApplyTabs() {
    const bar = document.getElementById('settings-tabs');
    if (!bar) return;
    const keys = settingsVisibleTabs();
    bar.hidden = keys.length < 2;
    let want = settingsTab || loadPref('settingsTab', '');
    if (!keys.includes(want)) want = keys[0] || bar.querySelector('.settings-tab').dataset.settingsTab;
    settingsShowTab(want);
}

function settingsShowTab(key) {
    settingsTab = key;
    document.querySelectorAll('#page-settings .settings-group').forEach(g => {
        g.hidden = g.dataset.settingsTab !== key;
    });
    document.querySelectorAll('#settings-tabs .settings-tab').forEach(btn => {
        const on = btn.dataset.settingsTab === key;
        btn.classList.toggle('active', on);
        btn.setAttribute('aria-selected', on ? 'true' : 'false');
        btn.tabIndex = on ? 0 : -1;
    });
}

// A tab chosen by the user: shown and remembered.
function settingsSetTab(key) {
    settingsShowTab(key);
    savePref('settingsTab', key);
}

function settingsTabKey(e) {
    const tabs = [...document.querySelectorAll('#settings-tabs .settings-tab')].filter(t => !t.hidden);
    const i = tabs.indexOf(document.activeElement);
    if (i < 0) return;
    let j = -1;
    if (e.key === 'ArrowRight') j = (i + 1) % tabs.length;
    else if (e.key === 'ArrowLeft') j = (i - 1 + tabs.length) % tabs.length;
    else if (e.key === 'Home') j = 0;
    else if (e.key === 'End') j = tabs.length - 1;
    if (j < 0) return;
    e.preventDefault();
    settingsSetTab(tabs[j].dataset.settingsTab);
    tabs[j].focus();
}

// Brings the Settings tab holding an element (or its id) into view, for code
// that sends the user to a Settings panel. Returns false when the element is
// not on the Settings page.
function showSettingsTabFor(elementOrId) {
    const el = typeof elementOrId === 'string' ? document.getElementById(elementOrId) : elementOrId;
    const group = el && el.closest && el.closest('#page-settings .settings-group');
    if (!group) return false;
    settingsShowTab(group.dataset.settingsTab);
    return true;
}

function forcedPasswordChangeShowing() {
    const modal = document.getElementById('changeAdminPasswordModal');
    return !!modal && modal.style.display === 'flex';
}

function showForcePasswordChange() {
    // Already open: leave the fields and the cursor alone (every refused
    // request lands here again).
    if (forcedPasswordChangeShowing()) return;
    // Hide the entire dashboard — only password change is allowed
    const layout = document.querySelector('.app-layout');
    if (layout) layout.style.display = 'none';
    const modal = document.getElementById('changeAdminPasswordModal');
    if (modal) {
        modal.style.display = 'flex';
        document.getElementById('adminNewPassword').focus();
    }
}

function changeAdminPassword() {
    const newPass = document.getElementById('adminNewPassword').value;
    const confirmPass = document.getElementById('adminConfirmPassword').value;
    const errorEl = document.getElementById('adminPasswordError');

    if (!newPass || newPass.length < 12) {
        errorEl.textContent = 'Password must be at least 12 characters';
        errorEl.style.display = 'block';
        return;
    }
    if (newPass !== confirmPass) {
        errorEl.textContent = 'Passwords do not match';
        errorEl.style.display = 'block';
        return;
    }

    fetch('/api/admin/change-password', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ new_password: newPass })
    })
    .then(r => r.json().then(data => ({ ok: r.ok, data })))
    .then(({ ok, data }) => {
        if (!ok) {
            errorEl.textContent = data.error || 'Failed to change password';
            errorEl.style.display = 'block';
            return;
        }
        // Password changed — dismiss modal, restore dashboard, then start it
        // (first login) or pick up where it was (a change forced later).
        document.getElementById('changeAdminPasswordModal').style.display = 'none';
        document.getElementById('adminNewPassword').value = '';
        document.getElementById('adminConfirmPassword').value = '';
        errorEl.style.display = 'none';
        const layout = document.querySelector('.app-layout');
        if (layout) layout.style.display = 'flex';
        startDashboard();
    })
    .catch(() => {
        errorEl.textContent = 'Connection error';
        errorEl.style.display = 'block';
    });
}

function logout() {
    fetch('/api/logout', { method: 'POST' })
        .finally(() => {
            window.location.href = '/login.html';
        });
}

// --- Agency Management ---

function fetchAgencies() {
    const latest = latestLoad('agencies');
    fetch('/api/agencies')
        .then(r => r.json())
        .then(agencies => {
            if (!latest()) return;
            agenciesList = agencies;
            renderAgenciesTable(agencies);
            populateAgencyFilters();
        })
        .catch(err => console.error('Error fetching agencies:', err));
}

function renderAgenciesTable(agencies) {
    const tbody = document.getElementById('agencies-table-body');
    const emptyState = document.getElementById('agencies-empty');
    const table = document.getElementById('agencies-table');

    if (!agencies || agencies.length === 0) {
        tbody.innerHTML = '';
        table.style.display = 'none';
        emptyState.style.display = 'block';
        return;
    }

    table.style.display = 'table';
    emptyState.style.display = 'none';

    tbody.innerHTML = agencies.map(agency => {
        const safeName = escapeHtml(agency.name);
        const safeId = escapeHtml(agency.id);
        const isDefault = agency.id === 'default';
        const policy = floorPolicyOf(agency);
        return `
            <tr>
                <td><strong>${safeName}</strong></td>
                <td><code>${safeId}</code></td>
                <td>${agency.user_count || 0}</td>
                <td>
                    <select onchange="setAgencyFloorControl(${jsArg(agency.id)}, this.value, this)" style="margin-bottom: 0; width: auto;">
                        <option value="open" ${policy === 'open' ? 'selected' : ''}>Open</option>
                        <option value="busy" ${policy === 'busy' ? 'selected' : ''}>Busy tone</option>
                        <option value="queue" ${policy === 'queue' ? 'selected' : ''}>Queue and replay</option>
                    </select>
                </td>
                <td>${agency.external_id ? `<span class="ext-id">${escapeHtml(agency.external_source)}/${escapeHtml(agency.external_id)}</span>` : '<span style="color:#8B949E;">—</span>'}</td>
                <td>
                    <div class="actions-cell">
                        <button class="btn-action edit" onclick="showExternalIdModal('agency', ${jsArg(agency.id)}, '', ${jsArg(agency.external_source || '')}, ${jsArg(agency.external_id || '')})">External ID</button>
                        ${!isDefault ? `<button class="btn-action delete" onclick="deleteAgency(${jsArg(agency.id)})">Delete</button>` : ''}
                    </div>
                </td>
            </tr>
        `;
    }).join('');
}

function populateAgencyFilters() {
    // Populate the users page filter dropdown
    const filter = document.getElementById('users-agency-filter');
    if (filter && agenciesList) {
        const currentVal = filter.value;
        filter.innerHTML = '<option value="">All Agencies</option>';
        agenciesList.forEach(a => {
            filter.innerHTML += `<option value="${escapeHtml(a.id)}">${escapeHtml(a.name)}</option>`;
        });
        filter.value = currentVal;
    }
}

function populateAgencyDropdown(selectId) {
    const select = document.getElementById(selectId);
    if (!select) return;
    // Fetch fresh list
    fetch('/api/agencies')
        .then(r => r.json())
        .then(agencies => {
            agenciesList = agencies;
            select.innerHTML = '<option value="">Select Agency</option>';
            agencies.forEach(a => {
                select.innerHTML += `<option value="${escapeHtml(a.id)}">${escapeHtml(a.name)}</option>`;
            });
        })
        .catch(() => {});
}

function showCreateAgencyModal() {
    document.getElementById('newAgencyName').value = '';
    document.getElementById('newAgencyId').value = '';
    document.getElementById('newAgencyMaxUsers').value = '100';
    document.getElementById('newAgencyMaxChannels').value = '20';
    showModal('createAgencyModal');
    document.getElementById('newAgencyName').focus();
}

function createAgency() {
    const name = document.getElementById('newAgencyName').value.trim();
    let id = document.getElementById('newAgencyId').value.trim().toLowerCase().replace(/[^a-z0-9_-]/g, '');
    const maxUsers = parseInt(document.getElementById('newAgencyMaxUsers').value) || 100;
    // Talkgroups only: 50+ is reserved for server-allocated channels
    // (mutual aid and ad-hoc groups, LMR bridges, Zello bridges).
    const maxChannels = parseInt(document.getElementById('newAgencyMaxChannels').value) || 50;

    if (!name || !id) {
        showStatus('agency-status', 'Name and ID are required', 'warning');
        return;
    }

    fetch('/api/agencies', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ id, name, max_users: maxUsers, max_channels: maxChannels })
    })
    .then(r => r.json().then(data => ({ ok: r.ok, data })))
    .then(({ ok, data }) => {
        if (!ok) throw new Error(data.error || 'Failed');
        closeModal('createAgencyModal');
        showStatus('agency-status', `Agency "${name}" created`, 'success');
        addLog(`Agency "${name}" created`, 'success');
        fetchAgencies();
    })
    .catch(err => {
        showStatus('agency-status', `Failed: ${err.message}`, 'error');
    });
}

let agencyAdminAgencyId = '';

function showCreateAgencyAdminModal(agencyId, agencyName) {
    agencyAdminAgencyId = agencyId;
    document.getElementById('agencyAdminAgencyName').textContent = agencyName;
    document.getElementById('agencyAdminUsername').value = '';
    document.getElementById('agencyAdminPassword').value = '';
    showModal('createAgencyAdminModal');
    document.getElementById('agencyAdminUsername').focus();
}

function createAgencyAdmin() {
    const username = document.getElementById('agencyAdminUsername').value.trim();
    const password = document.getElementById('agencyAdminPassword').value;

    if (!username || !password) {
        showStatus('agency-status', 'Username and password required', 'warning');
        return;
    }

    fetch(`/api/agencies/${encodeURIComponent(agencyAdminAgencyId)}/admin`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ username, password })
    })
    .then(r => r.json().then(data => ({ ok: r.ok, data })))
    .then(({ ok, data }) => {
        if (!ok) throw new Error(data.error || 'Failed');
        closeModal('createAgencyAdminModal');
        showStatus('agency-status', `Admin "${username}" created for agency`, 'success');
        addLog(`Agency admin "${username}" created`, 'success');
        fetchAgencies();
    })
    .catch(err => {
        showStatus('agency-status', `Failed: ${err.message}`, 'error');
    });
}

function deleteAgency(agencyId) {
    if (!confirm(`Delete agency "${agencyId}"? All users must be removed first.`)) return;

    fetch(`/api/agencies/${encodeURIComponent(agencyId)}`, { method: 'DELETE' })
    .then(r => r.json().then(data => ({ ok: r.ok, data })))
    .then(({ ok, data }) => {
        if (!ok) throw new Error(data.error || 'Failed');
        showStatus('agency-status', `Agency "${agencyId}" deleted`, 'success');
        addLog(`Agency "${agencyId}" deleted`, 'success');
        fetchAgencies();
    })
    .catch(err => {
        showStatus('agency-status', `Failed: ${err.message}`, 'error');
    });
}

// --- Server Update ---

let latestRelease = null;

function fetchVersionInfo() {
    fetch('/api/version')
        .then(r => r.json())
        .then(data => {
            const ver = data.version || 'Unknown';
            document.getElementById('current-version').textContent = ver;
            const dashVer = document.getElementById('dashboard-version');
            if (dashVer) dashVer.textContent = ver;
            const healthVer = document.getElementById('health-version');
            if (healthVer) healthVer.textContent = ver;
            const sidebarVer = document.getElementById('sidebar-version');
            if (sidebarVer) sidebarVer.textContent = ver;
            lastStats.version = ver;
        })
        .catch(err => console.error('Error fetching version:', err));
}

function checkForUpdates() {
    // Disable both buttons (settings + dashboard)
    const settingsBtn = document.getElementById('check-updates-btn');
    const dashboardBtn = document.getElementById('dashboard-check-updates-btn');
    const resultEl = document.getElementById('update-check-result');

    if (settingsBtn) { settingsBtn.disabled = true; settingsBtn.textContent = 'Checking...'; }
    if (dashboardBtn) { dashboardBtn.disabled = true; dashboardBtn.textContent = 'Checking...'; }
    if (resultEl) resultEl.style.display = 'none';

    fetch('/api/update/check', { method: 'POST' })
        .then(r => r.json())
        .then(data => {
            if (settingsBtn) { settingsBtn.disabled = false; settingsBtn.textContent = 'Check for Updates'; }
            if (dashboardBtn) { dashboardBtn.disabled = false; dashboardBtn.textContent = 'Check for Updates'; }
            if (resultEl) resultEl.style.display = 'block';

            if (data.error) {
                if (resultEl) {
                    resultEl.className = 'status-message error';
                    resultEl.textContent = data.error;
                }
                return;
            }

            if (data.managed) {
                // infra-TAK (or another platform) installs updates.
                if (resultEl) {
                    resultEl.className = 'status-message';
                    resultEl.textContent = data.message || 'Updates are installed by the platform that manages this server.';
                }
                return;
            }

            if (data.update_available) {
                latestRelease = data;
                if (resultEl) {
                    resultEl.className = 'status-message warning';
                    resultEl.innerHTML = `Update available: <strong>${escapeHtml(data.latest_version)}</strong> (current: ${escapeHtml(data.current_version)})`;
                }

                const versionText = `${data.current_version} → ${data.latest_version}`;

                // Show both update banners
                const settingsBanner = document.getElementById('update-banner');
                if (settingsBanner) {
                    settingsBanner.style.display = 'block';
                    document.getElementById('update-banner-version').textContent = versionText;
                }
                const dashBanner = document.getElementById('dashboard-update-banner');
                if (dashBanner) {
                    dashBanner.style.display = 'block';
                    document.getElementById('dashboard-update-banner-version').textContent = versionText;
                }
            } else {
                if (resultEl) {
                    resultEl.className = 'status-message success';
                    resultEl.textContent = 'You are running the latest version.';
                }
                // Hide both banners
                const settingsBanner = document.getElementById('update-banner');
                if (settingsBanner) settingsBanner.style.display = 'none';
                const dashBanner = document.getElementById('dashboard-update-banner');
                if (dashBanner) dashBanner.style.display = 'none';
            }
        })
        .catch(err => {
            if (settingsBtn) { settingsBtn.disabled = false; settingsBtn.textContent = 'Check for Updates'; }
            if (dashboardBtn) { dashboardBtn.disabled = false; dashboardBtn.textContent = 'Check for Updates'; }
            if (resultEl) {
                resultEl.style.display = 'block';
                resultEl.className = 'status-message error';
                resultEl.textContent = 'Failed to check for updates: ' + err.message;
            }
        });
}

function autoCheckForUpdates() {
    fetch('/api/update/check', { method: 'POST' })
        .then(r => r.json())
        .then(data => {
            if (data.error || !data.update_available) return;
            latestRelease = data;
            const versionText = `${data.current_version} → ${data.latest_version}`;
            const settingsBanner = document.getElementById('update-banner');
            if (settingsBanner) {
                settingsBanner.style.display = 'block';
                document.getElementById('update-banner-version').textContent = versionText;
            }
            const dashBanner = document.getElementById('dashboard-update-banner');
            if (dashBanner) {
                dashBanner.style.display = 'block';
                document.getElementById('dashboard-update-banner-version').textContent = versionText;
            }
        })
        .catch(() => {});
}

function showUpdateModal() {
    if (!latestRelease) return;

    document.getElementById('update-current-version').textContent = latestRelease.current_version;
    document.getElementById('update-new-version').textContent = latestRelease.latest_version;

    // Show release notes if available
    const notesEl = document.getElementById('update-release-notes');
    const notesContent = document.getElementById('update-notes-content');
    if (latestRelease.release_notes) {
        notesContent.textContent = latestRelease.release_notes;
        notesEl.style.display = 'block';
    } else {
        notesEl.style.display = 'none';
    }

    // Say plainly how the release is checked (updater.go).
    const verEl = document.getElementById('update-verification');
    if (verEl) {
        verEl.textContent = latestRelease.verification === 'signature'
            ? 'The release must carry a valid signature from the MeshRelay release key; an unsigned or wrongly signed release is refused.'
            : 'This server has no release signing key built in: the release is checked by checksum only. That catches a damaged download, not a release whose files were replaced on the release page.';
        verEl.style.color = latestRelease.verification === 'signature' ? '' : '#FBBF24';
    }

    // Reset modal state
    document.getElementById('update-info').style.display = 'flex';
    document.getElementById('update-progress').style.display = 'none';
    document.getElementById('update-error').style.display = 'none';
    document.getElementById('update-success').style.display = 'none';
    document.getElementById('update-apply-btn').style.display = 'inline-block';
    document.getElementById('update-apply-btn').disabled = false;
    document.getElementById('update-apply-btn').textContent = 'Update Server';
    document.getElementById('update-close-btn').textContent = 'Cancel';

    showModal('updateModal');
}

// The modal itself IS the confirmation: it names the version and what will
// happen, and the endpoint is already super-admin gated. The old flow also
// demanded the password be re-typed, but the server never read it — the apply
// handler has no password field at all — so it added a step without adding any
// check.
function applyUpdate() {
    if (!latestRelease) return;

    const applyBtn = document.getElementById('update-apply-btn');
    applyBtn.disabled = true;
    applyBtn.textContent = 'Updating...';

    document.getElementById('update-progress').style.display = 'block';
    document.getElementById('update-error').style.display = 'none';

    fetch('/api/update/apply', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        // The server installs the release its own GitHub lookup found and
        // checks every file against the release's SHA256SUMS; it takes no
        // download addresses from the browser.
        body: JSON.stringify({})
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) {
            showUpdateError(data.error);
            return;
        }
        // Start polling for progress
        startUpdatePolling();
    })
    .catch(err => {
        showUpdateError('Failed to start update: ' + err.message);
    });
}

let updatePollTimer = null;

function startUpdatePolling() {
    if (updatePollTimer) clearInterval(updatePollTimer);

    updatePollTimer = setInterval(() => {
        fetch('/api/update/status')
            .then(r => r.json())
            .then(status => {
                const bar = document.getElementById('update-progress-bar');
                const stage = document.getElementById('update-stage');

                bar.style.width = status.progress + '%';
                stage.textContent = formatStage(status.stage) + (status.message ? ' — ' + status.message : '');

                if (status.error) {
                    clearInterval(updatePollTimer);
                    updatePollTimer = null;
                    showUpdateError(status.error);
                    return;
                }

                if (!status.in_progress && status.stage === 'restarting') {
                    clearInterval(updatePollTimer);
                    updatePollTimer = null;
                    stage.textContent = 'Server restarting... Reconnecting shortly.';
                    bar.style.width = '100%';
                    waitForServerRestart();
                }
            })
            .catch(() => {
                // Server may be restarting — wait and try to reconnect
                clearInterval(updatePollTimer);
                updatePollTimer = null;
                document.getElementById('update-stage').textContent = 'Server restarting...';
                document.getElementById('update-progress-bar').style.width = '100%';
                waitForServerRestart();
            });
    }, 1000);
}

function waitForServerRestart() {
    const applyBtn = document.getElementById('update-apply-btn');
    applyBtn.style.display = 'none';

    let attempts = 0;
    const maxAttempts = 30;

    const checkInterval = setInterval(() => {
        attempts++;
        fetch('/api/version')
            .then(r => r.json())
            .then(data => {
                clearInterval(checkInterval);
                const successEl = document.getElementById('update-success');
                successEl.textContent = 'Update complete! Now running ' + data.version;
                successEl.style.display = 'block';
                document.getElementById('update-progress').style.display = 'none';
                document.getElementById('update-close-btn').textContent = 'Close';
                document.getElementById('current-version').textContent = data.version;
                const dashVer = document.getElementById('dashboard-version');
                if (dashVer) dashVer.textContent = data.version;
                document.getElementById('update-banner').style.display = 'none';
                const dashBanner = document.getElementById('dashboard-update-banner');
                if (dashBanner) dashBanner.style.display = 'none';
                document.getElementById('update-check-result').style.display = 'none';
                latestRelease = null;
                addLog('Server updated to ' + data.version, 'success');
            })
            .catch(() => {
                if (attempts >= maxAttempts) {
                    clearInterval(checkInterval);
                    showUpdateError('Server did not come back after restart. Check server manually.');
                }
            });
    }, 2000);
}

function showUpdateError(message) {
    const applyBtn = document.getElementById('update-apply-btn');
    applyBtn.disabled = false;
    applyBtn.textContent = 'Retry Update';
    document.getElementById('update-progress').style.display = 'none';

    const errorEl = document.getElementById('update-error');
    errorEl.textContent = message;
    errorEl.style.display = 'block';
    addLog('Update failed: ' + message, 'error');
}

function formatStage(stage) {
    const stages = {
        'downloading': 'Downloading update',
        'downloading_web': 'Downloading web files',
        'backing_up': 'Creating backup',
        'installing': 'Installing update',
        'restarting': 'Restarting server'
    };
    return stages[stage] || stage || 'Preparing';
}

// Wrap fetch to handle 401 and must_change_password globally, and ensure credentials are sent
const originalFetch = window.fetch;
window.fetch = function(url, options = {}) {
    // Always send cookies so the HttpOnly session cookie rides along
    options.credentials = options.credentials || 'same-origin';
    // The agency this page was loaded for: the server refuses a request of a
    // page left open from before a switch (agency_switch.go).
    if (currentRole === 'agency_admin' && currentAgencyId && typeof url === 'string' && /^\/(?!\/)/.test(url)) {
        const h = new Headers(options.headers || {});
        h.set('X-MeshRelay-Agency', currentAgencyId);
        options.headers = h;
    }
    return originalFetch(url, options).then(response => {
        const urlStr = url.toString();
        if (response.status === 409 && currentRole === 'agency_admin') {
            response.clone().json().then(data => {
                if (data.code === 'agency_changed') loadForNewAgency();
            }).catch(() => {});
        }
        // While a switch is under way the old session has ended and the new
        // cookie is on its way: no trip to the sign-in page.
        if (response.status === 401 && !agencySwitching() && !urlStr.includes('/api/session') && !urlStr.includes('/api/login')) {
            window.location.href = '/login.html';
        }
        // Handle must_change_password (403) — bounce to password-change screen
        if (response.status === 403 && !urlStr.includes('/api/admin/change-password')) {
            response.clone().json().then(data => {
                if (data.error === 'must_change_password') {
                    showForcePasswordChange();
                }
            }).catch(() => {});
        }
        return response;
    });
};

// Check the session, then run the dashboard's one-time start-up. Called on
// page load and again after a password change; a session that must still
// change its password starts nothing (the server would refuse it all).
function startDashboard() {
    return checkSession().then(valid => {
        if (!valid) return;
        if (dashboardStarted) {
            // Started before the change was forced: only the WebSocket,
            // which stopped retrying while the form was up, needs restarting.
            if (!ws || ws.readyState === WebSocket.CLOSED) connectWebSocket();
            return;
        }
        dashboardStarted = true;

        connectWebSocket();
        fetchServerIdentity();
        fetchUsers();
        fetchVersionInfo();
        if (currentRole === 'super_admin') {
            fetchAgencies();
            // Auto-check for updates on login
            autoCheckForUpdates();
        }

        // Set up navigation click handlers
        document.querySelectorAll('.nav-item').forEach(item => {
            item.addEventListener('click', () => {
                if (item.dataset.href) {
                    window.open(item.dataset.href, '_blank', 'noopener');
                    return;
                }
                const page = item.dataset.page;
                if (page) navigateTo(page);
            });
        });

        // Logout button
        const logoutBtn = document.getElementById('nav-logout');
        if (logoutBtn) {
            logoutBtn.addEventListener('click', logout);
        }

        // Allow Enter key to submit modals
        document.getElementById('newPassword').addEventListener('keydown', (e) => {
            if (e.key === 'Enter') createUser();
        });
        document.getElementById('editNewPassword').addEventListener('keydown', (e) => {
            if (e.key === 'Enter') saveUserEdits();
        });
    });
}

// Initialize on page load
document.addEventListener('DOMContentLoaded', () => {
    // The password form works before (and without) the rest of the start-up.
    document.getElementById('adminConfirmPassword').addEventListener('keydown', (e) => {
        if (e.key === 'Enter') changeAdminPassword();
    });
    startDashboard();
});


// ===== LMR Bridges — drag-and-drop radio bridge builder =====
//
// Same interaction as Mutual Aid: drag agencies from the left pool onto a
// bridge. The difference is what a bridge IS — a radio gateway with its own
// login, on a channel from the dedicated LMR block (100-149, or 15000-19999 with
// extended_channels on), shared by every
// agency dropped onto it. Agencies see it as a named channel ("LMR Bridge")
// pushed the same way a mutual-aid patch is.
//
// The agency cards reuse the ma-* drag handlers, so a card dragged here behaves
// exactly as it does on the Mutual Aid page.

let lmrBuilderSeq = 0;                 // unique id per new-bridge builder
const lmrBuilders = {};                // builderId -> Set(agencyId)
const lmrEditSets = {};                // bridgeId  -> Set(agencyId) for live edits

function fetchLmrBridges() {
    const latest = latestLoad('lmr-bridges');
    Promise.all([
        fetch('/api/agencies').then(r => r.json()).catch(() => []),
        fetch('/api/lmr-bridges').then(r => r.json()).catch(() => []),
        fetch('/api/users').then(r => r.json()).catch(() => [])
    ]).then(([agencies, bridges, users]) => {
        if (!latest()) return;
        agenciesList = agencies || [];
        lmrUsers = Array.isArray(users) ? users : [];
        renderLmrAgencyPool(agenciesList);
        renderLmrBridges(bridges || []);
    }).catch(err => console.error('Failed to load LMR bridges:', err));
}

function renderLmrAgencyPool(agencies) {
    const pool = document.getElementById('lmr-agency-pool');
    const countEl = document.getElementById('lmr-agency-count');
    if (!pool) return;
    if (countEl) countEl.textContent = agencies.length;

    if (!agencies.length) {
        pool.innerHTML = '<div class="ma-empty">No agencies yet. Create agencies first.</div>';
        return;
    }
    pool.innerHTML = agencies.map(a => `
        <div class="ma-agency-card" draggable="true" data-agency-id="${escapeAttr(a.id)}"
             ondragstart="maDragStart(event)" ondragend="maDragEnd(event)">
            <div class="ma-agency-name">${escapeHtml(a.name)}</div>
            <div class="ma-agency-id">${escapeHtml(a.id)}</div>
        </div>`).join('');
}

function renderLmrBridges(bridges) {
    const wrap = document.getElementById('lmr-bridges-list');
    if (!wrap) return;
    lmrSuperBridges = bridges;

    let existingHtml = '';
    if (bridges.length) {
        existingHtml = '<div class="ma-existing-label">Active Bridges</div>' + bridges.map(b => {
            const safeId = escapeAttr(b.id);
            const names = b.agency_names || b.agencies || [];
            // Existing bridges are editable: each chip can be removed, and the
            // card is itself a dropzone for adding more agencies.
            const chips = (b.agencies || []).map((aid, i) =>
                `<span class="ma-chip">${escapeHtml(names[i] || aid)}<button class="ma-chip-x"
                    onclick="lmrRemoveAgency(${jsArg(b.id)},${jsArg(aid)})"
                    title="Remove agency">&times;</button></span>`).join('');
            const dot = b.online ? 'lmr-dot-on' : 'lmr-dot-off';
            const state = b.enabled ? 'Enabled' : 'Disabled';
            return `<div class="ma-patch-card ma-patch-existing" id="lmr-card-${safeId}">
                <div class="ma-patch-card-head">
                    <span class="ma-patch-title">
                        <span class="lmr-dot ${dot}" title="${b.online ? 'Gateway connected' : 'Gateway offline'}"></span>
                        ${escapeHtml(b.channel_name || b.name || 'LMR Bridge')}
                    </span>
                    <button class="ma-patch-remove" onclick="deleteLmrBridge(${jsArg(b.id)})" title="Remove bridge">&times;</button>
                </div>
                <div class="ma-dropzone lmr-edit-zone"
                     ondragover="maDragOver(event)" ondragleave="maDragLeave(event)"
                     ondrop="lmrDropExisting(event,${jsArg(b.id)})">
                    <div class="ma-patch-chips">${chips}</div>
                    <div class="ma-dropzone-hint lmr-edit-hint">Drop an agency here to add it</div>
                </div>
                <div class="ma-patch-meta">
                    Channel ${b.channel} &middot; gateway login <code>${escapeHtml(b.username || '')}</code>
                    &middot; ${b.share_all ? 'every agency' : (b.agencies || []).length + ' agencies'}
                    &middot; <a href="#" onclick="toggleLmrBridge(${jsArg(b.id)});return false;">${state}</a>
                </div>
                <div class="lmr-actions">
                    <button class="btn-secondary lmr-qr-btn"
                            onclick="showLmrBridgeQr(${jsArg(b.username || '')},${jsArg(b.agencies && b.agencies[0] || '')})">
                        Enrollment QR
                    </button>
                </div>
                <div class="chimg-row"><span class="lmr-atak-label">Image</span>${chImgControl({ kind: 'lmr', id: b.id }, b.image_id, b.channel_name || b.name || 'LMR bridge')}</div>
                ${lmrFeedsLine(b)}
                ${lmrGatewayOnSharedLine(b)}
                ${lmrAtakSection(b, '/api/lmr-bridges/', lmrAtakSuperState(b))}
                ${lmrTxSection(b, '/api/lmr-bridges/', true)}
            </div>`;
        }).join('');
    }

    renderBuilderList(wrap, existingHtml, addLmrBuilder);
}

function addLmrBuilder() {
    const wrap = document.getElementById('lmr-bridges-list');
    if (!wrap) return;
    const id = 'lmrb-' + (++lmrBuilderSeq);
    lmrBuilders[id] = new Set();
    const html = `
        <div class="ma-patch-card ma-patch-builder" id="${id}">
            <input type="text" class="ma-patch-name lmr-name" placeholder="Bridge name (e.g. County VHF)" />
            <div class="lmr-cred-row">
                <input type="text" class="lmr-user" placeholder="Gateway username" autocomplete="off" />
                <input type="password" class="lmr-pass" placeholder="Gateway password" autocomplete="new-password" />
            </div>
            <div class="ma-dropzone" ondragover="maDragOver(event)" ondragleave="maDragLeave(event)"
                 ondrop="lmrDrop(event,'${id}')">
                <div class="ma-dropzone-hint">Drag agencies here (one or more)</div>
                <div class="ma-dropzone-items"></div>
            </div>
            <div class="ma-patch-actions">
                <button class="btn-primary lmr-create-btn" onclick="createLmrBridge('${id}')" disabled>Create Bridge</button>
                <button class="ma-patch-cancel" onclick="removeLmrBuilder('${id}')">Clear</button>
            </div>
        </div>`;
    const existing = wrap.querySelector('.ma-existing-section, .ma-existing-label');
    if (existing) existing.insertAdjacentHTML('beforebegin', html);
    else wrap.insertAdjacentHTML('afterbegin', html);
}

function removeLmrBuilder(id) {
    delete lmrBuilders[id];
    const el = document.getElementById(id);
    if (el) el.remove();
    const wrap = document.getElementById('lmr-bridges-list');
    if (wrap && !wrap.querySelector('.ma-patch-builder')) addLmrBuilder();
}

// Drop onto a NEW-bridge builder.
function lmrDrop(e, builderId) {
    e.preventDefault();
    e.currentTarget.classList.remove('ma-dropzone-over');
    const agencyId = e.dataTransfer.getData('text/plain');
    const agencyName = e.dataTransfer.getData('agency-name') || agencyId;
    if (!agencyId) return;
    const set = lmrBuilders[builderId];
    if (!set || set.has(agencyId)) return;
    set.add(agencyId);

    const items = document.querySelector(`#${builderId} .ma-dropzone-items`);
    if (items) {
        items.insertAdjacentHTML('beforeend',
            `<span class="ma-chip" data-agency-id="${escapeAttr(agencyId)}">${escapeHtml(agencyName)}<button
                class="ma-chip-x" onclick="lmrUndrop('${builderId}',${jsArg(agencyId)})">&times;</button></span>`);
    }
    refreshLmrBuilderState(builderId);
}

function lmrUndrop(builderId, agencyId) {
    const set = lmrBuilders[builderId];
    if (set) set.delete(agencyId);
    const chip = document.querySelector(`#${builderId} .ma-chip[data-agency-id="${CSS.escape(agencyId)}"]`);
    if (chip) chip.remove();
    refreshLmrBuilderState(builderId);
}

function refreshLmrBuilderState(builderId) {
    const el = document.getElementById(builderId);
    if (!el) return;
    const set = lmrBuilders[builderId];
    const btn = el.querySelector('.lmr-create-btn');
    const hint = el.querySelector('.ma-dropzone-hint');
    const n = set ? set.size : 0;
    if (btn) {
        btn.disabled = n < 1;
        btn.textContent = 'Create Bridge';
    }
    if (hint) hint.style.display = n ? 'none' : '';
}

function createLmrBridge(builderId) {
    const el = document.getElementById(builderId);
    if (!el) return;
    const set = lmrBuilders[builderId];
    const agencies = set ? Array.from(set) : [];
    const name = el.querySelector('.lmr-name').value.trim();
    const username = el.querySelector('.lmr-user').value.trim();
    const password = el.querySelector('.lmr-pass').value;

    if (!agencies.length) {
        showStatus('lmr-status', 'Drag at least one agency onto the bridge', 'warning');
        return;
    }
    if (!username || !password) {
        showStatus('lmr-status', 'Gateway username and password are required', 'warning');
        return;
    }

    const btn = el.querySelector('.lmr-create-btn');
    if (btn) { btn.disabled = true; btn.textContent = 'Creating…'; }

    fetch('/api/lmr-bridges', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
            name: name, username: username, password: password,
            agencies: agencies, channel_name: name || 'LMR Bridge'
        })
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) {
            showStatus('lmr-status', data.error, 'error');
            if (btn) { btn.disabled = false; refreshLmrBuilderState(builderId); }
            return;
        }
        showStatus('lmr-status',
            `Bridge created on channel ${data.channel} — point the gateway at login "${username}"`, 'success');
        removeLmrBuilder(builderId);
        fetchLmrBridges();
    })
    .catch(err => {
        showStatus('lmr-status', 'Failed to create bridge: ' + err.message, 'error');
        if (btn) { btn.disabled = false; refreshLmrBuilderState(builderId); }
    });
}

// --- editing an existing bridge -------------------------------------------

// Drop an agency onto an EXISTING bridge card to add it.
function lmrDropExisting(e, bridgeId) {
    e.preventDefault();
    e.currentTarget.classList.remove('ma-dropzone-over');
    const agencyId = e.dataTransfer.getData('text/plain');
    if (!agencyId) return;
    lmrPatchAgencies(bridgeId, agencyId, 'add');
}

function lmrRemoveAgency(bridgeId, agencyId) {
    lmrPatchAgencies(bridgeId, agencyId, 'remove');
}

// Read the bridge's current agencies, apply one add/remove, PUT the new set.
function lmrPatchAgencies(bridgeId, agencyId, op) {
    fetch('/api/lmr-bridges').then(r => r.json()).then(list => {
        const b = (list || []).find(x => x.id === bridgeId);
        if (!b) return;
        let agencies = (b.agencies || []).slice();
        if (op === 'add') {
            if (agencies.includes(agencyId)) return;   // already on the bridge
            agencies.push(agencyId);
        } else {
            if (agencies.length <= 1) {
                showStatus('lmr-status', 'A bridge needs at least one agency', 'warning');
                return;
            }
            agencies = agencies.filter(a => a !== agencyId);
        }
        return fetch('/api/lmr-bridges/' + bridgeId, {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ agencies: agencies })
        })
        .then(r => r.json())
        .then(data => {
            if (data.error) { showStatus('lmr-status', data.error, 'error'); return; }
            showStatus('lmr-status',
                op === 'add' ? 'Agency added — clients notified' : 'Agency removed — clients notified',
                'success');
            fetchLmrBridges();
        });
    })
    .catch(err => showStatus('lmr-status', 'Failed to update bridge: ' + err.message, 'error'));
}

function toggleLmrBridge(id) {
    fetch('/api/lmr-bridges/' + id + '/toggle', { method: 'POST' })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('lmr-status', data.error, 'error'); return; }
        showStatus('lmr-status', data.enabled ? 'Bridge enabled' : 'Bridge disabled', 'success');
        fetchLmrBridges();
    })
    .catch(err => showStatus('lmr-status', 'Failed to toggle bridge: ' + err.message, 'error'));
}

function deleteLmrBridge(id) {
    if (!confirm('Remove this bridge? Its channel is withdrawn from all agencies and the gateway login is deleted.')) {
        return;
    }
    fetch('/api/lmr-bridges/' + id, { method: 'DELETE' })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('lmr-status', data.error, 'error'); return; }
        showStatus('lmr-status', 'Bridge removed', 'success');
        fetchLmrBridges();
    })
    .catch(err => showStatus('lmr-status', 'Failed to remove bridge: ' + err.message, 'error'));
}


/**
 * Show the enrollment QR for a bridge's gateway login.
 *
 * This is the same short-lived enrollment token the Users tab issues — the
 * bridge owns the account, so the QR is surfaced here rather than making the
 * operator go find the user. Scanning it in the MeshRelay Gateway app is the
 * whole of gateway setup: server, username and token in one code.
 */
function showLmrBridgeQr(username, agencyId) {
    if (!username) {
        showStatus('lmr-status', 'This bridge has no gateway login', 'warning');
        return;
    }
    showQRCode(username, agencyId || '');
}


// ===== Mutual Aid — agency-admin view =====
//
// Deliberately the same interaction as the super_admin builder: a pool of
// agencies on the left, a drop target on the right. The difference is what the
// action MEANS — an agency requests a patch with one partner, rather than
// creating one across many — so the dropzone holds a single agency and the
// button reads "Request Patch".
//
// A request waits for the other agency to approve, unless they already list us
// as a standing agreement, in which case it links immediately.

let maDirectoryCache = [];
let maDiscovery = null;
let maPendingReq = [];
let maPatches = [];
let maDropped = null;          // the agency currently in the dropzone

function fetchAgencyMutualAid() {
    const arr = v => Array.isArray(v) ? v : [];
    const latest = latestLoad('agency-mutual-aid');
    Promise.all([
        fetch('/api/my-agency/discovery').then(r => r.json()).catch(() => null),
        fetch('/api/mutual-aid/requests').then(r => r.json()).catch(() => []),
        fetch('/api/agencies/discoverable').then(r => r.json()).catch(() => []),
        fetch('/api/my-agency/mutual-aid').then(r => r.json()).catch(() => [])
    ]).then(([discovery, requests, directory, links]) => {
        if (!latest()) return;
        maDiscovery = discovery;
        maPendingReq = arr(requests).filter(r => r.status === 'pending');
        maDirectoryCache = arr(directory);
        maPatches = arr(links);
        // Render each section independently: one failing endpoint must not
        // blank the others.
        const safe = (name, fn) => {
            try { fn(); } catch (e) { console.error('Mutual aid: ' + name, e); }
        };
        safe('discovery', renderDiscovery);
        safe('directory', () => filterDirectory());
        safe('patches', renderAgencyPatches);
    }).catch(err => console.error('Failed to load mutual aid:', err));
}

function renderDiscovery() {
    const cb = document.getElementById('ma-discoverable');
    if (cb && maDiscovery) cb.checked = !!maDiscovery.discoverable;
}

function saveDiscovery() {
    const cb = document.getElementById('ma-discoverable');
    fetch('/api/my-agency/discovery', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ discoverable: cb.checked })
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('mutual-aid-status', data.error, 'error'); return; }
        showStatus('mutual-aid-status',
            cb.checked ? 'Your agency is now discoverable to other agencies'
                       : 'Your agency is hidden from the directory', 'success');
        fetchAgencyMutualAid();
    })
    .catch(err => showStatus('mutual-aid-status', 'Failed to save: ' + err.message, 'error'));
}

// --- left column: draggable agency cards ---

function filterDirectory() {
    const box = document.getElementById('ma-dir-search');
    const q = (box ? box.value : '').trim().toLowerCase();
    const shown = q
        ? maDirectoryCache.filter(a => (a.name || '').toLowerCase().includes(q)
                                    || (a.id || '').toLowerCase().includes(q))
        : maDirectoryCache;
    renderDirectoryPool(shown, q);
}

function renderDirectoryPool(agencies, query) {
    const pool = document.getElementById('ma-directory');
    const count = document.getElementById('ma-dir-count');
    const search = document.getElementById('ma-dir-search-row');
    if (!pool) return;
    if (count) count.textContent = maDirectoryCache.length;
    if (search) search.style.display = maDirectoryCache.length > 5 ? '' : 'none';

    if (!maDiscovery || !maDiscovery.discoverable) {
        pool.innerHTML = `<div class="ma-empty">
            Turn on <strong>Discoverable</strong> above to browse other agencies.
            Discovery is mutual &mdash; agencies that hide themselves are not listed.
        </div>`;
        return;
    }
    if (!agencies.length) {
        pool.innerHTML = query
            ? `<div class="ma-empty">No agency matches &ldquo;${escapeHtml(query)}&rdquo;.</div>`
            : '<div class="ma-empty">No other agencies are discoverable yet.</div>';
        return;
    }

    pool.innerHTML = agencies.map(a => {
        // An agency already patched or mid-request cannot be dragged again.
        const busy = a.state !== 'none';
        const label = a.state === 'linked' ? 'Patched'
                    : a.state === 'requested' ? 'Requested'
                    : a.state === 'awaiting_you' ? 'Awaiting you' : '';
        const trust = a.we_trust_them
            ? `<button class="ma-trust-btn ma-trust-on" onclick="toggleTrust(event,${jsArg(a.id)},false)"
                 title="You auto-accept their requests. Click to stop.">Trusted</button>`
            : `<button class="ma-trust-btn" onclick="toggleTrust(event,${jsArg(a.id)},true)"
                 title="Auto-accept future requests from this agency.">Trust</button>`;
        return `<div class="ma-agency-card${busy ? ' ma-agency-busy' : ''}"
                     ${busy ? '' : 'draggable="true"'}
                     data-agency-id="${escapeAttr(a.id)}"
                     ondragstart="maDragStart(event)" ondragend="maDragEnd(event)">
            <div class="ma-agency-name">${escapeHtml(a.name)}</div>
            <div class="ma-agency-id">${busy ? escapeHtml(label) : escapeHtml(a.id)}</div>
            ${a.auto_accepts_us && !busy
                ? '<div class="ma-agency-note">Auto-accepts &mdash; links instantly</div>' : ''}
            ${trust}
        </div>`;
    }).join('');
}

// --- right column: request builder, pending requests, live patches ---

function renderAgencyPatches() {
    const wrap = document.getElementById('ma-patches-agency');
    const count = document.getElementById('ma-request-count');
    if (!wrap) return;
    if (count) count.textContent = maPendingReq.length + maPatches.length;

    let html = requestBuilderHtml();

    if (maPendingReq.length) {
        html += '<div class="ma-existing-label">Pending Requests</div>';
        html += maPendingReq.map(r => {
            const inbound = r.direction === 'inbound';
            const who = inbound ? r.from_name : r.to_name;
            const safeId = escapeAttr(r.id);
            const actions = inbound
                ? `<button class="btn-primary" onclick="approveMaRequest(${jsArg(r.id)})">Approve</button>
                   <button class="ma-patch-cancel" onclick="declineMaRequest(${jsArg(r.id)})">Decline</button>`
                : `<button class="ma-patch-cancel" onclick="declineMaRequest(${jsArg(r.id)})">Withdraw</button>`;
            return `<div class="ma-patch-card">
                <div class="ma-patch-card-head">
                    <span class="ma-patch-title">${escapeHtml(r.channel_name || 'Mutual Aid')}</span>
                    <span class="ma-req-dir">${inbound ? 'requested by ' + escapeHtml(who)
                                                       : 'sent to ' + escapeHtml(who)}</span>
                </div>
                <div class="ma-patch-actions">${actions}</div>
            </div>`;
        }).join('');
    }

    if (maPatches.length) {
        html += '<div class="ma-existing-label">Active Patches</div>';
        html += maPatches.map(l => {
            const names = l.agency_names || l.agencies || [];
            const chips = (l.agencies || []).map((aid, i) =>
                `<span class="ma-chip">${escapeHtml(names[i] || aid)}</span>`).join('');
            return `<div class="ma-patch-card ma-patch-existing">
                <div class="ma-patch-card-head">
                    <span class="ma-patch-title">${escapeHtml(l.channel_name || 'Mutual Aid')}</span>
                    <button class="ma-patch-remove" onclick="leavePatch(${jsArg(l.id)})"
                            title="Leave this patch">&times;</button>
                </div>
                <div class="ma-patch-chips">${chips}</div>
                <div class="ma-patch-meta">Channel ${l.channel}</div>
            </div>`;
        }).join('');
    }
    wrap.innerHTML = html;
    refreshRequestBuilder();
}

function requestBuilderHtml() {
    return `<div class="ma-patch-card ma-patch-builder" id="ma-req-builder">
        <input type="text" class="ma-patch-name" id="ma-req-name"
               placeholder="Channel name (e.g. County Ops)" />
        <div class="ma-dropzone" ondragover="maDragOver(event)" ondragleave="maDragLeave(event)"
             ondrop="maAgencyDrop(event)">
            <div class="ma-dropzone-hint" id="ma-req-hint">Drag one agency here</div>
            <div class="ma-dropzone-items" id="ma-req-items"></div>
        </div>
        <div class="ma-patch-actions">
            <button class="btn-primary" id="ma-req-btn" onclick="sendPatchRequest()" disabled>
                Request Patch</button>
            <button class="ma-patch-cancel" onclick="clearRequestBuilder()">Clear</button>
        </div>
    </div>`;
}

// Drop handler for the request builder. Only ONE agency: a request is between
// two agencies, unlike a super_admin patch which may span several.
function maAgencyDrop(e) {
    e.preventDefault();
    e.currentTarget.classList.remove('ma-dropzone-over');
    const id = e.dataTransfer.getData('text/plain');
    const name = e.dataTransfer.getData('agency-name') || id;
    if (!id) return;
    const entry = maDirectoryCache.find(a => a.id === id);
    if (entry && entry.state !== 'none') {
        showStatus('mutual-aid-status',
            'That agency is already patched or has a request pending', 'warning');
        return;
    }
    maDropped = { id, name };
    refreshRequestBuilder();
}

function refreshRequestBuilder() {
    const items = document.getElementById('ma-req-items');
    const hint = document.getElementById('ma-req-hint');
    const btn = document.getElementById('ma-req-btn');
    if (!items) return;
    if (maDropped) {
        const a = maDirectoryCache.find(x => x.id === maDropped.id);
        items.innerHTML = `<span class="ma-chip">${escapeHtml(maDropped.name)}<button
            class="ma-chip-x" onclick="clearRequestBuilder()">&times;</button></span>`;
        if (hint) hint.style.display = 'none';
        if (btn) {
            btn.disabled = false;
            // Say up front whether this will link now or wait for approval.
            btn.textContent = (a && a.auto_accepts_us) ? 'Request Patch (links now)' : 'Request Patch';
        }
    } else {
        items.innerHTML = '';
        if (hint) hint.style.display = '';
        if (btn) { btn.disabled = true; btn.textContent = 'Request Patch'; }
    }
}

function clearRequestBuilder() {
    maDropped = null;
    refreshRequestBuilder();
}

function sendPatchRequest() {
    if (!maDropped) return;
    const nameEl = document.getElementById('ma-req-name');
    const channelName = (nameEl ? nameEl.value : '').trim() || 'Mutual Aid';
    const target = maDropped;
    const btn = document.getElementById('ma-req-btn');
    if (btn) { btn.disabled = true; btn.textContent = 'Requesting…'; }

    fetch('/api/mutual-aid/requests', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ to_agency: target.id, channel_name: channelName })
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) {
            showStatus('mutual-aid-status', data.error, 'error');
            refreshRequestBuilder();
            return;
        }
        showStatus('mutual-aid-status', data.auto_accepted
            ? `Patched with ${target.name} on channel ${data.channel} (standing agreement)`
            : `Request sent to ${target.name} — waiting for their approval`, 'success');
        maDropped = null;
        if (nameEl) nameEl.value = '';
        fetchAgencyMutualAid();
    })
    .catch(err => {
        showStatus('mutual-aid-status', 'Failed to request: ' + err.message, 'error');
        refreshRequestBuilder();
    });
}

// --- actions ---

function approveMaRequest(id) {
    fetch('/api/mutual-aid/requests/' + id + '/approve', { method: 'POST' })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('mutual-aid-status', data.error, 'error'); return; }
        showStatus('mutual-aid-status', `Patched on channel ${data.channel}`, 'success');
        fetchAgencyMutualAid();
    })
    .catch(err => showStatus('mutual-aid-status', 'Failed to approve: ' + err.message, 'error'));
}

function declineMaRequest(id) {
    fetch('/api/mutual-aid/requests/' + id + '/decline', { method: 'POST' })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('mutual-aid-status', data.error, 'error'); return; }
        showStatus('mutual-aid-status', 'Request closed', 'success');
        fetchAgencyMutualAid();
    })
    .catch(err => showStatus('mutual-aid-status', 'Failed: ' + err.message, 'error'));
}

function leavePatch(id) {
    if (!confirm('Leave this patch? The channel is removed from BOTH agencies.')) return;
    fetch('/api/mutual-aid/' + id + '/leave', { method: 'POST' })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('mutual-aid-status', data.error, 'error'); return; }
        showStatus('mutual-aid-status', 'Patch removed', 'success');
        fetchAgencyMutualAid();
    })
    .catch(err => showStatus('mutual-aid-status', 'Failed to leave: ' + err.message, 'error'));
}

// Standing agreements govern what WE accept, so trusting a partner does not let
// our own requests skip their approval — it lets theirs to us link instantly.
function toggleTrust(ev, agencyId, trust) {
    if (ev) ev.stopPropagation();   // the card is draggable; don't start a drag
    fetch('/api/my-agency/discovery')
    .then(r => r.json())
    .then(d => {
        const current = (d.auto_accept || []).map(x => x.id);
        const next = trust
            ? Array.from(new Set(current.concat([agencyId])))
            : current.filter(id => id !== agencyId);
        return fetch('/api/my-agency/discovery', {
            method: 'PUT',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ auto_accept_from: next })
        }).then(r => r.json());
    })
    .then(data => {
        if (data.error) { showStatus('mutual-aid-status', data.error, 'error'); return; }
        showStatus('mutual-aid-status', trust
            ? 'Added to your standing agreements — their requests will link instantly'
            : 'Removed from your standing agreements', 'success');
        fetchAgencyMutualAid();
    })
    .catch(err => showStatus('mutual-aid-status', 'Failed: ' + err.message, 'error'));
}

// The dashboard socket carries a fingerprint of this agency's mutual-aid state.
// When it changes, something happened that the open page would otherwise only
// show after a manual refresh — an incoming request, an approval, a partner
// leaving. Comparing a revision keeps the endpoints idle while nothing happens.
let maLastRevision = null;

function maCheckRevision(data) {
    if (!data || data.mutual_aid_rev === undefined) return;
    const rev = data.mutual_aid_rev;
    if (maLastRevision === null) { maLastRevision = rev; return; }
    if (rev === maLastRevision) return;
    maLastRevision = rev;

    if (currentRole === 'super_admin') return;

    // Refresh whichever agency page is open. The fingerprint covers mutual aid
    // AND both bridge types, so a bridge appearing or being shared updates the
    // page the operator is actually looking at.
    const active = id => {
        const el = document.getElementById(id);
        return el && el.classList.contains('active');
    };
    if (active('page-mutual-aid')) fetchAgencyMutualAid();
    if (active('page-zello-bridges')) fetchAgencyZelloBridges();
    if (active('page-lmr-bridges')) fetchAgencyLmrBridges();
    maUpdateNavBadge();
}

// Pending inbound count on the nav item, so an admin on another page notices.
function maUpdateNavBadge() {
    if (currentRole === 'super_admin') return;
    fetch('/api/mutual-aid/requests')
        .then(r => r.json())
        .then(list => {
            const inbound = (Array.isArray(list) ? list : [])
                .filter(r => r.status === 'pending' && r.direction === 'inbound').length;
            const nav = document.querySelector('.nav-item[data-page="mutual-aid"]');
            if (!nav) return;
            let badge = nav.querySelector('.nav-badge');
            if (!inbound) { if (badge) badge.remove(); return; }
            if (!badge) {
                badge = document.createElement('span');
                badge.className = 'nav-badge';
                nav.appendChild(badge);
            }
            badge.textContent = inbound;
        })
        .catch(() => {});
}


// ===== Zello Bridges — agency-admin view =====
//
// A Zello bridge belongs to the agency that created it, backed by that agency's
// own Zello Work account. It is private: no other agency knows it exists until
// the owner grants access. Granting is a direct act by the owner — their
// bridge, their account — so there is nothing to approve.
//
// A recipient gets USE only: the channel appears for their clients, but the API
// never sends them the Zello network, username or mappings, and they cannot
// share, edit or delete. They may leave, which withdraws the channel.
//
// Layout mirrors Mutual Aid: agencies on the left, bridges on the right, drag
// to grant.

let zbDirectory = [];
let zbDiscovery = null;
let zbAgencyName = '';
let zbBridges = [];

function fetchAgencyZelloBridges() {
    const arr = v => Array.isArray(v) ? v : [];
    const latest = latestLoad('agency-zello-bridges');
    Promise.all([
        fetch('/api/my-agency/zello-bridges').then(r => r.json()).catch(() => []),
        fetch('/api/agencies/discoverable').then(r => r.json()).catch(() => []),
        // The session carries only the agency ID; this is where the NAME comes
        // from, for the locked Agency field in the create modal.
        fetch('/api/my-agency/discovery').then(r => r.json()).catch(() => null),
        fetch('/api/users').then(r => r.json()).catch(() => [])
    ]).then(([bridges, directory, discovery, users]) => {
        if (!latest()) return;
        lmrUsers = arr(users);
        zbDiscovery = discovery;
        zbBridges = arr(bridges);
        zbDirectory = arr(directory);
        if (discovery && discovery.agency_name) zbAgencyName = discovery.agency_name;
        const safe = (name, fn) => {
            try { fn(); } catch (e) { console.error('Zello: ' + name, e); }
        };
        safe('directory', zbFilterDirectory);
        safe('bridges', zbRenderBridges);
    }).catch(err => console.error('Failed to load Zello bridges:', err));
}

// --- left column: agencies you can grant access to ---

function zbFilterDirectory() {
    const box = document.getElementById('zb-dir-search');
    const q = (box ? box.value : '').trim().toLowerCase();
    const shown = q
        ? zbDirectory.filter(a => (a.name || '').toLowerCase().includes(q)
                               || (a.id || '').toLowerCase().includes(q))
        : zbDirectory;
    zbRenderDirectory(shown, q);
}

function zbRenderDirectory(agencies, query) {
    const pool = document.getElementById('zb-directory');
    const count = document.getElementById('zb-dir-count');
    const search = document.getElementById('zb-dir-search-row');
    if (!pool) return;
    if (count) count.textContent = zbDirectory.length;
    if (search) search.style.display = zbDirectory.length > 5 ? '' : 'none';

    if (zbDiscovery && !zbDiscovery.discoverable) {
        pool.innerHTML = `<div class="ma-empty">
            Turn on <strong>Discoverable</strong> on the Mutual Aid page to share bridges with other agencies.
            Discovery is mutual &mdash; agencies that hide themselves are not listed and cannot see you.
        </div>`;
        return;
    }
    if (!agencies.length) {
        pool.innerHTML = query
            ? `<div class="ma-empty">No agency matches &ldquo;${escapeHtml(query)}&rdquo;.</div>`
            : `<div class="ma-empty">No other agencies are discoverable.
                 Only discoverable agencies can be granted access.</div>`;
        return;
    }
    pool.innerHTML = agencies.map(a => `
        <div class="ma-agency-card" draggable="true" data-agency-id="${escapeAttr(a.id)}"
             ondragstart="maDragStart(event)" ondragend="maDragEnd(event)">
            <div class="ma-agency-name">${escapeHtml(a.name)}</div>
            <div class="ma-agency-id">${escapeHtml(a.id)}</div>
        </div>`).join('');
}

// --- right column: your bridges ---

function zbRenderBridges() {
    const wrap = document.getElementById('zb-agency-list');
    const count = document.getElementById('zb-bridge-count');
    const addBtn = document.getElementById('zb-add-btn');
    if (!wrap) return;
    if (count) count.textContent = zbBridges.length;
    if (addBtn) addBtn.style.display = '';

    if (!zbBridges.length) {
        wrap.innerHTML = `<div class="ma-empty">
            No Zello bridges yet. Add one to connect your agency's Zello Work
            account, then drag an agency here to share it.
        </div>`;
        return;
    }

    wrap.innerHTML = zbBridges.map(b => {
        const owner = b.access === 'owner';
        const dot = zelloStatusColor(b.status);
        const safeId = escapeAttr(b.id);

        if (!owner) {
            // Shared with us: channels and nothing else. No credentials, no
            // mapping editor, no delete — only the option to leave.
            const chans = (b.channels || []).map(c =>
                `<span class="ma-chip">${escapeHtml(c.name || 'channel')} &middot; ch ${c.channel}</span>`
            ).join('') || '<span class="zb-map-empty">no channels</span>';
            // Reached only because every channel is shared with every agency:
            // there is nothing to leave (the server refuses it too).
            const allShareAll = (b.channels || []).length > 0 && (b.channels || []).every(c => c.share_all);
            return `<div class="ma-patch-card ma-patch-existing">
                <div class="ma-patch-card-head">
                    <span class="ma-patch-title">
                        <span class="zb-dot" style="background:${dot}"></span>
                        ${escapeHtml(b.name)}
                    </span>
                    ${allShareAll ? '' : `<button class="ma-patch-remove" onclick="zbLeave(${jsArg(b.id)})"
                            title="Leave this bridge">&times;</button>`}
                </div>
                <div class="ma-patch-chips">${chans}</div>
                <div class="ma-patch-meta">Shared by ${escapeHtml(b.owner_name || 'another agency')}
                    &middot; ${escapeHtml(b.status || 'unknown')}</div>
                ${zelloTxRecipientLines(b)}
            </div>`;
        }

        // Owner: the bridge is a drop target for granting access.
        const shared = (b.shared_with || []).map(a =>
            `<span class="ma-chip">${escapeHtml(a.name)}<button class="ma-chip-x"
                onclick="zbUnshare(${jsArg(b.id)},${jsArg(a.id)})"
                title="Revoke access">&times;</button></span>`).join('');
        const maps = (b.mappings || []).map(m =>
            `<div class="zb-map">${escapeHtml(m.zello_channel || '(unmapped)')}
                <span class="zb-arrow">&rarr;</span> ch ${m.mesh_channel}</div>`).join('')
            || '<div class="zb-map-empty">No channels mapped yet</div>';

        return `<div class="ma-patch-card" id="zb-card-${safeId}">
            <div class="ma-patch-card-head">
                <span class="ma-patch-title">
                    <span class="zb-dot" style="background:${dot}"></span>
                    ${escapeHtml(b.name)}
                </span>
                <button class="ma-patch-remove" onclick="zbDelete(${jsArg(b.id)},${jsArg(b.name)})"
                        title="Delete this bridge">&times;</button>
            </div>
            <div class="ma-patch-meta">${escapeHtml(b.network || '')}
                &middot; ${escapeHtml(b.status || 'disconnected')}
                ${b.last_error ? '&middot; <span class="zb-error">' + escapeHtml(b.last_error) + '</span>' : ''}
            </div>
            <div class="zb-maps">${maps}</div>
            <div class="ma-dropzone zb-share-zone"
                 ondragover="maDragOver(event)" ondragleave="maDragLeave(event)"
                 ondrop="zbShareDrop(event,${jsArg(b.id)})">
                <div class="ma-patch-chips">${shared}</div>
                <div class="ma-dropzone-hint ma-edit-hint">Drag an agency here to share this bridge</div>
            </div>
            ${zelloTxSections(b, '/api/my-agency/zello-bridges/', false)}
        </div>`;
    }).join('');
}

// --- actions ---

function zbShareDrop(e, bridgeId) {
    e.preventDefault();
    e.currentTarget.classList.remove('ma-dropzone-over');
    const agencyId = e.dataTransfer.getData('text/plain');
    if (!agencyId) return;
    fetch('/api/my-agency/zello-bridges/' + bridgeId + '/share', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ agency_id: agencyId })
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('zello-bridges-status', data.error, 'error'); return; }
        showStatus('zello-bridges-status', 'Access granted — the channel now appears for them', 'success');
        fetchAgencyZelloBridges();
    })
    .catch(err => showStatus('zello-bridges-status', 'Failed to share: ' + err.message, 'error'));
}

function zbUnshare(bridgeId, agencyId) {
    fetch('/api/my-agency/zello-bridges/' + bridgeId + '/unshare', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ agency_id: agencyId })
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('zello-bridges-status', data.error, 'error'); return; }
        showStatus('zello-bridges-status', 'Access revoked — the channel was removed from their clients', 'success');
        fetchAgencyZelloBridges();
    })
    .catch(err => showStatus('zello-bridges-status', 'Failed: ' + err.message, 'error'));
}

function zbLeave(bridgeId) {
    if (!confirm('Leave this bridge? Its channel is removed from your clients.')) return;
    fetch('/api/my-agency/zello-bridges/' + bridgeId + '/unshare', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({})
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('zello-bridges-status', data.error, 'error'); return; }
        showStatus('zello-bridges-status', 'Left the bridge', 'success');
        fetchAgencyZelloBridges();
    })
    .catch(err => showStatus('zello-bridges-status', 'Failed to leave: ' + err.message, 'error'));
}

function zbDelete(bridgeId, name) {
    if (!confirm('Delete "' + name + '"? Its channels are removed from every agency using it.')) return;
    fetch('/api/my-agency/zello-bridges/' + bridgeId, { method: 'DELETE' })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('zello-bridges-status', data.error, 'error'); return; }
        showStatus('zello-bridges-status', 'Bridge deleted', 'success');
        fetchAgencyZelloBridges();
    })
    .catch(err => showStatus('zello-bridges-status', 'Failed to delete: ' + err.message, 'error'));
}

// "+ Add Bridge" uses the SAME modal for both roles — it is the only place that
// collects the API key, which the prompt-based flow this replaced did not. For
// an agency admin the Agency field is locked to their own agency: they cannot
// create a bridge owned by anyone else.
function zbAddBridge() {
    if (currentRole === 'super_admin') { showCreateZelloBridgeModal(); return; }

    document.getElementById('zelloBridgeModalTitle').textContent = 'Add Zello Connection';
    document.getElementById('zbEditId').value = '';
    ['zbName','zbNetwork','zbUsername','zbPassword','zbAuthToken']
        .forEach(id => document.getElementById(id).value = '');
    document.getElementById('zbZelloChannel').innerHTML = '';  // mapped on the card
    document.getElementById('zbMeshChannel').value = '0';
    document.getElementById('zbEnabled').checked = true;
    document.getElementById('zbEnabled').parentElement.style.display = '';
    document.getElementById('zelloBridgeError').style.display = 'none';

    // Lock the agency to the caller's own. Shown (so it is clear which agency
    // will own the bridge) but not changeable.
    const sel = document.getElementById('zbAgency');
    sel.innerHTML = `<option value="${escapeAttr(currentAgencyId || '')}">${
        escapeHtml(zbAgencyName || currentAgencyId || 'Your agency')}</option>`;
    sel.value = currentAgencyId || '';
    sel.disabled = true;

    showModal('zelloBridgeModal');
}


// ===== LMR Bridges — ATAK marker =====
//
// A bridge can be shown on the ATAK map: the server publishes a marker for the
// channel on the TAK server connection of each agency in the bridge, and on
// the master TAK connection for agencies that share with it (sent once when
// an agency's own connection is to the master's TAK server). Same card
// section on the super admin and agency views; only the API path differs.

const lmrAtakDrafts = {};   // bridgeId -> {lat, lon} typed but not saved yet

const LMR_ATAK_NOTE = 'The marker is visible to everyone on the TAK servers it is sent to. '
    + 'Listening still needs a MeshRelay login with access to this channel.';

// Wording for the two views: the agency admin reads about "your" TAK server,
// the super admin about each agency's ("its").
const LMR_ATAK_WORDS = {
    agency: {
        own: 'your TAK server',
        ownWhy: {
            none: 'your agency has no TAK connection set up',
            off: 'your TAK connection is switched off',
            down: 'your TAK connection is down (sent again when it reconnects)'
        },
        masterWhy: {
            not_shared: 'your agency does not share with the master TAK server',
            off: 'the master TAK connection is switched off',
            connecting: 'the master TAK server is not connected right now (sent when it connects)',
            same_server: 'the master TAK server is the same server as yours, so the marker goes on your own connection only'
        },
        sameNote: 'The master TAK server is the same server, so it is sent once.'
    },
    super: {
        own: 'its own TAK server',
        ownWhy: {
            none: 'no TAK connection set up',
            off: 'its TAK connection is switched off',
            down: 'its TAK connection is down (sent again when it reconnects)'
        },
        masterWhy: {
            not_shared: 'not sharing with the master TAK server',
            off: 'the master TAK connection is switched off',
            connecting: 'the master TAK server is not connected right now (sent when it connects)',
            same_server: 'its TAK server is the master\'s, so the marker goes on its own connection only'
        },
        sameNote: 'same server as the master, sent once.'
    }
};

// Where one agency's copy of the marker goes. tak: its own TAK link
// ('connected', 'down', 'off', 'none'); master: the master TAK connection for
// this agency ('connected', 'connecting', 'off', 'same_server', 'not_shared',
// 'none'); sent: 'own', 'master', 'both' or 'none' (from the server, which
// decides delivery the same way). view: 'agency' or 'super'.
// Returns {ok, text}: ok false when it is not sent, or not sent everywhere
// it should be.
function lmrAtakRoute(tak, master, sent, view) {
    const w = LMR_ATAK_WORDS[view] || LMR_ATAK_WORDS.agency;
    tak = tak || 'none';
    master = master || 'none';
    if (!sent) sent = tak === 'connected' ? 'own' : 'none';   // an older server: own link only
    const ownWhy = w.ownWhy[tak] || w.ownWhy.none;
    const masterWhy = w.masterWhy[master] || '';               // 'none' / 'connected': nothing to say
    const cap = t => t.charAt(0).toUpperCase() + t.slice(1);
    switch (sent) {
        case 'both':
            return { ok: true, text: 'sent to both ' + w.own + ' and the master TAK server.' };
        case 'own': {
            if (master === 'same_server') return { ok: true, text: 'sent to ' + w.own + '. ' + cap(w.sameNote) };
            if (master === 'off' || master === 'connecting') {
                return { ok: false, text: 'sent to ' + w.own + ', but not through the master TAK server: ' + masterWhy + '.' };
            }
            return { ok: true, text: 'sent to ' + w.own + '.' };
        }
        case 'master':
            if (tak === 'down' || tak === 'off') {
                return { ok: false, text: 'sent through the master TAK server, but not to ' + w.own + ': ' + ownWhy + '.' };
            }
            return { ok: true, text: 'sent through the master TAK server.' };
        default: {
            const why = [ownWhy];
            if (masterWhy) why.push(masterWhy);
            return { ok: false, text: 'not being sent: ' + why.join('; ') + '.' };
        }
    }
}

function lmrAtakFmt(v) {
    return (typeof v === 'number' && isFinite(v)) ? String(v) : '';
}

// The ATAK section of an owner's bridge card. base is the API prefix the card
// belongs to ('/api/my-agency/lmr-bridges/' or '/api/lmr-bridges/');
// stateHtml is the line saying where the marker goes. dir: the same section
// on a shared channel's card (base '/api/dir-channels/' or
// '/api/my-agency/dir-channels/', PUT .../map with show_on_map).
function lmrAtakSection(b, base, stateHtml, dir) {
    const draftKey = (dir ? 'dir:' : '') + b.id;
    const draft = lmrAtakDrafts[draftKey];
    const lat = draft ? draft.lat : lmrAtakFmt(b.lat);
    const lon = draft ? draft.lon : lmrAtakFmt(b.lon);
    const on = dir ? b.show_on_map : b.show_in_atak;
    return `<div class="lmr-atak" data-bridge="${escapeAttr(b.id)}" data-base="${escapeAttr(base)}"${dir ? ' data-kind="dir"' : ''}>
        <div class="lmr-atak-row">
            <span class="lmr-atak-label">${dir ? 'Show on map' : 'Show in ATAK'}</span>
            <label class="toggle-switch lmr-atak-switch" title="Publish a map marker for this channel to the agency's TAK server">
                <input type="checkbox" class="lmr-atak-on" ${on ? 'checked' : ''}
                       onchange="lmrAtakSave(this)">
                <span class="toggle-slider"></span>
            </label>
            <input type="text" inputmode="decimal" class="lmr-atak-coord lmr-atak-lat" placeholder="Latitude"
                   value="${escapeAttr(lat)}" oninput="lmrAtakDraft(this)" aria-label="Latitude">
            <input type="text" inputmode="decimal" class="lmr-atak-coord lmr-atak-lon" placeholder="Longitude"
                   value="${escapeAttr(lon)}" oninput="lmrAtakDraft(this)" aria-label="Longitude">
            <button class="btn-secondary lmr-atak-save" onclick="lmrAtakSave(this)">${dir ? 'Save position' : 'Save location'}</button>
        </div>
        ${stateHtml}
        <div class="lmr-atak-note">${escapeHtml(dir ? DIR_MAP_NOTE : LMR_ATAK_NOTE)}</div>
    </div>`;
}

function lmrAtakStateLine(ok, text) {
    return `<div class="lmr-atak-state ${ok === null ? '' : (ok ? 'lmr-atak-ok' : 'lmr-atak-warn')}">${escapeHtml(text)}</div>`;
}

// Agency view: the caller's own agency (atak_tak, atak_master, atak_sent).
function lmrAtakAgencyState(b) {
    if (!b.show_in_atak) return lmrAtakStateLine(null, 'Off: no marker is sent.');
    if (b.enabled === false) return lmrAtakStateLine(false, 'Marker not being sent: the bridge is paused.');
    const t = lmrAtakRoute(b.atak_tak, b.atak_master, b.atak_sent, 'agency');
    let text = 'Marker ' + (t.text.startsWith('not ') ? t.text : 'is being ' + t.text);
    if ((b.shared_with || []).length) text += ' Agencies you share this bridge with get it through their own TAK setup.';
    return lmrAtakStateLine(t.ok, text);
}

// Super admin view: every agency in the bridge (atak_marker).
function lmrAtakSuperState(b) {
    if (!b.show_in_atak) return lmrAtakStateLine(null, 'Off: no marker is sent.');
    if (b.enabled === false) return lmrAtakStateLine(false, 'Marker not being sent: the bridge is disabled.');
    const rows = (b.atak_marker || []).map(a => {
        const t = lmrAtakRoute(a.tak, a.master, a.sent, 'super');
        return `<div class="lmr-atak-state ${t.ok ? 'lmr-atak-ok' : 'lmr-atak-warn'}">${escapeHtml((a.name || a.agency_id) + ': ' + t.text)}</div>`;
    });
    return rows.join('');
}

function lmrAtakDraft(el) {
    const box = el.closest('.lmr-atak');
    lmrAtakDrafts[(box.dataset.kind === 'dir' ? 'dir:' : '') + box.dataset.bridge] = {
        lat: box.querySelector('.lmr-atak-lat').value,
        lon: box.querySelector('.lmr-atak-lon').value
    };
}

function lmrAtakSave(el) {
    const box = el.closest('.lmr-atak');
    const id = box.dataset.bridge;
    const base = box.dataset.base;
    const sw = box.querySelector('.lmr-atak-on');
    const latS = box.querySelector('.lmr-atak-lat').value.trim();
    const lonS = box.querySelector('.lmr-atak-lon').value.trim();
    if (box.dataset.kind === 'dir') return dirMapSave(el, box, id, base, sw, latS, lonS);
    const refresh = () => (base.indexOf('/my-agency/') >= 0 ? fetchAgencyLmrBridges() : fetchLmrBridges());

    let lat = null, lon = null;
    if (latS !== '' || lonS !== '') {
        lat = Number(latS);
        lon = Number(lonS);
        if (latS === '' || lonS === '' || !isFinite(lat) || !isFinite(lon)) {
            showStatus('lmr-status', 'Enter both latitude and longitude as decimal degrees (for example 39.8283 and -98.5795)', 'warning');
            if (el === sw) sw.checked = !sw.checked;
            return;
        }
    }
    if (sw.checked && lat === null) {
        showStatus('lmr-status', 'Set the bridge\'s location before showing it in ATAK', 'warning');
        sw.checked = false;
        return;
    }
    fetch(base + encodeURIComponent(id) + '/atak', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ show_in_atak: sw.checked, lat: lat, lon: lon })
    })
    .then(r => r.json())
    .then(d => {
        if (d.error) {
            showStatus('lmr-status', d.error, 'error');
            refresh();
            return;
        }
        delete lmrAtakDrafts[id];
        showStatus('lmr-status', d.show_in_atak ? 'Shown in ATAK' : (lat === null ? 'ATAK marker off, location cleared' : 'ATAK marker off, location saved'), 'success');
        refresh();
    })
    .catch(e => { showStatus('lmr-status', 'Failed to save ATAK marker: ' + e.message, 'error'); refresh(); });
}

// ===== LMR bridges: who can transmit, share with every agency =====
//
// Who may key the bridge's radio (listening is never affected): everyone it
// is shared with (the default), only the owning agency, only chosen agencies
// and users, or nobody. "Share with every agency" is the server admin's
// switch; the owner can turn it off. Both are saved with
// PUT <base><id>/transmit, base being '/api/my-agency/lmr-bridges/' or
// '/api/lmr-bridges/'.
//
// The same control serves each Zello channel mapping (data-zch on the box,
// base '/api/my-agency/zello-bridges/' or '/api/zello-bridges/', the Zello
// channel name in the body). One difference: a Zello channel is listen only
// until someone chooses otherwise, and "everyone" is the stored word
// 'everyone' (an LMR bridge stores '' for everyone).

let lmrUsers = [];          // PTT accounts this caller may choose from (/api/users)
let lmrSuperBridges = [];   // last super admin list, for re-rendering a draft
const lmrTxDrafts = {};     // bridgeId (+ "\u0000" + Zello channel) -> {policy, agencies: [], users: []} while choosing
let zelloSuperList = [];    // last super admin Zello list, for re-rendering a draft

const LMR_SHARE_ALL_NOTE = 'Every agency on this server, including agencies added later, gets this channel '
    + '(guest events still need a direct share). Who can transmit still applies.';
const LMR_SHARE_ALL_NEEDS_POLICY = 'Choose who can transmit first: a bridge shared with every agency '
    + 'cannot let every agency transmit.';

function lmrTxOptions(isSuper, zello) {
    return [
        [zello ? 'everyone' : '', 'Everyone it is shared with'],
        ['owner', isSuper ? 'Only the owning agency' : 'Only my agency'],
        ['selected', 'Only the agencies and users I choose'],
        ['none', 'Nobody — listen only']
    ];
}

// The chosen agency ids and user keys, as stored, for either view.
function lmrTxChosen(b, isSuper) {
    const agencies = (b.tx_agencies || []).map(a => (typeof a === 'string' ? a : a.id));
    const users = (b.tx_users || []).map(u => (typeof u === 'string' ? u : u.key));
    return { agencies, users };
}

// Agencies the bridge reaches, as {id, name}, that the caller may choose.
// A Zello mapping's view always carries tx_reach.
function lmrTxReach(b, isSuper) {
    return (isSuper && b.reach ? b.reach : b.tx_reach) || [];
}

function lmrTxKey(id, zch) { return zch === undefined || zch === null ? id : id + '\u0000' + zch; }

// b: an LMR bridge, or (zch given) a Zello mapping's transmit view with the
// bridge's id as b.id, or (zch === DIR_TX) a shared channel.
const DIR_TX = { dir: true };
// only (shared channels' detail panel): 'policy' for who can talk alone,
// 'share' for the "Share with every agency" switch alone.
function lmrTxSection(b, base, isSuper, zch, only) {
    const dir = zch === DIR_TX;
    if (dir) zch = undefined;
    const zello = zch !== undefined && zch !== null;
    const explicit = zello || dir; // "everyone" is stored as 'everyone'; nothing set = listen only
    const dkey = lmrTxKey(b.id, zch);
    const draft = lmrTxDrafts[dkey];
    const policy = draft ? draft.policy : (b.tx_policy || (explicit ? 'none' : ''));
    const chosen = draft ? draft : lmrTxChosen(b, isSuper);
    const opts = lmrTxOptions(isSuper, explicit).map(([v, label]) =>
        `<option value="${escapeAttr(v)}" ${v === policy ? 'selected' : ''}>${escapeHtml(label)}</option>`).join('');

    let picker = '';
    if (policy === 'selected') {
        const reach = lmrTxReach(b, isSuper);
        const reachIds = new Set(reach.map(a => a.id));
        const agencyBoxes = reach.map(a => `
            <label class="lmr-tx-pick-item">
                <input type="checkbox" class="lmr-tx-agency" value="${escapeAttr(a.id)}"
                       ${chosen.agencies.indexOf(a.id) >= 0 ? 'checked' : ''} onchange="lmrTxDraftPick(this)">
                ${escapeHtml(a.name || a.id)}
            </label>`).join('') || '<div class="lmr-atak-state">No agencies to choose from.</div>';
        // Radio gateways are accounts too; they are never chosen. An agency
        // admin chooses only its own users (the server refuses others).
        const gateways = new Set((explicit ? [] : (isSuper ? lmrSuperBridges : lmrMyBridges))
            .filter(x => x.username && (isSuper || x.access === 'owner'))
            .map(x => (isSuper ? x.owner_agency_id : '') + ':' + x.username));
        const users = lmrUsers.filter(u => reachIds.has(u.agency_id) && u.role !== 'dispatch'
            && (isSuper || !currentAgencyId || u.agency_id === currentAgencyId)
            && !gateways.has((isSuper ? u.agency_id : '') + ':' + u.username));
        const userBoxes = users.map(u => {
            const k = u.agency_id + ':' + u.username;
            const agencyName = (reach.find(a => a.id === u.agency_id) || {}).name || u.agency_id;
            const label = (u.name && u.name !== u.username ? u.name + ' (' + u.username + ')' : u.username)
                + (isSuper ? ' — ' + agencyName : '');
            return `<label class="lmr-tx-pick-item">
                <input type="checkbox" class="lmr-tx-user" value="${escapeAttr(k)}"
                       ${chosen.users.indexOf(k) >= 0 ? 'checked' : ''} onchange="lmrTxDraftPick(this)">
                ${escapeHtml(label)}
            </label>`;
        }).join('') || '<div class="lmr-atak-state">No user accounts to choose from.</div>';
        const hidden = !isSuper && b.tx_hidden
            ? `<div class="lmr-atak-note">${escapeHtml(b.tx_hidden + ' more chosen by the server admin (not shown here) stay as they are.')}</div>`
            : '';
        picker = `<div class="lmr-tx-pick">
            <div class="lmr-tx-pick-col"><div class="lmr-tx-pick-head">Agencies (all their users)</div>${agencyBoxes}</div>
            <div class="lmr-tx-pick-col"><div class="lmr-tx-pick-head">Users</div><div class="lmr-tx-pick-list">${userBoxes}</div></div>
        </div>
        ${hidden}
        <div class="lmr-tx-row">
            <button class="btn-secondary lmr-atak-save" onclick="lmrTxSaveChosen(this)">Save choices</button>
            ${draft ? '<button class="btn-secondary lmr-atak-save" onclick="lmrTxCancel(this)">Cancel</button>' : ''}
        </div>`;
    }

    // Share with every agency: the server admin turns it on, the owner may
    // turn it off.
    const canToggle = isSuper || b.share_all;
    const shareTitle = isSuper ? '' : (b.share_all ? 'Turn off: only the agencies on the list keep the channel'
        : 'Only the server admin can turn this on');
    const zAttr = zello ? ` data-zch="${escapeAttr(zch)}"` : (dir ? ' data-dir="1"' : '');
    const shareRow = `<div class="lmr-tx-row">
            <span class="lmr-atak-label">Share with every agency</span>
            <label class="toggle-switch lmr-atak-switch" title="${escapeAttr(shareTitle)}">
                <input type="checkbox" class="lmr-tx-share-all" ${b.share_all ? 'checked' : ''}
                       ${canToggle ? '' : 'disabled'} onchange="lmrTxShareAll(this)">
                <span class="toggle-slider"></span>
            </label>
        </div>
        <div class="lmr-atak-note">${escapeHtml(LMR_SHARE_ALL_NOTE)}${!isSuper && !b.share_all ? ' ' + escapeHtml('Only the server admin can turn this on.') : ''}</div>`;

    const open = `<div class="lmr-tx" data-bridge="${escapeAttr(b.id)}" data-base="${escapeAttr(base)}" data-super="${isSuper ? '1' : ''}"${zAttr}>`;
    if (only === 'share') return open + shareRow + '</div>';
    return `${open}
        <div class="lmr-tx-row">
            <span class="lmr-atak-label">${zello ? 'Who can transmit into ' + escapeHtml(zch) : (dir ? 'Who can talk' : 'Who can transmit')}</span>
            <select class="lmr-tx-policy" onchange="lmrTxPolicyChanged(this)">${opts}</select>
        </div>
        ${picker}
        <div class="lmr-atak-note">Listening is never affected. Guests also need ${dir ? '“Guests can talk”' : '“Guests: can transmit”'}.</div>
        ${only === 'policy' ? '' : shareRow}
    </div>`;
}

// Read-only line for an agency the bridge is merely shared with.
function lmrTxRecipientLine(b) {
    const parts = [];
    if (b.tx_summary) parts.push(b.tx_summary);
    if (b.share_all) parts.push('Shared with every agency by the server admin');
    if (!parts.length) return '';
    const ok = (b.tx_summary || '').indexOf('You can transmit') === 0;
    return `<div class="lmr-atak lmr-atak-readonly">${lmrAtakStateLine(ok ? true : null, parts.join(' · '))}</div>`;
}

function lmrTxBox(el) { return el.closest('.lmr-tx'); }
function lmrTxIsZello(box) { return box.dataset.zch !== undefined; }
function lmrTxIsDir(box) { return box.dataset.dir !== undefined; }
// Policies stored explicitly ('everyone' / nothing = listen only): Zello and shared channels.
function lmrTxExplicit(box) { return lmrTxIsZello(box) || lmrTxIsDir(box); }
function lmrTxDraftKey(box) { return lmrTxKey(box.dataset.bridge, lmrTxIsZello(box) ? box.dataset.zch : undefined); }
function lmrTxStatusId(box) { return lmrTxIsDir(box) ? dirStatusId() : (lmrTxIsZello(box) ? 'zello-bridges-status' : 'lmr-status'); }

function lmrTxRefresh(box) {
    if (lmrTxIsDir(box)) { fetchDirChannels(); return; }
    if (lmrTxIsZello(box)) { if (box.dataset.super) fetchZelloBridges(); else fetchAgencyZelloBridges(); return; }
    if (box.dataset.super) fetchLmrBridges(); else fetchAgencyLmrBridges();
}

function lmrTxRerender(box) {
    if (lmrTxIsDir(box)) { renderDirChannels(); return; }
    if (lmrTxIsZello(box)) { if (box.dataset.super) renderZelloBridges(zelloSuperList); else zbRenderBridges(); return; }
    if (box.dataset.super) renderLmrBridges(lmrSuperBridges); else lmrRenderAgencyBridges();
}

// The bridge, or for a Zello box the mapping's transmit view (with the
// bridge id as .id), or a shared channel.
function lmrTxBridge(box) {
    if (lmrTxIsDir(box)) return dirChannels.find(d => d.id === box.dataset.bridge);
    if (lmrTxIsZello(box)) {
        const zb = (box.dataset.super ? zelloSuperList : zbBridges).find(b => b.id === box.dataset.bridge);
        const v = zb && (zb.transmit || []).find(t => t.zello_channel === box.dataset.zch);
        return v ? Object.assign({}, v, { id: zb.id }) : undefined;
    }
    const list = box.dataset.super ? lmrSuperBridges : lmrMyBridges;
    return list.find(b => b.id === box.dataset.bridge);
}

function lmrTxPut(box, body, okMsg) {
    const id = box.dataset.bridge;
    const status = lmrTxStatusId(box);
    if (lmrTxIsZello(box)) body = Object.assign({ zello_channel: box.dataset.zch }, body);
    return fetch(box.dataset.base + encodeURIComponent(id) + '/transmit', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(d => {
        if (dirRadioConfirmAsk(d, body)) return lmrTxPut(box, body, okMsg);
        if (d.error) { showStatus(status, d.error, 'error'); lmrTxRefresh(box); return; }
        // Only a save of "who can talk" ends its draft: another switch saved
        // from the same box (share with every agency) keeps unsaved picks.
        if ('tx_policy' in body || 'tx_agencies' in body || 'tx_users' in body) delete lmrTxDrafts[lmrTxDraftKey(box)];
        showStatus(status, okMsg, 'success');
        lmrTxRefresh(box);
    })
    .catch(e => { showStatus(status, 'Failed to save: ' + e.message, 'error'); lmrTxRefresh(box); });
}

function lmrTxPolicyChanged(sel) {
    const box = lmrTxBox(sel);
    const b = lmrTxBridge(box);
    if (!b) return;
    const v = sel.value;
    const zello = lmrTxIsZello(box);
    const dir = lmrTxIsDir(box);
    if (v === 'selected') {
        // Choose first, then save.
        const chosen = lmrTxChosen(b, !!box.dataset.super);
        lmrTxDrafts[lmrTxDraftKey(box)] = { policy: 'selected', agencies: chosen.agencies, users: chosen.users };
        lmrTxRerender(box);
        return;
    }
    if (!dir && v === (zello ? 'everyone' : '') && b.share_all) {
        showStatus(lmrTxStatusId(box), 'This ' + (zello ? 'channel' : 'bridge') + ' is shared with every agency, so it cannot let everyone transmit. Turn off "Share with every agency" first.', 'warning');
        lmrTxRerender(box);
        return;
    }
    if (v === 'none' && !confirm(zello
            ? 'Make this channel listen only? No phone or console will be able to transmit into Zello on it.'
            : 'Make this bridge listen only? No phone or console will be able to key the radio.')) {
        lmrTxRerender(box);
        return;
    }
    if (zello && v === 'everyone' && !confirm('Let everyone this channel is shared with transmit into Zello?')) {
        lmrTxRerender(box);
        return;
    }
    if (dir && v === 'everyone' && b.share_all && !confirm('Let every agency on the server talk on this channel?')) {
        lmrTxRerender(box);
        return;
    }
    const label = (lmrTxOptions(!!box.dataset.super, zello || dir).find(o => o[0] === v) || ['', v])[1];
    lmrTxPut(box, { tx_policy: v }, 'Who can transmit: ' + label);
}

function lmrTxDraftPick(el) {
    const box = lmrTxBox(el);
    const id = lmrTxDraftKey(box);
    const d = lmrTxDrafts[id] || (lmrTxDrafts[id] = Object.assign({ policy: 'selected' }, lmrTxChosen(lmrTxBridge(box) || {}, !!box.dataset.super)));
    d.agencies = Array.from(box.querySelectorAll('.lmr-tx-agency:checked')).map(x => x.value);
    d.users = Array.from(box.querySelectorAll('.lmr-tx-user:checked')).map(x => x.value);
}

function lmrTxSaveChosen(el) {
    const box = lmrTxBox(el);
    const agencies = Array.from(box.querySelectorAll('.lmr-tx-agency:checked')).map(x => x.value);
    const users = Array.from(box.querySelectorAll('.lmr-tx-user:checked')).map(x => x.value);
    if (!agencies.length && !users.length && !(lmrTxBridge(box) || {}).tx_hidden) {
        showStatus(lmrTxStatusId(box), 'Choose at least one agency or user, or choose "Nobody — listen only"', 'warning');
        return;
    }
    lmrTxPut(box, { tx_policy: 'selected', tx_agencies: agencies, tx_users: users },
        'Saved: only the chosen agencies and users can transmit');
}

function lmrTxCancel(el) {
    const box = lmrTxBox(el);
    delete lmrTxDrafts[lmrTxDraftKey(box)];
    lmrTxRerender(box);
}

function lmrTxShareAll(el) {
    const box = lmrTxBox(el);
    const b = lmrTxBridge(box);
    const zello = lmrTxIsZello(box);
    // A shared channel may be open to every agency AND let everyone talk
    // (an open county channel); a bridge may not.
    if (el.checked && b && !lmrTxIsDir(box) && (zello ? b.tx_policy === 'everyone' : !(b.tx_policy || ''))) {
        el.checked = false;
        showStatus(lmrTxStatusId(box), LMR_SHARE_ALL_NEEDS_POLICY, 'warning');
        return;
    }
    if (el.checked && !confirm('Share this ' + (zello ? 'channel' : 'bridge') + ' with every agency on the server, including agencies added later?')) {
        el.checked = false;
        return;
    }
    // A shared channel with a linked radio (transmit on): when this lets more
    // people key it, the server answers 409 and lmrTxPut asks first.
    const body = { share_all: el.checked };
    if (!el.checked && !confirm('Stop sharing with every agency? Agencies not on the list lose the channel.')) {
        el.checked = true;
        return;
    }
    lmrTxPut(box, body,
        el.checked ? 'Shared with every agency' : 'No longer shared with every agency');
}


// ===== LMR Bridges — agency-admin view =====
//
// An LMR bridge belongs to the agency that created it: their gateway box, their
// radio, their gateway login. It is private until the owner grants another
// agency access, which makes the bridged channel appear for them too.
//
// A recipient gets USE only — never the gateway login, which is a credential.
// Same layout and grant model as the agency Zello view.

let lmrDirectory = [];
let lmrDiscovery = null;
let lmrMyBridges = [];

// Pause / resume a bridge: paused = the server sends the gateway nothing and
// the gateway inhibits its transmitter, so the radio cannot be keyed from here.
function lmrToggle(id, resume) {
    if (!resume && !confirm('Pause this bridge? The radio will stop transmitting immediately and the channel is withdrawn from phones until you resume.')) return;
    fetch('/api/my-agency/lmr-bridges/' + id + '/toggle', { method: 'POST' })
        .then(r => r.json())
        .then(d => {
            if (d.error) { showStatus('lmr-status', d.error, 'error'); return; }
            showStatus('lmr-status', d.enabled ? 'Bridge resumed' : 'Bridge paused — the radio will not transmit', d.enabled ? 'success' : 'error');
            fetchAgencyLmrBridges();
        })
        .catch(e => showStatus('lmr-status', 'Failed: ' + e.message, 'error'));
}

// Guests on a bridge: listen only (default) or allowed to key the radio.
function lmrGuests(id, allowed) {
    if (!allowed && !confirm('Let guests transmit on this bridge? Guest accounts (invited from a phone, or guest-event logins) will be able to key the radio.')) return;
    fetch('/api/my-agency/lmr-bridges/' + id + '/guests', { method: 'POST' })
        .then(r => r.json())
        .then(d => {
            if (d.error) { showStatus('lmr-status', d.error, 'error'); return; }
            showStatus('lmr-status', d.allow_guests ? 'Guests can now transmit on this bridge' : 'Guests are listen-only on this bridge', 'success');
            fetchAgencyLmrBridges();
        })
        .catch(e => showStatus('lmr-status', 'Failed: ' + e.message, 'error'));
}

function fetchAgencyLmrBridges() {
    const arr = v => Array.isArray(v) ? v : [];
    const latest = latestLoad('agency-lmr-bridges');
    Promise.all([
        fetch('/api/my-agency/lmr-bridges').then(r => r.json()).catch(() => []),
        fetch('/api/agencies/discoverable').then(r => r.json()).catch(() => []),
        fetch('/api/my-agency/discovery').then(r => r.json()).catch(() => null),
        fetch('/api/users').then(r => r.json()).catch(() => [])
    ]).then(([bridges, directory, discovery, users]) => {
        if (!latest()) return;
        lmrMyBridges = arr(bridges);
        lmrUsers = arr(users);
        lmrDiscovery = discovery;
        lmrDirectory = arr(directory);
        const safe = (name, fn) => {
            try { fn(); } catch (e) { console.error('LMR: ' + name, e); }
        };
        safe('directory', lmrFilterDirectory);
        safe('bridges', lmrRenderAgencyBridges);
    }).catch(err => console.error('Failed to load LMR bridges:', err));
}

function lmrFilterDirectory() {
    const box = document.getElementById('lmr-dir-search');
    const q = (box ? box.value : '').trim().toLowerCase();
    const shown = q
        ? lmrDirectory.filter(a => (a.name || '').toLowerCase().includes(q)
                                || (a.id || '').toLowerCase().includes(q))
        : lmrDirectory;
    lmrRenderDirectory(shown, q);
}

function lmrRenderDirectory(agencies, query) {
    const pool = document.getElementById('lmr-directory');
    const count = document.getElementById('lmr-dir-count');
    const search = document.getElementById('lmr-dir-search-row');
    if (!pool) return;
    if (count) count.textContent = lmrDirectory.length;
    if (search) search.style.display = lmrDirectory.length > 5 ? '' : 'none';

    if (lmrDiscovery && !lmrDiscovery.discoverable) {
        pool.innerHTML = `<div class="ma-empty">
            Turn on <strong>Discoverable</strong> on the Mutual Aid page to share bridges with other agencies.
            Discovery is mutual &mdash; agencies that hide themselves are not listed and cannot see you.
        </div>`;
        return;
    }
    if (!agencies.length) {
        pool.innerHTML = query
            ? `<div class="ma-empty">No agency matches &ldquo;${escapeHtml(query)}&rdquo;.</div>`
            : `<div class="ma-empty">No other agencies are discoverable.
                 Only discoverable agencies can be granted access.</div>`;
        return;
    }
    pool.innerHTML = agencies.map(a => `
        <div class="ma-agency-card" draggable="true" data-agency-id="${escapeAttr(a.id)}"
             ondragstart="maDragStart(event)" ondragend="maDragEnd(event)">
            <div class="ma-agency-name">${escapeHtml(a.name)}</div>
            <div class="ma-agency-id">${escapeHtml(a.id)}</div>
        </div>`).join('');
}

function lmrRenderAgencyBridges() {
    const wrap = document.getElementById('lmr-agency-list');
    if (!wrap) return;
    // A push update can re-render mid-entry; keep an open builder and its
    // typed values rather than discarding them.
    const openBuilder = document.getElementById('lmr-agency-builder');
    const keep = openBuilder ? openBuilder.outerHTML : null;

    if (!lmrMyBridges.length) {
        wrap.innerHTML = (keep || '') + `<div class="ma-empty">
            No LMR bridges yet. Create one to connect a radio gateway, then drag
            an agency here to share its channel.
        </div>`;
        return;
    }

    wrap.innerHTML = lmrMyBridges.map(b => {
        const safeId = escapeAttr(b.id);
        if (b.access !== 'owner') {
            // Shared with us: the channel and who shared it. No gateway login.
            return `<div class="ma-patch-card ma-patch-existing">
                <div class="ma-patch-card-head">
                    <span class="ma-patch-title">${escapeHtml(b.channel_name || 'LMR Bridge')}</span>
                    ${b.share_all ? '' : `<button class="ma-patch-remove" onclick="lmrLeave(${jsArg(b.id)})"
                            title="Leave this bridge">&times;</button>`}
                </div>
                <div class="ma-patch-meta">Channel ${b.channel}
                    &middot; shared by ${escapeHtml(b.owner_name || 'another agency')}</div>
                ${lmrTxRecipientLine(b)}
                ${b.show_in_atak ? `<div class="lmr-atak lmr-atak-readonly">${lmrAtakAgencyState(b)}</div>` : ''}
            </div>`;
        }

        const dot = b.online ? 'lmr-dot-on' : 'lmr-dot-off';
        const shared = (b.shared_with || []).map(a =>
            `<span class="ma-chip">${escapeHtml(a.name)}<button class="ma-chip-x"
                onclick="lmrUnshare(${jsArg(b.id)},${jsArg(a.id)})"
                title="Revoke access">&times;</button></span>`).join('');
        const paused = b.enabled === false;
        return `<div class="ma-patch-card${paused ? ' lmr-paused' : ''}">
            <div class="ma-patch-card-head">
                <span class="ma-patch-title">
                    <span class="lmr-dot ${dot}" title="${b.online ? 'Gateway connected' : 'Gateway offline'}"></span>
                    ${escapeHtml(b.channel_name || b.name || 'LMR Bridge')}
                    ${paused ? '<span class="ma-chip" style="margin-left:8px;background:#7a1f1f;color:#fff">PAUSED — radio will not transmit</span>' : ''}
                </span>
                <button class="btn-action${paused ? '' : ' delete'}" style="margin-right:8px"
                        onclick="lmrToggle(${jsArg(b.id)}, ${paused ? 'true' : 'false'})"
                        title="${paused ? 'Resume: the gateway may transmit again' : 'Pause: stop all audio to the gateway so the radio cannot be keyed'}">
                    ${paused ? 'Resume' : 'Pause'}
                </button>
                <button class="btn-action" style="margin-right:8px"
                        onclick="lmrGuests(${jsArg(b.id)}, ${b.allow_guests ? 'true' : 'false'})"
                        title="Guests (invited from a phone, or guest-event logins) can always listen. This decides whether they may key the radio.">
                    Guests: ${b.allow_guests ? 'can transmit' : 'listen only'}
                </button>
                <button class="ma-patch-remove" onclick="lmrDelete(${jsArg(b.id)},${jsArg(b.channel_name || b.name)})"
                        title="Delete this bridge">&times;</button>
            </div>
            <div class="ma-patch-meta">
                Channel ${b.channel} &middot; gateway login <code>${escapeHtml(b.username || '')}</code>
                &middot; <a href="#" onclick="showLmrBridgeQr(${jsArg(b.username || '')},'');return false;">Enrollment QR</a>
            </div>
            <div class="ma-dropzone zb-share-zone"
                 ondragover="maDragOver(event)" ondragleave="maDragLeave(event)"
                 ondrop="lmrShareDrop(event,${jsArg(b.id)})">
                <div class="ma-patch-chips">${shared}</div>
                <div class="ma-dropzone-hint ma-edit-hint">Drag an agency here to share this bridge</div>
            </div>
            <div class="chimg-row"><span class="lmr-atak-label">Image</span>${chImgControl({ kind: 'lmr', id: b.id }, b.image_id, b.channel_name || b.name || 'LMR bridge')}</div>
            ${lmrFeedsLine(b)}
                ${lmrGatewayOnSharedLine(b)}
            ${lmrAtakSection(b, '/api/my-agency/lmr-bridges/', lmrAtakAgencyState(b))}
            ${lmrTxSection(b, '/api/my-agency/lmr-bridges/', false)}
        </div>`;
    }).join('');
    if (keep) wrap.insertAdjacentHTML('afterbegin', keep);
}

function lmrShareDrop(e, bridgeId) {
    e.preventDefault();
    e.currentTarget.classList.remove('ma-dropzone-over');
    const agencyId = e.dataTransfer.getData('text/plain');
    if (!agencyId) return;
    fetch('/api/my-agency/lmr-bridges/' + bridgeId + '/share', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ agency_id: agencyId })
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('lmr-status', data.error, 'error'); return; }
        showStatus('lmr-status', 'Access granted — the channel now appears for them', 'success');
        fetchAgencyLmrBridges();
    })
    .catch(err => showStatus('lmr-status', 'Failed to share: ' + err.message, 'error'));
}

function lmrUnshare(bridgeId, agencyId) {
    fetch('/api/my-agency/lmr-bridges/' + bridgeId + '/unshare', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ agency_id: agencyId })
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('lmr-status', data.error, 'error'); return; }
        showStatus('lmr-status', 'Access revoked — the channel was removed from their clients', 'success');
        fetchAgencyLmrBridges();
    })
    .catch(err => showStatus('lmr-status', 'Failed: ' + err.message, 'error'));
}

function lmrLeave(bridgeId) {
    if (!confirm('Leave this bridge? Its channel is removed from your clients.')) return;
    fetch('/api/my-agency/lmr-bridges/' + bridgeId + '/unshare', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({})
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('lmr-status', data.error, 'error'); return; }
        showStatus('lmr-status', 'Left the bridge', 'success');
        fetchAgencyLmrBridges();
    })
    .catch(err => showStatus('lmr-status', 'Failed to leave: ' + err.message, 'error'));
}

function lmrDelete(bridgeId, name) {
    if (!confirm('Delete "' + name + '"? The gateway login is removed and the channel '
               + 'disappears from every agency using it.')) return;
    fetch('/api/my-agency/lmr-bridges/' + bridgeId, { method: 'DELETE' })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('lmr-status', data.error, 'error'); return; }
        showStatus('lmr-status', 'Bridge removed', 'success');
        fetchAgencyLmrBridges();
    })
    .catch(err => showStatus('lmr-status', 'Failed to delete: ' + err.message, 'error'));
}

// Inline builder, mirroring the super_admin one: name, gateway credentials, and
// a dropzone. The difference is what a dropped agency MEANS — the bridge is
// owned by the caller's agency, so agencies dropped here are ones to SHARE it
// with, and dropping none is perfectly valid (a private bridge).
let lmrAgencyShare = new Set();

function lmrAddBridge() {
    const wrap = document.getElementById('lmr-agency-list');
    if (!wrap) return;
    if (document.getElementById('lmr-agency-builder')) return;   // one at a time
    lmrAgencyShare = new Set();
    wrap.insertAdjacentHTML('afterbegin', `
        <div class="ma-patch-card ma-patch-builder" id="lmr-agency-builder">
            <input type="text" class="ma-patch-name" id="lmr-new-name"
                   placeholder="Bridge name (e.g. County VHF)" />
            <div class="lmr-cred-row">
                <input type="text" id="lmr-new-user" placeholder="Gateway username" autocomplete="off" />
                <input type="password" id="lmr-new-pass" placeholder="Gateway password" autocomplete="new-password" />
            </div>
            <div class="ma-dropzone" ondragover="maDragOver(event)" ondragleave="maDragLeave(event)"
                 ondrop="lmrNewDrop(event)">
                <div class="ma-dropzone-hint" id="lmr-new-hint">
                    Optional: drag agencies here to share this bridge with them</div>
                <div class="ma-dropzone-items" id="lmr-new-items"></div>
            </div>
            <div class="ma-patch-actions">
                <button class="btn-primary" onclick="createMyLmrBridge()">Create Bridge</button>
                <button class="ma-patch-cancel" onclick="cancelLmrBuilder()">Clear</button>
            </div>
        </div>`);
    const nameEl = document.getElementById('lmr-new-name');
    if (nameEl) nameEl.focus();
}

function cancelLmrBuilder() {
    lmrAgencyShare = new Set();
    const el = document.getElementById('lmr-agency-builder');
    if (el) el.remove();
}

function lmrNewDrop(e) {
    e.preventDefault();
    e.currentTarget.classList.remove('ma-dropzone-over');
    const id = e.dataTransfer.getData('text/plain');
    const name = e.dataTransfer.getData('agency-name') || id;
    if (!id || lmrAgencyShare.has(id)) return;
    lmrAgencyShare.add(id);
    const items = document.getElementById('lmr-new-items');
    const hint = document.getElementById('lmr-new-hint');
    if (items) {
        items.insertAdjacentHTML('beforeend',
            `<span class="ma-chip" data-agency-id="${escapeAttr(id)}">${escapeHtml(name)}<button
                class="ma-chip-x" onclick="lmrNewUndrop(${jsArg(id)})">&times;</button></span>`);
    }
    if (hint) hint.style.display = 'none';
}

function lmrNewUndrop(agencyId) {
    lmrAgencyShare.delete(agencyId);
    const chip = document.querySelector(
        `#lmr-new-items .ma-chip[data-agency-id="${CSS.escape(agencyId)}"]`);
    if (chip) chip.remove();
    const hint = document.getElementById('lmr-new-hint');
    if (hint && !lmrAgencyShare.size) hint.style.display = '';
}

function createMyLmrBridge() {
    const name = (document.getElementById('lmr-new-name').value || '').trim();
    const username = (document.getElementById('lmr-new-user').value || '').trim();
    const password = document.getElementById('lmr-new-pass').value || '';
    if (!username || !password) {
        showStatus('lmr-status', 'Gateway username and password are required', 'warning');
        return;
    }
    const shareWith = Array.from(lmrAgencyShare);

    fetch('/api/my-agency/lmr-bridges', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
            name: name || 'LMR Bridge',
            channel_name: name || 'LMR Bridge',
            username: username, password: password
        })
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('lmr-status', data.error, 'error'); return null; }
        // Grant any agencies dropped into the builder, in sequence so one
        // failure does not silently skip the rest.
        return shareWith.reduce((chain, agencyId) => chain.then(() =>
            fetch('/api/my-agency/lmr-bridges/' + data.id + '/share', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ agency_id: agencyId })
            }).then(r => r.json()).then(res => {
                if (res.error) showStatus('lmr-status', 'Shared partly: ' + res.error, 'warning');
            })
        ), Promise.resolve()).then(() => data);
    })
    .then(data => {
        if (!data) return;
        cancelLmrBuilder();
        showStatus('lmr-status',
            `Bridge created on channel ${data.channel} — scan the Enrollment QR on the gateway`,
            'success');
        fetchAgencyLmrBridges();
    })
    .catch(err => showStatus('lmr-status', 'Failed to create: ' + err.message, 'error'));
}


// --- Channels (agency channel count + names, synced to phones and Command) ---
// Agency admins edit their own agency; a super admin sees every agency.

let agencyChannelsData = [];

function fetchAgencyChannels() {
    const latest = latestLoad('agency-channels');
    fetch('/api/my-agency/channels')
        .then(r => r.json())
        .then(data => {
            if (!latest()) return;
            if (data.error) { showStatus('channels-status', data.error, 'error'); return; }
            agencyChannelsData = data || [];
            renderAgencyChannels();
        })
        .catch(err => showStatus('channels-status', 'Failed to load: ' + err.message, 'error'));
}

function renderAgencyChannels() {
    const box = document.getElementById('channels-agencies');
    if (!box) return;
    if (!agencyChannelsData.length) { box.innerHTML = '<div class="empty-state">No agencies</div>'; return; }
    box.innerHTML = agencyChannelsData.map((a, i) => {
        const rows = a.names.map((n, ch) => `
            <div class="chn-row">
                <span class="chn-num">${ch + 1}</span>
                <input type="text" maxlength="32" class="chn-input" data-agency="${i}" data-ch="${ch}"
                       value="${escapeHtml(n)}" placeholder="e.g. ${ch + 1}-TG${ch + 1}">
                ${chImgControl({ kind: 'talkgroup', agency_id: a.agency_id, channel: ch }, (a.images || [])[ch], n || `Channel ${ch + 1}`, a.logo)}
            </div>`).join('');
        return `
            <div class="panel chn-panel" style="margin-bottom: 20px;">
                <div class="chn-head">
                    <h3>${escapeHtml(a.agency_name)}${currentRole === 'super_admin' ? ` <span class="agency-badge">${escapeHtml(a.agency_id)}</span>` : ''}</h3>
                    <span class="chn-logo" title="The default image of every channel of this agency without its own, and of its LMR, Zello and shared channels">Agency logo
                        ${chImgControl({ kind: 'logo', agency_id: a.agency_id }, a.logo, (a.agency_name || 'Agency') + ' logo')}</span>
                    <label class="chn-count">Channels
                        <input type="number" min="1" max="${a.limit}" value="${a.count}" id="chn-count-${i}"
                               onchange="resizeAgencyChannels(${i}, this.value)">
                        <span class="chn-limit">of ${a.limit}</span>
                    </label>
                </div>
                <div class="chn-grid">${rows}</div>
                <div class="chn-actions">
                    <button class="btn-primary" onclick="saveAgencyChannels(${i})">Save</button>
                </div>
            </div>`;
    }).join('');
}

// Change the number of rows before saving (names typed so far are kept).
function resizeAgencyChannels(i, value) {
    const a = agencyChannelsData[i];
    let n = parseInt(value, 10);
    if (!(n >= 1)) n = 1;
    if (n > a.limit) n = a.limit;
    a.names = collectAgencyChannelNames(i);
    while (a.names.length < n) a.names.push('');
    a.names.length = n;
    a.count = n;
    renderAgencyChannels();
}

function collectAgencyChannelNames(i) {
    const names = agencyChannelsData[i].names.slice();
    document.querySelectorAll(`.chn-input[data-agency="${i}"]`).forEach(el => {
        names[parseInt(el.dataset.ch, 10)] = el.value.trim();
    });
    return names;
}

function saveAgencyChannels(i) {
    const a = agencyChannelsData[i];
    const names = collectAgencyChannelNames(i);
    const body = { count: names.length, names };
    if (currentRole === 'super_admin') body.agency_id = a.agency_id;
    fetch('/api/my-agency/channels', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('channels-status', data.error, 'error'); return; }
        agencyChannelsData[i] = data;
        renderAgencyChannels();
        showStatus('channels-status', `${data.agency_name}: ${data.count} channels saved and sent to its phones and consoles`, 'success');
    })
    .catch(err => showStatus('channels-status', 'Failed to save: ' + err.message, 'error'));
}


// --- Emergency Alerts (the listen-only EMERGENCY channel) -------------------
// Name of the channel, the LMR bridge its audio is also sent out on, and the
// active emergencies (an admin can clear one from here).

let agencyEmergencyData = [];
let emergencyRefresh = null;

function fetchAgencyEmergency() {
    fetch('/api/my-agency/emergency')
        .then(r => r.json())
        .then(data => {
            if (data.error) { showStatus('emergency-status', data.error, 'error'); return; }
            agencyEmergencyData = data || [];
            renderAgencyEmergency();
        })
        .catch(err => showStatus('emergency-status', 'Failed to load: ' + err.message, 'error'));
    // Keep the active list current while the page is open.
    if (!emergencyRefresh) {
        emergencyRefresh = setInterval(() => {
            const page = document.getElementById('page-emergency');
            if (!page || !page.classList.contains('active')) { clearInterval(emergencyRefresh); emergencyRefresh = null; return; }
            if (document.activeElement && document.activeElement.closest && document.activeElement.closest('#emergency-agencies')) return;
            fetch('/api/my-agency/emergency').then(r => r.json()).then(d => {
                if (!d.error) { agencyEmergencyData = d || []; renderAgencyEmergency(); }
            }).catch(() => {});
        }, 10000);
    }
}

function renderAgencyEmergency() {
    const box = document.getElementById('emergency-agencies');
    if (!box) return;
    if (!agencyEmergencyData.length) { box.innerHTML = '<div class="empty-state">No agencies</div>'; return; }
    box.innerHTML = agencyEmergencyData.map((a, i) => {
        const opts = ['<option value="">None (phones and Command only)</option>'].concat(a.bridges.map(b =>
            `<option value="${escapeHtml(b.id)}"${b.id === a.lmr_bridge ? ' selected' : ''}>${escapeHtml(b.name)} (ch ${b.channel})${b.shared ? ' — shared with you' : ''}${b.enabled ? '' : ' — paused'}</option>`)).join('');
        const active = a.active.length ? a.active.map(e => `
                <div class="em-active-row">
                    <span class="em-dot"></span>
                    <span class="em-user">${escapeHtml(e.user)}</span>
                    <span class="em-meta">was on ${escapeHtml(e.channel_name)} · since ${new Date(e.since).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })}</span>
                    <button class="btn-secondary" onclick="clearAgencyEmergency(${i}, ${jsArg(e.user)})">Clear</button>
                </div>`).join('') : '<div class="list-hint">No active emergencies.</div>';
        return `
            <div class="panel chn-panel" style="margin-bottom: 20px;">
                <div class="chn-head">
                    <h3>${escapeHtml(a.agency_name)}${currentRole === 'super_admin' ? ` <span class="agency-badge">${escapeHtml(a.agency_id)}</span>` : ''}</h3>
                </div>
                <div class="settings-field" style="margin-bottom: 14px;">
                    <label class="modal-field-label">Channel name</label>
                    <input type="text" maxlength="32" class="chn-input em-field" id="em-name-${i}" value="${escapeHtml(a.channel_name)}" placeholder="EMERGENCY">
                    <div class="list-hint">Shown on every phone and on Command (channel ${a.channel}, listen-only).</div>
                </div>
                <div class="settings-field" style="margin-bottom: 14px;">
                    <label class="modal-field-label">Also send emergency audio out on an LMR radio channel</label>
                    <select class="chn-input em-field" id="em-bridge-${i}">${opts}</select>
                    <div class="list-hint">${a.bridges.length
                        ? 'The bridge\'s radio transmits the emergency audio. One way only: radio traffic is not put on the EMERGENCY channel.'
                        : 'Your agency has no LMR bridges. Add one on the LMR Bridges page to use this.'}</div>
                </div>
                <div class="chn-actions">
                    <button class="btn-primary" onclick="saveAgencyEmergency(${i})">Save</button>
                </div>
                <h4 style="margin: 18px 0 8px;">Active emergencies</h4>
                ${active}
            </div>`;
    }).join('');
}

function saveAgencyEmergency(i) {
    const a = agencyEmergencyData[i];
    const body = {
        channel_name: document.getElementById(`em-name-${i}`).value.trim(),
        lmr_bridge: document.getElementById(`em-bridge-${i}`).value
    };
    if (currentRole === 'super_admin') body.agency_id = a.agency_id;
    fetch('/api/my-agency/emergency', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('emergency-status', data.error, 'error'); return; }
        agencyEmergencyData[i] = data;
        renderAgencyEmergency();
        showStatus('emergency-status', `${data.agency_name}: emergency channel saved`, 'success');
    })
    .catch(err => showStatus('emergency-status', 'Failed to save: ' + err.message, 'error'));
}

function clearAgencyEmergency(i, user) {
    const a = agencyEmergencyData[i];
    if (!confirm(`Clear ${user}'s emergency? Their phone, dispatch and everyone in the agency will see it cleared.`)) return;
    const body = { user };
    if (currentRole === 'super_admin') body.agency_id = a.agency_id;
    fetch('/api/my-agency/emergency/clear', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('emergency-status', data.error, 'error'); return; }
        agencyEmergencyData[i] = data;
        renderAgencyEmergency();
        showStatus('emergency-status', `${user}'s emergency cleared`, 'success');
    })
    .catch(err => showStatus('emergency-status', 'Failed to clear: ' + err.message, 'error'));
}


// --- Handsets (Siyata SD7 profile and device list, handsets.go) -------------
// The profile every handset of the agency gets, and each handset's last
// report. Values from handsets and admins are escaped (escapeHtml). The body
// cam password and SRT passphrase are never read back: the server says only
// whether one is set, and the page shows XX.

const HS_SETTINGS = [
    { id: 'top_display', label: 'Top display', type: 'bool', keys: 'display' },
    { id: 'night_mode', label: 'Top display night mode', type: 'bool', keys: 'display' },
    { id: 'side_shortcuts', label: 'Side button shortcuts', type: 'bool', keys: 'b1 b2' },
    { id: 'key_button1_press', label: 'Button 1, press', type: 'action', keys: 'b1' },
    { id: 'key_button1_hold', label: 'Button 1, hold', type: 'action', keys: 'b1' },
    { id: 'key_button2_press', label: 'Button 2, press', type: 'action', keys: 'b2' },
    { id: 'key_button2_hold', label: 'Button 2, hold', type: 'action', keys: 'b2' },
    { id: 'key_front_press', label: 'Front button, press', type: 'action', keys: 'front' },
    { id: 'key_front_hold', label: 'Front button, hold', type: 'action', keys: 'front' },
    { id: 'key_knob_tap', label: 'Channel knob, tap', type: 'action', keys: 'knob' },
    { id: 'channel_knob', label: 'Channel knob changes channel', type: 'bool', keys: 'knob' },
    { id: 'sos_key', label: 'SOS key raises an emergency', type: 'bool', keys: 'sos' }
];
// Line drawing of the handset (top, left side, front) with its keys named as
// in the rows above. Colours come from style.css (.hsd-*); each key is a
// group (data-key) that lights up while its row is hovered or focused.
const HS_DIAGRAM = `<svg class="hs-diagram" viewBox="0 0 760 440" role="img" aria-label="Siyata SD7 keys: top, left side and front">
  <g class="hsd-outline">
    <rect x="300" y="34" width="170" height="62" rx="10"/>
    <rect x="84" y="158" width="62" height="262" rx="9"/>
    <rect x="104" y="172" width="22" height="7" rx="3"/>
    <rect x="312" y="128" width="26" height="30" rx="4"/>
    <rect x="430" y="128" width="30" height="30" rx="4"/>
    <rect x="300" y="158" width="170" height="262" rx="12"/>
    <circle cx="328" cy="184" r="8"/>
    <path d="M322 214h126M322 232h126M322 250h126M322 268h126M322 286h126M322 304h126" stroke-width="1"/>
  </g>
  <g class="hsd-k" data-key="display"><rect class="hsd-shape" x="352" y="46" width="66" height="38" rx="3"/><path class="hsd-lead" d="M385 84V108H520"/><text class="hsd-label" x="526" y="112">Top display</text></g>
  <g class="hsd-k" data-key="volume"><circle class="hsd-shape" cx="325" cy="76" r="11"/><path class="hsd-lead" d="M314 76H250"/><text class="hsd-label" x="244" y="80" text-anchor="end">Volume / power knob</text></g>
  <g class="hsd-k hsd-prog" data-key="sos"><rect class="hsd-shape" x="312" y="42" width="26" height="14" rx="3"/><path class="hsd-lead" d="M300 49H250"/><text class="hsd-label" x="244" y="53" text-anchor="end">SOS key</text></g>
  <g class="hsd-k hsd-prog" data-key="knob"><circle class="hsd-shape" cx="445" cy="65" r="16"/><path class="hsd-lead" d="M461 65H520"/><text class="hsd-label" x="526" y="69">Channel knob</text>
    <rect class="hsd-shape" x="96" y="128" width="26" height="30" rx="4"/><path class="hsd-shape hsd-thin" d="M100 136h18M100 143h18M100 150h18"/><path class="hsd-lead" d="M109 128V112H180"/><text class="hsd-label" x="186" y="116">Channel knob</text></g>
  <g class="hsd-k hsd-prog" data-key="ptt"><rect class="hsd-shape" x="101" y="212" width="28" height="92" rx="12"/><path class="hsd-shape" d="M115 226v64"/><path class="hsd-lead" d="M129 258H180"/><text class="hsd-label" x="186" y="262">PTT</text></g>
  <g class="hsd-k hsd-prog" data-key="b1"><rect class="hsd-shape" x="102" y="318" width="26" height="26" rx="5"/><path class="hsd-lead" d="M128 331H180"/><text class="hsd-label" x="186" y="335">Button 1</text></g>
  <g class="hsd-k hsd-prog" data-key="b2"><rect class="hsd-shape" x="102" y="350" width="26" height="26" rx="5"/><path class="hsd-lead" d="M128 363H180"/><text class="hsd-label" x="186" y="367">Button 2</text></g>
  <g class="hsd-k hsd-prog" data-key="front"><rect class="hsd-shape" x="352" y="334" width="82" height="34" rx="10"/><path class="hsd-lead" d="M434 351H520"/><text class="hsd-label" x="526" y="355">Front button</text></g>
  <g class="hsd-caption"><text x="385" y="24" text-anchor="middle">Top</text><text x="115" y="436" text-anchor="middle">Left side</text><text x="385" y="436" text-anchor="middle">Front</text></g>
</svg>`;
const HS_ACTIONS = [
    ['none', 'None'], ['night_mode', 'Night mode'], ['speak_channel', 'Speak channel'],
    ['repeat_last', 'Repeat last transmission'], ['out_of_service', 'Out of service'],
    ['always_listen', 'Always listen'], ['next_channel', 'Next channel'],
    ['previous_channel', 'Previous channel'], ['flashlight', 'Flashlight'], ['body_cam', 'Body cam'],
    ['contacts', 'Contacts (direct talk)'], ['dual', 'Dual PTT (channel B)']
];
// The lists of contacts and dual are worked with the channel knob, whose tap
// picks, so the tap cannot open them; dual goes on a press only, as a hold of
// its key talks on channel B (handsetActionOn in handsets.go).
const hsActionsFor = (id) => HS_ACTIONS.filter(([a]) => a === 'contacts' ? id !== 'key_knob_tap' : a !== 'dual' || id.endsWith('_press'));
const HS_PORTS = { rtsp: 8554, rtsps: 8554, rtmp: 1935, srt: 8890 };
// The port SRT and RTMP streams are read back on (handset_viewer.go).
const HS_READ_PORTS = { rtsp: 8554, rtsps: 8322 };
const HS_NET = { wifi: 'Wi-Fi', lte: 'LTE', '5g': '5G', cell: 'Cellular', none: 'None' };
const HS_CAM = { off: 'Off', starting: 'Starting', live: 'Live', reconnecting: 'Reconnecting', failed: 'Failed' };

let hsProfile = null;      // the agency's profile as the server returned it
let hsSecretAction = {};   // 'pass' / 'passphrase' -> 'clear' when the admin removed it
let hsRefresh = null;

function hsAgencyQuery() {
    const sel = document.getElementById('hs-agency');
    return (currentRole === 'super_admin' && sel && sel.value) ? '?agency=' + encodeURIComponent(sel.value) : '';
}

function initHandsetsPage() {
    const sel = document.getElementById('hs-agency');
    if (currentRole === 'super_admin' && sel) {
        fetch('/api/agencies').then(r => r.json()).then(agencies => {
            agenciesList = agencies || [];
            const current = sel.value;
            sel.innerHTML = agenciesList.filter(a => !String(a.id).startsWith('event-'))
                .map(a => `<option value="${escapeHtml(a.id)}">${escapeHtml(a.name)}</option>`).join('');
            if (current && agenciesList.some(a => a.id === current)) sel.value = current;
            fetchHandsetsPage();
        }).catch(() => fetchHandsetsPage());
    } else {
        fetchHandsetsPage();
    }
    // Keep the device list current while the page is open.
    if (!hsRefresh) {
        hsRefresh = setInterval(() => {
            const page = document.getElementById('page-handsets');
            if (!page || !page.classList.contains('active')) { clearInterval(hsRefresh); hsRefresh = null; return; }
            fetchHandsetList();
        }, 15000);
    }
}

function fetchHandsetsPage() {
    fetchHandsetList();
    const latest = latestLoad('handset-profile');
    fetch('/api/my-agency/handset-profile' + hsAgencyQuery())
        .then(r => r.json())
        .then(data => {
            if (!latest()) return;
            if (data.error) { showStatus('handsets-status', data.error, 'error'); return; }
            hsProfile = (data && data[0]) || null;
            hsSecretAction = {};
            renderHandsetProfile();
        })
        .catch(err => showStatus('handsets-status', 'Failed to load: ' + err.message, 'error'));
}

function fetchHandsetList() {
    const latest = latestLoad('handset-list');
    fetch('/api/my-agency/handsets' + hsAgencyQuery())
        .then(r => r.json())
        .then(data => {
            if (!latest()) return;
            if (data.error) { showStatus('handsets-status', data.error, 'error'); return; }
            renderHandsetList((data && data[0]) || { handsets: [], version: 0 });
        })
        .catch(() => {});
}

// A cell with an action: what it says on the left, its button on the right.
const hsActCell = (text, button, cls = '') => `<td class="hs-act ${cls}"><div class="hs-cell"><div class="hs-text">${text}</div>${button}</div></td>`;

function renderHandsetList(a) {
    const body = document.getElementById('hs-table-body');
    const empty = document.getElementById('hs-empty');
    if (!body) return;
    const list = a.handsets || [];
    hsList = list;
    hsListAgency = a.agency_id || '';
    empty.style.display = list.length ? 'none' : '';
    body.innerHTML = list.map((h, i) => {
        const becomes = h.online && h.callsign_offered && h.callsign_offered !== h.callsign
            ? `<div class="list-hint">becomes ${escapeHtml(h.callsign_offered)}</div>` : '';
        const person = h.assigned
            ? `${escapeHtml(h.assigned.name || h.assigned.username)}<div class="list-hint">${escapeHtml(h.assigned.username)}${h.assigned.agency ? ', ' + escapeHtml(h.assigned.agency) : ''}${h.assigned.disabled ? ' (disabled)' : ''}</div>`
              + (h.assigned_why ? `<div class="hs-flag" title="${escapeHtml(h.assigned_why)}">name not shown</div>`
                : becomes)
            : '<span class="list-hint">Nobody</span>' + becomes;
        const assign = hsActCell(person, `<button class="btn-secondary btn-sm hs-assign-btn" onclick="showHandsetAssign(${i})">${h.assigned ? 'Change' : 'Assign'}</button>`);
        // The custom name (custom_callsign.go) and what it would be without it.
        const custom = h.custom_callsign_why
            ? `<div class="hs-flag" title="${escapeHtml(h.custom_callsign_why)}">custom name ${escapeHtml(h.custom_callsign)} not in use</div>`
            : h.custom_callsign ? `<div class="list-hint">custom name (automatic: ${escapeHtml(h.callsign_automatic || h.login)})</div>` : '';
        const user = hsActCell(escapeHtml(h.login) + (h.callsign && h.callsign !== h.login
            ? `<div class="list-hint">${escapeHtml(h.callsign)}</div>` : '') + custom,
            `<button class="btn-secondary btn-sm hs-name-btn" onclick="showHandsetName(${i})">Change name</button>`);
        if (h.no_report) {   // no body cam videos to ask for either
            return `<tr>${user}${assign}<td colspan="7"><span class="list-hint">Not heard from since the server started</span></td><td><span class="status-dot-offline"></span> Offline</td></tr>`;
        }
        const model = escapeHtml([h.make, h.model].filter(Boolean).join(' ')) +
            (h.android ? `<div class="list-hint">Android SDK ${escapeHtml(h.android)}</div>` : '');
        const app = escapeHtml(h.app) + (h.vc ? ` <span class="list-hint">(${escapeHtml(h.vc)})</span>` : '');
        const batt = `${escapeHtml(h.batt)}%${h.chg ? ' <span class="list-hint">charging</span>' : ''}`;
        const net = escapeHtml(HS_NET[h.net] || h.net || '') +
            (h.net && h.net !== 'none' ? ` <span class="list-hint">signal ${escapeHtml(h.sig)}/4</span>` : '');
        const cam = handsetCamCell(h, i);
        let prof = h.profile ? 'Version ' + escapeHtml(h.profile) : 'None';
        if (h.profile !== a.version) {
            prof += ` <span class="hs-flag" title="The agency's profile is ${a.version ? 'version ' + escapeHtml(a.version) : 'removed'}; the handset gets it at its next report">not current</span>`;
        }
        const seen = h.last_seen ? new Date(h.last_seen) : null;
        const seenText = seen ? `<span title="${escapeHtml(seen.toLocaleString())}">${escapeHtml(timeSince(seen))}</span>` : '';
        const status = h.online ? '<span class="status-dot-online"></span> Online' : '<span class="status-dot-offline"></span> Offline';
        return `<tr>${user}${assign}<td>${model}</td><td>${app}</td><td>${batt}</td><td>${net}</td>${cam}<td>${prof}</td><td>${seenText}</td><td>${status}</td></tr>`;
    }).join('');
}

// --- A handset's body cam videos (handset_video.go) ---
// The admin asks, the handset's user answers on the handset; with a yes the
// recordings are listed and the chosen ones come to the server one by one, to
// be downloaded from here. File names come from the handset: escaped.

let hvOpen = null;   // { login, agency, picked: Set, data, drawn } while the window is open
let hvPoll = null;

function handsetCamCell(h, i) {
    const cam = escapeHtml(HS_CAM[h.cam] || h.cam || ''), v = h.video;
    if (!v) return `<td>${cam}</td>`;
    // With an access or copies the window stays useful whatever the handset does.
    const off = v.why && !v.state && !v.items;
    const note = v.state === 'open' ? 'access\u00a0open' : v.state === 'asking' ? 'waiting\u00a0for an\u00a0answer' : v.items ? v.items + '\u00a0here' : '';
    return hsActCell(cam + (note ? `<div class="list-hint">${escapeHtml(note)}</div>` : ''),
        `<button class="btn-secondary btn-sm hs-video-btn" onclick="showHandsetVideo(${i})"${off ? ` disabled title="${escapeHtml(v.why)}"` : ''}>Videos</button>`, 'hs-cam');
}

function showHandsetVideo(i) {
    const h = hsList[i];
    if (!h) return;
    hvOpen = { login: h.login, agency: hsListAgency, picked: new Set(), data: null, drawn: {} };
    document.getElementById('hv-title').textContent = 'Handset ' + h.login + (h.callsign && h.callsign !== h.login ? ' (' + h.callsign + ')' : '');
    for (const id of ['hv-access', 'hv-list', 'hv-items']) document.getElementById(id).innerHTML = '';
    hvSay('Loading...');
    showModal('handsetVideoModal');
    hvFetch();
    if (!hvPoll) {
        hvPoll = setInterval(() => {
            if (!hvOpen || !document.getElementById('handsetVideoModal').classList.contains('active')) {
                clearInterval(hvPoll); hvPoll = null; hvOpen = null;
                return;
            }
            hvFetch();
        }, 2000);
    }
}

function hvSay(text) { document.getElementById('hv-status').textContent = text || ''; }

function hvFetch() {
    const target = hvOpen;
    const latest = latestLoad('handset-video');
    fetch('/api/my-agency/handsets/video?login=' + encodeURIComponent(target.login)
        + (currentRole === 'super_admin' ? '&agency=' + encodeURIComponent(target.agency) : ''))
        .then(r => r.json())
        .then(data => {
            if (hvOpen !== target || !latest()) return;
            if (data.error) { hvSay(data.error); return; }
            if (!target.data) hvSay('');
            hvRender(data);
        })
        .catch(() => {});
}

function hvPost(action, extra) {
    const target = hvOpen;
    if (!target) return Promise.resolve();
    const body = Object.assign({ login: target.login }, extra || {});
    if (currentRole === 'super_admin') body.agency_id = target.agency;
    hvSay('');
    return fetch('/api/my-agency/handsets/video/' + action, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
        .then(r => r.json())
        .then(data => {
            if (hvOpen !== target) return;
            if (data.error) { hvSay(data.error); return; }
            latestLoad('handset-video');   // an older answer on its way is not drawn over this one
            if (action === 'fetch') target.picked.clear();
            hvRender(data);
        })
        .catch(err => { if (hvOpen === target) hvSay('Failed: ' + err.message); });
}

const hvRequest = () => hvPost('request');
const hvEnd = () => hvPost('end');
const hvRefresh = () => hvPost('list');
const hvGet = () => hvPost('fetch', { files: [...hvOpen.picked] });
function hvRemove(n) {
    const it = hvOpen && hvOpen.data.items[n];
    if (!it) return;
    if (it.state === 'ready' && !it.downloaded && !confirm('Delete the server\'s copy? It has not been downloaded. The recording stays on the handset.')) return;
    hvPost('remove', { item: it.item });
}
function hvPick(n, on) {
    const f = hvOpen && hvOpen.data.files[n];
    if (!f) return;
    if (on) hvOpen.picked.add(f.id); else hvOpen.picked.delete(f.id);
    hvBar();
}
function hvPickAll(on) {
    const here = hvHere();
    hvOpen.picked = new Set(on ? hvOpen.data.files.filter(f => !f.why && !here.has(f.id)).map(f => f.id) : []);
    hvOpen.drawn.list = '';
    hvRender(hvOpen.data);
}
const hvHere = () => new Set(hvOpen.data.items.filter(it => it.state !== 'failed').map(it => it.file));

function hvSize(n) {
    if (n >= 1073741824) return (n / 1073741824).toFixed(1) + ' GB';
    if (n >= 1048576) return (n / 1048576).toFixed(1) + ' MB';
    return Math.ceil(n / 1024) + ' KB';
}
function hvLength(s) {
    if (!s) return '';
    const h = Math.floor(s / 3600), m = Math.floor(s % 3600 / 60), p = (v) => String(v).padStart(2, '0');
    return h ? `${h}:${p(m)}:${p(s % 60)}` : `${m}:${p(s % 60)}`;
}

// Draws a part only when it changed, so scrolling and ticking are not disturbed.
function hvDraw(part, html) {
    if (hvOpen.drawn[part] === html) return;
    hvOpen.drawn[part] = html;
    const el = document.getElementById('hv-' + part);
    const box = el.querySelector('.hv-scroll'), top = box ? box.scrollTop : 0;
    el.innerHTML = html;
    if (box && el.querySelector('.hv-scroll')) el.querySelector('.hv-scroll').scrollTop = top;
}

function hvRender(d) {
    hvOpen.data = d;
    const left = `${Math.floor(d.seconds / 60) || 0}:${String((d.seconds || 0) % 60).padStart(2, '0')}`;
    if (d.state === 'open') {
        hvDraw('access', `<div>Access is open for another ${left} (asked by ${escapeHtml(d.by)}).${d.online ? '' : ' The handset is offline right now.'}</div>`
            + '<button class="btn-secondary btn-sm" onclick="hvEnd()">End access</button>');
    } else if (d.state === 'asking') {
        hvDraw('access', `<div>${d.shown ? 'The question is on the handset\'s screen.' : (d.seconds > 108 ? 'Reaching the handset...' : 'The question is not on the handset\'s screen yet: it may be in use, or its screen off.')} Waiting for an answer, ${left} left.</div>`
            + '<button class="btn-secondary btn-sm" onclick="hvEnd()">Withdraw</button>');
    } else {
        const why = d.why || (d.wait ? 'It can be asked again in a few seconds.' : '');
        const last = d.last ? 'Last request: ' + d.last + '.' : '';
        hvDraw('access', `<div>${escapeHtml(last)}${last && why ? '<br>' : ''}${escapeHtml(why)}</div>`
            + `<button class="btn-primary btn-sm" id="hv-request" onclick="hvRequest()"${why ? ' disabled' : ''}>Request video access</button>`);
    }

    const here = hvHere();
    const ids = new Set(d.files.map(f => f.id));
    for (const id of [...hvOpen.picked]) if (!ids.has(id) || here.has(id)) hvOpen.picked.delete(id);
    if (d.state !== 'open') {
        hvDraw('list', '');
    } else if (d.list === 'ready') {
        const rows = d.files.map((f, n) => {
            const off = f.why || (here.has(f.id) ? 'Already below.' : '');
            const when = f.start ? new Date(f.start).toLocaleString() : 'Time unknown';
            return `<label class="hv-row"><input type="checkbox"${off ? ' disabled' : ''}${hvOpen.picked.has(f.id) ? ' checked' : ''} onchange="hvPick(${n}, this.checked)">
                <span class="hv-name">${escapeHtml(when)}${f.duration ? ' <span class="list-hint">length ' + hvLength(f.duration) + '</span>' : ''}<div class="list-hint">${escapeHtml(f.name)}${off ? ' - ' + escapeHtml(off) : ''}</div></span>
                <span class="hv-size">${hvSize(f.size)}</span></label>`;
        }).join('');
        hvDraw('list', '<h3>On the handset</h3>' + (rows ? `<div class="hv-scroll">${rows}</div>` : '<p class="list-hint">No recordings on the handset.</p>')
            + (d.cut ? '<p class="list-hint">Older recordings on the handset are not shown.</p>' : '')
            + `<div class="hv-bar"><span id="hv-total"></span>${rows ? '<button class="btn-secondary btn-sm" onclick="hvPickAll(true)">All</button><button class="btn-secondary btn-sm" onclick="hvPickAll(false)">None</button>' : ''}`
            + '<button class="btn-secondary btn-sm" onclick="hvRefresh()">Refresh list</button>'
            + (rows ? '<button class="btn-primary btn-sm" id="hv-get" onclick="hvGet()">Get from handset</button>' : '') + '</div>');
        hvBar();
    } else {
        hvDraw('list', '<h3>On the handset</h3><p class="list-hint">' + (d.list === 'failed' ? 'The handset did not send its list.' : 'Reading the list of recordings...') + '</p>'
            + (d.list === 'failed' ? '<div class="hv-bar"><button class="btn-secondary btn-sm" onclick="hvRefresh()">Try again</button></div>' : ''));
    }

    const items = d.items.map((it, n) => {
        let state = '', act = '';
        if (it.state === 'queued') state = 'Queued' + (it.why ? ', ' + escapeHtml(it.why) : '');
        else if (it.state === 'asked') state = 'Starting...';
        else if (it.state === 'uploading') {
            const pct = it.size ? Math.floor(100 * it.got / it.size) : 0;
            state = `Uploading ${pct}%${it.why ? ', ' + escapeHtml(it.why) : ''}<progress max="100" value="${pct}"></progress>`;
        } else if (it.state === 'failed') state = 'Failed: ' + escapeHtml(it.why);
        else {
            state = (it.downloaded ? 'Downloaded by ' + escapeHtml(it.downloaded) + '. ' : 'Ready. ') + 'Deleted here at ' + escapeHtml(new Date(it.until).toLocaleString());
            act = `<a class="btn-primary btn-sm" href="/api/my-agency/handsets/video/file/${encodeURIComponent(it.item)}" download>Download</a>`;
        }
        return `<div class="hv-row"><span class="hv-name">${escapeHtml(it.name)}<div class="list-hint">${state}</div></span><span class="hv-size">${hvSize(it.size)}</span><span class="hv-acts">${act}
            <button class="btn-secondary btn-sm" onclick="hvRemove(${n})">${/^(ready|failed)$/.test(it.state) ? 'Remove' : 'Cancel'}</button></span></div>`;
    }).join('');
    hvDraw('items', items ? '<h3>On this server</h3><div class="hv-scroll">' + items + '</div>' : '');
}

// The line under the list: how much is chosen, and over what network it comes.
function hvBar() {
    const d = hvOpen.data, total = document.getElementById('hv-total'), get = document.getElementById('hv-get');
    const picked = d.files.filter(f => hvOpen.picked.has(f.id));
    const net = HS_NET[d.net] || d.net || 'unknown';
    const mobile = !['wifi', 'none', ''].includes(d.net || '');
    if (total) total.textContent = (picked.length ? `${picked.length} chosen, ${hvSize(picked.reduce((a, f) => a + f.size, 0))}. ` : 'Nothing chosen. ')
        + (d.online ? `Handset network: ${net}.` + (mobile ? ' This uses the handset\'s mobile data.' : '') : 'The handset is offline.');
    if (get) get.disabled = !picked.length;
}

// --- Assign a person to a handset (handset_assign.go) ---
// The admin picks a person of any agency on the server; the server works out
// the name the handset gets and says why when it can't have it.

let hsList = [], hsListAgency = '';
let hsAssign = null;   // { login, agency, user, users } while the dialog is open; user: hsPersonKey or ''
const HS_ASSIGN_SHOWN = 300;   // people listed at once; the search finds the rest

const hsPersonKey = (agency, login) => agency + '|' + login;   // an agency ID holds no "|"

function showHandsetAssign(i) {
    const h = hsList[i];
    if (!h) return;
    hsAssign = { login: h.login, agency: hsListAgency, users: null,
        user: h.assigned ? hsPersonKey(h.assigned.agency_id || hsListAgency, h.assigned.username) : '' };
    document.getElementById('hs-assign-title').textContent = 'Handset ' + h.login;
    document.getElementById('hs-assign-search').value = '';
    document.getElementById('hs-assign-user').innerHTML = '';
    document.getElementById('hs-assign-save').disabled = true;
    document.getElementById('hs-assign-preview').textContent = 'Loading users...';
    showModal('handsetAssignModal');
    const target = hsAssign;
    fetch('/api/my-agency/handsets/people')
        .then(r => r.json())
        .then(users => {
            if (hsAssign !== target) return;
            if (!Array.isArray(users)) throw new Error((users && users.error) || 'no list');
            const cmp = (a, b) => a.localeCompare(b, undefined, { sensitivity: 'base' });
            // The handset's agency first, then the others by name.
            target.users = users.map(u => ({ ...u, key: hsPersonKey(u.agency_id, u.username) }))
                .sort((a, b) => (b.agency_id === target.agency) - (a.agency_id === target.agency)
                    || cmp(a.agency, b.agency) || cmp(a.name || a.username, b.name || b.username));
            // A person this admin's list does not hold (a super admin) stays selectable.
            if (target.user && !target.users.some(u => u.key === target.user)) {
                target.users.unshift({ key: target.user, username: h.assigned.username, name: h.assigned.name || '', agency: h.assigned.agency || '' });
            }
            renderHandsetAssignUsers();
            previewHandsetAssign();
        })
        .catch(err => { if (hsAssign === target) document.getElementById('hs-assign-preview').textContent = 'Failed to load users: ' + err.message; });
}

function renderHandsetAssignUsers() {
    if (!hsAssign || !hsAssign.users) return;
    const sel = document.getElementById('hs-assign-user');
    const q = document.getElementById('hs-assign-search').value.trim().toLowerCase();
    const opt = (v, text) => `<option value="${escapeHtml(v)}"${v === hsAssign.user ? ' selected' : ''}>${escapeHtml(text)}</option>`;
    const text = u => (u.name ? `${u.name} (${u.username})` : u.username) + (u.agency ? ` \u2014 ${u.agency}` : '');
    const words = q.split(/\s+/).filter(Boolean);
    const found = hsAssign.users.filter(u => { const t = text(u).toLowerCase(); return words.every(w => t.includes(w)); });
    const list = found.slice(0, HS_ASSIGN_SHOWN);
    // The person chosen stays listed whatever is searched for.
    const chosen = hsAssign.users.find(u => u.key === hsAssign.user);
    if (chosen && !list.includes(chosen)) list.unshift(chosen);
    sel.innerHTML = opt('', 'Nobody (show the handset\'s login name)') + list.map(u => opt(u.key, text(u))).join('')
        + (found.length > HS_ASSIGN_SHOWN ? `<option disabled>${found.length - HS_ASSIGN_SHOWN} more: search to find them</option>` : '');
}

function postHandsetAssign(preview) {
    const cut = hsAssign.user.indexOf('|');
    const body = { login: hsAssign.login, user: hsAssign.user.slice(cut + 1), preview };
    if (cut >= 0) body.user_agency = hsAssign.user.slice(0, cut);
    if (currentRole === 'super_admin') body.agency_id = hsAssign.agency;
    return fetch('/api/my-agency/handsets/assign', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    }).then(r => r.json().then(data => {
        if (!r.ok || data.error) throw new Error(data.error || `Server error (${r.status})`);
        return data;
    }));
}

function previewHandsetAssign() {
    if (!hsAssign) return;
    hsAssign.user = document.getElementById('hs-assign-user').value;
    const save = document.getElementById('hs-assign-save'), text = document.getElementById('hs-assign-preview');
    save.disabled = true;
    const latest = latestLoad('handset-assign'), target = hsAssign;
    postHandsetAssign(true).then(d => {
        if (!latest() || hsAssign !== target) return;
        const blocked = !!(d.user && d.why);
        text.textContent = blocked ? 'Can\'t be assigned: ' + d.why + '.'
            : 'The handset will be shown as ' + d.callsign + (d.custom ? ` (its custom name; ${d.automatic || d.login} without it)` : '') + (d.why ? '. Note: ' + d.why : '') + '.';
        save.disabled = blocked;
    }).catch(err => { if (latest() && hsAssign === target) text.textContent = err.message; });
}

function saveHandsetAssign() {
    if (!hsAssign) return;
    const save = document.getElementById('hs-assign-save');
    save.disabled = true;
    postHandsetAssign(false).then(d => {
        closeModal('handsetAssignModal');
        showStatus('handsets-status', d.user ? `${d.login} is assigned to ${d.name || d.user} and shown as ${d.callsign}`
            : `Nobody is assigned to ${d.login}`, 'success');
        hsAssign = null;
        fetchHandsetList();
    }).catch(err => {
        save.disabled = false;
        document.getElementById('hs-assign-preview').textContent = err.message;
    });
}

// --- A handset's name (custom_callsign.go) ---

let hsName = null;   // { login, agency, custom } while the dialog is open

function showHandsetName(i) {
    const h = hsList[i];
    if (!h) return;
    hsName = { login: h.login, agency: hsListAgency, custom: h.custom_callsign || '' };
    document.getElementById('hs-name-title').textContent = 'Handset ' + h.login;
    document.getElementById('hs-name-mode').value = hsName.custom ? 'custom' : 'auto';
    document.getElementById('hs-name-input').value = hsName.custom;
    showModal('handsetNameModal');
    handsetNameChanged();
}

function handsetNameChosen() {
    return document.getElementById('hs-name-mode').value === 'custom'
        ? document.getElementById('hs-name-input').value.trim().toUpperCase() : '';
}

function handsetNameChanged() {
    if (!hsName) return;
    const custom = document.getElementById('hs-name-mode').value === 'custom', cs = handsetNameChosen();
    const save = document.getElementById('hs-name-save'), text = document.getElementById('hs-name-preview');
    document.getElementById('hs-name-input').style.display = custom ? '' : 'none';
    save.disabled = true;
    const latest = latestLoad('handset-name'), target = hsName;
    postCallsign(hsName.agency, hsName.login, cs, true).then(d => {
        if (!latest() || hsName !== target) return;
        const auto = d.automatic || d.username;
        text.textContent = custom && !cs ? `Type a name: letters A-Z, digits and -. Automatic is ${auto}.`
            : d.why ? `Can't be used: ${d.why}.`
            : `The handset will be shown as ${cs || auto}.` + (cs ? ` Automatic is ${auto}.` : '');
        save.disabled = custom && !cs || !!d.why;
    }).catch(err => { if (latest() && hsName === target) text.textContent = err.message; });
}

function saveHandsetName() {
    if (!hsName) return;
    const save = document.getElementById('hs-name-save'), cs = handsetNameChosen(), login = hsName.login;
    save.disabled = true;
    postCallsign(hsName.agency, login, cs, false).then(d => {
        closeModal('handsetNameModal');
        showStatus('handsets-status', `${login} is shown as ${cs || d.automatic || login}`, 'success');
        hsName = null;
        fetchHandsetList();
    }).catch(err => {
        save.disabled = false;
        document.getElementById('hs-name-preview').textContent = err.message;
    });
}

function hsSettingState(p, id) {
    const values = (p.sd7 && p.sd7.values) || {};
    const locked = (p.sd7 && p.sd7.locked) || [];
    const has = Object.prototype.hasOwnProperty.call(values, id);
    const lock = locked.includes(id);
    if (has && lock) return 'locked';
    if (has) return 'set';
    if (lock) return 'lockonly';
    return 'off';
}

function renderHandsetProfile() {
    const box = document.getElementById('hs-profile');
    if (!box) return;
    const p = hsProfile;
    if (!p) { box.innerHTML = '<div class="empty-state">No agency</div>'; return; }
    const values = (p.sd7 && p.sd7.values) || {};
    const rows = HS_SETTINGS.map(s => {
        const state = hsSettingState(p, s.id);
        const v = values[s.id];
        const stateSel = `<select class="chn-input hs-state" id="hs-state-${s.id}" onchange="hsStateChanged('${s.id}')">
                <option value="off"${state === 'off' ? ' selected' : ''}>Not managed</option>
                <option value="set"${state === 'set' ? ' selected' : ''}>Set</option>
                <option value="locked"${state === 'locked' ? ' selected' : ''}>Set and locked</option>
                ${state === 'lockonly' ? '<option value="lockonly" selected>Locked at the handset\'s value</option>' : ''}
            </select>`;
        let valueSel;
        if (s.type === 'bool') {
            valueSel = `<select class="chn-input hs-value" id="hs-value-${s.id}">
                <option value="true"${v === true ? ' selected' : ''}>On</option>
                <option value="false"${v === false ? ' selected' : ''}>Off</option></select>`;
        } else {
            valueSel = `<select class="chn-input hs-value" id="hs-value-${s.id}">` + hsActionsFor(s.id).map(([id, label]) =>
                `<option value="${id}"${v === id ? ' selected' : ''}>${label}</option>`).join('') + '</select>';
        }
        return `<div class="hs-row" data-keys="${s.keys}">
                <span class="hs-label">${escapeHtml(s.label)}</span>
                ${stateSel}
                ${valueSel}
            </div>`;
    }).join('');

    const b = p.bodycam || { enabled: false, protocol: 'rtsp', port: 8554, path: '{callsign}', quality: 'low', keep_copy: true, locked: true };
    const proto = b.protocol || 'rtsp';
    const v = p.viewer || {};
    const readProto = v.read_protocol === 'rtsps' ? 'rtsps' : 'rtsp';
    const secret = (key, set, label) => {
        const cleared = hsSecretAction[key] === 'clear';
        const shownSet = set && !cleared;
        return `<div class="settings-field hs-field" id="hs-${key}-field">
                <label class="modal-field-label" for="hs-${key}">${label}</label>
                <div class="hs-inline">
                    <input type="password" class="chn-input" id="hs-${key}" autocomplete="new-password" maxlength="${key === 'passphrase' ? 79 : 64}"
                           placeholder="${shownSet ? 'XX (set: type to replace)' : 'Not set'}">
                    ${shownSet ? `<button class="btn-secondary" type="button" onclick="hsClearSecret('${key}')">Remove</button>` : ''}
                </div>
            </div>`;
    };
    const sizeNote = p.has_profile ? `Profile version ${escapeHtml(p.version)}, ${escapeHtml(p.size)} of ${escapeHtml(p.max_size)} bytes.` : 'No profile: handsets keep their own settings.';

    box.innerHTML = `
        <div class="list-hint" style="margin-bottom: 12px;">${sizeNote}</div>
        <h4 style="margin: 8px 0;">Keys and settings</h4>
        <div class="hs-diagram-wrap">${HS_DIAGRAM}</div>
        <div class="hs-grid" id="hs-grid">${rows}</div>
        <div class="list-hint" style="margin-top: 6px;">A key action the handset doesn't offer on that key is ignored by the handset.</div>
        <div class="list-hint" style="margin-top: 6px;">Dual PTT (channel B): Short click opens the channel list to choose channel B. With dual on, holding this key talks on channel B (the key's own hold action is not used then); a short click reopens the list. Tip: set this key's hold action to None, so a hold with dual off does nothing.</div>

        <h4 style="margin: 20px 0 8px;">Body cam</h4>
        <label class="hs-check"><input type="checkbox" id="hs-bc-enabled" ${b.enabled ? 'checked' : ''} onchange="hsBodycamToggle()"> Set up the body cam from the server</label>
        <div id="hs-bc-fields">
            <div class="hs-fields">
                <div class="settings-field hs-field">
                    <label class="modal-field-label" for="hs-bc-protocol">Protocol</label>
                    <select class="chn-input" id="hs-bc-protocol" onchange="hsProtocolChanged()">
                        ${['rtsp', 'rtsps', 'rtmp', 'srt'].map(x => `<option value="${x}"${proto === x ? ' selected' : ''}>${x.toUpperCase()}</option>`).join('')}
                    </select>
                </div>
                <div class="settings-field hs-field hs-wide">
                    <label class="modal-field-label" for="hs-bc-host">Server address</label>
                    <input type="text" class="chn-input" id="hs-bc-host" maxlength="253" placeholder="media.example.org" value="${escapeHtml(b.host || '')}">
                </div>
                <div class="settings-field hs-field">
                    <label class="modal-field-label" for="hs-bc-port">Port</label>
                    <input type="number" class="chn-input" id="hs-bc-port" min="1" max="65535" value="${escapeHtml(b.port || HS_PORTS[proto])}" data-default="${HS_PORTS[proto]}">
                </div>
                <div class="settings-field hs-field hs-wide">
                    <label class="modal-field-label" for="hs-bc-path">Stream path</label>
                    <input type="text" class="chn-input" id="hs-bc-path" maxlength="128" placeholder="{callsign}" value="${escapeHtml(b.path || '{callsign}')}">
                    <div class="list-hint">{callsign} becomes each handset's callsign (letters, digits, _ and - only), so every handset streams to its own path.</div>
                </div>
                <div class="settings-field hs-field">
                    <label class="modal-field-label" for="hs-bc-user">Username</label>
                    <input type="text" class="chn-input" id="hs-bc-user" maxlength="64" autocomplete="off" value="${escapeHtml(b.user || '')}">
                </div>
                ${secret('pass', b.pass_set, 'Password')}
                <div id="hs-passphrase-wrap" style="display: ${proto === 'srt' ? '' : 'none'};">${secret('passphrase', b.passphrase_set, 'SRT passphrase (10-79 characters)')}</div>
                <div class="settings-field hs-field">
                    <label class="modal-field-label" for="hs-bc-quality">Quality</label>
                    <select class="chn-input" id="hs-bc-quality">
                        <option value="low"${b.quality === 'low' || !b.quality ? ' selected' : ''}>Low (480p)</option>
                        <option value="medium"${b.quality === 'medium' ? ' selected' : ''}>Medium (720p)</option>
                        <option value="high"${b.quality === 'high' ? ' selected' : ''}>High (720p, 30 fps)</option>
                    </select>
                </div>
                <div class="settings-field hs-field">
                    <label class="modal-field-label" for="hs-bc-watermark">Watermark</label>
                    <select class="chn-input" id="hs-bc-watermark">
                        <option value=""${b.watermark !== true && b.watermark !== false ? ' selected' : ''}>Handset decides</option>
                        <option value="on"${b.watermark === true ? ' selected' : ''}>On</option>
                        <option value="off"${b.watermark === false ? ' selected' : ''}>Off</option>
                    </select>
                    <div class="list-hint">Callsign, date/time and GPS position burned into the video</div>
                </div>
                <div class="settings-field hs-field">
                    <label class="modal-field-label" for="hs-bc-audio">Audio</label>
                    <select class="chn-input" id="hs-bc-audio">
                        <option value=""${b.audio !== true && b.audio !== false ? ' selected' : ''}>Handset decides</option>
                        <option value="on"${b.audio === true ? ' selected' : ''}>On</option>
                        <option value="off"${b.audio === false ? ' selected' : ''}>Off</option>
                    </select>
                    <div class="list-hint">Includes the handset microphone in the stream. Check your agency's recording policy.</div>
                </div>
                <div class="settings-field hs-field">
                    <label class="modal-field-label" for="hs-bc-emergency">Start on emergency</label>
                    <select class="chn-input" id="hs-bc-emergency">
                        <option value=""${b.on_emergency !== true && b.on_emergency !== false ? ' selected' : ''}>Handset decides</option>
                        <option value="on"${b.on_emergency === true ? ' selected' : ''}>On</option>
                        <option value="off"${b.on_emergency === false ? ' selected' : ''}>Off</option>
                    </select>
                    <div class="list-hint">Starts the body cam when the user raises an emergency. It keeps running until they stop it.</div>
                </div>
            </div>
            <label class="hs-check"><input type="checkbox" id="hs-bc-keep" ${b.keep_copy ? 'checked' : ''}> Keep a copy of the video on the handset</label>
            <label class="hs-check"><input type="checkbox" id="hs-bc-locked" ${b.locked ? 'checked' : ''}> Lock the body cam setup on the handset</label>
            <h4 style="margin: 16px 0 4px;">Viewing in the Command console</h4>
            <div class="list-hint">The server reads each stream from your media server over RTSP and relays it to the console; TAK clients get
                the same RTSP address. A stream published over SRT or RTMP is read back on the read port below, with the same path and login.
                These settings stay on this server; handsets never get them.</div>
            <div class="hs-fields">
                <div class="settings-field hs-field">
                    <label class="modal-field-label" for="hs-v-read-proto">Read security (SRT and RTMP streams)</label>
                    <select class="chn-input" id="hs-v-read-proto" onchange="hsReadProtocolChanged()">
                        <option value="rtsp"${readProto === 'rtsp' ? ' selected' : ''}>RTSP (not encrypted)</option>
                        <option value="rtsps"${readProto === 'rtsps' ? ' selected' : ''}>RTSPS (TLS)</option>
                    </select>
                    <div class="list-hint">RTSPS needs a valid certificate on the media server.</div>
                </div>
                <div class="settings-field hs-field">
                    <label class="modal-field-label" for="hs-v-read-port">Read port (RTSP)</label>
                    <input type="number" class="chn-input" id="hs-v-read-port" min="1" max="65535" value="${escapeHtml(String(v.read_port || HS_READ_PORTS[readProto]))}" data-default="${HS_READ_PORTS[readProto]}">
                    <div class="list-hint">Default 8554, or 8322 for RTSPS.</div>
                </div>
                <div class="settings-field hs-field hs-wide">
                    <label class="modal-field-label" for="hs-v-url">Viewer address (WebRTC, https)</label>
                    <input type="text" class="chn-input" id="hs-v-url" maxlength="200" placeholder="Optional: https://webrtc.example.org" value="${escapeHtml(v.url || '')}">
                    <div class="list-hint">Leave empty to play through this server. Set an address only to play by WebRTC from your media server.</div>
                </div>
            </div>
        </div>

        <div class="chn-actions" style="gap: 10px;">
            ${p.has_profile ? '<button class="btn-secondary" onclick="clearHandsetProfile()">Remove profile</button>' : ''}
            <button class="btn-primary" onclick="saveHandsetProfile()">Save</button>
        </div>`;
    HS_SETTINGS.forEach(s => hsStateChanged(s.id));
    hsBodycamToggle();
    // Hovering or focusing a row lights up its key in the drawing.
    const grid = document.getElementById('hs-grid');
    const light = (row) => {
        const keys = row ? (row.dataset.keys || '').split(' ') : [];
        box.querySelectorAll('.hs-diagram .hsd-k').forEach(g => g.classList.toggle('on', keys.includes(g.dataset.key)));
    };
    grid.addEventListener('mouseover', e => light(e.target.closest('.hs-row')));
    grid.addEventListener('mouseleave', () => light(null));
    grid.addEventListener('focusin', e => light(e.target.closest('.hs-row')));
    grid.addEventListener('focusout', () => light(null));
}

function hsStateChanged(id) {
    const st = document.getElementById('hs-state-' + id);
    const val = document.getElementById('hs-value-' + id);
    if (st && val) val.disabled = (st.value === 'off' || st.value === 'lockonly');
}

function hsBodycamToggle() {
    const on = document.getElementById('hs-bc-enabled');
    const box = document.getElementById('hs-bc-fields');
    if (on && box) box.classList.toggle('hs-disabled', !on.checked);
}

function hsProtocolChanged() {
    const proto = document.getElementById('hs-bc-protocol').value;
    const port = document.getElementById('hs-bc-port');
    // A port still at the old protocol's default follows the new protocol.
    if (!port.value || port.value === port.dataset.default) port.value = HS_PORTS[proto];
    port.dataset.default = HS_PORTS[proto];
    document.getElementById('hs-passphrase-wrap').style.display = proto === 'srt' ? '' : 'none';
}

function hsReadProtocolChanged() {
    const proto = document.getElementById('hs-v-read-proto').value;
    const port = document.getElementById('hs-v-read-port');
    if (!port.value || port.value === port.dataset.default) port.value = HS_READ_PORTS[proto];
    port.dataset.default = HS_READ_PORTS[proto];
}

function hsClearSecret(key) {
    hsSecretAction[key] = 'clear';
    const field = document.getElementById(`hs-${key}-field`);
    const input = document.getElementById('hs-' + key);
    if (input) { input.value = ''; input.placeholder = 'Not set (removed when you save)'; }
    if (field) { const btn = field.querySelector('button'); if (btn) btn.remove(); }
}

function saveHandsetProfile() {
    const p = hsProfile;
    if (!p) return;
    const values = {};
    const locked = [];
    HS_SETTINGS.forEach(s => {
        const st = document.getElementById('hs-state-' + s.id).value;
        const v = document.getElementById('hs-value-' + s.id).value;
        if (st === 'set' || st === 'locked') values[s.id] = s.type === 'bool' ? v === 'true' : v;
        if (st === 'locked' || st === 'lockonly') locked.push(s.id);
    });
    const bodycam = {
        enabled: document.getElementById('hs-bc-enabled').checked,
        protocol: document.getElementById('hs-bc-protocol').value,
        host: document.getElementById('hs-bc-host').value.trim(),
        port: parseInt(document.getElementById('hs-bc-port').value, 10) || 0,
        path: document.getElementById('hs-bc-path').value.trim(),
        user: document.getElementById('hs-bc-user').value.trim(),
        quality: document.getElementById('hs-bc-quality').value,
        keep_copy: document.getElementById('hs-bc-keep').checked,
        locked: document.getElementById('hs-bc-locked').checked
    };
    // Watermark: "" = left out (the handset decides).
    const wm = document.getElementById('hs-bc-watermark').value;
    if (wm === 'on') bodycam.watermark = true;
    else if (wm === 'off') bodycam.watermark = false;
    // Audio: the same.
    const au = document.getElementById('hs-bc-audio').value;
    if (au === 'on') bodycam.audio = true;
    else if (au === 'off') bodycam.audio = false;
    // Start on emergency: the same.
    const oe = document.getElementById('hs-bc-emergency').value;
    if (oe === 'on') bodycam.on_emergency = true;
    else if (oe === 'off') bodycam.on_emergency = false;
    const viewer = {
        url: document.getElementById('hs-v-url').value.trim(),
        read_protocol: document.getElementById('hs-v-read-proto').value,
        read_port: parseInt(document.getElementById('hs-v-read-port').value, 10) || 0
    };
    // Write-only secrets: typed = new value, removed = "", untouched = left out (kept).
    ['pass', 'passphrase'].forEach(key => {
        const typed = document.getElementById('hs-' + key).value;
        if (typed) bodycam[key] = typed;
        else if (hsSecretAction[key] === 'clear') bodycam[key] = '';
    });
    const body = { sd7: { values, locked }, bodycam, viewer };
    if (currentRole === 'super_admin') body.agency_id = p.agency_id;
    fetch('/api/my-agency/handset-profile', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('handsets-status', data.error, 'error'); return; }
        const unchanged = p.has_profile && data.version === p.version;
        hsProfile = data;
        hsSecretAction = {};
        renderHandsetProfile();
        fetchHandsetList();
        showStatus('handsets-status', unchanged
            ? `${data.agency_name}: saved. Nothing the handsets get changed, so nothing was sent.`
            : `${data.agency_name}: profile version ${data.version} saved and sent to its handsets`, 'success');
    })
    .catch(err => showStatus('handsets-status', 'Failed to save: ' + err.message, 'error'));
}

function clearHandsetProfile() {
    const p = hsProfile;
    if (!p) return;
    if (!confirm(`Remove the handset profile of ${p.agency_name}? Its handsets get their settings unlocked and stop using the server's body cam setup. Their current settings stay as they are.`)) return;
    const body = {};
    if (currentRole === 'super_admin') body.agency_id = p.agency_id;
    fetch('/api/my-agency/handset-profile/clear', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('handsets-status', data.error, 'error'); return; }
        hsProfile = data;
        hsSecretAction = {};
        renderHandsetProfile();
        fetchHandsetList();
        showStatus('handsets-status', `${data.agency_name}: profile removed; its handsets are unlocked`, 'success');
    })
    .catch(err => showStatus('handsets-status', 'Failed to remove: ' + err.message, 'error'));
}


// --- Maps (custom ZXY tile layers for the Command console) -----------------

function initMapsPage() {
    const sel = document.getElementById('map-agency');
    if (currentRole === 'super_admin' && sel) {
        fetch('/api/agencies').then(r => r.json()).then(agencies => {
            agenciesList = agencies || [];
            const current = sel.value;
            sel.innerHTML = '<option value="">Every agency</option>' + agenciesList
                .filter(a => !String(a.id).startsWith('event-'))
                .map(a => `<option value="${escapeHtml(a.id)}">${escapeHtml(a.name)}</option>`).join('');
            sel.value = current;
            fetchMapLayers();
        }).catch(() => fetchMapLayers());
    } else {
        fetchMapLayers();
    }
}

function fetchMapLayers() {
    const latest = latestLoad('map-layers');
    fetch('/api/my-agency/maps')
        .then(r => r.json())
        .then(list => {
            if (!latest()) return;
            if (list.error) { showStatus('maps-status', list.error, 'error'); return; }
            renderMapLayers(list || []);
        })
        .catch(err => showStatus('maps-status', 'Failed to load: ' + err.message, 'error'));
}

function mapAgencyLabel(id) {
    if (!id) return 'Every agency';
    const a = (agenciesList || []).find(x => x.id === id);
    return a ? a.name : id;
}

function renderMapLayers(list) {
    const body = document.getElementById('maps-table-body');
    document.getElementById('maps-empty').style.display = list.length ? 'none' : 'block';
    body.innerHTML = list.map(m => {
        const mine = currentRole === 'super_admin' || (m.agency && m.agency === currentAgencyId);
        return `<tr>
            <td><strong>${escapeHtml(m.name)}</strong></td>
            <td>${m.kind === 'overlay' ? 'Overlay' + (m.opacity < 1 ? ` (${Math.round(m.opacity * 100)}%)` : '') : 'Base map'}</td>
            <td class="super-admin-only">${escapeHtml(mapAgencyLabel(m.agency))}</td>
            <td class="map-url-cell" title="${escapeHtml(m.url)}">${escapeHtml(m.url)}</td>
            <td>${mine ? `<button class="btn-action delete" onclick="deleteMapLayer(${jsArg(m.id)}, ${jsArg(m.name)})">Delete</button>`
                       : '<span class="map-shared">Added by the server admin</span>'}</td>
        </tr>`;
    }).join('');
    if (currentRole !== 'super_admin') body.querySelectorAll('.super-admin-only').forEach(el => el.style.display = 'none');
}

function mapKindChanged() {
    const overlay = document.getElementById('map-kind').value === 'overlay';
    document.getElementById('map-opacity-wrap').style.display = overlay ? '' : 'none';
}

// Fill a ZXY template for one tile (z=4 over the eastern US).
function sampleTileUrl(tpl, subdomains) {
    const z = 4, x = 4, y = 6;
    return tpl.replace('{z}', z).replace('{x}', x).replace('{y}', y)
        .replace('{-y}', (1 << z) - 1 - y).replace('{s}', (subdomains || 'a')[0]).replace('{r}', '');
}

function previewMapTile() {
    const url = document.getElementById('map-url').value.trim();
    document.getElementById('map-subdomains-wrap').style.display = url.includes('{s}') ? '' : 'none';
    const img = document.getElementById('map-preview-img');
    const txt = document.getElementById('map-preview-text');
    if (!/^https:\/\//i.test(url) || !url.includes('{z}') || !url.includes('{x}') || !(url.includes('{y}') || url.includes('{-y}'))) {
        img.style.display = 'none';
        txt.style.display = '';
        txt.textContent = url ? 'Needs https:// and {z}, {x}, {y}' : 'Paste a tile URL to preview one tile';
        return;
    }
    img.referrerPolicy = 'strict-origin-when-cross-origin';
    img.onload = () => { img.style.display = ''; txt.style.display = 'none'; };
    img.onerror = () => { img.style.display = 'none'; txt.style.display = ''; txt.textContent = "Couldn't load a tile from this URL"; };
    img.src = sampleTileUrl(url, document.getElementById('map-subdomains').value.trim());
}

function addMapLayer() {
    const body = {
        name: document.getElementById('map-name').value.trim(),
        url: document.getElementById('map-url').value.trim(),
        kind: document.getElementById('map-kind').value,
        max_zoom: parseInt(document.getElementById('map-maxzoom').value, 10) || 19,
        opacity: document.getElementById('map-kind').value === 'overlay' ? parseFloat(document.getElementById('map-opacity').value) : 1,
        subdomains: document.getElementById('map-subdomains').value.trim(),
        attribution: document.getElementById('map-attribution').value.trim(),
    };
    if (currentRole === 'super_admin') body.agency_id = document.getElementById('map-agency').value;
    fetch('/api/my-agency/maps', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(data => {
        if (data.error) { showStatus('maps-status', data.error, 'error'); return; }
        showStatus('maps-status', `"${data.name}" added. Consoles pick it up when they next load the page.`, 'success');
        ['map-name', 'map-url', 'map-attribution', 'map-subdomains'].forEach(id => document.getElementById(id).value = '');
        previewMapTile();
        fetchMapLayers();
    })
    .catch(err => showStatus('maps-status', 'Failed to add: ' + err.message, 'error'));
}

function deleteMapLayer(id, name) {
    if (!confirm(`Remove the map "${name}" from every console?`)) return;
    fetch('/api/my-agency/maps/' + encodeURIComponent(id), { method: 'DELETE' })
        .then(r => r.json())
        .then(data => {
            if (data.error) { showStatus('maps-status', data.error, 'error'); return; }
            showStatus('maps-status', `"${name}" removed`, 'success');
            fetchMapLayers();
        })
        .catch(err => showStatus('maps-status', 'Failed to remove: ' + err.message, 'error'));
}

// --- Move users to another server (Settings, super admin) -------------------
// Export: the server encrypts the file with the passphrase typed here; the
// passphrase is sent once over the dashboard connection and never stored.
// Import: the file and passphrase are sent for a preview (nothing changes),
// then again for the import itself, with the same options.

let migPreviewKey = '';   // options + file the shown preview belongs to

function initMigrationPanel() {
    const sel = document.getElementById('mig-export-agency');
    if (!sel) return;
    fetch('/api/agencies').then(r => r.json()).then(list => {
        const current = sel.value;
        sel.innerHTML = '<option value="">All agencies</option>' + (list || []).map(a =>
            `<option value="${escapeHtml(a.id)}">${escapeHtml(a.name)} (${escapeHtml(a.id)})</option>`).join('');
        if (current && (list || []).some(a => a.id === current)) sel.value = current;
    }).catch(() => {});
}

function migExport() {
    const pass = document.getElementById('mig-export-pass').value;
    const pass2 = document.getElementById('mig-export-pass2').value;
    const agency = document.getElementById('mig-export-agency').value;
    const withKey = document.getElementById('mig-export-identity').checked;
    if (pass.length < 12) { showStatus('migration-status', 'The passphrase must be at least 12 characters.', 'error'); return; }
    if (pass !== pass2) { showStatus('migration-status', 'The two passphrases are not the same.', 'error'); return; }
    if (withKey && !confirm('The file will contain this server\'s private identity key. Anyone with the file and the passphrase can pose as this server to the phones. Continue?')) return;
    const btn = document.getElementById('mig-export-btn');
    btn.disabled = true;
    showStatus('migration-status', 'Encrypting the export…', 'info');
    fetch('/api/user-migration/export', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ agency: agency, include_identity_key: withKey, passphrase: pass })
    }).then(r => {
        if (!r.ok) return r.json().catch(() => ({})).then(d => { throw new Error(d.error || ('Server error ' + r.status)); });
        const cd = r.headers.get('Content-Disposition') || '';
        const m = /filename="([^"]+)"/.exec(cd);
        return r.blob().then(b => ({ blob: b, name: m ? m[1] : 'meshrelay-users.mrusers' }));
    }).then(({ blob, name }) => {
        const url = URL.createObjectURL(blob);
        const a = document.createElement('a');
        a.href = url;
        a.download = name;
        document.body.appendChild(a);
        a.click();
        a.remove();
        setTimeout(() => URL.revokeObjectURL(url), 10000);
        document.getElementById('mig-export-pass').value = '';
        document.getElementById('mig-export-pass2').value = '';
        showStatus('migration-status', 'Export downloaded: ' + name, 'success');
        addLog('Users exported (' + (agency || 'all agencies') + ')', 'success');
    }).catch(err => {
        showStatus('migration-status', 'Export failed: ' + err.message, 'error');
    }).finally(() => { btn.disabled = false; });
}

function migOptions() {
    return {
        mode: document.getElementById('mig-import-mode').value,
        create_agencies: document.getElementById('mig-create-agencies').checked ? '1' : '',
        include_guests: document.getElementById('mig-include-guests').checked ? '1' : '',
        import_web_admins: document.getElementById('mig-import-admins').checked ? '1' : '',
        use_identity_key: document.getElementById('mig-use-identity').checked ? '1' : ''
    };
}

function migKey() {
    const f = document.getElementById('mig-import-file').files[0];
    return JSON.stringify([f ? f.name + ':' + f.size + ':' + f.lastModified : '',
        document.getElementById('mig-import-pass').value.length, migOptions()]);
}

// Any change after a preview: the Import button waits for a new preview.
function migInputsChanged() {
    document.getElementById('mig-import-btn').disabled = !migPreviewKey || migPreviewKey !== migKey();
}

function migForm() {
    const f = document.getElementById('mig-import-file').files[0];
    const pass = document.getElementById('mig-import-pass').value;
    if (!f) throw new Error('Choose the export file.');
    if (!pass) throw new Error('Type the passphrase the file was exported with.');
    const form = new FormData();
    form.append('file', f);
    form.append('passphrase', pass);
    const o = migOptions();
    Object.keys(o).forEach(k => form.append(k, o[k]));
    return form;
}

function migPost(path) {
    let form;
    try { form = migForm(); } catch (e) { return Promise.reject(e); }
    return fetch(path, { method: 'POST', body: form }).then(r => r.json().catch(() => ({})).then(d => {
        if (!r.ok) throw new Error(d.error || ('Server error ' + r.status));
        return d;
    }));
}

const migActionText = {
    create: 'Created', exists: 'Already here, kept', new: 'Added', replace: 'Replaced', skip: 'Skipped'
};
const migKindText = { agency: 'Agency', user: 'Phone account', dashboard: 'Dashboard account' };

function migRenderPreview(d, applied) {
    const src = d.source || {};
    const plan = d.plan || {};
    const items = plan.items || [];
    const c = plan.counts || {};
    const n = k => c[k] || 0;
    const id = plan.identity || {};
    const idNote = document.getElementById('mig-identity-note');
    const idBox = document.getElementById('mig-use-identity');
    idBox.disabled = !id.in_file || id.same;
    if (idBox.disabled) idBox.checked = false;
    idNote.textContent = !id.in_file ? '(this file has none)'
        : id.same ? '(this server already has that identity)'
        : '(file key ' + String(id.fingerprint || '').slice(0, 16) + '…, this server ' + String(id.current || '').slice(0, 16) + '…)';
    const verb = applied ? 'Imported' : 'Would import';
    let summary = `File from ${src.server_version || 'unknown version'}, exported ${src.exported_at || ''} by ${src.exported_by || ''}` +
        ` (${src.scope ? 'agency ' + src.scope : 'all agencies'}). ${verb}: ` +
        `${n('agency_create')} new agencies, ${n('user_new')} new and ${n('user_replace')} replaced phone accounts, ` +
        `${n('dashboard_new')} new and ${n('dashboard_replace')} replaced dashboard accounts; ` +
        `${n('agency_skip') + n('user_skip') + n('dashboard_skip')} skipped.`;
    if (id.replace) summary += applied ? ' The server identity key was replaced.' : ' The server identity key will be replaced.';
    // Phone credentials are tied to the server identity key (credentials.go).
    if (id.stale_imported) summary += ` ${id.stale_imported} imported phone account(s) have a password or phone keys made for another server key: they ${applied ? 'need' : 'will need'} a new password or QR code (import with the file's identity key to keep them working).`;
    if (id.stale_here) summary += ` ${id.stale_here} phone account(s) already on this server ${applied ? 'need' : 'will need'} a new password or QR code, because the identity key is replaced.`;
    document.getElementById('mig-preview-summary').textContent = summary;
    document.getElementById('mig-preview-body').innerHTML = items.map(it => {
        const act = migActionText[it.action] || it.action;
        const why = it.reason ? ' — ' + it.reason : '';
        const name = it.kind === 'agency' ? it.name : (it.name + (it.display ? ' (' + it.display + ')' : '') +
            (it.guest ? ' · guest' : '') + (it.phones ? ' · ' + it.phones + ' phone key' + (it.phones === 1 ? '' : 's') : ''));
        return `<tr><td>${escapeHtml(migKindText[it.kind] || it.kind)}</td><td>${escapeHtml(it.agency)}</td>` +
            `<td>${escapeHtml(name)}</td><td>${escapeHtml(it.role || '')}</td>` +
            `<td class="mig-act-${escapeHtml(it.action)}">${escapeHtml(act + why)}</td></tr>`;
    }).join('');
    document.getElementById('mig-preview').style.display = '';
}

function migPreview() {
    const btn = document.getElementById('mig-preview-btn');
    btn.disabled = true;
    showStatus('migration-status', 'Checking the file…', 'info');
    const key = migKey();
    migPost('/api/user-migration/preview').then(d => {
        migRenderPreview(d, false);
        migPreviewKey = migKey() === key ? key : '';
        migInputsChanged();
        showStatus('migration-status', 'Preview ready. Nothing has been changed yet.', 'success');
    }).catch(err => {
        migPreviewKey = '';
        migInputsChanged();
        showStatus('migration-status', 'Preview failed: ' + err.message, 'error');
    }).finally(() => { btn.disabled = false; });
}

function migApply() {
    if (!migPreviewKey || migPreviewKey !== migKey()) { showStatus('migration-status', 'Preview the import first.', 'error'); return; }
    const o = migOptions();
    let msg = 'Import these accounts now? Copies of the current users, dashboard accounts and agencies are saved next to them first.';
    if (o.mode === 'replace') msg += '\n\nExisting accounts will be REPLACED by the file\'s; their phones are signed out if their password or phone key changed.';
    if (o.use_identity_key) msg += '\n\nThis server\'s identity key will be REPLACED by the one in the file. Phones that trust this server\'s current key will refuse it.';
    if (!confirm(msg)) return;
    const btn = document.getElementById('mig-import-btn');
    btn.disabled = true;
    showStatus('migration-status', 'Importing…', 'info');
    migPost('/api/user-migration/import').then(d => {
        migRenderPreview(d, true);
        migPreviewKey = '';
        document.getElementById('mig-import-pass').value = '';
        const text = `Import done: ${d.agencies_created} agencies, ${d.users} phone accounts, ${d.dashboard} dashboard accounts` +
            ` (${d.replaced} replaced, ${d.skipped} skipped, ${d.sessions_ended} phone sessions ended).`;
        showStatus('migration-status', text, 'success');
        addLog(text, 'success');
        fetchUsers();
    }).catch(err => {
        showStatus('migration-status', 'Import failed: ' + err.message, 'error');
    }).finally(() => { migInputsChanged(); });
}


// ===== Shared channels (server directory) =====
//
// Channels in the server's directory rather than in a list of agencies: one
// talk channel per county, open to every agency, for example. Phones find
// them through the catalog (docs/SHARED_CHANNELS.md); nothing is pushed.
// The server admin sees and manages every one; an agency admin creates and
// manages its own and sees, read only, the ones that reach it.

let dirChannels = [];
let dirDirectory = []; // agencies an agency admin may share with (discoverable)
let dirLoaded = false;
const DIR_SERVICES = [['', 'None'], ['law', 'Law enforcement'], ['fire', 'Fire'], ['ems', 'EMS'],
    ['emergency-management', 'Emergency management'], ['public-works', 'Public works'], ['other', 'Other']];
const DIR_RENDER_MAX = 300;

// Page state: the filter chip, "Group by area" (remembered), collapsed
// groups, and the one channel open in the detail panel.
let dirFilter = 'all';
let dirGroup = !!loadPref('dirGroupByArea', false);
const dirCollapsed = new Set();
let dirOpenId = null;
let dirTab = 'general';
const dirGenDrafts = {};   // channel id -> {name, area, service, owner} typed but not saved

function dirBase() { return currentRole === 'super_admin' ? '/api/dir-channels' : '/api/my-agency/dir-channels'; }

function dirServiceLabel(v) { return v ? (DIR_SERVICES.find(o => o[0] === v) || ['', v])[1] : ''; }

// Messages go to the panel while it is open (it covers the page), else to the page.
function dirStatusId() { return dirOpenId ? 'dir-panel-status' : 'dir-status'; }

function dirInitForm() {
    const isSuper = currentRole === 'super_admin';
    const svc = document.getElementById('dir-new-service');
    if (svc && !svc.options.length) {
        svc.innerHTML = DIR_SERVICES.map(([v, l]) => `<option value="${escapeAttr(v)}">${escapeHtml(l)}</option>`).join('');
    }
    document.querySelectorAll('.super-only-dir').forEach(el => { el.style.display = isSuper ? '' : 'none'; });
    const talk = document.getElementById('dir-new-talk');
    if (talk && talk.options[1]) talk.options[1].textContent = isSuper ? 'Only the owning agency' : 'Only my agency';
    const grp = document.getElementById('dir-group');
    if (grp) grp.checked = dirGroup;
    if (isSuper && (dirFilter === 'own' || dirFilter === 'shared')) dirFilter = 'all';
}

function fetchDirChannels() {
    const isSuper = currentRole === 'super_admin';
    const latest = latestLoad('dir-channels');
    const main = Promise.all([
        fetch(dirBase()).then(r => r.json()).catch(() => null),
        fetch(isSuper ? '/api/agencies' : '/api/agencies/discoverable').then(r => r.json()).catch(() => []),
        fetch('/api/users').then(r => r.json()).catch(() => [])
    ]).then(([list, agencies, users]) => {
        if (!latest()) return;
        if (list === null && !dirLoaded) showStatus('dir-status', 'Could not load the shared channels. Reload the page to try again.', 'error');
        dirChannels = Array.isArray(list) ? list : [];
        dirDirectory = Array.isArray(agencies) ? agencies : [];
        lmrUsers = Array.isArray(users) ? users : [];
        dirLoaded = true;
        if (isSuper) {
            agenciesList = dirDirectory;
            const own = document.getElementById('dir-new-owner');
            if (own) {
                const cur = own.value;
                own.innerHTML = '<option value="">Choose an agency</option>' + dirDirectory
                    .filter(a => !String(a.id).startsWith('event-'))
                    .map(a => `<option value="${escapeAttr(a.id)}" ${a.id === cur ? 'selected' : ''}>${escapeHtml(a.name || a.id)}</option>`).join('');
            }
        }
        renderDirChannels();
    });
    return Promise.all([main, isSuper ? fetchDirAreas() : null]);
}

// --- The list ---------------------------------------------------------------

// [key, label, test, agency admin only]
const DIR_FILTERS = [
    ['all', 'All', () => true, false],
    ['own', 'Owned by us', d => d.access === 'owner', true],
    ['shared', 'Shared with us', d => d.access !== 'owner', true],
    ['map', 'On map', d => !!d.show_on_map, false],
    ['radio', 'Radio', d => !!(d.radio || d.radio_linked), false],
    ['disabled', 'Disabled', d => !d.enabled, false]
];

function dirFiltersForRole() {
    const isSuper = currentRole === 'super_admin';
    return DIR_FILTERS.filter(f => !(f[3] && isSuper));
}

function dirSetFilter(key) {
    dirFilter = key;
    renderDirChannels();
}

function dirSetGroup(on) {
    dirGroup = !!on;
    savePref('dirGroupByArea', dirGroup);
    renderDirChannels();
}

function dirToggleGroup(area) {
    if (dirCollapsed.has(area)) dirCollapsed.delete(area); else dirCollapsed.add(area);
    renderDirChannels();
}

function dirMatches(d, q) {
    if (!q) return true;
    return [d.name, d.area, d.owner_name, dirServiceLabel(d.service), String(d.number)]
        .some(v => (v || '').toLowerCase().includes(q));
}

function dirCompare(a, b) {
    return String(a.name || '').localeCompare(String(b.name || ''), undefined, { numeric: true, sensitivity: 'base' })
        || (a.number || 0) - (b.number || 0);
}

function dirOwnerText(d) {
    if (d.owner_agency_id) return d.owner_name || d.owner_agency_id;
    return 'No owner';
}

// Who can listen, who can talk, in a word or two.
function dirListenWord(d) {
    if (d.share_all) return 'Every agency';
    if (d.access !== 'owner') return 'Shared with us';
    const n = (d.agencies || []).length;
    return n ? n + (n === 1 ? ' agency' : ' agencies') : 'Owner only';
}

function dirTalkWord(d) {
    if (d.access !== 'owner') {
        const s = d.tx_summary || '';
        if (s.indexOf('You can transmit') === 0) return 'You can talk';
        if (s.indexOf('Only some') === 0) return 'Some can talk';
        return 'Listen only';
    }
    return { everyone: 'Everyone', owner: 'Owner only', selected: 'Chosen', none: 'Listen only' }[d.tx_policy || 'none'] || 'Listen only';
}

function dirBadge(text, title, cls) {
    return `<span class="dir-badge${cls ? ' ' + cls : ''}" title="${escapeAttr(title)}">${text}</span>`;
}

function dirBadges(d) {
    const out = [];
    const listen = dirListenWord(d), talk = dirTalkWord(d);
    out.push(dirBadge(escapeHtml('Listen: ' + listen), 'Who can listen: ' + listen));
    out.push(dirBadge(escapeHtml('Talk: ' + talk), 'Who can talk: ' + (d.access === 'owner' ? talk : (d.tx_summary || talk))));
    const radio = d.radio || (d.radio_linked ? { transmit: d.radio_tx } : null);
    if (radio) {
        out.push(radio.transmit
            ? dirBadge('Radio &middot; talk reaches it', radio.can_key ? 'Can key the radio now: ' + radio.can_key
                : 'A radio is linked: everyone who can talk here also keys it', 'dir-badge-on')
            : dirBadge('Radio', 'A radio is linked: its traffic is heard here (listen only)', 'dir-badge-on'));
    }
    if (d.show_on_map) out.push(dirBadge('On map', d.map_state === 'on' ? 'Map marker on' : 'Map marker switched on, not being sent now'));
    if (d.duplicate) out.push(dirBadge('Same name', 'Another shared channel has the same name and area'));
    if (!d.enabled) out.push(dirBadge('Disabled', 'Disabled: nobody hears it', 'dir-badge-off'));
    return out.join('');
}

function dirRowHtml(d) {
    const sub = [String(d.number), d.area, dirOwnerText(d)].filter(Boolean).join(' · ');
    const sel = d.id === dirOpenId;
    return `<button type="button" class="dir-row${sel ? ' selected' : ''}${d.enabled ? '' : ' dir-row-off'}" data-dir-id="${escapeAttr(d.id)}"
            onclick="dirOpen(${jsArg(d.id)})" aria-controls="dir-panel"${sel ? ' aria-current="true"' : ''}>
        <span class="dir-row-text">
            <span class="dir-row-name" title="${escapeAttr(d.name)}">${escapeHtml(d.name)}</span>
            <span class="dir-row-sub" title="${escapeAttr('Channel ' + sub)}">${escapeHtml(sub)}</span>
        </span>
        <span class="dir-row-badges">${dirBadges(d)}</span>
        <span class="dir-row-chev" aria-hidden="true"></span>
    </button>`;
}

function renderDirChips(base) {
    const wrap = document.getElementById('dir-chips');
    if (!wrap) return;
    const filters = dirFiltersForRole();
    if (!filters.some(f => f[0] === dirFilter)) dirFilter = 'all';
    wrap.innerHTML = filters.map(([k, label, test]) => {
        const n = base.filter(test).length;
        const on = k === dirFilter;
        return `<button type="button" class="dir-chip${on ? ' active' : ''}" aria-pressed="${on}" data-filter="${escapeAttr(k)}"
            onclick="dirSetFilter(${jsArg(k)})">${escapeHtml(label)}<span class="dir-chip-n">${n}</span></button>`;
    }).join('');
}

function renderDirChannels() {
    mpRefreshIfOpen();
    const wrap = document.getElementById('dir-list');
    if (!wrap) return;
    const box = document.getElementById('dir-search');
    const q = (box ? box.value : '').trim().toLowerCase();
    const searched = dirChannels.filter(d => dirMatches(d, q));
    renderDirChips(searched);
    const test = (DIR_FILTERS.find(f => f[0] === dirFilter) || DIR_FILTERS[0])[2];
    const shown = searched.filter(test).sort(dirCompare);
    const count = document.getElementById('dir-count');
    if (count) count.textContent = shown.length === dirChannels.length
        ? dirChannels.length + (dirChannels.length === 1 ? ' channel' : ' channels')
        : shown.length + ' of ' + dirChannels.length;

    if (!dirLoaded) {
        wrap.innerHTML = '<div class="dir-loading">Loading&hellip;</div>';
    } else if (!dirChannels.length) {
        wrap.innerHTML = `<div class="dir-empty">
            <div class="dir-empty-title">No shared channels yet</div>
            <p>A shared channel is one talk channel many agencies can use, such as one per county.</p>
            <button class="btn-primary" onclick="dirOpenNew(false)">New channel</button>
        </div>`;
    } else if (!shown.length) {
        wrap.innerHTML = `<div class="dir-empty dir-empty-quiet">No channel matches.
            <button type="button" class="dir-link" onclick="dirClearFilters()">Clear search and filters</button></div>`;
    } else if (dirGroup) {
        const groups = new Map();
        for (const d of shown) {
            const a = (d.area || '').trim();
            if (!groups.has(a)) groups.set(a, []);
            groups.get(a).push(d);
        }
        const names = [...groups.keys()].sort((a, b) => (a === '') - (b === '') || a.localeCompare(b, undefined, { numeric: true, sensitivity: 'base' }));
        let budget = DIR_RENDER_MAX;
        wrap.innerHTML = names.map(a => {
            const list = groups.get(a);
            const open = !dirCollapsed.has(a);
            const rows = open ? list.slice(0, Math.max(0, budget)).map(dirRowHtml).join('') : '';
            if (open) budget -= list.length;
            return `<div class="dir-group">
                <button type="button" class="dir-group-head" aria-expanded="${open}" onclick="dirToggleGroup(${jsArg(a)})">
                    <span class="dir-group-caret" aria-hidden="true"></span>
                    <span class="dir-group-name" title="${escapeAttr(a || 'No area')}">${escapeHtml(a || 'No area')}</span>
                    <span class="dir-group-n">${list.length}</span>
                </button>
                ${open ? `<div class="dir-group-rows">${rows}</div>` : ''}
            </div>`;
        }).join('') + (budget < 0 ? `<div class="dir-empty dir-empty-quiet">${-budget} more: search to narrow the list.</div>` : '');
    } else {
        let html = shown.slice(0, DIR_RENDER_MAX).map(dirRowHtml).join('');
        if (shown.length > DIR_RENDER_MAX) {
            html += `<div class="dir-empty dir-empty-quiet">${shown.length - DIR_RENDER_MAX} more: search to narrow the list.</div>`;
        }
        wrap.innerHTML = `<div class="dir-rows">${html}</div>`;
    }

    if (dirOpenId) {
        if (!dirChannels.some(d => d.id === dirOpenId)) dirClosePanel(true);
        else renderDirPanel();
    }
}

function dirClearFilters() {
    const box = document.getElementById('dir-search');
    if (box) box.value = '';
    dirFilter = 'all';
    renderDirChannels();
}

// --- The detail panel -------------------------------------------------------

const DIR_TABS = [['general', 'General'], ['access', 'Access'], ['map', 'Map'], ['radio', 'Radio']];
const DIR_TABS_READONLY = [['summary', 'Summary']];

function dirTabsFor(d) {
    return d && d.access === 'owner' ? DIR_TABS : DIR_TABS_READONLY;
}

function dirFind(id) { return dirChannels.find(x => x.id === id) || null; }

// Unsaved edits in the open panel: the General fields, a typed map position,
// or "who can talk" choices not saved yet.
function dirPanelDirty() {
    const id = dirOpenId;
    if (!id) return false;
    const d = dirFind(id) || {};
    const g = dirGenDrafts[id];
    if (g && (g.name.trim() !== (d.name || '') || g.area.trim() !== (d.area || '') || g.service !== (d.service || '')
            || (g.owner !== undefined && g.owner !== (d.owner_agency_id || '')))) return true;
    const m = lmrAtakDrafts['dir:' + id];
    if (m && (m.lat.trim() !== lmrAtakFmt(d.lat) || m.lon.trim() !== lmrAtakFmt(d.lon))) return true;
    return !!lmrTxDrafts[id];
}

function dirDropDrafts(id) {
    delete dirGenDrafts[id];
    delete lmrAtakDrafts['dir:' + id];
    delete lmrTxDrafts[id];
}

function dirConfirmDiscard() {
    if (!dirPanelDirty()) return true;
    if (!confirm('Discard the changes you have not saved?')) return false;
    dirDropDrafts(dirOpenId);
    return true;
}

function dirOpen(id, tab) {
    if (dirOpenId && dirOpenId !== id && !dirConfirmDiscard()) return;
    const d = dirFind(id);
    if (!d) return;
    const was = dirOpenId;
    dirOpenId = id;
    const tabs = dirTabsFor(d);
    if (tab && tabs.some(t => t[0] === tab)) dirTab = tab;
    else if (was !== id) dirTab = tabs[0][0];
    const panel = document.getElementById('dir-panel');
    panel.hidden = false;
    document.getElementById('dir-main').classList.add('open');
    document.getElementById('dir-panel-status').style.display = 'none';
    document.querySelectorAll('#dir-list .dir-row').forEach(r => {
        const on = r.dataset.dirId === id;
        r.classList.toggle('selected', on);
        if (on) r.setAttribute('aria-current', 'true'); else r.removeAttribute('aria-current');
    });
    renderDirPanel();
    const body = document.getElementById('dir-panel-body');
    if (body) body.scrollTop = 0;
    const close = document.getElementById('dir-panel-close');
    if (close) close.focus({ preventScroll: true });
    // Narrow screens: the details replace the list; start at their top.
    if (window.matchMedia && window.matchMedia('(max-width: 1180px)').matches && panel.scrollIntoView) panel.scrollIntoView({ block: 'start' });
}

// force: close without asking (the channel is gone).
function dirClosePanel(force) {
    if (!dirOpenId) return true;
    if (!force && !dirConfirmDiscard()) return false;
    const id = dirOpenId;
    if (force) dirDropDrafts(id);
    dirOpenId = null;
    document.getElementById('dir-panel').hidden = true;
    document.getElementById('dir-main').classList.remove('open');
    let row = null;
    document.querySelectorAll('#dir-list .dir-row').forEach(r => {
        r.classList.remove('selected');
        r.removeAttribute('aria-current');
        if (r.dataset.dirId === id) row = r;
    });
    if (row) { row.focus({ preventScroll: true }); if (row.scrollIntoView) row.scrollIntoView({ block: 'nearest' }); }
    return true;
}

function dirSetTab(tab) {
    dirTab = tab;
    renderDirPanel();
    const btn = document.querySelector('#dir-tabs .dir-tab.active');
    if (btn) btn.focus();
    const body = document.getElementById('dir-panel-body');
    if (body) body.scrollTop = 0;
}

function dirTabKey(e) {
    const tabs = [...document.querySelectorAll('#dir-tabs .dir-tab')];
    const i = tabs.indexOf(document.activeElement);
    if (i < 0) return;
    let j = -1;
    if (e.key === 'ArrowRight') j = (i + 1) % tabs.length;
    else if (e.key === 'ArrowLeft') j = (i - 1 + tabs.length) % tabs.length;
    else if (e.key === 'Home') j = 0;
    else if (e.key === 'End') j = tabs.length - 1;
    if (j < 0) return;
    e.preventDefault();
    dirSetTab(tabs[j].dataset.tab);
}

function renderDirPanel() {
    const d = dirFind(dirOpenId);
    if (!d) return;
    const body = document.getElementById('dir-panel-body');
    // Keep the scroll position and the focused control across a re-render.
    const scroll = body.scrollTop;
    const ctrls = () => [...body.querySelectorAll('input, select, textarea, button')];
    const before = body.contains(document.activeElement) ? ctrls().indexOf(document.activeElement) : -1;
    const beforeTag = before >= 0 ? document.activeElement.tagName : '';

    document.getElementById('dir-panel-title').textContent = d.name;
    document.getElementById('dir-panel-title').title = d.name;
    const sub = ['Channel ' + d.number, d.area, dirOwnerText(d)].filter(Boolean).join(' · ');
    const subEl = document.getElementById('dir-panel-subtitle');
    subEl.textContent = sub;
    subEl.title = sub;

    const tabs = dirTabsFor(d);
    if (!tabs.some(t => t[0] === dirTab)) dirTab = tabs[0][0];
    const tabWrap = document.getElementById('dir-tabs');
    tabWrap.innerHTML = tabs.map(([k, label]) => `<button type="button" role="tab" class="dir-tab${k === dirTab ? ' active' : ''}" data-tab="${k}"
        id="dir-tab-${k}" aria-selected="${k === dirTab}" tabindex="${k === dirTab ? 0 : -1}" onclick="dirSetTab('${k}')">${label}</button>`).join('');
    body.setAttribute('aria-labelledby', 'dir-tab-' + dirTab);

    const isSuper = currentRole === 'super_admin';
    let html;
    if (dirTab === 'summary') html = dirReadOnlyHtml(d);
    else if (dirTab === 'access') html = dirAccessHtml(d, isSuper);
    else if (dirTab === 'map') html = dirMapHtml(d, isSuper);
    else if (dirTab === 'radio') html = dirRadioSection(d);
    else html = dirGeneralHtml(d, isSuper);
    body.innerHTML = html;
    body.dataset.tab = dirTab;
    document.getElementById('dir-panel-foot').innerHTML = dirFootHtml(d);

    body.scrollTop = scroll;
    if (before >= 0) {
        const el = ctrls()[before];
        if (el && el.tagName === beforeTag) el.focus({ preventScroll: true });
    }
}

function dirSwitch(cls, checked, onchange, label) {
    return `<label class="toggle-switch lmr-atak-switch" title="${escapeAttr(label)}">
        <input type="checkbox" class="${cls}" ${checked ? 'checked' : ''} onchange="${onchange}" aria-label="${escapeAttr(label)}">
        <span class="toggle-slider"></span>
    </label>`;
}

function dirGeneralHtml(d, isSuper) {
    const g = dirGenDrafts[d.id] || {};
    const val = (k, v) => (g[k] !== undefined ? g[k] : v);
    const svc = val('service', d.service || '');
    const owner = val('owner', d.owner_agency_id || '');
    const notes = [];
    if (d.duplicate) notes.push('Another shared channel has the same name and area: same name as another channel.');
    if (!d.owner_agency_id) notes.push('No owner' + (d.former_owner ? ' (agency ' + d.former_owner + ' was deleted)' : '') + ': give it an owner to enable it.');
    const ownerSel = isSuper ? `<label class="dir-field"><span class="dir-field-label">Owning agency</span>
        <select class="dir-edit-owner" oninput="dirGenDraftInput()" aria-label="Owning agency">${dirDirectory
            .filter(a => !String(a.id).startsWith('event-'))
            .map(a => `<option value="${escapeAttr(a.id)}" ${a.id === owner ? 'selected' : ''}>${escapeHtml(a.name || a.id)}</option>`).join('')}
            ${d.owner_agency_id && !dirDirectory.some(a => a.id === d.owner_agency_id)
                ? `<option value="${escapeAttr(d.owner_agency_id)}" ${owner === d.owner_agency_id ? 'selected' : ''}>${escapeHtml(d.owner_name || d.owner_agency_id)}</option>` : ''}
            ${d.owner_agency_id ? '' : `<option value="" ${owner === '' ? 'selected' : ''}>No owner</option>`}</select></label>` : '';
    return `<section class="dir-sec">
        <div class="dir-fields">
            <label class="dir-field"><span class="dir-field-label">Name</span>
                <input type="text" class="dir-edit-name" value="${escapeAttr(val('name', d.name))}" maxlength="32" oninput="dirGenDraftInput()"></label>
            <label class="dir-field"><span class="dir-field-label">Area</span>
                <input type="text" class="dir-edit-area" value="${escapeAttr(val('area', d.area || ''))}" maxlength="64" placeholder="Optional, e.g. a county" oninput="dirGenDraftInput()"></label>
            <label class="dir-field"><span class="dir-field-label">Service</span>
                <select class="dir-edit-service" oninput="dirGenDraftInput()">${DIR_SERVICES.map(([v, l]) =>
                    `<option value="${escapeAttr(v)}" ${v === svc ? 'selected' : ''}>${escapeHtml(l)}</option>`).join('')}</select></label>
            ${ownerSel}
        </div>
        ${notes.map(n => `<div class="lmr-atak-state lmr-atak-warn">${escapeHtml(n)}</div>`).join('')}
    </section>
    <section class="dir-sec">
        <div class="dir-sec-title">Picture</div>
        <div class="chimg-row">${chImgControl({ kind: 'shared', id: d.id }, d.image_id, d.name)}</div>
        <div class="lmr-atak-note">Shown next to the channel's name on phones and consoles. PNG or JPEG, at most 2 MB.</div>
    </section>
    <section class="dir-sec">
        <div class="dir-switch-line">
            <div><div class="dir-sec-title">Enabled</div>
                <div class="lmr-atak-note">${d.enabled ? 'People it is shared with hear and talk on it.' : 'Disabled: nobody hears it or talks on it.'}</div></div>
            ${dirSwitch('dir-enabled', d.enabled, `dirToggle(${escapeAttr(JSON.stringify(d.id))}, this.checked, this)`, 'Enabled')}
        </div>
    </section>
    <section class="dir-sec dir-danger">
        <div class="lmr-atak-note">Deleting removes the channel for every agency. Its number is never used again.</div>
        <button class="btn-action delete dir-btn" onclick="dirDelete(${jsArg(d.id)},${jsArg(d.name)})">Delete channel</button>
    </section>`;
}

// The panel's footer: Save for the fields of General and Map; the switches
// and lists of the other tabs save as soon as they are changed.
function dirFootHtml(d) {
    if (dirTab === 'general') {
        return `<button class="btn-primary dir-btn" id="dir-save" onclick="dirSaveEdit(this, ${jsArg(d.id)})">Save</button>
            <span class="dir-foot-note">Saves name, area, service${currentRole === 'super_admin' ? ' and owner' : ''}</span>`;
    }
    if (dirTab === 'map') {
        return `<button class="btn-primary dir-btn" id="dir-save" onclick="dirMapSaveBtn()">Save position</button>
            <span class="dir-foot-note">The switch saves at once</span>`;
    }
    if (dirTab === 'summary') return '';
    return '<span class="dir-foot-note dir-foot-only">Changes on this tab are saved as you make them.</span>';
}

function dirMapSaveBtn() {
    const btn = document.querySelector('#dir-panel-body .lmr-atak[data-kind="dir"] .lmr-atak-save');
    if (btn) lmrAtakSave(btn);
}

function dirGenDraftInput() {
    const body = document.getElementById('dir-panel-body');
    if (!body || !dirOpenId) return;
    const q = c => body.querySelector(c);
    const draft = { name: q('.dir-edit-name').value, area: q('.dir-edit-area').value, service: q('.dir-edit-service').value };
    if (q('.dir-edit-owner')) draft.owner = q('.dir-edit-owner').value;
    dirGenDrafts[dirOpenId] = draft;
}

function dirAccessHtml(d, isSuper) {
    const base = dirBase() + '/';
    const chips = (d.agencies || []).map(a => `<span class="ma-chip">${escapeHtml(a.name)}<button class="ma-chip-x"
            onclick="dirUnshare(${jsArg(d.id)},${jsArg(a.id)})" title="${escapeAttr('Remove access for ' + a.name)}" aria-label="${escapeAttr('Remove access for ' + a.name)}">&times;</button></span>`).join('');
    const shareOpts = dirDirectory.filter(a => a.id !== d.owner_agency_id && !(d.agencies || []).some(x => x.id === a.id)
            && !String(a.id).startsWith('event-'))
        .map(a => `<option value="${escapeAttr(a.id)}">${escapeHtml(a.name || a.id)}</option>`).join('');
    const r = d.radio;
    const radioNote = r && r.transmit
        ? `<div class="lmr-atak-note dir-radio-access">${escapeHtml('Radio ' + r.bridge_name + ' is linked with transmit on: everyone who can talk here also keys it. '
            + 'Can key the radio now: ' + (r.can_key || 'nobody') + '. A change that lets more people talk here asks first.')}</div>` : '';
    return `<section class="dir-sec">
        ${radioNote}
        <div class="dir-sec-title">Listening</div>
        <div class="lmr-atak-note dir-sec-lead">The owning agency always has the channel. Add the agencies that should have it too.</div>
        <div class="dir-share-row">
            <div class="dir-chip-list">${chips || '<span class="lmr-atak-note">Only the owning agency.</span>'}</div>
            ${shareOpts ? `<div class="dir-inline"><select class="dir-share-pick lmr-tx-policy" aria-label="Agency to share with"><option value="">Add an agency</option>${shareOpts}</select>
            <button class="btn-secondary lmr-atak-save" onclick="dirShare(this, ${jsArg(d.id)})">Share</button></div>` : ''}
        </div>
        ${lmrTxSection(d, base, isSuper, DIR_TX, 'share')}
    </section>
    <section class="dir-sec">
        <div class="dir-sec-title">Talking</div>
        ${lmrTxSection(d, base, isSuper, DIR_TX, 'policy')}
        <div class="dir-switch-line dir-switch-sub">
            <div><div class="lmr-atak-label">Guests can talk</div>
                <div class="lmr-atak-note">Guests (invited from a phone, or guest-event logins) can always listen. This decides whether they may talk.</div></div>
            ${dirSwitch('dir-guests', d.allow_guests, `dirGuests(${escapeAttr(JSON.stringify(d.id))}, this.checked, this)`, 'Guests can talk')}
        </div>
    </section>`;
}

function dirMapHtml(d, isSuper) {
    return `<section class="dir-sec">
        ${lmrAtakSection(d, dirBase() + '/', dirMapStateLine(d, isSuper), true)}
        <div class="dir-sec-actions dir-sec-actions-left">
            <button class="btn-secondary dir-btn" onclick="dirPlaceOnMap(${jsArg(d.id)})">Pick the position on a map</button>
        </div>
    </section>`;
}

function dirReadOnlyHtml(d) {
    const rows = [
        ['Channel', String(d.number)],
        ['Area', d.area || ''],
        ['Owner', dirOwnerText(d)],
        ['Service', dirServiceLabel(d.service)],
        ['Talking', d.tx_summary || 'Listen only'],
        ['Listening', d.share_all ? 'Shared with every agency by the server admin' : 'Shared with your agency by its owner']
    ];
    if (d.radio_linked) rows.push(['Radio', d.radio_tx ? 'A radio is linked: if you can talk here, your talk also goes out over it'
        : 'A radio is linked: its traffic is heard here (listen only)']);
    if (!d.enabled) rows.push(['Status', 'Disabled: nobody hears it']);
    const leave = d.share_all
        ? '<div class="lmr-atak-note">Shared with every agency by the server admin, so it stays in your list.</div>'
        : `<div class="lmr-atak-note">Your phones stop seeing it. The owner is not affected.</div>
           <button class="btn-action delete dir-btn" onclick="dirLeave(${jsArg(d.id)})">Stop using</button>`;
    return `<section class="dir-sec">
        <p class="dir-summary">This channel is shared with your agency by ${escapeHtml(dirOwnerText(d))}. Only its owner can change it.</p>
        <dl class="dir-facts">${rows.filter(r => r[1]).map(([k, v]) => `<dt>${escapeHtml(k)}</dt><dd>${escapeHtml(v)}</dd>`).join('')}</dl>
    </section>
    <section class="dir-sec dir-danger">
        ${leave}
    </section>`;
}

// Place on map, focused on this channel (its own pin, or first to place).
function dirPlaceOnMap(id) {
    mpTab = 'channels';
    mpOpen('c:' + id);
}

// --- Dialogs and the More menu ----------------------------------------------

function dirToggleMenu(force) {
    const menu = document.getElementById('dir-more-menu');
    const btn = document.getElementById('dir-more-btn');
    if (!menu || !btn) return;
    const open = force !== undefined ? force : menu.hidden;
    menu.hidden = !open;
    btn.setAttribute('aria-expanded', String(open));
    if (open) {
        const first = [...menu.querySelectorAll('[role="menuitem"]')].find(b => b.style.display !== 'none');
        if (first) first.focus();
    }
}

function dirMenuPick(kind) {
    dirToggleMenu(false);
    if (kind === 'many') dirOpenNew(true);
    else if (kind === 'coords') dirOpenMapBulk();
    else if (kind === 'markers') dirOpenMarkers();
}

document.addEventListener('click', e => {
    const menu = document.getElementById('dir-more-menu');
    if (menu && !menu.hidden && !e.target.closest('.dir-menu-wrap')) dirToggleMenu(false);
});

document.addEventListener('keydown', e => {
    const menu = document.getElementById('dir-more-menu');
    if (!menu || menu.hidden || !menu.contains(document.activeElement)) return;
    const items = [...menu.querySelectorAll('[role="menuitem"]')].filter(b => b.style.display !== 'none');
    const i = items.indexOf(document.activeElement);
    if (e.key === 'ArrowDown') { e.preventDefault(); items[(i + 1) % items.length].focus(); }
    else if (e.key === 'ArrowUp') { e.preventDefault(); items[(i - 1 + items.length) % items.length].focus(); }
    else if (e.key === 'Tab') dirToggleMenu(false);
});

function dirHideStatus(id) { const el = document.getElementById(id); if (el) el.style.display = 'none'; }

function dirOpenNew(many) {
    dirInitForm();
    dirHideStatus('dir-new-status');
    const sw = document.getElementById('dir-new-many');
    sw.checked = !!many;
    dirNewManyChanged();
    showModal('dirNewModal');
}

function dirNewManyChanged() {
    const many = document.getElementById('dir-new-many').checked;
    document.getElementById('dir-new-one').hidden = many;
    document.getElementById('dir-new-area-wrap').hidden = many;
    document.getElementById('dir-new-bulk').hidden = !many;
    document.getElementById('dir-new-create').textContent = many ? 'Create all' : 'Create';
    const f = document.getElementById(many ? 'dir-bulk-lines' : 'dir-new-name');
    if (f) f.focus();
}

function dirOpenMapBulk() {
    dirHideStatus('dir-mapbulk-status');
    showModal('dirMapBulkModal');
    const t = document.getElementById('dir-map-bulk-lines');
    if (t) t.focus();
}

function dirOpenMarkers() {
    if (currentRole !== 'super_admin') return;
    dirHideStatus('dir-markers-status');
    renderDirAreas();
    showModal('dirMarkersModal');
    fetchDirAreas();
}

function dirMarkersToMap() {
    closeModal('dirMarkersModal');
    mpTab = 'areas';
    mpOpen();
}

function dirModalOpen(id) { const el = document.getElementById(id); return !!(el && el.classList.contains('active')); }

// Esc: the More menu, then one of this page's dialogs, then the panel. The
// Place on map view has its own Esc (it sits above everything).
document.addEventListener('keydown', e => {
    if (e.key !== 'Escape') return;
    if (typeof mpIsOpen === 'function' && mpIsOpen()) return;
    const page = document.getElementById('page-shared-channels');
    if (!page || !page.classList.contains('active')) return;
    const menu = document.getElementById('dir-more-menu');
    if (menu && !menu.hidden) { dirToggleMenu(false); document.getElementById('dir-more-btn').focus(); return; }
    for (const id of ['dirNewModal', 'dirMapBulkModal', 'dirMarkersModal']) {
        if (dirModalOpen(id)) { closeModal(id); return; }
    }
    if (document.querySelector('.modal.active')) return;
    if (dirOpenId) { e.preventDefault(); dirClosePanel(); }
}, true);

// Arrow keys, Home and End move between the panel's tabs.
document.addEventListener('keydown', e => {
    if (!dirOpenId || !e.target || !e.target.closest || !e.target.closest('#dir-tabs')) return;
    dirTabKey(e);
});

// --- A radio behind a shared channel (server lmr_shared_link.go) -------------
// The owner links one of its own LMR bridges: the radio's traffic is heard
// on the channel; transmitting over the radio is a separate switch, off by
// default. With it on, THIS channel's settings decide who keys the radio:
// everyone who can talk here. The bridge's own sharing and "Who can
// transmit" govern only the bridge's own channel (radio_keyers.go).

const DIR_RADIO_TX_NOTE = 'This keys a real radio on a licensed frequency. Everyone who can talk on this channel (Access tab) can key it, '
    + 'whether or not the bridge itself is shared with their agency. One person at a time across this channel and the bridge\'s own channel; '
    + 'at most 60 seconds per transmission. Text messages and emergencies never go to the radio.';

// A 409 from a change that lets more people key a linked radio: ask with
// the server's words, then send the same request again confirmed. True when
// the caller should resend.
function dirRadioConfirmAsk(d, body) {
    if (!d || (d.confirm !== 'confirm_radio' && d.confirm !== 'confirm_every_agency') || body[d.confirm]) return false;
    if (!confirm(d.error + '\n\nContinue?')) {
        d.error = 'Not changed: ' + d.error;
        return false;
    }
    body[d.confirm] = true;
    return true;
}

function dirRadioStateLine(r) {
    const tx = r.transmit ? ' Everyone who can talk here can transmit over it.' : ' Listen only: talk here does not go out over the radio.';
    switch (r.state) {
        case 'online': return lmrAtakStateLine(true, 'Gateway online: the radio is heard on this channel.' + tx);
        case 'paused': return lmrAtakStateLine(false, 'The bridge is paused: the radio is not heard here and cannot be keyed from here until it is resumed.');
        case 'gateway_disabled': return lmrAtakStateLine(false, 'The bridge\'s gateway login is disabled: nothing reaches or leaves the radio.');
        case 'channel_disabled': return lmrAtakStateLine(false, 'This channel is disabled: the radio is not heard here.');
    }
    return lmrAtakStateLine(false, 'Gateway not connected: nothing is heard from the radio until it signs in.' + tx);
}

// "Can key the radio now: ...", from this channel's own settings.
function dirRadioCanKeyLine(r) {
    const now = r.transmit ? (r.can_key || 'nobody') : 'nobody (transmit over the radio is off)';
    return `<div class="lmr-atak-note dir-radio-cankey"><strong>Can key the radio now:</strong> ${escapeHtml(now)}</div>`;
}

function dirRadioSection(d) {
    const choices = d.radio_choices || [];
    const r = d.radio;
    const cur = r ? r.bridge_id : '';
    if (!choices.length && !r) {
        return `<div class="lmr-tx dir-radio"><div class="lmr-tx-row"><span class="lmr-atak-label">Radio</span>
            <span class="lmr-atak-note">The owning agency has no LMR bridge to link to this channel.</span></div></div>`;
    }
    const opts = ['<option value="">None: no radio behind this channel</option>'].concat(choices.map(c =>
        `<option value="${escapeAttr(c.id)}" ${c.id === cur ? 'selected' : ''} ${c.linked_to ? 'disabled' : ''}>${escapeHtml(
            c.name + ' (channel ' + c.channel + ')' + (c.linked_to ? ': already feeds ' + c.linked_to : ''))}</option>`)).join('');
    let more = '';
    if (r) {
        more = `<div class="lmr-tx-row">
                <span class="lmr-atak-label">Everyone who can talk on this channel can transmit over the radio</span>
                <label class="toggle-switch lmr-atak-switch">
                    <input type="checkbox" class="dir-radio-tx" ${r.transmit ? 'checked' : ''} onchange="dirRadioTx(this, ${jsArg(d.id)})">
                    <span class="toggle-slider"></span>
                </label>
            </div>
            ${dirRadioCanKeyLine(r)}
            <div class="lmr-atak-note">${escapeHtml(DIR_RADIO_TX_NOTE)}</div>
            ${dirRadioStateLine(r)}
            <div class="lmr-atak-note dir-radio-bridge-note">${escapeHtml('The bridge ' + r.bridge_name + '\'s own sharing (' + r.bridge_shared
                + ') and "Who can transmit" (' + r.bridge_tx + ') apply only to the bridge\'s own channel ' + r.channel
                + ', which keeps working as before. They do not limit who keys the radio from here.')}</div>
            <div class="lmr-tx-row">
                <label class="dir-check"><input type="checkbox" class="dir-radio-marker" ${r.keep_bridge_marker ? 'checked' : ''}
                    onchange="dirRadioMarker(this, ${jsArg(d.id)})"> Keep the bridge's own map marker too</label>
            </div>
            <div class="lmr-atak-note">While both markers are on within 100 m of each other, only this channel's marker is shown where it is published, unless this is ticked.</div>`;
    }
    return `<div class="lmr-tx dir-radio" data-dir-id="${escapeAttr(d.id)}">
        <div class="lmr-tx-row">
            <span class="lmr-atak-label">Radio</span>
            <select class="lmr-tx-policy dir-radio-pick" onchange="dirRadioPick(this, ${jsArg(d.id)})" aria-label="Radio linked to this channel">${opts}</select>
        </div>
        <div class="lmr-atak-note">Everyone who can listen to this channel hears the radio's traffic. Only your agency's own bridges can be linked, one channel per bridge.</div>
        ${more}
    </div>`;
}

function dirRadioPut(id, body, okMsg) {
    return fetch(dirBase() + '/' + encodeURIComponent(id) + '/radio', {
        method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body)
    })
    .then(r => r.json())
    .then(d => {
        if (dirRadioConfirmAsk(d, body)) return dirRadioPut(id, body, okMsg);
        if (d.error) { showStatus(dirStatusId(), d.error, 'error'); fetchDirChannels(); return null; }
        showStatus(dirStatusId(), okMsg, 'success');
        fetchDirChannels();
        return d;
    })
    .catch(e => { showStatus(dirStatusId(), 'Failed: ' + e.message, 'error'); fetchDirChannels(); return null; });
}

function dirRadioPick(sel, id) {
    const d = dirChannels.find(x => x.id === id) || {};
    const v = sel.value;
    if (v) {
        const c = (d.radio_choices || []).find(x => x.id === v) || { name: v };
        const who = d.share_all ? 'every agency on the server' : 'every agency this channel is shared with';
        // A different radio always starts listen only (the server turns
        // transmit off and the marker choice back to its default).
        const swap = !!(d.radio && d.radio.bridge_id && d.radio.bridge_id !== v);
        const txNote = swap && d.radio.transmit
            ? ' Transmitting over the radio is turned off for the new radio until you turn it on again.'
            : ' Transmitting over the radio stays off until you turn it on.';
        if (!confirm((swap ? 'Replace ' + d.radio.bridge_name + ' with ' : 'Link ') + c.name + ' on "' + d.name + '"? Its radio traffic will be heard by ' + who
                + '.' + txNote)) { renderDirChannels(); return; }
        dirRadioPut(id, { bridge_id: v }, swap ? 'Radio changed: listen only' : 'Radio linked: listen only');
        return;
    }
    if (!confirm('Unlink the radio from "' + d.name + '"? Its traffic will no longer be heard on this channel.')) { renderDirChannels(); return; }
    dirRadioPut(id, { bridge_id: '' }, 'Radio unlinked');
}

function dirRadioTx(el, id) {
    const d = dirChannels.find(x => x.id === id) || {};
    const r = d.radio || {};
    if (!el.checked) {
        dirRadioPut(id, { transmit: false }, 'Transmit over the radio: off (listen only)');
        return;
    }
    const who = r.can_key_if_on || 'nobody';
    if (!confirm('Let people on "' + d.name + '" transmit over the radio ' + (r.bridge_name || '') + '?\n\n'
            + 'Everyone who can talk on this channel can key this radio: ' + who + '.\n\n' + DIR_RADIO_TX_NOTE)) { el.checked = false; return; }
    const body = { transmit: true, confirm_radio: true };
    if (r.key_every_agency) {
        if (!confirm('This channel is shared with EVERY agency on the server and everyone may talk on it: people of every agency, '
                + 'including agencies added later, will be able to key this radio. Continue?')) { el.checked = false; return; }
        body.confirm_every_agency = true;
    }
    dirRadioPut(id, body, 'Transmit over the radio is on. Can key it: ' + who);
}

function dirRadioMarker(el, id) {
    dirRadioPut(id, { keep_bridge_marker: el.checked }, el.checked ? 'Both map markers kept' : 'Only this channel\'s marker where both are at the same place');
}

// The "feeds shared channel" line on a bridge's card.
function lmrFeedsLine(b) {
    const f = b.feeds_shared;
    if (!f) return '';
    let text = 'Feeds shared channel ' + f.name + ' (' + f.number + '): its radio is heard there'
        + (f.every_agency ? ' by every agency' : '') + '.';
    text += f.transmit ? ' Also keyed from shared channel ' + f.name + ': ' + (f.keyed_by || 'nobody')
        + '. That channel\'s own talk settings decide this, not this bridge\'s sharing or "Who can transmit".' : ' Listen only from there.';
    if (!f.enabled) text += ' That channel is disabled.';
    return `<div class="lmr-atak lmr-atak-readonly">${lmrAtakStateLine(null, text)}</div>`;
}

// A bridge's gateway login tuned to a shared channel by hand hears nothing
// there (a shared channel reaches a radio only through the radio link), so
// its radio is silent. Say so on the card, with the way to do it properly.
function lmrGatewayOnSharedLine(b) {
    const g = b.gateway_on_shared;
    if (!g) return '';
    const ch = g.name ? g.name + ' (' + g.number + ')' : String(g.number);
    const text = 'Its gateway is on shared channel ' + ch + ', where a gateway hears nothing, so the radio is silent. '
        + 'Set the gateway back to its bridge channel ' + b.channel
        + ', and link this bridge to the shared channel instead (Shared Channels, the channel, Radio).';
    const label = g.id ? 'Open that channel\'s Radio tab' : 'Open Shared Channels';
    return `<div class="lmr-atak lmr-atak-readonly lmr-gw-shared">${lmrAtakStateLine(false, text)}
        <div class="lmr-atak-state"><a href="#" onclick="lmrOpenSharedRadio(${jsArg(g.id || '')});return false;">${escapeHtml(label)}</a></div></div>`;
}

// Shared Channels, with the channel's Radio tab open when id is given.
function lmrOpenSharedRadio(id) {
    navigateTo('shared-channels');
    if (!id) return;
    fetchDirChannels().then(() => { if (dirFind(id)) dirOpen(id, 'radio'); });
}

// errId: where an error goes (default: the panel when open, else the page);
// okId: where the success message goes (default: the same place).
function dirCall(method, path, body, okMsg, errId, okId) {
    const err = () => errId || dirStatusId();
    return fetch(path, { method, headers: { 'Content-Type': 'application/json' }, body: body ? JSON.stringify(body) : undefined })
        .then(r => r.json())
        .then(d => {
            if (body && dirRadioConfirmAsk(d, body)) return dirCall(method, path, body, okMsg, errId, okId);
            if (d.error) { showStatus(err(), d.error, 'error'); return null; }
            if (okMsg) showStatus(okId || err(), typeof okMsg === 'function' ? okMsg(d) : okMsg, 'success');
            fetchDirChannels();
            return d;
        })
        .catch(e => { showStatus(err(), 'Failed: ' + e.message, 'error'); return null; });
}

function dirCreate(bulk) {
    const isSuper = currentRole === 'super_admin';
    const st = 'dir-new-status';
    const body = {
        service: document.getElementById('dir-new-service').value,
        tx_policy: document.getElementById('dir-new-talk').value,
        share_all: isSuper && document.getElementById('dir-new-shareall').checked
    };
    if (isSuper) body.owner_agency_id = document.getElementById('dir-new-owner').value;
    if (isSuper && !body.owner_agency_id) { showStatus(st, 'Choose the owning agency', 'warning'); return; }
    if (bulk) {
        body.lines = document.getElementById('dir-bulk-lines').value;
        if (!body.lines.trim()) { showStatus(st, 'Paste at least one channel name', 'warning'); return; }
    } else {
        body.name = document.getElementById('dir-new-name').value.trim();
        body.area = document.getElementById('dir-new-area').value.trim();
        if (!body.name) { showStatus(st, 'Enter a channel name', 'warning'); return; }
    }
    dirCall('POST', dirBase() + (bulk ? '/bulk' : ''), body, d => {
        const n = (d.channels || []).length;
        let msg = n === 1 ? 'Created channel ' + d.channels[0].number : 'Created ' + n + ' channels';
        if (d.duplicates) msg += ' (' + d.duplicates + ' with the same name as another channel)';
        return msg;
    }, st, 'dir-status').then(d => {
        if (!d) return;
        if (bulk) document.getElementById('dir-bulk-lines').value = '';
        else { document.getElementById('dir-new-name').value = ''; document.getElementById('dir-new-area').value = ''; }
        closeModal('dirNewModal');
    });
}

function dirSaveEdit(el, id) {
    const body0 = document.getElementById('dir-panel-body');
    if (!body0 || !body0.querySelector('.dir-edit-name')) return;
    const q = c => body0.querySelector(c);
    const body = {
        name: q('.dir-edit-name').value.trim(),
        area: q('.dir-edit-area').value.trim(),
        service: q('.dir-edit-service').value
    };
    if (!body.name) { showStatus(dirStatusId(), 'Enter a channel name', 'warning'); return; }
    const owner = q('.dir-edit-owner');
    if (owner && owner.value) body.owner_agency_id = owner.value;
    // The draft stays until the save is accepted; the reload that follows shows the saved values.
    dirCall('PUT', dirBase() + '/' + encodeURIComponent(id), body, 'Saved').then(d => { if (d) delete dirGenDrafts[id]; });
}

// el: the switch, when it is the panel's Enabled switch (put back on Cancel).
function dirToggle(id, enable, el) {
    if (!enable && !confirm('Disable this channel? Nobody will hear or talk on it, and phones using it are told it is gone.')) {
        if (el) el.checked = true;
        return;
    }
    dirCall('PUT', dirBase() + '/' + encodeURIComponent(id), { enabled: enable }, enable ? 'Channel enabled' : 'Channel disabled');
}

function dirGuests(id, allow, el) {
    if (allow && !confirm('Let guests talk on this channel?')) { if (el) el.checked = false; return; }
    dirCall('PUT', dirBase() + '/' + encodeURIComponent(id), { allow_guests: allow }, allow ? 'Guests can now talk' : 'Guests are listen only')
        .then(d => { if (!d && el) el.checked = !allow; });
}

function dirDelete(id, name) {
    if (!confirm('Delete "' + name + '"? Its number is never used again.')) return;
    dirCall('DELETE', dirBase() + '/' + encodeURIComponent(id), null, 'Channel deleted', null, 'dir-status')
        .then(d => { if (d && dirOpenId === id) dirClosePanel(true); });
}

function dirShare(el, id) {
    const pick = el.closest('.dir-share-row').querySelector('.dir-share-pick');
    if (!pick || !pick.value) { showStatus(dirStatusId(), 'Choose an agency', 'warning'); return; }
    dirCall('POST', dirBase() + '/' + encodeURIComponent(id) + '/share', { agency_id: pick.value }, 'Shared');
}

function dirUnshare(id, agencyId) {
    dirCall('POST', dirBase() + '/' + encodeURIComponent(id) + '/unshare', { agency_id: agencyId }, 'Access removed');
}

function dirLeave(id) {
    if (!confirm('Stop using this channel? It is removed from your agency.')) return;
    dirCall('POST', dirBase() + '/' + encodeURIComponent(id) + '/unshare', {}, 'Left the channel', null, 'dir-status')
        .then(d => { if (d && dirOpenId === id) dirClosePanel(true); });
}

// --- Shared channels on the ATAK map (server dir_markers.go) ---------------
// The owner (or the server admin) positions a channel and switches its
// marker on; the server admin positions whole areas and picks what is
// published: channel markers, area markers, both, or none.

const DIR_MAP_NOTE = 'Anyone on this TAK server who can see the marker sees the channel\'s name, area and number, '
    + 'even people whose agency cannot use the channel.';
const DIR_MAP_MODES = [['channels', 'Channel markers'], ['areas', 'Area markers'], ['both', 'Channels and areas'], ['off', 'Off: no markers']];
let dirAreas = [];
let dirMapPlan = null;

// Where a channel's marker goes, from map_state and the delivery the server
// filled in (agency admin: map_marker; server admin: map_counts).
function dirMapStateLine(d, isSuper) {
    switch (d.map_state) {
        case 'disabled': return lmrAtakStateLine(false, 'Marker not being sent: the channel is disabled.');
        case 'mode': return lmrAtakStateLine(false, 'Marker not being sent: the server admin publishes area markers only, or no markers (Map markers).');
        case 'capped': return lmrAtakStateLine(false, 'Marker not being sent: more channel markers are switched on than this server allows, so none is published. Use area markers, or switch some off.');
        case 'on': break;
        default: return lmrAtakStateLine(null, 'Off: no marker is sent.');
    }
    if (!isSuper) {
        const m = d.map_marker || {};
        const t = lmrAtakRoute(m.tak, m.master, m.sent, 'agency');
        let text = 'Marker ' + (t.text.startsWith('not ') ? t.text : 'is being ' + t.text);
        if ((d.agencies || []).length || d.share_all) text += ' Agencies this channel is shared with get it through their own TAK setup.';
        return lmrAtakStateLine(t.ok, text);
    }
    const c = d.map_counts || {};
    const n = k => Number(c[k]) || 0;
    const sent = n('own') + n('master') + n('both');
    const parts = [];
    if (n('own')) parts.push(n('own') + ' on their own TAK server');
    if (n('master')) parts.push(n('master') + ' through the master TAK server');
    if (n('both')) parts.push(n('both') + ' on both');
    if (n('none')) parts.push(n('none') + ' not sent (no TAK connection up)');
    return lmrAtakStateLine(sent > 0, 'Marker on. Agencies: ' + (parts.join(', ') || 'none') + '.');
}

function dirMapSave(el, box, id, base, sw, latS, lonS) {
    let lat = null, lon = null;
    if (latS !== '' || lonS !== '') {
        lat = Number(latS);
        lon = Number(lonS);
        if (latS === '' || lonS === '' || !isFinite(lat) || !isFinite(lon)) {
            showStatus(dirStatusId(), 'Enter both latitude and longitude as decimal degrees (for example 39.8283 and -98.5795)', 'warning');
            if (el === sw) sw.checked = !sw.checked;
            return;
        }
    }
    if (sw.checked && lat === null) {
        showStatus(dirStatusId(), 'Set the channel\'s position before showing it on the map', 'warning');
        sw.checked = false;
        return;
    }
    fetch(base + encodeURIComponent(id) + '/map', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ show_on_map: sw.checked, lat: lat, lon: lon })
    })
    .then(r => r.json())
    .then(d => {
        if (d.error) { showStatus(dirStatusId(), d.error, 'error'); fetchDirChannels(); return; }
        delete lmrAtakDrafts['dir:' + id];
        showStatus(dirStatusId(), sw.checked ? 'Shown on the map' : (lat === null ? 'Map marker off, position cleared' : 'Map marker off, position saved'), 'success');
        fetchDirChannels();
    })
    .catch(e => { showStatus(dirStatusId(), 'Failed to save the map marker: ' + e.message, 'error'); fetchDirChannels(); });
}

function dirMapBulk() {
    const box = document.getElementById('dir-map-bulk-lines');
    const lines = box ? box.value : '';
    if (!lines.trim()) { showStatus('dir-mapbulk-status', 'Paste one line per channel: channel number, latitude, longitude', 'warning'); return; }
    dirCall('POST', dirBase() + '/map-bulk', { lines: lines }, d => 'Placed ' + d.updated + ' channel(s) on the map', 'dir-mapbulk-status', 'dir-status')
        .then(d => { if (d && box) { box.value = ''; closeModal('dirMapBulkModal'); } });
}

function fetchDirAreas() {
    const latest = latestLoad('dir-areas');
    return fetch('/api/dir-areas').then(r => r.json()).then(d => {
        if (!latest() || !d || d.error) return;
        dirAreas = Array.isArray(d.areas) ? d.areas : [];
        dirMapPlan = d.plan || null;
        renderDirAreas();
        mpRefreshIfOpen();
    }).catch(() => {});
}

function renderDirAreas() {
    const panel = document.getElementById('dir-map-panel');
    if (!panel) return;
    const pl = dirMapPlan || { marker_mode: 'channels' };
    const mode = document.getElementById('dir-map-mode');
    if (mode) {
        mode.innerHTML = DIR_MAP_MODES.map(([v, l]) => `<option value="${escapeAttr(v)}" ${v === pl.marker_mode ? 'selected' : ''}>${escapeHtml(l)}</option>`).join('');
    }
    const hint = document.getElementById('dir-map-hint');
    if (hint) {
        const msgs = [];
        if (pl.capped) msgs.push(pl.channel_markers + ' channel markers are switched on, more than this server allows (' + pl.channel_marker_cap
            + ', dir_map_markers_max): no channel marker is being published. Use area markers, or switch some off.');
        if (pl.many_hint) msgs.push('Many markers: consider area markers (Map markers: Areas).');
        hint.innerHTML = msgs.map(m => `<div class="lmr-atak-state lmr-atak-warn">${escapeHtml(m)}</div>`).join('');
    }
    const wrap = document.getElementById('dir-areas');
    if (!wrap) return;
    if (!dirAreas.length) { wrap.innerHTML = '<div class="ma-empty">No areas yet: give shared channels an area.</div>'; return; }
    wrap.innerHTML = dirAreas.slice(0, DIR_RENDER_MAX).map(a => `<div class="dir-area-row" data-area="${escapeAttr(a.name)}">
        <span class="dir-area-name"><span class="ma-patch-title" title="${escapeAttr(a.name)}">${escapeHtml(a.name)}</span>
        <span class="lmr-atak-note">${a.orphaned ? 'no channels' : escapeHtml(a.enabled + ' of ' + a.channels + ' channels enabled')}${a.published ? ' &middot; published' : ''}</span></span>
        <input type="text" inputmode="decimal" class="lmr-atak-coord dir-area-lat" placeholder="Latitude" value="${escapeAttr(lmrAtakFmt(a.lat))}" aria-label="Latitude">
        <input type="text" inputmode="decimal" class="lmr-atak-coord dir-area-lon" placeholder="Longitude" value="${escapeAttr(lmrAtakFmt(a.lon))}" aria-label="Longitude">
        <label class="dir-check"><input type="checkbox" class="dir-area-on" ${a.show_on_map ? 'checked' : ''}> Show</label>
        <button class="btn-secondary lmr-atak-save" onclick="dirAreaSave(this)">Save</button>
        ${a.record ? '<button class="ma-patch-remove" onclick="dirAreaRemove(this)" title="Remove this area\'s marker" aria-label="Remove this area\'s marker">&times;</button>' : '<span></span>'}
    </div>`).join('') + (dirAreas.length > DIR_RENDER_MAX ? `<div class="ma-empty">${dirAreas.length - DIR_RENDER_MAX} more areas not shown.</div>` : '');
}

// Area and marker-mode messages: in the Map marker settings dialog while it is open.
function dirAreaStatusId() { return dirModalOpen('dirMarkersModal') ? 'dir-markers-status' : 'dir-status'; }

function dirAreaCall(method, path, body, okMsg) {
    return fetch(path, { method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
        .then(r => r.json())
        .then(d => {
            if (d.error) { showStatus(dirAreaStatusId(), d.error, 'error'); return null; }
            showStatus(dirAreaStatusId(), typeof okMsg === 'function' ? okMsg(d) : okMsg, 'success');
            fetchDirChannels();
            return d;
        })
        .catch(e => { showStatus(dirAreaStatusId(), 'Failed: ' + e.message, 'error'); return null; });
}

function dirAreaSave(el) {
    const row = el.closest('.dir-area-row');
    const latS = row.querySelector('.dir-area-lat').value.trim();
    const lonS = row.querySelector('.dir-area-lon').value.trim();
    const on = row.querySelector('.dir-area-on').checked;
    let lat = null, lon = null;
    if (latS !== '' || lonS !== '') {
        lat = Number(latS); lon = Number(lonS);
        if (latS === '' || lonS === '' || !isFinite(lat) || !isFinite(lon)) {
            showStatus(dirAreaStatusId(), 'Enter both latitude and longitude as decimal degrees', 'warning'); return;
        }
    }
    if (on && lat === null) { showStatus(dirAreaStatusId(), 'Set the area\'s position before showing it on the map', 'warning'); return; }
    dirAreaCall('POST', '/api/dir-areas', { name: row.dataset.area, lat: lat, lon: lon, show_on_map: on }, 'Area saved');
}

function dirAreaRemove(el) {
    const name = el.closest('.dir-area-row').dataset.area;
    if (!confirm('Remove the map marker of "' + name + '"?')) return;
    dirAreaCall('POST', '/api/dir-areas/remove', { name: name }, 'Area marker removed');
}

function dirAreaBulk() {
    const box = document.getElementById('dir-area-bulk-lines');
    if (!box || !box.value.trim()) { showStatus(dirAreaStatusId(), 'Paste one line per area: area, latitude, longitude', 'warning'); return; }
    dirAreaCall('POST', '/api/dir-areas/bulk', { lines: box.value }, d => 'Placed ' + d.updated + ' area(s) on the map')
        .then(d => { if (d) box.value = ''; });
}

function dirMapMode(el) {
    const label = (DIR_MAP_MODES.find(m => m[0] === el.value) || ['', el.value])[1];
    dirAreaCall('PUT', '/api/dir-channels/map-settings', { marker_mode: el.value }, 'Map markers: ' + label);
}


// --- Place on map: click shared channels (and areas) onto a map -------------
// A split view over the Shared Channels page: the list on the left, a map on
// the right. Select an item, click the map: the marker is saved at once
// through the same routes as the forms (PUT .../dir-channels/{id}/map,
// POST /api/dir-areas), then the next unplaced item is selected. Pins drag to
// move; Undo restores the previous switch and position. The map is the
// console's (dispatch.js initMap): the vendored Leaflet, the same base maps
// and the agency's custom maps from the Maps page (/api/dispatch/maps).

// BEGIN map-place-logic
// Pure helpers (no DOM, no Leaflet), tested by webtest/map_place_test.mjs.
const MP_UNDO_MAX = 20;

function mpNum(v) { return typeof v === 'number' && isFinite(v) ? v : null; }

// Placed: the marker is switched on and has a position.
function mpIsPlaced(it) { return !!(it && it.show_on_map) && mpNum(it.lat) !== null && mpNum(it.lon) !== null; }

function mpChannelItem(d) {
    return { key: 'c:' + d.id, kind: 'channel', id: d.id, name: d.name || '', number: d.number, area: d.area || '',
        enabled: d.enabled !== false, map_state: d.map_state || '', show_on_map: !!d.show_on_map, lat: mpNum(d.lat), lon: mpNum(d.lon) };
}

function mpAreaItem(a) {
    return { key: 'a:' + String(a.name || '').trim().toLowerCase(), kind: 'area', name: a.name || '', area: '',
        channels: a.channels || 0, enabled: a.enabled || 0, record: !!a.record,
        show_on_map: !!a.show_on_map, lat: mpNum(a.lat), lon: mpNum(a.lon) };
}

// Channel number order (areas: by name), the order "next" follows.
function mpCompare(a, b) {
    const na = typeof a.number === 'number' ? a.number : Infinity;
    const nb = typeof b.number === 'number' ? b.number : Infinity;
    if (na !== nb) return na < nb ? -1 : 1;
    const sa = a.name.toLowerCase(), sb = b.name.toLowerCase();
    return sa < sb ? -1 : sa > sb ? 1 : (a.key < b.key ? -1 : a.key > b.key ? 1 : 0);
}

// The list as shown: unplaced first, then placed, each in number order.
function mpOrder(items) {
    const s = items.slice().sort(mpCompare);
    return s.filter(x => !mpIsPlaced(x)).concat(s.filter(mpIsPlaced));
}

function mpMatches(it, q) {
    q = String(q || '').trim().toLowerCase();
    if (!q) return true;
    return [it.name, it.area, it.number === undefined ? '' : String(it.number)].some(v => String(v).toLowerCase().includes(q));
}

function mpCount(items) { return { placed: items.filter(mpIsPlaced).length, total: items.length }; }

// The unplaced item after afterKey in number order, wrapping round; never
// afterKey itself. null when nothing else is unplaced. afterKey null or not
// found: the first unplaced.
function mpNextUnplaced(items, afterKey) {
    const s = items.slice().sort(mpCompare);
    const i = s.findIndex(x => x.key === afterKey);
    for (let n = 1; n <= s.length; n++) {
        const x = s[(i + n + s.length) % s.length];
        if (x.key !== afterKey && !mpIsPlaced(x)) return x.key;
    }
    return null;
}

// What a save or an undo sends: the switch, the position, and for areas
// whether the area has a marker record at all (none: undo removes it).
function mpStateOf(it) {
    const st = { show_on_map: !!it.show_on_map, lat: mpNum(it.lat), lon: mpNum(it.lon) };
    if (it.kind === 'area') st.record = !!it.record;
    return st;
}

function mpActionKind(before, after) {
    if (!mpIsPlaced(after)) return 'remove';
    return mpIsPlaced(before) ? 'move' : 'place';
}

function mpActionText(kind, name) {
    return (kind === 'place' ? 'Placed ' : kind === 'move' ? 'Moved ' : 'Took off the map: ') + name;
}

// The request for a state: { method, path, body }. base: the caller's
// dir-channels prefix ('/api/dir-channels' or '/api/my-agency/dir-channels').
function mpRequest(it, st, base) {
    if (it.kind === 'area') {
        if (st.record === false) return { method: 'POST', path: '/api/dir-areas/remove', body: { name: it.name } };
        return { method: 'POST', path: '/api/dir-areas', body: { name: it.name, lat: st.lat, lon: st.lon, show_on_map: st.show_on_map } };
    }
    return { method: 'PUT', path: base + '/' + encodeURIComponent(it.id) + '/map', body: { show_on_map: st.show_on_map, lat: st.lat, lon: st.lon } };
}

function mpUndoPush(stack, entry) {
    stack.push(entry);
    while (stack.length > MP_UNDO_MAX) stack.shift();
    return stack;
}

// A clicked or dragged point: longitude wrapped into -180..180 (the map
// repeats sideways), both rounded to 6 decimals (about 10 cm).
function mpNormLatLng(lat, lng) {
    const r = v => Math.round(v * 1e6) / 1e6;
    let lon = ((lng + 180) % 360 + 360) % 360 - 180;
    if (lon === -180 && lng > 0) lon = 180;
    return { lat: r(Math.max(-90, Math.min(90, lat))), lon: r(lon) };
}

// "39.83, -98.58" (comma, space or semicolon between) -> { lat, lon } or
// { error }.
function mpParseLatLon(s) {
    const parts = String(s || '').trim().split(/[\s,;]+/).filter(Boolean);
    if (parts.length !== 2) return { error: 'Enter latitude and longitude, for example 39.83, -98.58' };
    const lat = Number(parts[0]), lon = Number(parts[1]);
    if (!isFinite(lat) || !isFinite(lon)) return { error: 'Enter latitude and longitude as decimal degrees, for example 39.83, -98.58' };
    if (lat < -90 || lat > 90 || lon < -180 || lon > 180) return { error: 'Latitude must be -90 to 90 and longitude -180 to 180' };
    return { lat, lon };
}
// END map-place-logic

let mpMap = null;
let mpPins = null;              // L.layerGroup of the current tab's pins
let mpPinByKey = new Map();
let mpTab = 'channels';
let mpSel = null;               // selected item key
let mpUndoStack = [];
let mpBusy = false;
let mpDragging = false;
let mpLeaflet = null;           // Promise: Leaflet loaded
let mpFitted = false;

function mpIsOpen() {
    const o = document.getElementById('mp-overlay');
    return !!o && o.style.display !== 'none';
}

// Leaflet is loaded the first time the view opens: the rest of the
// dashboard does not need it. Same files as the console (web/vendor/leaflet).
function mpEnsureLeaflet() {
    if (typeof L !== 'undefined') return Promise.resolve();
    if (mpLeaflet) return mpLeaflet;
    mpLeaflet = new Promise((resolve, reject) => {
        const css = document.createElement('link');
        css.rel = 'stylesheet';
        css.href = 'vendor/leaflet/leaflet.css';
        document.head.appendChild(css);
        const js = document.createElement('script');
        js.src = 'vendor/leaflet/leaflet.js';
        js.onload = () => resolve();
        js.onerror = () => { mpLeaflet = null; reject(new Error('the map library did not load')); };
        document.head.appendChild(js);
    });
    return mpLeaflet;
}

function mpItems(tab) {
    if ((tab || mpTab) === 'areas') return dirAreas.map(mpAreaItem);
    return dirChannels.filter(d => d.access === 'owner').map(mpChannelItem);
}

function mpFind(key) { return mpItems().find(x => x.key === key) || null; }

function mpMsg(text, type) {
    const el = document.getElementById('mp-msg');
    if (!el) return;
    el.textContent = text || '';
    el.className = 'mp-msg' + (text ? ' mp-msg-' + (type || 'info') : '');
}

// focus: an item key ('c:<id>') to select instead of the first unplaced one.
function mpOpen(focus) {
    const o = document.getElementById('mp-overlay');
    if (!o) return;
    const isSuper = currentRole === 'super_admin';
    if (!isSuper && mpTab === 'areas') mpTab = 'channels';
    o.style.display = 'flex';
    document.body.classList.add('mp-noscroll');
    mpUndoStack = [];
    mpSel = null;
    mpFitted = false;
    mpMsg('Loading...', 'info');
    mpRenderTabs();
    Promise.all([
        Promise.resolve(fetchDirChannels()).catch(() => {}),
        mpEnsureLeaflet().then(mpInitMap)
    ]).then(() => {
        const want = typeof focus === 'string' && mpFind(focus) ? focus : null;
        mpSel = want || mpNextUnplaced(mpItems(), null);
        mpMsg(mpSel ? 'Click the map to place the selected ' + (mpTab === 'areas' ? 'area' : 'channel') + '.' : '', 'info');
        mpRender();
        const f = want && mpFind(want);
        if (f && mpIsPlaced(f) && mpMap) { mpFitted = true; mpMap.setView([f.lat, f.lon], Math.max(mpMap.getZoom(), 12)); }
        else mpFit();
    }).catch(e => {
        mpMsg('The map cannot open: ' + e.message + '. Type positions in a channel\'s Map tab instead.', 'error');
        mpRender();
    });
}

function mpClose() {
    const o = document.getElementById('mp-overlay');
    if (o) o.style.display = 'none';
    document.body.classList.remove('mp-noscroll');
    fetchDirChannels();   // the list and the open panel show the new positions
}

function mpRenderTabs() {
    const isSuper = currentRole === 'super_admin';
    const tabs = document.getElementById('mp-tabs');
    if (tabs) tabs.style.display = isSuper ? '' : 'none';
    document.querySelectorAll('#mp-tabs .mp-tab').forEach(b => b.classList.toggle('active', b.dataset.tab === mpTab));
}

function mpSetTab(tab) {
    if (tab === 'areas' && currentRole !== 'super_admin') return;
    if (tab === mpTab) return;
    mpTab = tab;
    mpSel = mpNextUnplaced(mpItems(), null);
    const box = document.getElementById('mp-search');
    if (box) box.value = '';
    mpMsg('', '');
    mpRenderTabs();
    mpRender();
    mpFitted = false;
    mpFit();
}

// The console's base maps (dispatch.js initMap), same URLs and options.
function mpBaseLayers() {
    return {
        'Dark': L.layerGroup([
            L.tileLayer('https://server.arcgisonline.com/ArcGIS/rest/services/Canvas/World_Dark_Gray_Base/MapServer/tile/{z}/{y}/{x}',
                { maxZoom: 16, attribution: 'Tiles &copy; Esri, HERE, Garmin, &copy; OpenStreetMap contributors' }),
            L.tileLayer('https://server.arcgisonline.com/ArcGIS/rest/services/Canvas/World_Dark_Gray_Reference/MapServer/tile/{z}/{y}/{x}',
                { maxZoom: 16 }),
        ]),
        'Streets': L.tileLayer('https://tile.openstreetmap.org/{z}/{x}/{y}.png',
            { maxZoom: 19, attribution: '&copy; OpenStreetMap contributors', referrerPolicy: 'strict-origin-when-cross-origin' }),
        'Satellite': L.tileLayer('https://server.arcgisonline.com/ArcGIS/rest/services/World_Imagery/MapServer/tile/{z}/{y}/{x}',
            { maxZoom: 19, attribution: 'Imagery &copy; Esri' }),
        'Topo': L.tileLayer('https://{s}.tile.opentopomap.org/{z}/{x}/{y}.png',
            { maxZoom: 17, attribution: '&copy; OpenStreetMap contributors, SRTM | &copy; OpenTopoMap', referrerPolicy: 'strict-origin-when-cross-origin' }),
    };
}

function mpInitMap() {
    if (mpMap) { mpMap.invalidateSize({ pan: false }); return; }
    const view = loadPref('dash.mp.view', null);
    mpMap = L.map('mp-map', { zoomControl: true, attributionControl: true })
        .setView(view ? [view.lat, view.lon] : [39.5, -98.35], view ? view.zoom : 4);
    const layers = mpBaseLayers();
    const base = loadPref('dash.mp.layer', 'Streets');
    (layers[base] || layers.Streets).addTo(mpMap);
    const control = L.control.layers(layers, null, { position: 'topleft' }).addTo(mpMap);
    mpMap.on('baselayerchange', e => savePref('dash.mp.layer', e.name));
    mpMap.on('moveend', () => { const c = mpMap.getCenter(); savePref('dash.mp.view', { lat: c.lat, lon: c.lng, zoom: mpMap.getZoom() }); });
    mpMap.on('click', e => mpMapClick(e.latlng));
    mpPins = L.layerGroup().addTo(mpMap);
    mpLoadCustomLayers(control, layers, base);
    if (typeof ResizeObserver !== 'undefined') {
        new ResizeObserver(() => mpMap.invalidateSize({ pan: false })).observe(document.getElementById('mp-map'));
    }
    setTimeout(() => mpMap.invalidateSize({ pan: false }), 0);
}

// The agency's custom maps from the Maps page, as on the console.
function mpLoadCustomLayers(control, builtIn, savedBase) {
    fetch('/api/dispatch/maps').then(r => r.ok ? r.json() : []).then(list => {
        if (!Array.isArray(list) || !list.length) return;
        const isSuper = currentRole === 'super_admin';
        for (const m of list) {
            if (!m || typeof m.url !== 'string') continue;
            let label = String(m.name || 'Map');
            if (isSuper && m.agency) {
                const a = (dirDirectory || []).find(x => x.id === m.agency);
                label += ' (' + (a ? a.name || a.id : m.agency) + ')';
            }
            if (builtIn[label]) label += ' (custom)';
            const opts = { maxZoom: m.max_zoom || 19, opacity: m.opacity || 1,
                attribution: m.attribution ? escapeHtml(m.attribution) : '', referrerPolicy: 'strict-origin-when-cross-origin' };
            if (m.subdomains) opts.subdomains = m.subdomains;
            const layer = L.tileLayer(m.url, opts);
            const name = escapeHtml(label);   // the layer control shows names as HTML
            if (m.kind === 'overlay') control.addOverlay(layer, name);
            else {
                control.addBaseLayer(layer, name);
                if (name === savedBase && !builtIn[savedBase]) {
                    Object.values(builtIn).forEach(l => mpMap.removeLayer(l));
                    layer.addTo(mpMap);
                }
            }
        }
    }).catch(() => {});
}

function mpFit() {
    if (!mpMap || mpFitted) return;
    const pts = mpItems().filter(mpIsPlaced).map(x => [x.lat, x.lon]);
    if (!pts.length) return;
    mpFitted = true;
    if (pts.length === 1) mpMap.setView(pts[0], Math.max(mpMap.getZoom(), 12));
    else mpMap.fitBounds(L.latLngBounds(pts), { padding: [40, 40], maxZoom: 14 });
}

function mpRender() {
    mpRenderMode();
    mpRenderList();
    mpRenderSelected();
    mpRenderPins();
    const u = document.getElementById('mp-undo');
    if (u) {
        const top = mpUndoStack[mpUndoStack.length - 1];
        u.disabled = !top || mpBusy;
        u.title = top ? 'Undo: ' + mpActionText(top.action, top.name) : 'Nothing to undo';
    }
}

// Called when the page's data is reloaded while the view is open.
function mpRefreshIfOpen() {
    if (!mpIsOpen() || mpBusy || mpDragging) return;
    if (mpSel && !mpFind(mpSel)) mpSel = mpNextUnplaced(mpItems(), null);
    mpRender();
}

// What the marker mode means for this tab, so a save never looks like it
// published something it did not.
function mpRenderMode() {
    const el = document.getElementById('mp-mode');
    if (!el) return;
    const isSuper = currentRole === 'super_admin';
    const msgs = [];
    const warn = [];
    const mode = isSuper && dirMapPlan ? dirMapPlan.marker_mode : '';
    if (mpTab === 'areas') {
        if (mode === 'channels' || mode === 'off') warn.push('Area markers are not published now (Map markers: '
            + (mode === 'off' ? 'off' : 'channel markers only') + '). Positions are saved and used once area markers are switched on.');
        msgs.push('Placing an area switches its marker on.');
    } else {
        const items = mpItems();
        if (mode === 'areas' || mode === 'off' || (!isSuper && items.some(x => x.map_state === 'mode'))) {
            warn.push('Channel markers are not published now: the server admin publishes area markers only, or no markers. '
                + 'Positions are saved and used once channel markers are switched on.');
        }
        if ((isSuper && dirMapPlan && dirMapPlan.capped) || items.some(x => x.map_state === 'capped')) {
            warn.push('More channel markers are switched on than this server allows, so no channel marker is published.');
        }
        msgs.push('Placing a channel switches its map marker on: it goes to TAK at once. ' + DIR_MAP_NOTE);
    }
    el.textContent = '';
    for (const w of warn) {
        const d = document.createElement('div');
        d.className = 'lmr-atak-state lmr-atak-warn';
        d.textContent = w;
        el.appendChild(d);
    }
    for (const m of msgs) {
        const d = document.createElement('div');
        d.className = 'lmr-atak-note';
        d.textContent = m;
        el.appendChild(d);
    }
}

function mpRenderList() {
    const wrap = document.getElementById('mp-list');
    if (!wrap) return;
    const items = mpItems();
    const c = mpCount(items);
    const count = document.getElementById('mp-count');
    if (count) count.textContent = c.placed + ' of ' + c.total + ' placed';
    const box = document.getElementById('mp-search');
    const q = box ? box.value : '';
    const shown = mpOrder(items).filter(x => mpMatches(x, q));
    wrap.textContent = '';
    if (!shown.length) {
        const e = document.createElement('div');
        e.className = 'ma-empty';
        e.textContent = q ? 'Nothing matches.'
            : mpTab === 'areas' ? 'No areas yet: give shared channels an area.' : 'No shared channels your agency owns.';
        wrap.appendChild(e);
        return;
    }
    for (const it of shown.slice(0, DIR_RENDER_MAX)) {
        const row = document.createElement('div');
        row.className = 'mp-row' + (it.key === mpSel ? ' selected' : '') + (mpIsPlaced(it) ? ' placed' : '');
        row.dataset.key = it.key;
        row.setAttribute('role', 'button');
        row.tabIndex = 0;
        row.onclick = () => mpSelect(it.key, true);
        row.onkeydown = e => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); mpSelect(it.key, true); } };
        const dot = document.createElement('span');
        dot.className = 'mp-dot';
        const text = document.createElement('div');
        text.className = 'mp-row-text';
        const name = document.createElement('div');
        name.className = 'mp-row-name';
        name.textContent = it.name;
        const sub = document.createElement('div');
        sub.className = 'mp-row-sub';
        const bits = [];
        if (it.kind === 'channel') {
            bits.push('Channel ' + it.number);
            if (it.area) bits.push(it.area);
        } else {
            bits.push(it.channels ? it.enabled + ' of ' + it.channels + ' channels enabled' : 'no channels');
        }
        bits.push(mpIsPlaced(it) ? 'placed' : (it.lat !== null ? 'off the map (position kept)' : 'not placed'));
        if (it.kind === 'channel' && !it.enabled) bits.push('disabled');
        sub.textContent = bits.join(' · ');
        text.append(name, sub);
        row.append(dot, text);
        wrap.appendChild(row);
    }
    if (shown.length > DIR_RENDER_MAX) {
        const e = document.createElement('div');
        e.className = 'ma-empty';
        e.textContent = (shown.length - DIR_RENDER_MAX) + ' more: search to narrow the list.';
        wrap.appendChild(e);
    }
}

function mpRenderSelected() {
    const el = document.getElementById('mp-selected');
    if (!el) return;
    el.textContent = '';
    const it = mpSel ? mpFind(mpSel) : null;
    const line = document.createElement('div');
    line.className = 'mp-sel-text';
    if (!it) {
        const items = mpItems();
        line.textContent = items.length && !items.some(x => !mpIsPlaced(x))
            ? 'All ' + items.length + ' placed. Click a pin to move it or take it off the map.'
            : 'Pick ' + (mpTab === 'areas' ? 'an area' : 'a channel') + ' in the list, then click the map.';
        el.appendChild(line);
        return;
    }
    const strong = document.createElement('strong');
    strong.textContent = it.name + (it.kind === 'channel' ? ' (' + it.number + ')' : '');
    line.append('Selected: ', strong);
    const hint = document.createElement('div');
    hint.className = 'lmr-atak-note';
    hint.textContent = mpIsPlaced(it)
        ? 'At ' + it.lat.toFixed(5) + ', ' + it.lon.toFixed(5) + '. Click the map or drag the pin to move it.'
        : 'Click the map to place it.';
    el.append(line, hint);
    if (mpIsPlaced(it)) {
        const off = document.createElement('button');
        off.className = 'btn-secondary lmr-atak-save';
        off.textContent = 'Take off map';
        off.onclick = () => mpTakeOff(it.key);
        el.appendChild(off);
    }
}

function mpPinIcon(it, selected) {
    return L.divIcon({ className: '', iconSize: [0, 0],
        html: `<div class="mp-pin${selected ? ' selected' : ''}${it.kind === 'area' ? ' area' : ''}"><div class="mp-pin-dot"></div>`
            + `<div class="mp-pin-label">${escapeHtml(it.name)}</div></div>` });
}

function mpRenderPins() {
    if (!mpMap || !mpPins || mpDragging) return;
    mpPins.clearLayers();
    mpPinByKey = new Map();
    for (const it of mpItems()) {
        if (!mpIsPlaced(it)) continue;
        const sel = it.key === mpSel;
        const m = L.marker([it.lat, it.lon], { icon: mpPinIcon(it, sel), draggable: true, keyboard: false, autoPan: true,
            zIndexOffset: sel ? 1000 : 0, title: it.kind === 'channel' ? it.name + ' (' + it.number + ')' : it.name });
        const key = it.key;
        m.on('click', () => mpSelect(key, false));
        m.on('dragstart', () => { mpDragging = true; });
        m.on('dragend', e => {
            mpDragging = false;
            const p = e.target.getLatLng();
            const cur = mpFind(key);
            if (!cur) { mpRender(); return; }
            const n = mpNormLatLng(p.lat, p.lng);
            const after = { show_on_map: true, lat: n.lat, lon: n.lon };
            if (cur.kind === 'area') after.record = true;
            mpCommit(cur, after, { drag: true });
        });
        m.addTo(mpPins);
        mpPinByKey.set(key, m);
    }
}

function mpSelect(key, pan) {
    mpSel = key;
    mpRender();
    const it = mpFind(key);
    if (pan && it && mpIsPlaced(it) && mpMap) mpMap.panTo([it.lat, it.lon]);
    const row = document.querySelector('#mp-list .mp-row.selected');
    if (row && row.scrollIntoView) row.scrollIntoView({ block: 'nearest' });
}

function mpMapClick(latlng) {
    if (mpBusy) { mpMsg('Still saving the last change...', 'info'); return; }
    const it = mpSel ? mpFind(mpSel) : null;
    if (!it) { mpMsg('Pick ' + (mpTab === 'areas' ? 'an area' : 'a channel') + ' in the list first.', 'info'); return; }
    const n = mpNormLatLng(latlng.lat, latlng.lng);
    const after = { show_on_map: true, lat: n.lat, lon: n.lon };
    if (it.kind === 'area') after.record = true;
    mpCommit(it, after, {});
}

function mpTakeOff(key) {
    if (mpBusy) { mpMsg('Still saving the last change...', 'info'); return; }
    const it = mpFind(key);
    if (!it || !mpIsPlaced(it)) return;
    // The position is kept: the marker is only switched off.
    mpCommit(it, Object.assign(mpStateOf(it), { show_on_map: false }), {});
}

// Show the change on the map before the server answers; mpRender() puts
// every pin back where the data says if the save fails.
function mpShowPending(it, after) {
    if (!mpMap || !mpPins) return;
    const pin = mpPinByKey.get(it.key);
    if (!mpIsPlaced(after)) { if (pin) mpPins.removeLayer(pin); return; }
    if (pin) pin.setLatLng([after.lat, after.lon]);
    else L.marker([after.lat, after.lon], { icon: mpPinIcon(it, true), keyboard: false, opacity: 0.6 }).addTo(mpPins);
}

function mpSend(it, st) {
    const rq = mpRequest(it, st, dirBase());
    return fetch(rq.path, { method: rq.method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(rq.body) })
        .then(r => r.json().catch(() => ({})).then(d => {
            if (!r.ok || !d || d.error) return { ok: false, error: (d && d.error) || ('the server answered ' + r.status) };
            return { ok: true, data: d };
        }))
        .catch(e => ({ ok: false, error: e.message || 'network error' }));
}

// Record a saved state in the page's data (the list, pins and cards read it).
function mpStore(it, st, data) {
    if (it.kind === 'area') {
        const a = dirAreas.find(x => mpAreaItem(x).key === it.key);
        if (!a) return;
        a.show_on_map = st.show_on_map; a.lat = st.lat; a.lon = st.lon; a.record = st.record !== false;
        return;
    }
    const d = dirChannels.find(x => x.id === it.id);
    if (!d) return;
    if (data && data.channel && data.channel.id === it.id) Object.assign(d, data.channel);
    else Object.assign(d, { show_on_map: st.show_on_map, lat: st.lat, lon: st.lon });
    delete lmrAtakDrafts['dir:' + it.id];   // a half-typed card position would hide the new one
}

// Save one item's new state. opts.undo: restoring a previous state (no new
// undo entry, no auto-advance). opts.drag: a pin was dragged (the selection
// stays). Otherwise a placement or a move by click moves on to the next
// unplaced item; taking a marker off keeps it selected.
function mpCommit(it, after, opts) {
    if (mpBusy) { mpMsg('Still saving the last change...', 'info'); mpRender(); return Promise.resolve(false); }
    const before = mpStateOf(it);
    const action = opts.undo ? opts.undo.action : mpActionKind(before, after);
    mpBusy = true;
    mpShowPending(it, after);
    mpMsg('Saving...', 'info');
    const u = document.getElementById('mp-undo');
    if (u) u.disabled = true;
    return mpSend(it, after).then(res => {
        mpBusy = false;
        if (!res.ok) {
            mpMsg((opts.undo ? 'Undo failed: ' : 'Not saved: ') + res.error, 'error');
            mpRender();   // the pin goes back
            return false;
        }
        mpStore(it, after, res.data);
        if (opts.undo) {
            mpSel = it.key;
            mpMsg('Undone: ' + mpActionText(action, it.name), 'success');
        } else {
            mpUndoPush(mpUndoStack, { key: it.key, kind: it.kind, id: it.id, name: it.name, action, before, after });
            let text = mpActionText(action, it.name);
            if (action !== 'remove' && !opts.drag) {
                const next = mpNextUnplaced(mpItems(), it.key);
                mpSel = next;
                const n = next ? mpFind(next) : null;
                text += n ? '. Next: ' + n.name : '. Everything is placed.';
            }
            mpMsg(text, 'success');
        }
        mpRender();
        if (mpSel) {
            const row = document.querySelector('#mp-list .mp-row.selected');
            if (row && row.scrollIntoView) row.scrollIntoView({ block: 'nearest' });
        }
        return true;
    });
}

function mpUndo() {
    if (mpBusy) { mpMsg('Still saving the last change...', 'info'); return; }
    const top = mpUndoStack[mpUndoStack.length - 1];
    if (!top) return;
    const items = mpItems(top.kind === 'area' ? 'areas' : 'channels');
    const it = items.find(x => x.key === top.key);
    if (!it) { mpUndoStack.pop(); mpMsg('Cannot undo: ' + top.name + ' no longer exists.', 'error'); mpRender(); return; }
    if (top.kind !== (mpTab === 'areas' ? 'area' : 'channel')) {
        mpTab = top.kind === 'area' ? 'areas' : 'channels';
        mpRenderTabs();
    }
    mpUndoStack.pop();
    mpCommit(it, top.before, { undo: top }).then(ok => { if (!ok) { mpUndoStack.push(top); mpRender(); } });
}

function mpGoto() {
    const box = document.getElementById('mp-goto');
    const p = mpParseLatLon(box ? box.value : '');
    if (p.error) { mpMsg(p.error, 'error'); return; }
    if (!mpMap) return;
    mpMap.setView([p.lat, p.lon], Math.max(mpMap.getZoom(), 12), { animate: false });
    mpMsg('Map centred on ' + p.lat + ', ' + p.lon + '.', 'info');
}

document.addEventListener('keydown', e => {
    if (!mpIsOpen()) return;
    const typing = e.target && /^(INPUT|TEXTAREA|SELECT)$/.test(e.target.tagName);
    if (e.key === 'Escape') { mpClose(); return; }
    if (!typing && (e.ctrlKey || e.metaKey) && !e.shiftKey && (e.key === 'z' || e.key === 'Z')) { e.preventDefault(); mpUndo(); }
});

// --- Channel images (server channel_images.go) --------------------------------
// A thumbnail with Upload and Remove, for a talkgroup, the agency logo, a
// shared channel, an LMR bridge or a Zello channel. Every check is the
// server's: this only picks the file and shows the result.

const CHIMG_ID = /^[0-9a-f]{32}$/;

// chImgControl renders the control. target: {kind, agency_id, channel, id,
// zello_channel}. fallback: the image shown faintly when the channel has none
// of its own (the agency logo).
function chImgControl(target, imageId, label, fallback) {
    const t = escapeAttr(JSON.stringify(target));
    const own = CHIMG_ID.test(imageId || '') ? imageId : '';
    const fb = !own && CHIMG_ID.test(fallback || '') ? fallback : '';
    const show = own || fb;
    const thumb = show
        ? `<img class="chimg-thumb${own ? '' : ' chimg-fallback'}" src="/api/channel-image/${show}" width="28" height="28" loading="lazy"
               alt="${escapeAttr((label || 'Channel') + (own ? ' image' : ': agency logo'))}" title="${own ? 'This channel\'s image' : 'No image of its own: the agency logo is used'}">`
        : '<span class="chimg-thumb chimg-none" title="No image"></span>';
    return `<span class="chimg" data-target="${t}">${thumb}
        <button type="button" class="btn-action" onclick="chImgPick(this)">Upload</button>
        ${own ? '<button type="button" class="btn-action delete" onclick="chImgRemove(this)">Remove</button>' : ''}</span>`;
}

function chImgTarget(btn) {
    try { return JSON.parse(btn.closest('.chimg').dataset.target); } catch (_) { return null; }
}

function chImgStatusBox() {
    const ids = { 'page-channels': 'channels-status', 'page-shared-channels': 'dir-status',
                  'page-lmr-bridges': 'lmr-status',
                  'page-zello-bridges': 'zello-bridges-status' };
    for (const [page, box] of Object.entries(ids)) {
        const el = document.getElementById(page);
        if (page === 'page-shared-channels' && el && el.classList.contains('active')) return dirStatusId();
        if (el && el.classList.contains('active') && document.getElementById(box)) return box;
    }
    return 'channels-status';
}

function chImgRefresh() {
    const active = id => { const el = document.getElementById(id); return el && el.classList.contains('active'); };
    const isSuper = currentRole === 'super_admin';
    if (active('page-channels')) fetchAgencyChannels();
    if (active('page-shared-channels')) fetchDirChannels();
    if (active('page-lmr-bridges')) { if (isSuper) fetchLmrBridges(); else fetchAgencyLmrBridges(); }
    if (active('page-zello-bridges')) { if (isSuper) fetchZelloBridges(); else fetchAgencyZelloBridges(); }
}

function chImgPick(btn) {
    const target = chImgTarget(btn);
    if (!target) return;
    const input = document.createElement('input');
    input.type = 'file';
    input.accept = 'image/png,image/jpeg';
    input.onchange = () => {
        const file = input.files && input.files[0];
        if (!file) return;
        if (file.size > 2 * 1024 * 1024) { showStatus(chImgStatusBox(), 'The image must be at most 2 MB', 'error'); return; }
        const form = new FormData();
        for (const [k, v] of Object.entries(target)) form.append(k, String(v));
        form.append('image', file);
        fetch('/api/channel-images', { method: 'POST', body: form })
            .then(r => r.json().then(d => ({ ok: r.ok, d })).catch(() => ({ ok: false, d: { error: 'HTTP ' + r.status } })))
            .then(({ ok, d }) => {
                if (!ok || d.error) { showStatus(chImgStatusBox(), d.error || 'Upload failed', 'error'); return; }
                showStatus(chImgStatusBox(), 'Image saved: phones and consoles pick it up', 'success');
                chImgRefresh();
            })
            .catch(err => showStatus(chImgStatusBox(), 'Upload failed: ' + err.message, 'error'));
    };
    input.click();
}

function chImgRemove(btn) {
    const target = chImgTarget(btn);
    if (!target) return;
    fetch('/api/channel-images/remove', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(target) })
        .then(r => r.json())
        .then(d => {
            if (d.error) { showStatus(chImgStatusBox(), d.error, 'error'); return; }
            showStatus(chImgStatusBox(), 'Image removed', 'success');
            chImgRefresh();
        })
        .catch(err => showStatus(chImgStatusBox(), 'Failed: ' + err.message, 'error'));
}
