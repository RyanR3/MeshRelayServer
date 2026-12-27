// MeshRelay Command — dispatch console
//
// Layout: channels/units (left), map + radio log (center), transmit /
// emergencies / now talking (right). Server messages: see dispatch_audio.go
// (audio, floor) and dispatch_command.go (directory, locations, talk activity,
// emergencies) in the server source.

let ws = null;
let wsReconnectTimer = null;
// Why the server closed the console: 'superseded' (opened in another tab or
// window: this one stays closed) or 'session' (signed out or changed).
let wsClosedFor = '';
let currentAgency = '';         // '' = super admin (every agency)
let currentUsername = '';
let volumeLevel = 1.0;
let vizCtx = null;
let vizAnimId = null;

let directory = { agencies: [], channels: [] };
let units = [];                 // field units (consoles filtered out)
let takUnits = [];              // TAK users from the agency's TAK Server (tak.go)
let txKey = loadPref('cmd.tx', '');            // "agency:channel" we transmit on
// Talking to one unit instead of the channel ("Talk to unit", server
// dispatch_direct.go): { agency, user }, or null. Not saved: after a reload
// the console talks on its channel again.
let directTarget = null;
const monitored = new Set(loadPref('cmd.monitor', []));
// Agency groups start closed; this remembers the ones the dispatcher opened.
const expandedAgencies = new Set(loadPref('cmd.expanded', []));
// Shared channels this console keeps (ids). Saved here like the rest of the
// layout; on every connect the server keeps only those it may still see
// (server dispatch_shared.go) and answers "shared_kept".
let sharedKept = loadPref('cmd.shared', []).filter(x => typeof x === 'string').slice(0, 50);
let sharedMax = 50;

const talkState = new Map();    // "agency|channel|user" -> { agency, channel, user, start, last, entry }
const radioLog = [];            // newest first
const emergencies = new Map();  // "agency|user" -> { agency, channel, user, at, active, acked, lat, lon }
const MAX_LOG = 300, KEEP_AUDIO = 40, TALK_GAP_MS = 1500;

// ─── Prefs / helpers ───────────────────────────────────────────────────────

// Warning triangle for emergencies (inline SVG, takes the text colour; no emoji).
const WARN_ICON = '<svg class="warn-icon" viewBox="0 0 24 24" aria-hidden="true"><path fill="currentColor" d="M1 21h22L12 2 1 21zm12-3h-2v-2h2v2zm0-4h-2v-4h2v4z"/></svg>';

function loadPref(key, fallback) {
    try { const v = localStorage.getItem(key); return v === null ? fallback : JSON.parse(v); } catch (_) { return fallback; }
}
function savePref(key, value) { try { localStorage.setItem(key, JSON.stringify(value)); } catch (_) {} }

const chKey = (agency, ch) => `${agency}:${ch}`;
const splitKey = (k) => { const i = k.lastIndexOf(':'); const tail = k.slice(i + 1); return [k.slice(0, i), tail === 'all' ? 'all' : parseInt(tail, 10)]; };
const isAllCall = (k) => !!k && k.endsWith(':all');
function txAgency() { return txKey ? splitKey(txKey)[0] : currentAgency; }

function agencyName(id) {
    const a = directory.agencies.find(x => x.id === id);
    return a ? a.name : id;
}
const AGENCY_COLORS = ['#3B82F6', '#22C55E', '#F59E0B', '#EC4899', '#14B8A6', '#58A6FF', '#F97316', '#84CC16', '#06B6D4', '#EAB308'];
function agencyColor(id) {
    const i = directory.agencies.findIndex(x => x.id === id);
    if (i >= 0) return AGENCY_COLORS[i % AGENCY_COLORS.length];
    let h = 0; for (const c of id || '') h = (h * 31 + c.charCodeAt(0)) | 0;
    return AGENCY_COLORS[Math.abs(h) % AGENCY_COLORS.length];
}
// The phone app's channel colours (res/values/colors.xml channel_1..10): a
// talkgroup gets colour (number % 10); bridge / mutual-aid rows use channel_1,
// as on the phone.
const APP_CHANNEL_COLORS = ['#4CAF50', '#2196F3', '#FFC107', '#FF5722', '#9C27B0',
                            '#00BCD4', '#E91E63', '#8BC34A', '#FF9800', '#3F51B5'];
function channelColor(c) {
    return c.kind === 'talkgroup' ? APP_CHANNEL_COLORS[c.channel % APP_CHANNEL_COLORS.length] : APP_CHANNEL_COLORS[0];
}

function channelInfo(agency, ch) {
    return directory.channels.find(c => c.agency === agency && c.channel === ch);
}
function channelLabel(agency, ch) {
    if (ch === 'all') return 'All Call';
    if (typeof ch === 'number' && ch < 0) return 'TAK';
    // Names come from the agency (dashboard → Channels), the same on every
    // phone and console; there is no per-console renaming.
    const c = channelInfo(agency, ch);
    if (c) return c.name;
    return ch < 50 ? `Channel ${ch + 1}` : `Channel ${ch}`;
}
function unitLabel(agency, user) {
    // A shared-channel row ('' agency on a super admin console) already
    // names the talker's agency in the callsign the server sends.
    return (agency && !currentAgency && directory.agencies.length > 1) ? `${user} (${agencyName(agency)})` : user;
}
// " · Agency" after a channel on a super admin console; nothing for a
// shared-channel row, which belongs to no agency there.
function agencySuffix(agency) {
    return (!currentAgency && agency && directory.agencies.length > 1) ? ' · ' + agencyName(agency) : '';
}
function isSharedRow(c) { return !!c && c.kind === 'shared'; }
// A channel's image (server channel_images.go): the id is checked before it
// goes into the URL; a fixed-size <img>, never a CSS url().
const CHIMG_ID = /^[0-9a-f]{32}$/;
function chIcon(c) {
    if (!c || !CHIMG_ID.test(c.image || '')) return '';
    return `<img class="ch-icon" src="/api/channel-image/${c.image}" width="18" height="18" loading="lazy" alt="${escHtml((c.name || 'Channel') + ' image')}">`;
}
// "Shared · <area>" like the phone.
function sharedSub(c) { return c.area ? `Shared · ${c.area}` : 'Shared'; }
// A shared channel with an LMR radio linked into it (server lmr_shared_link.go).
function radioTitle(c) {
    return c.radio_tx ? 'A radio is linked to this channel: you hear its traffic, and your talk here also goes out over the radio'
        : 'A radio is linked to this channel: you hear its traffic; your talk here does not go out over the radio';
}
function radioTag(c) {
    return c.radio ? `<span class="ch-kind ch-radio" title="${escAttr(radioTitle(c))}">radio</span>` : '';
}
// Phones that would hear talk on this row now (server channel_counts.go):
// a quiet " · N listening", plus a radio when a gateway or Zello is on it.
// Nothing from an older server.
function listeningText(c) {
    if (typeof c.listening !== 'number') return '';
    const n = Math.max(0, Math.floor(c.listening));
    return ` · <span class="ch-heard" title="Phones that would hear talk on this channel now">${escHtml(String(n))} listening${c.listen_radio ? ' + radio' : ''}</span>`;
}
function fmtTime(t) { return new Date(t).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' }); }
function fmtDur(ms) { const s = Math.max(1, Math.round(ms / 1000)); return s < 60 ? `${s}s` : `${Math.floor(s / 60)}m ${s % 60}s`; }
function ago(t) {
    const s = Math.round((Date.now() - t) / 1000);
    if (s < 60) return `${s}s ago`;
    if (s < 3600) return `${Math.round(s / 60)}m ago`;
    return `${Math.round(s / 3600)}h ago`;
}

// ─── Startup ───────────────────────────────────────────────────────────────

window.addEventListener('DOMContentLoaded', () => {
    vizCtx = document.getElementById('audio-visualizer').getContext('2d');
    clearViz();
    initMap();
    const p = loadPref('cmd.ui', {});
    document.getElementById('map-follow').checked = !!p.follow;
    document.getElementById('map-labels').checked = p.labels !== false;
    document.getElementById('channels-active-only').checked = loadPref('cmd.inUse', true);
    tickClock(); setInterval(tickClock, 1000);
    setInterval(sweepTalk, 300);
    setInterval(() => { renderUnits(); renderMarkers(); renderEmergencies(); renderEmergencyBanner(); }, 15000);
    checkSession();
    unlockAudioOnGesture();
});

function saveUiPrefs() {
    savePref('cmd.ui', {
        follow: document.getElementById('map-follow').checked,
        labels: document.getElementById('map-labels').checked,
    });
}

function tickClock() {
    const d = new Date();
    document.getElementById('clock-local').textContent = d.toLocaleTimeString([], { hour12: false });
    document.getElementById('clock-date').textContent = d.toLocaleDateString([], { weekday: 'short', month: 'short', day: 'numeric' });
}

async function checkSession() {
    try {
        const r = await fetch('/api/session', { credentials: 'same-origin' });
        const data = await r.json();
        if (!r.ok || !['dispatch', 'agency_admin', 'super_admin'].includes(data.role)) {
            window.location.href = '/login.html?next=/command';
            return;
        }
        // The server refuses the console (its WebSocket, the map files) until
        // a forced password change is done; the dashboard shows that form.
        if (data.must_change_password) {
            window.location.replace('/');
            return;
        }
        currentAgency = data.agency_id || '';
        currentUsername = data.username || '';
        document.getElementById('dispatch-agency-label').textContent = currentAgency ? '' : 'All agencies';
        document.getElementById('dispatch-user-label').textContent = currentUsername;
        if (currentAgency && txKey && splitKey(txKey)[0] !== currentAgency) txKey = '';
        connectDispatchWS();
        requestMic();
    } catch (e) {
        window.location.href = '/login.html?next=/command';
    }
}

// ─── WebSocket ─────────────────────────────────────────────────────────────

function connectDispatchWS() {
    if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) return;
    if (ws) { try { ws.onopen = ws.onclose = ws.onerror = ws.onmessage = null; ws.close(); } catch (_) {} }

    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    ws = new WebSocket(`${proto}//${location.host}/ws/dispatch`);
    ws.binaryType = 'arraybuffer';
    setWsStatus('connecting');

    ws.onopen = () => {
        setWsStatus('connected');
        if (wsReconnectTimer) { clearTimeout(wsReconnectTimer); wsReconnectTimer = null; }
        sendTuning();
    };
    ws.onclose = () => {
        stopPTT();
        if (wsReconnectTimer) clearTimeout(wsReconnectTimer);
        if (wsClosedFor === 'superseded') { setWsStatus('superseded'); return; }   // the other tab has it now
        if (wsClosedFor === 'session') { window.location.href = '/login.html?next=/command'; return; }
        setWsStatus('error');
        wsReconnectTimer = setTimeout(connectDispatchWS, 3000);
    };
    ws.onerror = () => setWsStatus('error');
    ws.onmessage = (e) => {
        if (e.data instanceof ArrayBuffer) {
            if (!e.data.byteLength) return;
            const t = new Uint8Array(e.data, 0, 1)[0];
            if (t === FRAME_AUDIO_OUT) onAudioFrame(e.data);
            else if (t === FRAME_DIRECT_OUT) onDirectFrame(e.data);
            else onControlPacket(e.data);
            return;
        }
        let msg;
        try { msg = JSON.parse(e.data); } catch (_) { return; }
        if (msg.type === 'closed') { wsClosedFor = msg.reason || ''; return; }
        if (msg.type === 'update') onUpdate(msg.data || {});
        else if (msg.type === 'talk') noteTalk(msg.agency, msg.channel, msg.user, false);
        else if (msg.type === 'emergency') handleEmergency(msg);
        else if (msg.type === 'status') onStatus(msg);
        else if (msg.type === 'message') onMessage(msg, true);
        else if (msg.type === 'messages') { messages.length = 0; (msg.list || []).forEach(m => onMessage(m, false)); markVisibleMessagesRead(); renderMessages(); }
        else if (msg.type === 'message_read') onMessageRead(msg.id);
        else if (msg.type === 'recording') onRecording(msg);
        else if (msg.type === 'transcript') onTranscript(msg);
        else if (msg.type === 'shared_kept') onSharedKept(msg);
        else if (msg.type === 'shared_removed') onSharedRemoved(msg);
        else if (msg.type === 'direct') onDirectAnswer(msg);
        else if (msg.type === 'direct_end') onDirectEnd(msg);
        else if (msg.type === 'direct_unplayable') onDirectUnplayable(msg);
        else if (msg.type === 'refused') onRefused(msg);
    };
}

function setWsStatus(state) {
    const el = document.getElementById('dispatch-ws-status');
    el.className = 'ws-status ws-' + state;
    el.textContent = state === 'connected' ? 'Connected' : state === 'connecting' ? 'Connecting…'
        : state === 'superseded' ? 'Opened in another tab' : 'Disconnected';
    if (state === 'superseded') {
        el.className = 'ws-status ws-error';
        el.title = 'This console was opened in another tab or window. Reload this page to use it here.';
    }
}

function sendTuning() {
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    ws.send(JSON.stringify({ type: 'shared_keep', ids: sharedKept }));
    if (txKey) {
        const [agency, channel] = splitKey(txKey);
        if (channel === 'all') ws.send(JSON.stringify({ type: 'channel', channel: 0, agency, allcall: true }));
        else ws.send(JSON.stringify({ type: 'channel', channel, agency }));
    }
    // After the channel: a channel change ends direct talk on the server.
    if (directTarget) ws.send(JSON.stringify({ type: 'direct', agency: directTarget.agency, user: directTarget.user }));
    ws.send(JSON.stringify({ type: 'monitor', keys: [...monitored] }));
}

function onUpdate(data) {
    directory = { agencies: data.agencies || [], channels: data.channels || [] };
    units = (data.clients || []).filter(c => !c.console);
    takUnits = data.tak_units || [];
    if (directTarget) {
        const u = units.find(x => x.agency_id === directTarget.agency && x.username === directTarget.user);
        if (!u || !u.direct) endDirectTalk(`${directTarget.user} went offline.`);
    }
    if (!txKey && directory.channels.length) {
        const first = directory.channels.find(c => c.kind !== 'emergency' && (!currentAgency || c.agency === currentAgency))
            || directory.channels.find(c => c.kind !== 'emergency') || directory.channels[0];
        selectTx(first.agency, first.channel);
    }
    if (!currentAgency) document.getElementById('dispatch-agency-label').textContent = `All agencies (${directory.agencies.length})`;
    else document.getElementById('dispatch-agency-label').textContent = agencyName(currentAgency);
    renderChannels(); renderUnits(); renderMarkers(); renderTxPanel(); renderHeader(); renderMsgTargets();
    renderEmergencies();       // a unit's Body cam button on its emergency row
    bodycamUnitsChanged();
    bcAutoOpen();
}

// ─── Channels ──────────────────────────────────────────────────────────────

// The EMERGENCY channel (server emergency_channel.go): always heard, nobody
// transmits on it — only a unit with an active emergency is put on it.
const EMERGENCY_CHANNEL = 99;

function selectTx(agency, channel) {
    if (Number(channel) === EMERGENCY_CHANNEL) {
        flashMessage('The emergency channel is listen-only. It is always heard here.');
        return;
    }
    const key = chKey(agency, channel);
    if (currentAgency && agency !== currentAgency) return;
    if (directTarget) talkOnChannelAgain();   // "Talk on channel" while talking to a unit
    if (key === txKey) return;
    stopPTT();
    txKey = key;
    savePref('cmd.tx', txKey);
    sendTuning();
    renderChannels(); renderTxPanel();
}

function toggleMonitor(agency, channel, ev) {
    if (ev) ev.stopPropagation();
    const key = chKey(agency, channel);
    if (monitored.has(key)) monitored.delete(key); else monitored.add(key);
    savePref('cmd.monitor', [...monitored]);
    sendTuning();
    renderChannels();
}

function toggleAgency(id) {
    if (expandedAgencies.has(id)) expandedAgencies.delete(id); else expandedAgencies.add(id);
    savePref('cmd.expanded', [...expandedAgencies]);
    renderChannels();
}

function talkersOn(agency, channel) {
    const out = [];
    for (const t of talkState.values()) if (t.agency === agency && t.channel === channel) out.push(t.user);
    return out;
}

function renderChannels() {
    const tree = document.getElementById('channel-tree');
    if (!tree) return;
    const q = (document.getElementById('channel-search').value || '').toLowerCase();
    const activeOnly = document.getElementById('channels-active-only').checked;
    let html = '';
    for (const a of directory.agencies) {
        const rows = directory.channels.filter(c => c.agency === a.id && !isSharedRow(c)).filter(c => {
            const key = chKey(c.agency, c.channel);
            const label = channelLabel(c.agency, c.channel).toLowerCase();
            if (q && !label.includes(q) && !a.name.toLowerCase().includes(q)) return false;
            if (activeOnly && !(c.units > 0 || talkersOn(c.agency, c.channel).length || key === txKey || monitored.has(key))) return false;
            return true;
        });
        if (!rows.length && (q || !activeOnly)) continue;   // keep the agency (and All Call) when merely quiet
        const total = rows.reduce((n, c) => n + c.units, 0);
        const collapsed = !expandedAgencies.has(a.id) && !q;   // a search opens every group
        html += `<div class="agency-group">
            <div class="agency-head" onclick="toggleAgency('${escAttr(a.id)}')">
                <span>${collapsed ? '▸' : '▾'}</span><span class="agency-swatch" style="background:${agencyColor(a.id)}"></span>
                ${escHtml(a.name)}<span class="count">${total} on</span></div>`;
        if (!collapsed) {
            const allKey = chKey(a.id, 'all');
            html += `<div class="ch-row allcall${allKey === txKey ? ' tx' : ''}" onclick="selectTx('${escAttr(a.id)}', 'all')" title="Transmit on every talkgroup of ${escAttr(a.name)}">
                <div class="ch-name">📢 All Call${allKey === txKey ? '<span class="ch-tx-tag">TX</span>' : ''}</div><span></span><span></span>
                <div class="ch-sub">Every talkgroup at once</div></div>`;
            if (!rows.length) html += '<div class="list-hint" style="padding:6px 8px">No channels in use — untick "In use" to see all.</div>';
            for (const c of rows) {
                const key = chKey(c.agency, c.channel);
                const talking = talkersOn(c.agency, c.channel);
                if (c.kind === 'emergency') {
                    html += `<div class="ch-row emergency-ch${talking.length ? ' talking' : ''}" title="Listen-only. Always heard. A unit with an active emergency talks here.">
                        <div class="ch-name">${WARN_ICON}${escHtml(c.name)}<span class="ch-kind">listen only</span></div>
                        <span></span><span></span>
                        <div class="ch-sub">${talking.length ? `<span class="talker">● ${escHtml(talking.join(', '))}</span>` : 'Always heard'}</div>
                    </div>`;
                    continue;
                }
                const kind = c.kind !== 'talkgroup' ? `<span class="ch-kind">${escHtml(c.kind.replace('_', ' '))}</span>` : '';
                const sub = talking.length
                    ? `<span class="talker">● ${escHtml(talking.join(', '))}</span>`
                    : `${c.units} unit${c.units === 1 ? '' : 's'}${listeningText(c)}${monitored.has(key) ? ' · monitoring' : ''}`;
                html += `<div class="ch-row${key === txKey ? ' tx' : ''}${talking.length ? ' talking' : ''}" style="--ch:${channelColor(c)}"
                        onclick="selectTx('${escAttr(c.agency)}', ${c.channel})" title="Click to transmit here">
                    <div class="ch-name">${chIcon(c)}${escHtml(channelLabel(c.agency, c.channel))}${kind}${key === txKey ? '<span class="ch-tx-tag">TX</span>' : ''}</div>
                    <span class="ch-units">${c.units}</span>
                    <button class="ch-mon${monitored.has(key) ? ' on' : ''}" title="Monitor (listen)" onclick="toggleMonitor('${escAttr(c.agency)}', ${c.channel}, event)">🔈</button>
                    <div class="ch-sub">${sub}</div>
                </div>`;
            }
        }
        html += '</div>';
    }
    tree.innerHTML = renderSharedGroup(q) + (html || '<div class="empty-small">No channels</div>');
}

// The console's kept shared channels, in their own group above the agencies.
function renderSharedGroup(q) {
    const rows = directory.channels.filter(isSharedRow).filter(c => !q
        || c.name.toLowerCase().includes(q) || (c.area || '').toLowerCase().includes(q));
    const collapsed = !expandedAgencies.has('\u0000shared') && !q;
    let html = `<div class="agency-group shared-group">
        <div class="agency-head" onclick="toggleAgency('\\u0000shared')">
            <span>${collapsed ? '▸' : '▾'}</span><span class="agency-swatch shared-swatch"></span>
            Shared channels<span class="count">${sharedKept.length}/${sharedMax}</span>
            <button class="mini-btn shared-find" onclick="event.stopPropagation(); openSharedPicker()" title="Find shared channels and add them to this console">Find</button></div>`;
    if (!collapsed) {
        if (!rows.length) html += `<div class="list-hint" style="padding:6px 8px">${sharedKept.length ? 'No kept shared channel matches.' : 'None kept. Use Find to add shared channels.'}</div>`;
        for (const c of rows) {
            const key = chKey(c.agency, c.channel);
            const talking = talkersOn(c.agency, c.channel);
            const listenOnly = c.can_talk === false;
            const sub = talking.length
                ? `<span class="talker">● ${escHtml(talking.join(', '))}</span>`
                : `${escHtml(sharedSub(c))}${listeningText(c)}${monitored.has(key) ? ' · monitoring' : ''}`;
            html += `<div class="ch-row shared-ch${key === txKey ? ' tx' : ''}${talking.length ? ' talking' : ''}" style="--ch:${channelColor(c)}"
                    onclick="selectTx('${escAttr(c.agency)}', ${c.channel})" title="${listenOnly ? 'Listen only: this console may not talk here' : 'Click to transmit here'}">
                <div class="ch-name">${chIcon(c)}${escHtml(c.name)}<span class="ch-kind">shared</span>${radioTag(c)}${listenOnly ? '<span class="ch-kind ch-listen">listen only</span>' : ''}${key === txKey ? '<span class="ch-tx-tag">TX</span>' : ''}</div>
                <span class="ch-units">${c.units}</span>
                <button class="ch-mon${monitored.has(key) ? ' on' : ''}" title="Monitor (listen)" onclick="toggleMonitor('${escAttr(c.agency)}', ${c.channel}, event)">🔈</button>
                <div class="ch-sub">${sub}</div>
            </div>`;
        }
    }
    return html + '</div>';
}

// ─── Shared channels: keep list + picker ───────────────────────────────────

function saveSharedKept() { savePref('cmd.shared', sharedKept); }

// The server's answer to "shared_keep": the ids it kept (it drops any this
// console may no longer see, and any past the limit).
function onSharedKept(m) {
    sharedKept = (m.ids || []).slice();
    if (m.max) sharedMax = m.max;
    saveSharedKept();
    renderSharedPicker();
    renderChannels();
}

// A kept channel went away for this console (disabled, deleted, or no longer
// shared with its agency). The server already stopped its audio.
function onSharedRemoved(m) {
    sharedKept = sharedKept.filter(id => id !== m.id);
    saveSharedKept();
    const key = chKey(currentAgency, m.channel);
    directory.channels = directory.channels.filter(c => !(isSharedRow(c) && c.channel === m.channel));
    if (monitored.delete(key)) savePref('cmd.monitor', [...monitored]);
    if (txKey === key) { stopPTT(); txKey = ''; savePref('cmd.tx', txKey); }
    flashMessage(`Shared channel "${m.name || m.channel}" is no longer available to this console.`);
    renderChannels(); renderTxPanel(); renderMsgTargets();
}

function keepShared(id, on) {
    if (on && !sharedKept.includes(id)) {
        if (sharedKept.length >= sharedMax) { alert(`This console keeps at most ${sharedMax} shared channels. Remove one first.`); return; }
        sharedKept.push(id);
    } else if (!on) {
        sharedKept = sharedKept.filter(x => x !== id);
        const c = directory.channels.find(x => isSharedRow(x) && x.id === id);
        if (c) {
            const key = chKey(c.agency, c.channel);
            if (monitored.delete(key)) savePref('cmd.monitor', [...monitored]);
            if (txKey === key) { stopPTT(); txKey = ''; savePref('cmd.tx', txKey); renderTxPanel(); }
            directory.channels = directory.channels.filter(x => x !== c);
        }
    }
    saveSharedKept();
    sendTuning();   // the server answers with the list it kept
    renderSharedPicker();
    renderChannels();
}

const picker = { q: '', items: [], total: 0, loading: false, timer: null, seq: 0 };

function openSharedPicker() {
    document.getElementById('shared-picker').style.display = 'flex';
    const input = document.getElementById('shared-search');
    input.value = picker.q;
    input.focus();
    searchShared(true);
}
function closeSharedPicker() { document.getElementById('shared-picker').style.display = 'none'; }

function onSharedSearchInput() {
    if (picker.timer) clearTimeout(picker.timer);
    picker.timer = setTimeout(() => searchShared(true), 300);   // the server rate-limits searches
}

// One page from the server (it applies the visibility rule and the search).
async function searchShared(fresh) {
    picker.q = document.getElementById('shared-search').value.trim();
    if (fresh) { picker.items = []; picker.total = 0; }
    const seq = ++picker.seq;
    picker.loading = true;
    renderSharedPicker();
    const params = new URLSearchParams({ q: picker.q, offset: picker.items.length, limit: 50 });
    let note = '';
    try {
        const r = await fetch('/api/dispatch/shared-channels?' + params.toString(), { credentials: 'same-origin' });
        const data = await r.json().catch(() => ({}));
        if (seq !== picker.seq) return;   // a newer search is under way
        if (r.ok) {
            picker.items = picker.items.concat(data.items || []);
            picker.total = data.total || 0;
            if (data.max_kept) sharedMax = data.max_kept;
        } else note = data.error || `Search failed (HTTP ${r.status})`;
    } catch (_) { if (seq === picker.seq) note = 'Search failed'; }
    if (seq !== picker.seq) return;
    picker.loading = false;
    renderSharedPicker(note);
}

function renderSharedPicker(note) {
    const list = document.getElementById('shared-results');
    if (!list || document.getElementById('shared-picker').style.display === 'none') return;
    document.getElementById('shared-kept-count').textContent = `${sharedKept.length} of ${sharedMax} kept`;
    const full = sharedKept.length >= sharedMax;
    list.textContent = '';
    for (const e of picker.items) {
        const kept = sharedKept.includes(e.id);
        const row = document.createElement('div');
        row.className = 'shared-item' + (kept ? ' kept' : '');
        const main = document.createElement('div');
        main.className = 'shared-item-main';
        const name = document.createElement('div');
        name.className = 'shared-item-name';
        if (CHIMG_ID.test(e.image || '')) {
            const icon = document.createElement('img');
            icon.className = 'ch-icon';
            icon.width = 18; icon.height = 18; icon.loading = 'lazy';
            icon.alt = e.name + ' image';
            icon.src = '/api/channel-image/' + e.image;
            name.appendChild(icon);
        }
        name.appendChild(document.createTextNode(e.name));
        if (!e.can_talk) {
            const tag = document.createElement('span');
            tag.className = 'ch-kind ch-listen';
            tag.textContent = 'listen only';
            name.appendChild(tag);
        }
        if (e.radio) {
            // An LMR radio is linked into this shared channel.
            const tag = document.createElement('span');
            tag.className = 'ch-kind ch-radio';
            tag.textContent = 'radio';
            tag.title = radioTitle(e);
            name.appendChild(tag);
        }
        const sub = document.createElement('div');
        sub.className = 'shared-item-sub';
        sub.textContent = [e.area ? `Shared · ${e.area}` : 'Shared', e.service, e.owner].filter(Boolean).join(' · ');
        main.append(name, sub);
        const btn = document.createElement('button');
        btn.className = 'mini-btn' + (kept ? '' : ' shared-add');
        btn.textContent = kept ? 'Remove' : 'Add';
        btn.disabled = !kept && full;
        btn.onclick = () => keepShared(e.id, !kept);
        row.append(main, btn);
        list.appendChild(row);
    }
    const foot = document.getElementById('shared-foot');
    foot.textContent = '';
    if (note) foot.textContent = note;
    else if (picker.loading) foot.textContent = 'Searching…';
    else if (!picker.items.length) foot.textContent = picker.q ? 'No shared channel matches.' : 'No shared channels are open to this console.';
    else {
        const shown = document.createElement('span');
        shown.textContent = `${picker.items.length} of ${picker.total}`;
        foot.appendChild(shown);
        if (picker.items.length < picker.total) {
            const more = document.createElement('button');
            more.className = 'mini-btn';
            more.textContent = 'More';
            more.onclick = () => searchShared(false);
            foot.appendChild(more);
        }
    }
}

function renderTxPanel() {
    const name = document.getElementById('tx-channel-name');
    const meta = document.getElementById('tx-channel-meta');
    const panel = document.querySelector('.tx-panel');
    const back = document.getElementById('tx-direct-back');
    const label = document.querySelector('#ptt-btn .ptt-label-text');
    if (panel) panel.classList.toggle('direct', !!directTarget);
    if (back) back.style.display = directTarget ? 'block' : 'none';
    if (label) label.textContent = directTarget ? 'HOLD TO TALK TO UNIT' : 'HOLD TO TALK';
    if (directTarget) {
        // Unmistakable: the dispatcher's voice goes to this one unit only.
        name.textContent = `Direct: ${unitLabel(directTarget.agency, directTarget.user)}`;
        meta.textContent = 'Only this unit hears you. Not recorded.';
        if (back) back.textContent = txKey ? `Back to ${channelLabel(...splitKey(txKey))}` : 'Back to channel';
        return;
    }
    if (!txKey) { name.textContent = '—'; meta.textContent = 'Pick a channel'; return; }
    const [agency, ch] = splitKey(txKey);
    if (ch === 'all') {
        const tgs = directory.channels.filter(c => c.agency === agency && c.kind === 'talkgroup');
        name.textContent = '📢 All Call';
        meta.textContent = `${agencyName(agency)} · ${tgs.length} talkgroups · ${tgs.reduce((n, c) => n + c.units, 0)} units`;
        return;
    }
    const info = channelInfo(agency, ch);
    name.textContent = channelLabel(agency, ch);
    if (isSharedRow(info)) {
        meta.textContent = `${sharedSub(info)}${info.can_talk === false ? ' · Listen only' : ''}${info.radio ? (info.radio_tx && info.can_talk !== false ? ' · Radio: your talk goes out over it' : ' · Radio (listen)') : ''}`;
        return;
    }
    meta.textContent = `${agencyName(agency)} · ${info ? info.units : 0} unit${info && info.units === 1 ? '' : 's'}`;
}

// ─── Units ─────────────────────────────────────────────────────────────────

const unitKey = (u) => `${u.agency_id}|${u.username}`;
function isTalking(agency, user) {
    for (const t of talkState.values()) if (t.agency === agency && t.user === user) return true;
    return false;
}
function locAge(u) { return u.location ? Date.now() - Date.parse(u.location.at) : Infinity; }

function renderUnits() {
    const list = document.getElementById('units-list');
    if (!list) return;
    document.getElementById('units-tab-count').textContent = units.length;
    const q = (document.getElementById('unit-search').value || '').toLowerCase();
    const sort = document.getElementById('unit-sort').value;
    let rows = units.filter(u => !q || u.username.toLowerCase().includes(q) || (u.account || '').toLowerCase().includes(q)
        || channelLabel(u.agency_id, u.channel).toLowerCase().includes(q));
    rows.sort((a, b) => sort === 'status' ? ((a.status ? a.status.code : 99) - (b.status ? b.status.code : 99)) || a.username.localeCompare(b.username)
        : sort === 'channel' ? (a.agency_id + a.channel).localeCompare(b.agency_id + b.channel, undefined, { numeric: true })
        : sort === 'recent' ? locAge(a) - locAge(b)
        : a.username.localeCompare(b.username, undefined, { sensitivity: 'base' }));
    const tak = takUnits.filter(t => !q || t.callsign.toLowerCase().includes(q) || (t.group || '').toLowerCase().includes(q))
        .sort((a, b) => a.callsign.localeCompare(b.callsign, undefined, { sensitivity: 'base' }));
    const takHtml = tak.length ? `<div class="units-section">TAK users (${tak.length})</div>` + tak.map(t => `
        <div class="unit-row${t.stale ? ' stale-row' : ''}" onclick="focusUnit('tak|${escAttr(t.uid)}')">
            <div class="unit-avatar tak-avatar" style="background:${takTeamColor(t.group)}">${escHtml(t.callsign.charAt(0).toUpperCase())}</div>
            <div style="min-width:0"><div class="unit-name">${escHtml(t.callsign)} <span class="tak-tag">TAK</span></div>
                <div class="unit-meta">${escHtml([t.group, t.role].filter(Boolean).join(' · ') || 'TAK user')}${t.source === 'master' ? ' · master TAK server' : ''}${!currentAgency ? ' · ' + escHtml(agencyName(t.agency)) : ''}</div></div>
            <div class="unit-right">${t.battery ? `<span class="${t.battery <= 20 ? 'batt-low' : ''}">${escHtml(String(t.battery))}%</span> · ` : ''}${ago(Date.parse(t.at))}</div>
        </div>`).join('') : '';
    document.getElementById('units-tab-count').textContent = units.length + takUnits.length;
    if (!rows.length && !tak.length) { list.innerHTML = '<div class="empty-small">No units online</div>'; return; }
    list.innerHTML = (rows.length && tak.length ? '<div class="units-section">MeshRelay</div>' : '') + rows.map(u => {
        const loc = u.location;
        const batt = loc && loc.battery !== undefined ? `<span class="${loc.battery <= 20 ? 'batt-low' : ''}">${escHtml(String(loc.battery))}%</span> · ` : '';
        const right = loc ? `${batt}${ago(Date.parse(loc.at))}` : '<span class="nofix">no position</span>';
        const signedIn = u.account && u.account !== u.username ? ` · ${escHtml(u.account)}` : '';
        const st = u.status ? `<span class="status-pill"><i style="background:${statusColor(u.status.code)}"></i>${escHtml(u.status.name)}</span> ` : '';
        const isDirect = isDirectTarget(u.agency_id, u.username);
        return `<div class="unit-row${isTalking(u.agency_id, u.username) ? ' talking' : ''}${isDirect ? ' direct-target' : ''}" onclick="focusUnit('${escAttr(unitKey(u))}')">
            <div class="unit-avatar" style="background:${agencyColor(u.agency_id)}">${escHtml(u.username.charAt(0).toUpperCase())}</div>
            <div style="min-width:0"><div class="unit-name">${escHtml(u.username)} ${st}</div>
                <div class="unit-meta">${escHtml(channelLabel(u.agency_id, u.channel))}${!currentAgency ? ' · ' + escHtml(agencyName(u.agency_id)) : ''}${signedIn}</div></div>
            <div class="unit-right">${right}${u.direct ? `<div>${directButton(u, 'mini')}</div>` : ''}${bodycamButton(u, 'mini')}</div>
        </div>`;
    }).join('') + takHtml;
}

function showLeftTab(name) {
    document.querySelectorAll('.tab').forEach(t => t.classList.toggle('active', t.dataset.tab === name));
    document.getElementById('tab-channels').style.display = name === 'channels' ? 'flex' : 'none';
    document.getElementById('tab-units').style.display = name === 'units' ? 'flex' : 'none';
}

// ─── Map ───────────────────────────────────────────────────────────────────

let map = null;
const markers = new Map();      // unitKey -> { marker, cls, label }
let fittedOnce = false;

function initMap() {
    if (typeof L === 'undefined') return;
    const view = loadPref('cmd.view', null);
    map = L.map('map', { zoomControl: true, attributionControl: true })
        .setView(view ? [view.lat, view.lon] : [39.5, -98.35], view ? view.zoom : 4);
    const layers = {
        // Esri's dark canvas + its label layer: no API key needed.
        'Dark': L.layerGroup([
            L.tileLayer('https://server.arcgisonline.com/ArcGIS/rest/services/Canvas/World_Dark_Gray_Base/MapServer/tile/{z}/{y}/{x}',
                { maxZoom: 16, attribution: 'Tiles &copy; Esri, HERE, Garmin, &copy; OpenStreetMap contributors' }),
            L.tileLayer('https://server.arcgisonline.com/ArcGIS/rest/services/Canvas/World_Dark_Gray_Reference/MapServer/tile/{z}/{y}/{x}',
                { maxZoom: 16 }),
        ]),
        // OpenStreetMap and OpenTopoMap refuse tiles requested without a
        // Referer ("Access blocked"), and the page's policy (same-origin) sends
        // none to other sites. These layers send just the site's address.
        'Streets': L.tileLayer('https://tile.openstreetmap.org/{z}/{x}/{y}.png',
            { maxZoom: 19, attribution: '&copy; OpenStreetMap contributors', referrerPolicy: 'strict-origin-when-cross-origin' }),
        'Satellite': L.tileLayer('https://server.arcgisonline.com/ArcGIS/rest/services/World_Imagery/MapServer/tile/{z}/{y}/{x}',
            { maxZoom: 19, attribution: 'Imagery &copy; Esri' }),
        'Topo': L.tileLayer('https://{s}.tile.opentopomap.org/{z}/{x}/{y}.png',
            { maxZoom: 17, attribution: '&copy; OpenStreetMap contributors, SRTM | &copy; OpenTopoMap', referrerPolicy: 'strict-origin-when-cross-origin' }),
    };
    const base = loadPref('cmd.layer', 'Dark');
    (layers[base] || layers.Dark).addTo(map);
    const layerControl = L.control.layers(layers, null, { position: 'topleft' }).addTo(map);
    map.on('baselayerchange', e => savePref('cmd.layer', e.name));
    loadCustomMapLayers(layerControl, layers, base);
    map.on('moveend', () => { const c = map.getCenter(); savePref('cmd.view', { lat: c.lat, lon: c.lng, zoom: map.getZoom() }); });
    // The map's box changes with the layout (panels appearing, the emergency
    // panel, window resizes Leaflet doesn't see). Without telling Leaflet, it
    // centres on a stale size and a "located" unit lands off-centre.
    if (typeof ResizeObserver !== 'undefined') {
        new ResizeObserver(() => map.invalidateSize({ pan: false })).observe(document.getElementById('map'));
    }
    if (view) fittedOnce = true;
}

function markerClass(u) {
    let cls = 'unit-marker';
    if (locAge(u) > 5 * 60000) cls += ' stale';
    if (isTalking(u.agency_id, u.username)) cls += ' talking';
    const em = emergencies.get(`${u.agency_id}|${u.username}`);
    if (em && em.active) cls += ' emergency';
    if (u.bodycam) cls += u.bodycam === 'reconnecting' ? ' cam-reconnecting' : ' cam-live';
    return cls;
}

function renderMarkers(force) {
    if (!map) return;
    const showLabels = document.getElementById('map-labels').checked;
    const seen = new Set();
    let located = 0;
    for (const u of units) {
        if (!u.location) continue;
        located++;
        const key = unitKey(u);
        seen.add(key);
        const pos = [u.location.lat, u.location.lon];
        const cls = markerClass(u);
        const label = showLabels ? u.username : '';
        let m = markers.get(key);
        if (!m) {
            const marker = L.marker(pos, { icon: unitIcon(u, cls, label), keyboard: false });
            marker.bindPopup(() => unitPopup(key), { maxWidth: 260 });
            marker.addTo(map);
            m = { marker, cls, label };
            markers.set(key, m);
        } else {
            m.marker.setLatLng(pos);
            if (force || m.cls !== cls || m.label !== label) {
                m.marker.setIcon(unitIcon(u, cls, label));
                m.cls = cls; m.label = label;
            }
        }
        m.marker.setZIndexOffset(cls.includes('emergency') ? 2000 : cls.includes('talking') ? 1000 : 0);
    }
    for (const t of takUnits) {
        if (t.lat === undefined) continue;
        located++;
        const key = 'tak|' + t.uid;
        seen.add(key);
        let cls = 'unit-marker tak-marker' + (t.stale ? ' stale' : '');
        const em = emergencies.get(`${t.agency}|${t.callsign} (TAK)`);
        if (em && em.active) cls += ' emergency';
        const label = showLabels ? t.callsign : '';
        let m = markers.get(key);
        const icon = () => L.divIcon({ className: '', iconSize: [0, 0],
            html: `<div class="${cls}"><div class="unit-dot tak-dot" style="background:${takTeamColor(t.group)}"></div>${label ? `<div class="unit-label">${escHtml(label)} <span class="tak-tag">TAK</span></div>` : ''}</div>` });
        if (!m) {
            const marker = L.marker([t.lat, t.lon], { icon: icon(), keyboard: false });
            marker.bindPopup(() => takPopup(t.uid), { maxWidth: 260 });
            marker.addTo(map);
            m = { marker, cls, label };
            markers.set(key, m);
        } else {
            m.marker.setLatLng([t.lat, t.lon]);
            if (force || m.cls !== cls || m.label !== label) { m.marker.setIcon(icon()); m.cls = cls; m.label = label; }
        }
    }
    for (const [key, m] of markers) {
        if (!seen.has(key)) { m.marker.remove(); markers.delete(key); }
    }
    document.getElementById('map-empty').style.display = located ? 'none' : 'block';
    if (!fittedOnce && located) { fittedOnce = true; fitAllUnits(); }
    renderEmergencyBanner();   // Locate unit / No position follows the markers
}

function unitIcon(u, cls, label) {
    return L.divIcon({
        className: '', iconSize: [0, 0],
        html: `<div class="${cls}"><div class="unit-dot" style="background:${agencyColor(u.agency_id)}"></div>${bodycamBadge(u)}${label ? `<div class="unit-label">${escHtml(label)}</div>` : ''}</div>`,
    });
}

function unitPopup(key) {
    const u = units.find(x => unitKey(x) === key);
    if (!u) return 'Offline';
    const l = u.location || {};
    const rows = [
        `${escHtml(channelLabel(u.agency_id, u.channel))} · ${escHtml(agencyName(u.agency_id))}`,
        u.account && u.account !== u.username ? `Signed in as ${escHtml(u.account)}` : '',
        l.at ? `Position ${ago(Date.parse(l.at))}${l.acc ? ` · ±${Math.round(l.acc)} m` : ''}` : '',
        l.speed ? `Moving ${Math.round(l.speed * 2.237)} mph, heading ${Math.round(l.heading || 0)}°` : '',
        l.battery !== undefined ? `Battery ${escHtml(String(l.battery))}%` : '',
        l.lat ? `${l.lat.toFixed(5)}, ${l.lon.toFixed(5)}` : '',
    ].filter(Boolean).map(r => `<div class="popup-row">${r}</div>`).join('');
    const a = escAttr(u.agency_id), ch = u.channel, un = escAttr(u.username);
    const code = u.status ? u.status.code : 0;
    const opts = STATUS_NAMES.map((n, i) => `<option value="${i}"${i === code ? ' selected' : ''}>${n}</option>`).join('');
    return `<div class="popup-title">${escHtml(u.username)}</div>${rows}
        <div class="popup-status">Status <select onchange="setUnitStatus('${a}', '${un}', this.value)">${opts}</select></div>
        <div class="popup-actions popup-grid">
            <button onclick="selectTx('${a}', ${ch})">Talk on channel</button>
            ${directButton(u, 'button')}
            <button onclick="toggleMonitor('${a}', ${ch})">${monitored.has(chKey(u.agency_id, ch)) ? 'Stop monitoring' : 'Monitor'}</button>
            <button onclick="messageUnit('${a}', '${un}')">Message</button>
            ${bodycamButton(u, 'button')}
        </div>`;
}

// Maps the agency added on the dashboard (Maps page): ZXY tile URLs, as base
// maps or overlays. The last base map and the overlays that were on are
// remembered per browser.
function loadCustomMapLayers(control, builtIn, savedBase) {
    fetch('/api/dispatch/maps').then(r => r.ok ? r.json() : []).then(list => {
        if (!Array.isArray(list) || !list.length) return;
        const onOverlays = new Set(loadPref('cmd.overlays', []));
        const multiAgency = !currentAgency && directory.agencies.length > 1;
        for (const m of list) {
            let label = m.name;
            if (multiAgency && m.agency) label += ` (${agencyName(m.agency)})`;
            if (builtIn[label]) label += ' (custom)';
            const opts = {
                maxZoom: m.max_zoom || 19,
                opacity: m.opacity || 1,
                attribution: m.attribution ? escHtml(m.attribution) : '',
                referrerPolicy: 'strict-origin-when-cross-origin',
            };
            if (m.subdomains) opts.subdomains = m.subdomains;
            const layer = L.tileLayer(m.url, opts);
            const name = escHtml(label);   // the layer control shows names as HTML
            if (m.kind === 'overlay') {
                layer._cmdOverlay = name;
                control.addOverlay(layer, name);
                if (onOverlays.has(name)) layer.addTo(map);
            } else {
                control.addBaseLayer(layer, name);
                if (name === savedBase && !builtIn[savedBase]) {
                    Object.values(builtIn).forEach(l => map.removeLayer(l));
                    layer.addTo(map);
                }
            }
        }
        const saveOverlays = () => {
            const on = [];
            map.eachLayer(l => { if (l._cmdOverlay) on.push(l._cmdOverlay); });
            savePref('cmd.overlays', on);
        };
        map.on('overlayadd overlayremove', saveOverlays);
    }).catch(() => {});
}

function fitAllUnits() {
    if (!map || !markers.size) return;
    const pts = [...markers.values()].map(m => m.marker.getLatLng());
    if (pts.length === 1) map.setView(pts[0], 15);
    else map.fitBounds(L.latLngBounds(pts), { padding: [40, 40], maxZoom: 16 });
}

// Put latlng in the middle of the map (and optionally open marker's popup
// without letting it pan the map off the unit).
function centerOn(latlng, zoom, marker) {
    if (!map) return;
    map.invalidateSize({ pan: false });
    map.setView(latlng, zoom, { animate: false });
    if (marker && marker.getPopup()) {
        const p = marker.getPopup();
        const auto = p.options.autoPan;
        p.options.autoPan = false;
        marker.openPopup();
        p.options.autoPan = auto;
    }
}

function focusUnit(key) {
    if (key.endsWith(' (TAK)')) {   // an emergency/message name: find the TAK user's marker
        const [agency, name] = [key.slice(0, key.indexOf('|')), key.slice(key.indexOf('|') + 1, -6)];
        const t = takUnits.find(x => x.agency === agency && x.callsign === name);
        if (t) key = 'tak|' + t.uid;
    }
    const m = markers.get(key);
    if (m && map) {
        centerOn(m.marker.getLatLng(), Math.max(map.getZoom(), 15), m.marker);
    } else {
        const u = units.find(x => unitKey(x) === key);
        if (u) flashMessage(`${u.username} has not shared a position.`);
    }
}

function flashMessage(text) {
    const el = document.getElementById('map-empty');
    el.textContent = text;
    el.style.display = 'block';
    setTimeout(() => { el.textContent = 'No unit positions yet. Units appear when their app shares its location with dispatch (Settings → Share location with dispatch).'; renderMarkers(); }, 3000);
}

// ─── Talk activity + radio log ─────────────────────────────────────────────

let renderQueued = false;
function queueRender() {
    if (renderQueued) return;
    renderQueued = true;
    setTimeout(() => {
        renderQueued = false;
        renderLog(); renderTalking(); renderChannels(); renderMarkers(); renderHeader();
    }, 200);
}

// Someone is talking (a "talk" event from the server, or an audio frame we
// hear). A gap of more than TALK_GAP_MS starts a new log entry.
function noteTalk(agency, channel, user, heard) {
    // Our own all-call comes back as talk on every talkgroup: one entry.
    if (user === currentUsername && isAllCall(txKey) && splitKey(txKey)[0] === agency && channel !== 'all') {
        const c = channelInfo(agency, channel);
        if (!c || c.kind === 'talkgroup') channel = 'all';
    }
    const key = `${agency}|${channel}|${user}`;
    const now = Date.now();
    let t = talkState.get(key);
    if (!t) {
        const entry = { agency, channel, user, start: now, end: now, heard: false, pcm: [], pcmLen: 0 };
        radioLog.unshift(entry);
        if (radioLog.length > MAX_LOG) radioLog.length = MAX_LOG;
        radioLog.forEach((e, i) => { if (i >= KEEP_AUDIO && e.pcm.length) { e.pcm = []; e.pcmLen = 0; } });
        t = { agency, channel, user, start: now, last: now, entry };
        talkState.set(key, t);
        if (document.getElementById('map-follow').checked) {
            const m = markers.get(`${agency}|${user}`);
            if (m && map) map.panTo(m.marker.getLatLng());
        }
    }
    t.last = now;
    t.entry.end = now;
    if (heard) t.entry.heard = true;
    queueRender();
}

function recordAudio(agency, channel, user, samples) {
    const t = talkState.get(`${agency}|${channel}|${user}`);
    if (!t || t.entry.pcmLen > 120 * audioCtx.sampleRate) return;   // cap 2 min per entry
    t.entry.pcm.push(samples.slice());
    t.entry.pcmLen += samples.length;
}

function sweepTalk() {
    const now = Date.now();
    let changed = false;
    for (const [k, t] of talkState) {
        if (now - t.last > TALK_GAP_MS) { talkState.delete(k); changed = true; }
    }
    if (changed) queueRender();
    else if (talkState.size) renderTalking();
}

function renderLog() {
    const body = document.getElementById('log-body');
    const filter = document.getElementById('log-filter').value;
    const rows = radioLog.filter(e => filter !== 'heard' || e.heard).slice(0, 150);
    document.getElementById('log-empty').style.display = rows.length ? 'none' : 'block';
    body.innerHTML = rows.map((e, i) => {
        const live = [...talkState.values()].some(t => t.entry === e);
        const idx = radioLog.indexOf(e);
        const replay = (e.pcmLen || e.recId) ? playButton(logPlayKey(e), 'Replay') : '';
        const ch = `${escHtml(channelLabel(e.agency, e.channel))}${escHtml(agencySuffix(e.agency))}`;
        const what = e.note ? escHtml(e.note) : e.emergency ? (e.active ? WARN_ICON + 'EMERGENCY' : 'Emergency cleared') : (live ? 'talking…' : fmtDur(e.end - e.start));
        return `<tr class="${live ? 'live' : ''}${e.emergency ? ' emerg' : ''}">
            <td>${fmtTime(e.start)}</td><td class="log-ch" title="${ch}">${ch}</td>
            <td><span class="log-unit" onclick="focusUnit('${escAttr(e.agency + '|' + e.user)}')">${escHtml(e.user)}</span></td>
            <td>${what}</td><td>${replay}</td></tr>${transcriptRow(e.text, e.transcribing)}`;
    }).join('');
}

// ─── Playback of one transmission (radio log and History) ────────────────────
//
// One thing plays at a time. Its button reads "Stop" while it plays and
// stops it; starting another stops the first.

let replaySource = null;
let playingKey = '';     // key of what is playing or being fetched, '' when idle
let playSeq = 0, playToken = 0;

// A log entry held in memory plays from that copy; one known only by its
// recording plays the recording (same key as its History row).
function logPlayKey(e) {
    if (!e.pcmLen && e.recId) return 'rec:' + e.recId;
    if (!e.playId) e.playId = ++playSeq;
    return 'log:' + e.playId;
}

function playButton(key, label) {
    const on = key === playingKey;
    return `<button class="replay-btn${on ? ' playing' : ''}" data-play="${escAttr(key)}" data-label="${escAttr(label)}" onclick="togglePlay(this.dataset.play)">${on ? '■ Stop' : '▶ ' + escHtml(label)}</button>`;
}

function refreshPlayButtons() {
    document.querySelectorAll('.replay-btn[data-play]').forEach(b => {
        const on = b.dataset.play === playingKey;
        b.classList.toggle('playing', on);
        b.textContent = on ? '■ Stop' : '▶ ' + b.dataset.label;
    });
}

function stopPlayback() {
    playToken++;
    const src = replaySource;
    replaySource = null;
    playingKey = '';
    if (src) { src.onended = null; try { src.stop(); } catch (_) {} }
    refreshPlayButtons();
}

function togglePlay(key) {
    if (key === playingKey) return stopPlayback();
    if (key.startsWith('rec:')) return playRecording(key.slice(4));
    const e = radioLog.find(x => 'log:' + x.playId === key);
    if (e) replayEntry(e, key);
}

// Play mono PCM (at the audio context's rate) as `key`.
function startPlayback(key, pcm) {
    const buf = audioCtx.createBuffer(1, pcm.length, audioCtx.sampleRate);
    buf.getChannelData(0).set(pcm);
    const src = audioCtx.createBufferSource();
    src.buffer = buf;
    src.connect(playGain || audioCtx.destination);
    src.onended = () => { if (replaySource === src) stopPlayback(); };
    replaySource = src;
    playingKey = key;
    src.start();
    refreshPlayButtons();
}

function replayEntry(e, key) {
    if (!e.pcmLen || !audioCtx) return;
    ensureAudio();
    stopPlayback();
    const pcm = new Float32Array(e.pcmLen);
    let o = 0;
    for (const p of e.pcm) { pcm.set(p, o); o += p.length; }
    startPlayback(key, pcm);
}

function clearLog() { radioLog.length = 0; renderLog(); }

function exportLog() {
    const lines = [['time', 'agency', 'channel', 'unit', 'seconds', 'note', 'transcript']];
    for (const e of [...radioLog].reverse()) {
        lines.push([new Date(e.start).toISOString(), agencyName(e.agency), channelLabel(e.agency, e.channel), e.user,
            e.emergency ? '' : Math.round((e.end - e.start) / 1000), e.emergency ? (e.active ? 'EMERGENCY' : 'emergency cleared') : '', e.text || '']);
    }
    const csv = lines.map(r => r.map(v => `"${String(v).replace(/"/g, '""')}"`).join(',')).join('\n');
    const a = document.createElement('a');
    a.href = URL.createObjectURL(new Blob([csv], { type: 'text/csv' }));
    a.download = `radio-log-${new Date().toISOString().slice(0, 10)}.csv`;
    a.click();
    setTimeout(() => URL.revokeObjectURL(a.href), 1000);
}

function renderTalking() {
    const el = document.getElementById('talking-list');
    const list = [...talkState.values()].sort((a, b) => a.start - b.start);
    if (!list.length) { el.innerHTML = '<div class="empty-small">Quiet</div>'; return; }
    el.innerHTML = list.map(t => `<div class="talking-item" onclick="focusUnit('${escAttr(t.agency + '|' + t.user)}')">
        <span class="status-dot dot-red pulse"></span>
        <div><div class="name">${escHtml(t.user)}</div><div class="where">${escHtml(channelLabel(t.agency, t.channel))}${!currentAgency && t.agency ? ' · ' + escHtml(agencyName(t.agency)) : ''} · ${fmtDur(Date.now() - t.start)}</div></div>
        ${t.entry.heard ? '<span class="heard">🔊 heard</span>' : ''}
    </div>`).join('');
}

function renderHeader() {
    document.getElementById('hdr-units').textContent = units.length;
    document.getElementById('hdr-located').textContent = units.filter(u => u.location).length + takUnits.length;
    document.getElementById('hdr-talking').textContent = new Set([...talkState.values()].map(t => t.agency + '|' + t.user)).size;
    const open = [...emergencies.values()].filter(e => e.active && !e.acked).length;
    document.getElementById('hdr-emergency').style.display = open ? 'flex' : 'none';
    document.getElementById('hdr-emergency-count').textContent = open;
}

// ─── Emergencies ───────────────────────────────────────────────────────────
//
// An active emergency that this console has not acknowledged keeps the alarm
// repeating and shows a card in the middle of the screen until Acknowledge is
// pressed or the emergency ends. Acknowledgement is local to this browser
// tab: other consoles still alert, and a page reload alerts again for every
// emergency that is still active (the server re-sends them on connect).

// BEGIN emergency-alert-logic — pure functions, no DOM (webtest/emergency_alert_test.mjs)
const ALARM_REPEAT_MS = 4000;   // the three-beep pattern (about 1.5 s) starts every 4 s

// Fold one server "emergency" message into the console's record of it.
// A message for an emergency that is already active (a reconnect re-send, a
// TAK alert repeated every few seconds) keeps the time it was raised and the
// acknowledgement; only a newly raised emergency is unacknowledged again.
function mergeEmergency(prev, m, now) {
    const active = !!m.active;
    const continuing = !!(prev && prev.active && active);
    const e = Object.assign({}, prev || {}, { agency: m.agency, user: m.user });
    e.channel = m.channel;
    e.tak = !!m.tak;
    e.alert = m.alert || '';
    // Another agency's unit on a channel this console shares with it
    // (server emergency_cross.go): which agency it is from.
    e.fromAgency = m.foreign ? String(m.from_agency_name || m.from_agency || '') : '';
    e.active = active;
    if (!continuing) e.at = typeof m.at === 'number' ? m.at : now;
    if (typeof m.lat === 'number' && typeof m.lon === 'number') { e.lat = m.lat; e.lon = m.lon; }
    if (active && !continuing) e.acked = false;
    return { e, raised: active && !continuing, changed: !prev || !!prev.active !== active };
}

const emergencyIsOpen = (e) => !!(e && e.active && !e.acked);

// Active, unacknowledged emergencies, oldest first (cards do not move under
// the pointer when another one arrives).
function openEmergencies(list) {
    return [...list].filter(emergencyIsOpen).sort((a, b) => (a.at - b.at) || String(a.user).localeCompare(String(b.user)));
}

function alarmShouldRun(list) { return [...list].some(emergencyIsOpen); }

// Play the pattern now? Only while needed, only when the browser lets audio
// play, and at most once per ALARM_REPEAT_MS.
function alarmDue(shouldRun, audioRunning, lastPlayed, now) {
    return !!shouldRun && !!audioRunning && (lastPlayed == null || now - lastPlayed >= ALARM_REPEAT_MS);
}

function emergencyKind(e) { return e.tak ? (e.alert || 'TAK alert') : e.fromAgency ? 'MeshRelay emergency, other agency' : 'MeshRelay emergency'; }

// The agency a card names: the unit's own when it is from another agency.
function emergencyAgencyLabel(e, nameOf) { return e.fromAgency || nameOf(e.agency); }

function emergencyHasPosition(e, hasLiveMarker) {
    return !!hasLiveMarker || (typeof e.lat === 'number' && typeof e.lon === 'number');
}
// END emergency-alert-logic

function handleEmergency(m) {
    const key = `${m.agency}|${m.user}`;
    const { e, raised, changed } = mergeEmergency(emergencies.get(key), m, Date.now());
    emergencies.set(key, e);
    if (changed) {
        radioLog.unshift({ agency: m.agency, channel: m.channel, user: m.user, start: e.at, end: e.at,
            emergency: true, active: e.active, heard: false, pcm: [], pcmLen: 0 });
        renderLog();
    }
    emergenciesChanged();
    renderMarkers(true);
    if (raised) focusEmergencies();
    bcAutoOpen();
}

// Everything that shows the emergency state, plus the alarm.
function emergenciesChanged() {
    renderEmergencies(); renderHeader(); renderEmergencyBanner(); syncAlarm();
}

let emergListHtml = '';
function renderEmergencies() {
    const el = document.getElementById('emerg-list');
    const list = [...emergencies.values()].sort((a, b) => (b.active - a.active) || (b.at - a.at));
    document.getElementById('emerg-panel').classList.toggle('has-active', list.some(e => e.active && !e.acked));
    const html = !list.length ? '<div class="empty-small">No active emergencies</div>' : list.map(e => {
        const k = escAttr(e.agency + '|' + e.user);
        return `<div class="emerg-item${e.active ? ' active' : ''}${e.acked ? ' acked' : ''}">
            <div class="emerg-head"><span>${e.active ? WARN_ICON : ''}${escHtml(e.user)}</span><span>${e.active ? (e.acked ? 'ACKNOWLEDGED' : 'ACTIVE') : 'Cleared'}</span></div>
            <div class="emerg-meta">${e.tak ? escHtml(e.alert || 'TAK alert') : escHtml(channelLabel(e.agency, e.channel))} · ${escHtml(emergencyAgencyLabel(e, agencyName))} · ${fmtTime(e.at)} (${ago(e.at)})</div>
            <div class="emerg-actions">
                <button class="mini-btn" onclick="locateEmergency('${k}')">Locate</button>
                ${e.tak ? '' : `<button class="mini-btn" onclick="selectTx('${escAttr(e.agency)}', ${e.channel})">Talk on channel</button>`}
                ${e.tak ? '' : directButton(units.find(u => u.agency_id === e.agency && u.username === e.user), 'mini')}
                ${emergencyCamButton(e, 'mini-btn bc-btn')}
                ${e.active && !e.acked ? `<button class="mini-btn" onclick="ackEmergency('${k}')">Acknowledge</button>` : ''}
                ${!e.active ? `<button class="mini-btn" onclick="emergencies.delete('${k}'); renderEmergencies();">Dismiss</button>` : ''}
            </div></div>`;
    }).join('');
    if (html !== emergListHtml) { el.innerHTML = html; emergListHtml = html; }
}

// ─── Body cam on emergency ─────────────────────────────────────────────────
// A unit's emergency (handled above) is one instance from the time it was
// raised (e.at, kept while it stays active, new for a new emergency) until it
// clears. While one is active and the unit's body cam is on (its flag, only
// for units this console sees), the viewer opens by itself once per
// instance: closed by the dispatcher, it stays closed for that emergency.

// The unit (with its body cam on) of a MeshRelay emergency, if this console
// sees it.
function emergencyCamUnit(e) {
    if (!e || e.tak) return null;
    const u = units.find(x => x.agency_id === e.agency && x.username === e.user);
    return u && u.bodycam ? u : null;
}

// The emergency's Body cam button (row and banner), while the flag is on.
function emergencyCamButton(e, cls) {
    const u = emergencyCamUnit(e);
    if (!u) return '';
    return `<button class="${cls}" onclick="event.stopPropagation(); openBodycam('${escAttr(u.agency_id)}', '${escAttr(u.username)}')" title="Watch this unit's body cam">${BC_CAM_SVG}Body cam</button>`;
}

const bcAutoDone = new Set();   // emergency instances whose video was opened (or offered) already

function bcAutoOpen() {
    const active = [...emergencies.values()].filter(e => e.active && !e.tak).sort((a, b) => a.at - b.at);
    for (const e of active) {
        const id = `${e.agency}|${e.user}@${e.at}`;
        if (bcAutoDone.has(id) || !emergencyCamUnit(e)) continue;
        bcAutoDone.add(id);
        if (bc && bc.agency === e.agency && bc.user === e.user) continue;      // already showing it
        if (bc) {
            const other = emergencies.get(`${bc.agency}|${bc.user}`);
            if (other && other.active) continue;   // never steal another emergency's video: its Body cam button offers it
        }
        openBodycam(e.agency, e.user);
    }
}

// The unit's live marker, if it has one (TAK users by callsign).
function emergencyLiveMarker(key) {
    if (markers.has(key)) return true;
    if (key.endsWith(' (TAK)')) {
        const i = key.indexOf('|'), agency = key.slice(0, i), name = key.slice(i + 1, -6);
        const t = takUnits.find(x => x.agency === agency && x.callsign === name);
        return !!(t && markers.has('tak|' + t.uid));
    }
    return false;
}

// The card(s) in the middle of the screen: one per active, unacknowledged
// emergency. Only Acknowledge (or the emergency ending) removes a card.
let bannerHtml = '';
function renderEmergencyBanner() {
    const box = document.getElementById('emerg-banner');
    const listEl = document.getElementById('emerg-banner-list');
    if (!box || !listEl) return;
    const open = openEmergencies(emergencies.values());
    if (!open.length) {
        box.style.display = 'none';
        if (bannerHtml) { listEl.innerHTML = ''; bannerHtml = ''; }
        return;
    }
    const html = open.map(e => {
        const key = e.agency + '|' + e.user, k = escAttr(key);
        const canLocate = emergencyHasPosition(e, emergencyLiveMarker(key));
        const channel = e.tak ? 'TAK (no channel)' : channelLabel(e.agency, e.channel);
        return `<div class="eb-card" data-key="${escHtml(key)}">
            <div class="eb-head">${WARN_ICON}<span class="eb-unit">${escHtml(e.user)}</span><span class="eb-kind">${escHtml(emergencyKind(e))}</span></div>
            <div class="eb-grid">
                <span>Agency</span><span>${escHtml(emergencyAgencyLabel(e, agencyName))}</span>
                <span>Channel</span><span>${escHtml(channel)}</span>
                <span>Raised</span><span>${fmtTime(e.at)} (${ago(e.at)})</span>
            </div>
            <div class="eb-actions">
                <button class="eb-btn eb-locate" onclick="bannerLocate('${k}')"${canLocate ? '' : ' disabled'}>${canLocate ? 'Locate unit' : 'No position'}</button>
                ${emergencyCamButton(e, 'eb-btn eb-cam')}
                <button class="eb-btn eb-ack" onclick="ackEmergency('${k}')">Acknowledge</button>
            </div></div>`;
    }).join('');
    if (html !== bannerHtml) { listEl.innerHTML = html; bannerHtml = html; }
    document.getElementById('emerg-banner-count').textContent =
        open.length === 1 ? 'EMERGENCY' : `${open.length} EMERGENCIES`;
    document.getElementById('emerg-banner-audio').style.display = audioRunning() ? 'none' : 'block';
    box.style.display = 'flex';
}

function ackEmergency(key) {
    const e = emergencies.get(key);
    if (e && e.active) e.acked = true;
    emergenciesChanged();
}

function locateEmergency(key) {
    const e = emergencies.get(key);
    if (!e) return;
    if (e.tak && e.lat !== undefined && map) { centerOn([e.lat, e.lon], 16); return; }  // where the alert was raised
    if (markers.has(key) || e.tak) return focusUnit(key);           // the unit's live position
    if (e.lat !== undefined && map) centerOn([e.lat, e.lon], 16);
    else flashMessage(`${e.user} has not shared a position.`);
}

// Locate from the banner: centre on the unit, then shift the map so the unit
// sits in the visible part below the banner instead of behind it.
function bannerLocate(key) {
    locateEmergency(key);
    const box = document.getElementById('emerg-banner');
    if (!map || !box || box.style.display === 'none') return;
    const mr = map.getContainer().getBoundingClientRect(), br = box.getBoundingClientRect();
    const covered = br.bottom - mr.top;              // map pixels hidden under the banner
    if (covered <= 0 || covered >= mr.height - 40) return;
    const target = (covered + mr.height) / 2;        // middle of the clear part
    map.panBy([0, -(target - mr.height / 2)], { animate: false });
}

function focusEmergencies() {
    document.getElementById('emerg-panel').scrollIntoView({ behavior: 'smooth', block: 'nearest' });
}

// ─── Alarm ─────────────────────────────────────────────────────────────────
// Repeats while any emergency is open (syncAlarm after every change). If the
// browser has not allowed audio yet, the tick keeps checking and the first
// pattern plays as soon as it does (the first click on the page).

let alarmTimer = null;
let alarmLastPlayed = null;
let alarmNodes = [];

function audioRunning() { return !!(audioCtx && audioCtx.state === 'running'); }

function syncAlarm() {
    if (alarmShouldRun(emergencies.values())) {
        if (!alarmTimer) alarmTimer = setInterval(alarmTick, 250);
        alarmTick();
    } else {
        stopAlarm();
    }
}

function alarmTick() {
    const run = alarmShouldRun(emergencies.values());
    if (!run) { stopAlarm(); return; }
    if (!audioRunning() && audioSupported()) { try { ensureAudio(); } catch (_) {} }  // resumes once allowed
    const banner = document.getElementById('emerg-banner-audio');
    if (banner) banner.style.display = audioRunning() ? 'none' : 'block';
    const now = Date.now();
    if (alarmDue(run, audioRunning(), alarmLastPlayed, now)) {
        alarmLastPlayed = now;
        alarm();
    }
}

function stopAlarm() {
    if (alarmTimer) { clearInterval(alarmTimer); alarmTimer = null; }
    alarmLastPlayed = null;
    for (const o of alarmNodes) { try { o.stop(); } catch (_) {} }  // cut a pattern that is still sounding
    alarmNodes = [];
}

function alarm() {
    try {
        ensureAudio();
        const t0 = audioCtx.currentTime;
        alarmNodes = [];
        for (let i = 0; i < 3; i++) {
            const o = audioCtx.createOscillator(), g = audioCtx.createGain();
            o.type = 'square';
            o.frequency.setValueAtTime(960, t0 + i * 0.5);
            o.frequency.setValueAtTime(720, t0 + i * 0.5 + 0.2);
            g.gain.setValueAtTime(0.12, t0 + i * 0.5);
            g.gain.setValueAtTime(0, t0 + i * 0.5 + 0.4);
            o.connect(g).connect(audioCtx.destination);
            o.start(t0 + i * 0.5); o.stop(t0 + i * 0.5 + 0.42);
            alarmNodes.push(o);
        }
    } catch (_) {}
}

// ─── Audio engine ───────────────────────────────────────────────────────────
// Field units talk 16 kHz Opus. The console decodes and encodes it in the
// browser (WebCodecs AudioDecoder / AudioEncoder), so the server only re-frames
// packets. Playback goes through an AudioWorklet that mixes one jitter-buffered
// queue per talker — replacing per-frame BufferSource scheduling, which
// doubled and stalled. Wire format: see dispatch_audio.go on the server.

const FRAME_AUDIO_OUT = 0xA0;   // server -> console: field audio
const FRAME_AUDIO_IN = 0xB0;    // console -> server: our microphone
const FRAME_DIRECT_OUT = 0xA1;  // server -> console: a unit's direct reply (dispatch_direct.go)
const OPUS_RATE = 16000;
const OPUS_FRAME = 320;         // 20 ms at 16 kHz
const PREBUFFER_MS = 80;        // per talker, before playback starts
const MAX_QUEUE_MS = 600;       // beyond this a talker's oldest audio is dropped

let audioCtx = null;
let playerNode = null;
let playGain = null;
let playAnalyser = null;
let workletReady = null;
const talkers = new Map();      // "agency/sender" -> { decoder, ts, lastHeard, name, agency }

const WORKLET_SRC = `
class Player extends AudioWorkletProcessor {
  constructor(opts) {
    super();
    this.q = new Map();          // id -> { bufs: [Float32Array], off, started, queued }
    this.pre = opts.processorOptions.prebuffer;
    this.max = opts.processorOptions.maxQueue;
    this.port.onmessage = (e) => {
      const { id, samples } = e.data;
      let t = this.q.get(id);
      if (!t) { t = { bufs: [], off: 0, started: false, queued: 0 }; this.q.set(id, t); }
      t.bufs.push(samples); t.queued += samples.length;
      while (t.queued > this.max && t.bufs.length > 1) { t.queued -= t.bufs[0].length - t.off; t.bufs.shift(); t.off = 0; }
      if (t.queued >= this.pre) t.started = true;
    };
  }
  process(inputs, outputs) {
    const out = outputs[0][0];
    out.fill(0);
    for (const [id, t] of this.q) {
      if (!t.started) continue;
      let i = 0;
      while (i < out.length && t.bufs.length) {
        const b = t.bufs[0];
        const n = Math.min(out.length - i, b.length - t.off);
        for (let k = 0; k < n; k++) out[i + k] += b[t.off + k];
        i += n; t.off += n; t.queued -= n;
        if (t.off >= b.length) { t.bufs.shift(); t.off = 0; }
      }
      if (!t.bufs.length) { t.started = false; t.queued = 0; }  // underrun: re-buffer
    }
    for (let k = 0; k < out.length; k++) out[k] = Math.max(-1, Math.min(1, out[k]));
    return true;
  }
}
registerProcessor('mr-player', Player);

class Capture extends AudioWorkletProcessor {
  process(inputs) {
    const ch = inputs[0] && inputs[0][0];
    if (ch && ch.length) this.port.postMessage(ch.slice(0));
    return true;
  }
}
registerProcessor('mr-capture', Capture);
`;

function audioSupported() {
    return typeof AudioDecoder !== 'undefined' && typeof AudioEncoder !== 'undefined'
        && typeof AudioWorkletNode !== 'undefined';
}

// Create the shared AudioContext + worklets. Must first run inside a user
// gesture (browsers block audio until then).
function ensureAudio() {
    if (audioCtx && audioCtx.state !== 'closed') {
        if (audioCtx.state === 'suspended') audioCtx.resume().catch(() => {});
        return workletReady;
    }
    audioCtx = new AudioContext({ latencyHint: 'interactive' });
    const url = URL.createObjectURL(new Blob([WORKLET_SRC], { type: 'application/javascript' }));
    workletReady = audioCtx.audioWorklet.addModule(url).then(() => {
        const rate = audioCtx.sampleRate;
        playerNode = new AudioWorkletNode(audioCtx, 'mr-player', {
            numberOfInputs: 0, numberOfOutputs: 1, outputChannelCount: [1],
            processorOptions: { prebuffer: Math.round(rate * PREBUFFER_MS / 1000), maxQueue: Math.round(rate * MAX_QUEUE_MS / 1000) },
        });
        playGain = audioCtx.createGain();
        playGain.gain.value = volumeLevel;
        playAnalyser = audioCtx.createAnalyser();
        playAnalyser.fftSize = 256;
        playerNode.connect(playGain).connect(audioCtx.destination);
        playGain.connect(playAnalyser);
        console.log('[dispatch] audio ready at ' + rate + ' Hz');
    }).catch(e => { console.error('[dispatch] audio worklet failed', e); throw e; });
    return workletReady;
}

let audioUnlocked = false;

// Browsers block audio until the user interacts with the page. The banner
// guarantees a gesture; any click or key also unlocks.
function unlockAudioOnGesture() {
    const banner = document.getElementById('audio-unlock-banner');
    if (!audioSupported()) {
        if (banner) {
            banner.textContent = 'This browser cannot play MeshRelay audio. Use a current Chrome, Edge, or Firefox.';
            banner.style.background = '#B45309';
            banner.style.display = 'flex';
        }
        return;
    }
    const unlock = () => {
        try {
            ensureAudio();
            if (audioCtx.state === 'suspended') audioCtx.resume().then(markUnlocked).catch(() => {});
            else markUnlocked();
        } catch (_) {}
    };
    function markUnlocked() {
        if (audioCtx && audioCtx.state === 'running') {
            audioUnlocked = true;
            if (banner) banner.style.display = 'none';
            document.removeEventListener('click', unlock);
            document.removeEventListener('keydown', unlock);
            document.removeEventListener('touchstart', unlock);
        }
    }
    document.addEventListener('click', unlock);
    document.addEventListener('keydown', unlock);
    document.addEventListener('touchstart', unlock);
    if (banner) { banner.style.display = 'flex'; banner.onclick = unlock; }
}

// Resample mono float samples (linear; speech-grade).
function resample(input, fromRate, toRate) {
    if (fromRate === toRate) return input;
    const outLen = Math.max(1, Math.round(input.length * toRate / fromRate));
    const out = new Float32Array(outLen);
    const step = fromRate / toRate;
    for (let i = 0; i < outLen; i++) {
        const pos = i * step, i0 = Math.floor(pos), f = pos - i0;
        const a = input[Math.min(i0, input.length - 1)], b = input[Math.min(i0 + 1, input.length - 1)];
        out[i] = a + (b - a) * f;
    }
    return out;
}

// ─── Incoming audio ─────────────────────────────────────────────────────────

function onAudioFrame(buf) {
    // [0xA0][u32 channel][u16 len|sender][u16 len|agency][opus]
    const v = new DataView(buf);
    let o = 1;
    if (buf.byteLength < 9) return;
    const channel = v.getUint32(o); o += 4;
    const sl = v.getUint16(o); o += 2;
    const sender = new TextDecoder().decode(new Uint8Array(buf, o, sl)); o += sl;
    const al = v.getUint16(o); o += 2;
    const agency = new TextDecoder().decode(new Uint8Array(buf, o, al)); o += al;
    const opus = new Uint8Array(buf, o);
    if (!opus.length) return;

    noteTalk(agency, channel, sender, true);
    showReceiving(sender, agency, channel);
    playOpus(agency + '/' + sender, sender, agency, channel, opus);
}

// A unit's direct reply to this console: [0xA1][u16 len|sender][u16 len|agency][opus].
// Played and shown, never put in the radio log: direct audio between phones
// is not recorded either.
function onDirectFrame(buf) {
    const v = new DataView(buf);
    let o = 1;
    if (buf.byteLength < 5) return;
    const sl = v.getUint16(o); o += 2;
    if (o + sl + 2 > buf.byteLength) return;
    const sender = new TextDecoder().decode(new Uint8Array(buf, o, sl)); o += sl;
    const al = v.getUint16(o); o += 2;
    if (o + al > buf.byteLength) return;
    const agency = new TextDecoder().decode(new Uint8Array(buf, o, al)); o += al;
    const opus = new Uint8Array(buf, o);
    if (!opus.length) return;
    showDirectReceiving(sender, agency);
    playOpus('direct:' + agency + '/' + sender, sender, agency, null, opus);
}

// Decode one Opus frame from a talker and play it. channel null: direct
// audio, not kept for replay.
function playOpus(id, sender, agency, channel, opus) {
    if (!audioCtx || !playerNode || audioCtx.state !== 'running') {
        if (!audioUnlocked) { const b = document.getElementById('audio-unlock-banner'); if (b) b.style.display = 'flex'; }
        return;
    }
    if (volumeLevel > 0) bcRadioFrom(agency, sender);   // its body cam's own sound pauses (no double voice)
    let t = talkers.get(id);
    if (t) t.channel = channel;
    if (!t) {
        t = { ts: 0, lastHeard: 0, name: sender, agency, channel };
        t.decoder = new AudioDecoder({
            output: (data) => {
                try {
                    const pcm = new Float32Array(data.numberOfFrames);
                    data.copyTo(pcm, { planeIndex: 0, format: 'f32-planar' });
                    const samples = resample(pcm, data.sampleRate, audioCtx.sampleRate);
                    if (t.channel !== null) recordAudio(agency, t.channel, sender, samples);
                    playerNode.port.postMessage({ id, samples }, [samples.buffer]);
                } finally { data.close(); }
            },
            error: (e) => { console.warn('[dispatch] decoder error for ' + id, e); talkers.delete(id); },
        });
        t.decoder.configure({ codec: 'opus', sampleRate: OPUS_RATE, numberOfChannels: 1 });
        talkers.set(id, t);
    }
    t.lastHeard = performance.now();
    try {
        t.decoder.decode(new EncodedAudioChunk({ type: 'key', timestamp: t.ts, data: opus }));
        t.ts += 20000;
    } catch (e) {
        console.warn('[dispatch] decode failed', e);
    }
}

// Close decoders for talkers who have gone quiet.
setInterval(() => {
    const now = performance.now();
    for (const [id, t] of talkers) {
        if (now - t.lastHeard > 10000) {
            try { t.decoder.close(); } catch (_) {}
            talkers.delete(id);
        }
    }
}, 5000);

let receivingTimer = null;
function showReceiving(sender, agency, channel) {
    setReceiving(`${unitLabel(agency, sender)} · ${channelLabel(agency, channel)}`);
}

function setReceiving(text) {
    document.getElementById('status-receiving').style.display = 'flex';
    document.getElementById('receiving-from').textContent = text;
    if (!isPTT && playAnalyser && !vizAnimId) drawViz(playAnalyser);
    if (receivingTimer) clearTimeout(receivingTimer);
    receivingTimer = setTimeout(() => {
        document.getElementById('status-receiving').style.display = 'none';
        document.getElementById('receiving-from').textContent = '';
        if (!isPTT) clearViz();
    }, 900);
}

// ─── Direct talk: one unit, not the channel ─────────────────────────────────
//
// "Talk to unit" points the PTT at one unit (server dispatch_direct.go). The
// unit hears "Dispatch (<operator>)", the name a dispatch text carries, and
// can answer it by direct talk; the answer plays here with a Reply button.
// Units in the list carry direct: true when they can be talked to this way
// (a phone or ATAK plugin; never a radio gateway or bridge).

function isDirectTarget(agency, user) {
    return !!directTarget && directTarget.agency === agency && directTarget.user === user;
}

// The "Talk to unit" button for a unit row, popup ('button') or a list
// ('mini'). Nothing for a unit that cannot be talked to directly, except a
// disabled button with the reason in the popup.
function directButton(u, style) {
    if (!u) return '';
    const cls = style === 'mini' ? 'mini-btn direct-btn' : 'direct-btn';
    if (!u.direct) {
        return style === 'mini' ? ''
            : `<button class="${cls}" disabled title="Only a phone or ATAK plugin can be talked to directly. Radio gateways and bridges are reached on their channel.">Talk to unit</button>`;
    }
    if (isDirectTarget(u.agency_id, u.username)) {
        return `<button class="${cls} on" onclick="event.stopPropagation(); talkOnChannelAgain()" title="You are talking to this unit only. Click to talk on the channel again.">Talking to unit</button>`;
    }
    return `<button class="${cls}" onclick="event.stopPropagation(); talkToUnit('${escAttr(u.agency_id)}', '${escAttr(u.username)}')" title="Your talk goes to this unit only, not its channel">Talk to unit</button>`;
}

function talkToUnit(agency, user) {
    if (currentAgency && agency !== currentAgency) return;
    if (!ws || ws.readyState !== WebSocket.OPEN) { showTxNotice('Not connected.'); return; }
    if (isDirectTarget(agency, user)) return;
    stopPTT();
    directTarget = { agency, user };
    ws.send(JSON.stringify({ type: 'direct', agency, user }));
    if (map) map.closePopup();
    hideTxNotice();
    directChanged();
}

// Back to the channel that was selected before.
function talkOnChannelAgain() {
    if (!directTarget) return;
    stopPTT();
    directTarget = null;
    if (ws && ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: 'direct', user: '' }));
    directChanged();
}

function txChannelName() { return txKey ? channelLabel(...splitKey(txKey)) : 'the channel'; }

// The unit was lost (offline, or the server refused it): back to the channel, and say so.
function endDirectTalk(why) {
    if (!directTarget) return;
    talkOnChannelAgain();
    showTxNotice(`${why} Talking on ${txChannelName()} again.`);
}

function directChanged() {
    renderTxPanel(); renderUnits(); renderEmergencies(); renderDirectFrom();
}

// The server's answer to {"type":"direct"}.
function onDirectAnswer(m) {
    if (!isDirectTarget(m.agency, m.user) || m.ok) return;   // confirmed, or an older choice
    stopPTT();
    directTarget = null;                                       // the server is on the channel again
    directChanged();
    showTxNotice(`Cannot talk to ${m.user}: ${m.why || 'refused'}. Talking on ${txChannelName()} again.`);
}

// The server dropped the target (it went offline, or may no longer be reached).
function onDirectEnd(m) {
    if (!isDirectTarget(m.agency, m.user)) return;
    stopPTT();
    directTarget = null;
    directChanged();
    showTxNotice(`${m.user} ${m.why === 'offline' ? 'went offline' : 'cannot be reached: ' + m.why}. Talking on ${txChannelName()} again.`);
}

function onDirectUnplayable(m) {
    showTxNotice(`Direct talk from ${m.user} could not be played: ${m.why}.`);
}

// Who last talked to this console directly, with a Reply button (30 s).
let directFrom = null;
let directFromTimer = null;
function showDirectReceiving(sender, agency) {
    setReceiving(`${unitLabel(agency, sender)} · Direct to you`);
    directFrom = { agency, user: sender };
    renderDirectFrom();
    if (directFromTimer) clearTimeout(directFromTimer);
    directFromTimer = setTimeout(() => { directFrom = null; renderDirectFrom(); }, 30000);
}

function renderDirectFrom() {
    const row = document.getElementById('status-direct-from');
    if (!row) return;
    if (!directFrom) { row.style.display = 'none'; row.innerHTML = ''; return; }
    const replying = isDirectTarget(directFrom.agency, directFrom.user);
    row.style.display = 'flex';
    row.innerHTML = `<span class="status-dot dot-blue"></span><span>Direct from <b>${escHtml(unitLabel(directFrom.agency, directFrom.user))}</b></span>`
        + (replying ? '' : `<button class="mini-btn direct-btn" onclick="talkToUnit('${escAttr(directFrom.agency)}', '${escAttr(directFrom.user)}')">Reply</button>`);
}

// The server refused a console action (too many in a short time): say what
// was not done, and for a text message which one, so it can be sent again.
function onRefused(msg) {
    let text = msg.reason || 'An action was not done; try again.';
    if (msg.command === 'message' && msg.text) text += ` (message: "${msg.text}")`;
    showTxNotice(text);
}

let txNoticeTimer = null;
function showTxNotice(text) {
    const el = document.getElementById('tx-notice');
    if (!el) return;
    el.textContent = text;
    el.style.display = 'block';
    if (txNoticeTimer) clearTimeout(txNoticeTimer);
    txNoticeTimer = setTimeout(hideTxNotice, 8000);
}
function hideTxNotice() {
    const el = document.getElementById('tx-notice');
    if (el) el.style.display = 'none';
}

// ─── Microphone + PTT ───────────────────────────────────────────────────────

let micStream = null;
let micSource = null;
let micNode = null;
let micSink = null;
let micAnalyser = null;
let encoder = null;
let encTs = 0;
let encBuf = new Float32Array(OPUS_FRAME);
let encFill = 0;
let isPTT = false;
let floorState = 'idle';   // idle | requested | granted | queued | denied

async function requestMic() {
    const errEl = document.getElementById('mic-error-text');
    const httpBlocked = location.protocol === 'http:' && location.hostname !== 'localhost' && location.hostname !== '127.0.0.1';
    try {
        if (!navigator.mediaDevices || !navigator.mediaDevices.getUserMedia) {
            throw new Error('mediaDevices unavailable (requires HTTPS)');
        }
        micStream = await navigator.mediaDevices.getUserMedia({
            audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true, autoGainControl: true },
        });
        document.getElementById('status-mic-error').style.display = 'none';
    } catch (e) {
        document.getElementById('status-mic-error').style.display = 'flex';
        errEl.innerHTML = httpBlocked
            ? 'Talking needs HTTPS — open this console over https:// to use the microphone. Listening works.'
            : 'Microphone blocked — <a href="#" onclick="requestMic(); return false;">Retry</a>';
        console.warn('Mic unavailable:', e);
    }
}

function makeEncoder() {
    const enc = new AudioEncoder({
        output: (chunk) => {
            if (!ws || ws.readyState !== WebSocket.OPEN) return;
            const out = new Uint8Array(1 + chunk.byteLength);
            out[0] = FRAME_AUDIO_IN;
            chunk.copyTo(out.subarray(1));
            ws.send(out.buffer);
        },
        error: (e) => { console.error('[dispatch] encoder error', e); stopPTT(); },
    });
    enc.configure({
        codec: 'opus', sampleRate: OPUS_RATE, numberOfChannels: 1, bitrate: 24000,
        opus: { frameDuration: 20000, complexity: 5 },
    });
    return enc;
}

// Feed captured samples (context rate) to the encoder in 20 ms / 16 kHz frames.
function onMicSamples(samples) {
    if (!isPTT || !encoder) return;
    const pcm = resample(samples, audioCtx.sampleRate, OPUS_RATE);
    let i = 0;
    while (i < pcm.length) {
        const n = Math.min(OPUS_FRAME - encFill, pcm.length - i);
        encBuf.set(pcm.subarray(i, i + n), encFill);
        encFill += n; i += n;
        if (encFill === OPUS_FRAME) {
            const frame = new AudioData({
                format: 'f32', sampleRate: OPUS_RATE, numberOfFrames: OPUS_FRAME,
                numberOfChannels: 1, timestamp: encTs, data: encBuf,
            });
            encTs += 20000;
            try { encoder.encode(frame); } finally { frame.close(); }
            encBuf = new Float32Array(OPUS_FRAME);
            encFill = 0;
        }
    }
}

async function startPTT(e) {
    if (e) e.preventDefault();
    if (isPTT) return;
    if (!audioSupported()) return;
    if (!micStream) {
        document.getElementById('status-mic-error').style.display = 'flex';
        if (location.protocol === 'https:') requestMic();
        return;
    }
    if (!ws || ws.readyState !== WebSocket.OPEN || !txKey) return;

    isPTT = true;
    setPttUi('requested');
    ws.send(JSON.stringify({ type: 'ptt', down: true }));
    try {
        await ensureAudio();
        if (!isPTT) return;                      // released while starting
        encoder = makeEncoder();
        encTs = 0; encFill = 0;
        micSource = audioCtx.createMediaStreamSource(micStream);
        micNode = new AudioWorkletNode(audioCtx, 'mr-capture', { numberOfInputs: 1, numberOfOutputs: 1 });
        micNode.port.onmessage = (ev) => onMicSamples(ev.data);
        micSink = audioCtx.createGain();
        micSink.gain.value = 0;                  // keep the node pulled, never audible
        micAnalyser = audioCtx.createAnalyser();
        micAnalyser.fftSize = 256;
        micSource.connect(micNode).connect(micSink).connect(audioCtx.destination);
        micSource.connect(micAnalyser);
        drawViz(micAnalyser);
    } catch (err) {
        console.error('PTT start error:', err);
        stopPTT();
    }
}

function stopPTT() {
    if (!isPTT) return;
    isPTT = false;
    if (ws && ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: 'ptt', down: false }));
    try {
        if (micNode) { micNode.port.onmessage = null; micNode.disconnect(); }
        if (micSource) micSource.disconnect();
        if (micSink) micSink.disconnect();
        if (encoder && encoder.state !== 'closed') { encoder.flush().catch(() => {}).finally(() => { try { encoder.close(); } catch (_) {} }); }
    } catch (_) {}
    micNode = micSource = micSink = micAnalyser = null;
    setTimeout(() => { if (!isPTT) encoder = null; }, 200);
    setPttUi('idle');
    clearViz();
}

// Floor / emergency packets from the server, same layout the apps receive.
function onControlPacket(buf) {
    const v = new DataView(buf);
    const type = v.getUint8(0);
    let o = 1;
    const str = () => { const n = v.getUint16(o); o += 2; const s = new TextDecoder().decode(new Uint8Array(buf, o, n)); o += n; return s; };
    try {
        if (type === 0x21) {            // granted: [i32 ch][str user][u16 dur][u8 queuePos]
            o += 4; str(); o += 2;
            const queuePos = v.getUint8(o);
            if (isPTT) setPttUi(queuePos > 0 ? 'queued' : 'granted', queuePos);
        } else if (type === 0x22) {     // denied: [i32 ch][u8 reason][u8 queuePos][str holder]
            o += 4;
            const reason = v.getUint8(o++); const queuePos = v.getUint8(o++); const holder = str();
            if (!isPTT) return;
            if (queuePos > 0) setPttUi('queued', queuePos, holder);
            else { setPttUi('denied', 0, holder, reason); stopPttAfterDeny(); }
        } else if (type === 0x23) {     // preempted: [i32 ch][str by][u8 pri]
            o += 4; const by = str();
            if (isPTT) { setPttUi('denied', 0, by, 'preempted'); stopPttAfterDeny(); }
        } else if (type === 0x26) {     // emergency: [i32 ch][str user][u8 active]
            const ch = v.getInt32(o); o += 4; const user = str(); const active = v.getUint8(o) === 1;
            showEmergency(ch, user, active);
        }
    } catch (e) { console.warn('[dispatch] bad control packet', e); }
}

// The server's transmit limit on keying a radio (bridge_tx.go: bridgeMaxTx,
// then silence for bridgeTxGap before the next transmission). It arrives as
// FLOOR_PREEMPTED by "Transmit limit", the same packet phones get (they show
// "Preempted by Transmit limit"); the console says what happened and what
// to do instead of "Interrupted by Transmit limit".
const TX_LIMIT_BY = 'Transmit limit';
const TX_LIMIT_TEXT = 'Transmit limit: 60 seconds on a radio channel. Release, wait 2 seconds and key again.';
const TX_LIMIT_DIRECT_TEXT = 'Transmit limit: 60 seconds talking to a unit. Release, wait 2 seconds and key again.';

let denyTimer = null;
function stopPttAfterDeny() {
    // Stop sending, but keep the "busy" message on screen for a moment (the
    // transmit limit's longer: it says what to do).
    // stopPTT() resets the floor state and its detail: keep both (without
    // the detail a busy or preempted notice read only "Channel busy").
    const keepUi = floorState, keepDetail = lastFloorDetail;
    const txLimit = keepDetail.reason === 'preempted' && keepDetail.holder === TX_LIMIT_BY;
    isPTT = true; stopPTT();
    floorState = keepUi;
    lastFloorDetail = keepDetail;
    renderFloorState(lastFloorDetail);
    if (denyTimer) clearTimeout(denyTimer);
    denyTimer = setTimeout(() => { if (!isPTT) setPttUi('idle'); }, txLimit ? 6000 : 2500);
}

let lastFloorDetail = {};
function setPttUi(state, queuePos = 0, holder = '', reason = null) {
    floorState = state;
    lastFloorDetail = { queuePos, holder, reason };
    renderFloorState(lastFloorDetail);
}

function renderFloorState({ queuePos, holder, reason }) {
    const btn = document.getElementById('ptt-btn');
    const tx = document.getElementById('status-transmitting');
    const txText = document.getElementById('transmitting-text');
    const ready = document.getElementById('status-ready');
    btn.classList.toggle('active', floorState === 'granted' || floorState === 'requested');
    btn.classList.toggle('busy', floorState === 'denied' || floorState === 'queued');
    const show = floorState !== 'idle';
    tx.style.display = show ? 'flex' : 'none';
    ready.style.display = show ? 'none' : 'flex';
    if (!txText) return;
    if (floorState === 'requested') txText.textContent = directTarget ? `Talking to ${directTarget.user}…` : 'Transmitting…';
    else if (floorState === 'granted') txText.textContent = directTarget ? `Talking to ${directTarget.user} only` : 'Transmitting';
    else if (floorState === 'queued') txText.textContent = `Queued #${queuePos}` + (holder ? ` — ${holder} is talking` : '');
    else if (floorState === 'denied' && directTarget) txText.textContent = reason === 'preempted'
        ? (holder === TX_LIMIT_BY ? TX_LIMIT_DIRECT_TEXT : `Interrupted by ${holder || 'the server'}`)
        : `Cannot talk to ${holder || directTarget.user}`;
    else if (floorState === 'denied') txText.textContent = reason === 'preempted'
        ? (holder === TX_LIMIT_BY ? TX_LIMIT_TEXT : `Interrupted by ${holder || 'a higher priority user'}`)
        : (reason === 1 ? 'Not allowed to talk on this channel' : `Channel busy${holder ? ' — ' + holder + ' is talking' : ''}`);
}

function showEmergency(ch, user, active) {
    handleEmergency({ agency: txAgency(), channel: ch, user, active });
}

// Hold Space to talk (when not typing in a field).
document.addEventListener('keydown', (e) => {
    if (e.code !== 'Space' || e.repeat) return;
    const tag = (e.target && e.target.tagName) || '';
    if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return;
    e.preventDefault();
    startPTT();
});
document.addEventListener('keyup', (e) => {
    if (e.code !== 'Space') return;
    const tag = (e.target && e.target.tagName) || '';
    if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return;
    e.preventDefault();
    stopPTT();
});
window.addEventListener('blur', () => stopPTT());

// ─── Volume ─────────────────────────────────────────────────────────────────

function setVolume(val) {
    volumeLevel = parseFloat(val);
    document.getElementById('volume-display').textContent = Math.round(volumeLevel * 100) + '%';
    if (playGain) playGain.gain.value = volumeLevel;
}

// ─── Unit status ───────────────────────────────────────────────────────────

const STATUS_NAMES = ['No status', 'Available', 'Busy', 'En route', 'On scene', 'Out of service'];
const STATUS_COLORS = ['#8B949E', '#22C55E', '#F59E0B', '#3B82F6', '#58A6FF', '#EF4444'];
function statusColor(code) { return STATUS_COLORS[code] || '#8B949E'; }

function setUnitStatus(agency, user, code) {
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    ws.send(JSON.stringify({ type: 'status', agency, user, code: parseInt(code, 10) }));
}

function onStatus(m) {
    const u = units.find(x => x.agency_id === m.agency && x.username === m.user);
    if (u) u.status = m.code ? { code: m.code, name: m.name, by: m.by, at: m.at } : null;
    radioLog.unshift({ agency: m.agency, channel: u ? u.channel : 0, user: m.user, start: Date.now(), end: Date.now(),
        note: `Status: ${m.name || 'cleared'}${m.by ? ' (by ' + m.by + ')' : ''}`, heard: false, pcm: [], pcmLen: 0 });
    renderUnits(); renderLog();
}

// ─── Messages ──────────────────────────────────────────────────────────────

const messages = [];

// Incoming messages count as read once this console is on screen and in
// focus; the unit then sees "Read" (the server tells it, once).
function consoleIsLooking() { return document.visibilityState === 'visible' && document.hasFocus(); }

function markVisibleMessagesRead() {
    if (!consoleIsLooking() || !ws || ws.readyState !== WebSocket.OPEN) return;
    const ids = messages.filter(m => m.dir === 'in' && !m.read && !m.readSent).map(m => m.id);
    if (!ids.length) return;
    messages.forEach(m => { if (ids.includes(m.id)) m.readSent = true; });
    ws.send(JSON.stringify({ type: 'read', ids }));
}
document.addEventListener('visibilitychange', () => { markVisibleMessagesRead(); renderMessages(); });
window.addEventListener('focus', () => { markVisibleMessagesRead(); renderMessages(); });

function onMessage(m, live) {
    messages.push(m);
    if (messages.length > 300) messages.shift();
    if (live && m.dir === 'in') chime();
    if (live) { markVisibleMessagesRead(); renderMessages(); }
}

function onMessageRead(id) {
    const m = messages.find(x => x.id === id);
    if (m) m.read = true;
    renderMessages();
}

function renderMessages() {
    const el = document.getElementById('msg-list');
    const badge = document.getElementById('msg-unread');
    const unread = messages.filter(m => m.dir === 'in' && !m.read && !m.readSent).length;
    badge.style.display = unread ? 'inline' : 'none';
    badge.textContent = unread;
    if (!messages.length) { el.innerHTML = '<div class="empty-small">No messages yet</div>'; return; }
    el.innerHTML = messages.slice(-80).map(m => {
        const who = m.dir === 'in'
            ? (m.tak_uid
                ? `<b onclick="messageTak('${escAttr(m.agency)}', '${escAttr(m.tak_uid)}', '${escAttr(m.from)}', '${escAttr(m.tak_source || '')}')">${escHtml(m.from)}</b> <span class="tak-tag">TAK</span>${m.tak_source === 'master' ? ' (master)' : ''} → Dispatch`
                : `<b onclick="messageUnit('${escAttr(m.agency)}', '${escAttr(m.from)}')">${escHtml(m.from)}</b> → Dispatch`)
            : `${escHtml(m.from)} → <b>${escHtml(m.to)}</b>${m.queued ? ` · ${m.queued} offline (will deliver)` : ''}${m.not_queued && (m.sent || m.queued) ? ` · ${m.not_queued} offline not delivered (${escHtml(m.not_sent || '')})` : ''}${!m.sent && !m.queued ? ((m.tak_uid || m.not_sent) ? ` · not delivered${m.not_sent ? ' (' + escHtml(m.not_sent) + ')' : ''}` : ' · nobody reached') : ''}`;
        const unreadCls = m.dir === 'in' && !m.read && !m.readSent ? ' unread' : '';
        return `<div class="msg ${m.dir}${unreadCls}"><div class="msg-meta">${who} · ${fmtTime(m.at)}</div>${escHtml(m.text)}</div>`;
    }).join('');
    el.scrollTop = el.scrollHeight;
}

function renderMsgTargets() {
    const sel = document.getElementById('msg-target');
    if (!sel || sel === document.activeElement) return;
    const prev = sel.value;
    let html = '';
    if (txKey) {
        const [agency, ch] = splitKey(txKey);
        const info = channelInfo(agency, ch);
        if (isSharedRow(info)) {
            // Console messages stay inside the agency: on a shared channel
            // they reach this agency's units on it only.
            if (agency) html += `<option value="ch|${escHtml(txKey)}">Your units on ${escHtml(channelLabel(agency, ch))}</option>`;
        } else if (ch !== 'all') html += `<option value="ch|${escHtml(txKey)}">Everyone on ${escHtml(channelLabel(agency, ch))}</option>`;
    }
    for (const a of directory.agencies) html += `<option value="all|${escHtml(a.id)}">All units · ${escHtml(a.name)}</option>`;
    for (const u of [...units].sort((x, y) => x.username.localeCompare(y.username))) {
        html += `<option value="unit|${escHtml(u.agency_id)}|${escHtml(u.username)}">${escHtml(unitLabel(u.agency_id, u.username))}</option>`;
    }
    for (const t of [...takUnits].sort((x, y) => x.callsign.localeCompare(y.callsign))) {
        html += `<option value="${takTargetValue(t.agency, t.uid, t.source)}" data-callsign="${escHtml(t.callsign)}">${escHtml(t.callsign)} (${t.source === 'master' ? 'TAK, master' : 'TAK'})</option>`;
    }
    sel.innerHTML = html;
    if (prev && [...sel.options].some(o => o.value === prev)) sel.value = prev;
}

function messageUnit(agency, user) {
    renderMsgTargets();
    const sel = document.getElementById('msg-target');
    const v = `unit|${agency}|${user}`;
    if (![...sel.options].some(o => o.value === v)) {
        const o = document.createElement('option');
        o.value = v; o.textContent = `${user} (offline)`;
        sel.appendChild(o);
    }
    sel.value = v;
    document.getElementById('msg-text').focus();
}

// A TAK user as a message target: "tak|agency|uid", or "takm|agency|uid" for
// a user on the master TAK server (sent from the agency's contact there).
function takTargetValue(agency, uid, source) {
    return escHtml(`${source === 'master' ? 'takm' : 'tak'}|${agency}|${uid}`);
}

function messageTak(agency, uid, callsign, source) {
    renderMsgTargets();
    const sel = document.getElementById('msg-target');
    const v = `${source === 'master' ? 'takm' : 'tak'}|${agency}|${uid}`;
    if (![...sel.options].some(o => o.value === v)) {
        const o = document.createElement('option');
        o.value = v; o.textContent = `${callsign || 'TAK user'} (${source === 'master' ? 'TAK, master' : 'TAK'})`;
        o.dataset.callsign = callsign || '';
        sel.appendChild(o);
    }
    sel.value = v;
    document.getElementById('msg-text').focus();
}

function takPopup(uid) {
    const t = takUnits.find(x => x.uid === uid);
    if (!t) return 'No longer reporting';
    const rows = [
        [t.group, t.role].filter(Boolean).join(' · '),
        `TAK user${t.source === 'master' ? ' · via the master TAK server' : ''}${!currentAgency ? ' · ' + escHtml(agencyName(t.agency)) : ''}${t.device ? ' · ' + escHtml(t.device) : ''}`,
        `Position ${ago(Date.parse(t.at))}${t.stale ? ' (stale)' : ''}`,
        t.speed > 0.5 ? `Moving ${Math.round(t.speed * 2.237)} mph, heading ${Math.round(t.course || 0)}°` : '',
        t.battery ? `Battery ${t.battery}%` : '',
        `${t.lat.toFixed(5)}, ${t.lon.toFixed(5)}`,
    ].filter(Boolean).map(r => `<div class="popup-row">${escHtml(r)}</div>`).join('');
    return `<div class="popup-title">${escHtml(t.callsign)} <span class="tak-tag">TAK</span></div>${rows}
        <div class="popup-actions"><button onclick="messageTak('${escAttr(t.agency)}', '${escAttr(t.uid)}', '${escAttr(t.callsign)}', '${escAttr(t.source || '')}')">Message</button></div>`;
}

// ATAK team colors.
const TAK_TEAMS = { white: '#FFFFFF', yellow: '#FACC15', orange: '#F97316', magenta: '#D946EF', red: '#EF4444', maroon: '#9F1239',
    purple: '#8B5CF6', 'dark blue': '#1E40AF', blue: '#3B82F6', cyan: '#22D3EE', teal: '#14B8A6', green: '#22C55E',
    'dark green': '#166534', brown: '#92400E' };
function takTeamColor(group) { return TAK_TEAMS[(group || '').toLowerCase()] || '#22D3EE'; }

function sendMessage() {
    const input = document.getElementById('msg-text');
    const text = input.value.trim();
    const sel = document.getElementById('msg-target');
    const target = sel.value;
    if (!text || !target || !ws || ws.readyState !== WebSocket.OPEN) return;
    const parts = target.split('|');
    const msg = { type: 'message', text };
    if (parts[0] === 'unit') msg.unit = { agency: parts[1], user: parts.slice(2).join('|') };
    else if (parts[0] === 'tak') msg.tak = { agency: parts[1], uid: parts.slice(2).join('|') };
    else if (parts[0] === 'takm') msg.tak = { agency: parts[1], uid: parts.slice(2).join('|'), source: 'master' };
    // The callsign the console shows: the server's history label when it
    // does not list the TAK user (never used for routing).
    if (msg.tak) msg.tak.callsign = (sel.selectedOptions[0]?.dataset.callsign || '').slice(0, 64);
    else if (parts[0] === 'ch') msg.to_channel = parts[1];
    else msg.to_agency = parts[1];
    ws.send(JSON.stringify(msg));
    input.value = '';
}

function chime() {
    try {
        ensureAudio();
        const t0 = audioCtx.currentTime;
        [880, 1320].forEach((f, i) => {
            const o = audioCtx.createOscillator(), g = audioCtx.createGain();
            o.frequency.value = f;
            g.gain.setValueAtTime(0.08, t0 + i * 0.12);
            g.gain.exponentialRampToValueAtTime(0.0001, t0 + i * 0.12 + 0.18);
            o.connect(g).connect(audioCtx.destination);
            o.start(t0 + i * 0.12); o.stop(t0 + i * 0.12 + 0.2);
        });
    } catch (_) {}
}

// ─── Server recordings ─────────────────────────────────────────────────────

// A finished recording: attach it to its live log entry so it can be replayed
// even if this console was not monitoring that channel.
function onRecording(r) {
    for (const e of radioLog) {
        if (!e.recId && !e.emergency && !e.note && e.agency === r.agency && e.user === r.user
            && (e.channel === r.channel || e.channel === 'all')
            && Math.abs(e.start - r.start) < 3000) {
            e.recId = r.id;
            e.transcribing = !!r.transcribing;
            break;
        }
    }
    renderLog();
}

// A transcript of a recording (server-side speech recognition).
function onTranscript(t) {
    for (const e of radioLog) {
        if (e.recId === t.id) { e.text = t.text || ''; e.transcribing = false; break; }
    }
    renderLog();
    const h = historyRows.find(r => r.id === t.id);
    if (h) { h.text = t.text || ''; h.transcribed = true; renderHistory(); }
}

// The transcript line shown under a transmission.
function transcriptRow(text, pending, cols = 5) {
    const lead = '<td></td>'.repeat(cols - 4);
    if (pending) return `<tr class="trx">${lead}<td colspan="4" class="trx-text pending">transcribing…</td></tr>`;
    if (!text) return '';
    return `<tr class="trx">${lead}<td colspan="4" class="trx-text" title="Machine transcript — may contain mistakes">${escHtml(text)}</td></tr>`;
}

function showLogTab(name) {
    document.querySelectorAll('.log-tab').forEach(t => t.classList.toggle('active', t.dataset.logtab === name));
    const live = name === 'live';
    document.getElementById('live-wrap').style.display = live ? 'block' : 'none';
    document.getElementById('live-tools').style.display = live ? 'flex' : 'none';
    document.getElementById('history-wrap').style.display = live ? 'none' : 'block';
    document.getElementById('history-tools').style.display = live ? 'none' : 'flex';
    if (!live) {
        const d = document.getElementById('hist-date');
        if (!d.value) d.value = new Date(Date.now() - new Date().getTimezoneOffset() * 60000).toISOString().slice(0, 10);
        const sel = document.getElementById('hist-channel');
        const prev = sel.value;
        sel.innerHTML = '<option value="">All channels</option>' + directory.channels.map(c =>
            `<option value="${escHtml(c.agency)}|${c.channel}">${escHtml(channelLabel(c.agency, c.channel))}${isSharedRow(c) ? ' · shared' : (!currentAgency ? ' · ' + escHtml(agencyName(c.agency)) : '')}</option>`).join('');
        sel.value = prev;
        searchRecordings();
    }
}

let historyRows = [];
async function searchRecordings() {
    const date = document.getElementById('hist-date').value;
    const ch = document.getElementById('hist-channel').value;
    const unit = document.getElementById('hist-unit').value.trim();
    const words = document.getElementById('hist-text').value.trim();
    const q = new URLSearchParams({ date, limit: 500 });
    if (ch) { const [a, n] = ch.split('|'); q.set('agency', a); q.set('channel', n); }
    if (unit) q.set('user', unit);
    if (words) q.set('text', words);
    try {
        const r = await fetch('/api/recordings?' + q.toString(), { credentials: 'same-origin' });
        historyRows = await r.json();
    } catch (e) { historyRows = []; }
    histSelected.clear();
    document.getElementById('hist-empty').style.display = historyRows.length ? 'none' : 'block';
    document.getElementById('hist-empty').textContent = historyRows.length ? '' : `No recordings on ${date}${ch || unit || words ? ' matching that filter' : ''}.`;
    renderHistory();
}

function renderHistory() {
    const body = document.getElementById('hist-body');
    body.innerHTML = historyRows.map((r, i) => `<tr>
        <td class="hist-sel"><input type="checkbox" class="hist-check" ${histSelected.has(r.id) ? 'checked' : ''} onchange="toggleHistRow('${escAttr(r.id)}', this.checked)" title="Select for download"></td>
        <td>${fmtTime(r.start)}</td>
        <td class="log-ch" title="${escHtml(recChannelLabel(r))}">${escHtml(recChannelLabel(r))}${r.shared ? '<span class="ch-kind">shared</span>' : escHtml(agencySuffix(r.agency))}</td>
        <td><span class="log-unit">${escHtml(recUserLabel(r))}</span></td>
        <td>${fmtDur(r.duration_ms)}</td>
        <td>${playButton('rec:' + r.id, 'Play')}</td></tr>${transcriptRow(r.text, false, 6)}`).join('');
    updateHistSelection();
}

// A recording on a shared channel, or another agency's on an LMR bridge's
// channel, carries the channel's current name (the row it is on here may be
// another agency's) and the talker's agency name when it is not this
// console's.
function recChannelLabel(r) { return (r.shared || r.channel_name) ? (r.channel_name || `Channel ${r.channel}`) : channelLabel(r.agency, r.channel); }
function recUserLabel(r) { return r.agency_name ? `${r.user} (${r.agency_name})` : r.user; }

// Fetch a recording's .mrr file ([u32 ms][u16 len][Opus] frames).
async function fetchRecording(id) {
    const r = await fetch(`/api/recordings/${encodeURIComponent(id)}/audio`, { credentials: 'same-origin' });
    if (!r.ok) throw new Error('HTTP ' + r.status);
    return r.arrayBuffer();
}

// Decode a recording to mono PCM at `rate`, pauses preserved.
async function decodeRecording(buf, rate) {
    const v = new DataView(buf);
    const frames = [];
    for (let o = 0; o + 6 <= buf.byteLength;) {
        const at = v.getUint32(o), n = v.getUint16(o + 4);
        o += 6;
        if (o + n > buf.byteLength) break;
        frames.push({ at, data: new Uint8Array(buf, o, n) });
        o += n;
    }
    if (!frames.length) return new Float32Array(0);
    const total = Math.ceil((frames[frames.length - 1].at + 40) / 1000 * rate);
    const out = new Float32Array(total);
    await new Promise((resolve) => {
        const dec = new AudioDecoder({
            output: (d) => {
                try {
                    const pcm = new Float32Array(d.numberOfFrames);
                    d.copyTo(pcm, { planeIndex: 0, format: 'f32-planar' });
                    const res = resample(pcm, d.sampleRate, rate);
                    const at = Math.round(d.timestamp / 1e6 * rate);
                    out.set(res.subarray(0, Math.max(0, Math.min(res.length, total - at))), at);
                } finally { d.close(); }
            },
            error: () => resolve(),
        });
        dec.configure({ codec: 'opus', sampleRate: OPUS_RATE, numberOfChannels: 1 });
        for (const f of frames) {
            try { dec.decode(new EncodedAudioChunk({ type: 'key', timestamp: f.at * 1000, data: f.data })); } catch (_) {}
        }
        dec.flush().then(() => { dec.close(); resolve(); }).catch(() => resolve());
    });
    return out;
}

// Fetch a recording, decode its Opus frames, and play it (gaps preserved).
async function playRecording(id) {
    if (!audioSupported()) return;
    const key = 'rec:' + id;
    stopPlayback();
    const token = playToken;
    playingKey = key;          // shows Stop while it loads, so a second click cancels
    refreshPlayButtons();
    let out = null;
    try {
        await ensureAudio();
        out = await decodeRecording(await fetchRecording(id), audioCtx.sampleRate);
    } catch (e) { console.warn('[dispatch] recording playback failed', e); }
    if (token !== playToken) return;   // stopped, or something else started
    if (!out || !out.length) return stopPlayback();
    startPlayback(key, out);
}

// ─── Download recordings as a zip ─────────────────────────────────────────────
//
// The selected recordings become WAV files (16 kHz mono — plays anywhere)
// plus transcripts.csv, zipped in the browser.

const histSelected = new Set();

function toggleHistRow(id, on) {
    if (on) histSelected.add(id); else histSelected.delete(id);
    updateHistSelection();
}

function toggleHistAll(on) {
    histSelected.clear();
    if (on) historyRows.forEach(r => histSelected.add(r.id));
    document.querySelectorAll('.hist-check').forEach(c => { c.checked = on; });
    updateHistSelection();
}

function updateHistSelection() {
    const btn = document.getElementById('hist-download');
    const n = histSelected.size;
    if (btn) {
        btn.disabled = n === 0 || histDownloading;
        btn.textContent = histDownloading ? btn.textContent : (n ? `Download (${n})` : 'Download');
    }
    const all = document.getElementById('hist-all');
    if (all) {
        all.checked = n > 0 && n === historyRows.length;
        all.indeterminate = n > 0 && n < historyRows.length;
    }
}

function wavFile(pcm, rate) {
    const b = new ArrayBuffer(44 + pcm.length * 2);
    const v = new DataView(b);
    const str = (o, t) => { for (let i = 0; i < t.length; i++) v.setUint8(o + i, t.charCodeAt(i)); };
    str(0, 'RIFF'); v.setUint32(4, 36 + pcm.length * 2, true); str(8, 'WAVE');
    str(12, 'fmt '); v.setUint32(16, 16, true); v.setUint16(20, 1, true); v.setUint16(22, 1, true);
    v.setUint32(24, rate, true); v.setUint32(28, rate * 2, true); v.setUint16(32, 2, true); v.setUint16(34, 16, true);
    str(36, 'data'); v.setUint32(40, pcm.length * 2, true);
    for (let i = 0; i < pcm.length; i++) {
        const x = Math.max(-1, Math.min(1, pcm[i]));
        v.setInt16(44 + i * 2, x < 0 ? x * 0x8000 : x * 0x7FFF, true);
    }
    return new Uint8Array(b);
}

const CRC_TABLE = (() => {
    const t = new Uint32Array(256);
    for (let n = 0; n < 256; n++) {
        let c = n;
        for (let k = 0; k < 8; k++) c = c & 1 ? 0xEDB88320 ^ (c >>> 1) : c >>> 1;
        t[n] = c >>> 0;
    }
    return t;
})();
function crc32(data) {
    let c = 0xFFFFFFFF;
    for (let i = 0; i < data.length; i++) c = CRC_TABLE[(c ^ data[i]) & 0xFF] ^ (c >>> 8);
    return (c ^ 0xFFFFFFFF) >>> 0;
}

// A plain (stored, uncompressed) zip — what every OS opens natively.
function makeZip(files) {
    const enc = new TextEncoder();
    const parts = [], central = [];
    let offset = 0;
    const now = new Date();
    const dosTime = (now.getHours() << 11) | (now.getMinutes() << 5) | (now.getSeconds() >> 1);
    const dosDate = ((now.getFullYear() - 1980) << 9) | ((now.getMonth() + 1) << 5) | now.getDate();
    for (const f of files) {
        const name = enc.encode(f.name);
        const crc = crc32(f.data);
        const h = new DataView(new ArrayBuffer(30));
        h.setUint32(0, 0x04034b50, true); h.setUint16(4, 20, true); h.setUint16(6, 0x0800, true); h.setUint16(8, 0, true);
        h.setUint16(10, dosTime, true); h.setUint16(12, dosDate, true); h.setUint32(14, crc, true);
        h.setUint32(18, f.data.length, true); h.setUint32(22, f.data.length, true); h.setUint16(26, name.length, true);
        parts.push(new Uint8Array(h.buffer), name, f.data);
        const c = new DataView(new ArrayBuffer(46));
        c.setUint32(0, 0x02014b50, true); c.setUint16(4, 20, true); c.setUint16(6, 20, true); c.setUint16(8, 0x0800, true);
        c.setUint16(12, dosTime, true); c.setUint16(14, dosDate, true); c.setUint32(16, crc, true);
        c.setUint32(20, f.data.length, true); c.setUint32(24, f.data.length, true); c.setUint16(28, name.length, true);
        c.setUint32(42, offset, true);
        central.push(new Uint8Array(c.buffer), name);
        offset += 30 + name.length + f.data.length;
    }
    const cdSize = central.reduce((n, p) => n + p.length, 0);
    const e = new DataView(new ArrayBuffer(22));
    e.setUint32(0, 0x06054b50, true); e.setUint16(8, files.length, true); e.setUint16(10, files.length, true);
    e.setUint32(12, cdSize, true); e.setUint32(16, offset, true);
    return new Blob([...parts, ...central, new Uint8Array(e.buffer)], { type: 'application/zip' });
}

function fileSafe(s) { return String(s).replace(/[^A-Za-z0-9._-]+/g, '-').replace(/^-+|-+$/g, '').slice(0, 40) || 'x'; }

let histDownloading = false;
async function downloadSelectedRecordings() {
    const rows = historyRows.filter(r => histSelected.has(r.id)).sort((a, b) => a.start - b.start);
    if (!rows.length || histDownloading) return;
    if (typeof AudioDecoder === 'undefined') { alert('This browser cannot decode the recordings. Use a current Chrome, Edge, Firefox or Safari.'); return; }
    const totalSec = rows.reduce((n, r) => n + r.duration_ms, 0) / 1000;
    if (totalSec > 4 * 3600) { alert('That is more than 4 hours of audio. Select fewer recordings and download them in parts.'); return; }
    histDownloading = true;
    const btn = document.getElementById('hist-download');
    const RATE = 16000;
    const files = [];
    const csv = [['time', 'agency', 'channel', 'unit', 'seconds', 'file', 'transcript']];
    const used = new Set();
    let failed = 0;
    try {
        for (let i = 0; i < rows.length; i++) {
            const r = rows[i];
            btn.textContent = `Preparing ${i + 1}/${rows.length}…`;
            const d = new Date(r.start);
            const pad = (n) => String(n).padStart(2, '0');
            const stamp = `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}_${pad(d.getHours())}-${pad(d.getMinutes())}-${pad(d.getSeconds())}`;
            let name = `${stamp}_${fileSafe(recChannelLabel(r))}_${fileSafe(r.user)}`;
            while (used.has(name)) name += '_';
            used.add(name);
            try {
                const pcm = await decodeRecording(await fetchRecording(r.id), RATE);
                files.push({ name: name + '.wav', data: wavFile(pcm, RATE) });
            } catch (e) {
                failed++;
                name = '';
            }
            csv.push([d.toISOString(), r.agency_name || agencyName(r.agency), recChannelLabel(r), r.user,
                (r.duration_ms / 1000).toFixed(1), name ? name + '.wav' : '(could not be downloaded)', r.text || '']);
        }
        const csvText = '\ufeff' + csv.map(row => row.map(v => `"${String(v).replace(/"/g, '""')}"`).join(',')).join('\r\n');
        files.push({ name: 'transcripts.csv', data: new TextEncoder().encode(csvText) });
        const date = document.getElementById('hist-date').value || new Date().toISOString().slice(0, 10);
        const a = document.createElement('a');
        a.href = URL.createObjectURL(makeZip(files));
        a.download = `recordings-${date}.zip`;
        a.click();
        setTimeout(() => URL.revokeObjectURL(a.href), 5000);
        if (failed) alert(`${failed} recording(s) could not be downloaded; they are listed in transcripts.csv.`);
    } finally {
        histDownloading = false;
        updateHistSelection();
    }
}

// ─── Visualizer ────────────────────────────────────────────────────────────

function clearViz() {
    if (vizAnimId) { cancelAnimationFrame(vizAnimId); vizAnimId = null; }
    const canvas = document.getElementById('audio-visualizer');
    const ctx = canvas.getContext('2d');
    ctx.clearRect(0, 0, canvas.width, canvas.height);
    ctx.strokeStyle = 'rgba(31,111,235,0.3)';
    ctx.lineWidth = 1.5;
    ctx.beginPath();
    ctx.moveTo(0, canvas.height / 2);
    ctx.lineTo(canvas.width, canvas.height / 2);
    ctx.stroke();
}

function drawViz(analyser) {
    if (vizAnimId) { cancelAnimationFrame(vizAnimId); vizAnimId = null; }
    if (!analyser) { clearViz(); return; }
    const canvas = document.getElementById('audio-visualizer');
    const ctx = canvas.getContext('2d');
    const bufLen = analyser.frequencyBinCount;
    const dataArr = new Uint8Array(bufLen);
    const color = isPTT ? '#EF4444' : '#3B82F6';
    function frame() {
        vizAnimId = requestAnimationFrame(frame);
        analyser.getByteTimeDomainData(dataArr);
        ctx.clearRect(0, 0, canvas.width, canvas.height);
        ctx.strokeStyle = color;
        ctx.lineWidth = 2;
        ctx.beginPath();
        const sliceW = canvas.width / bufLen;
        let x = 0;
        for (let i = 0; i < bufLen; i++) {
            const y = (dataArr[i] / 128.0) * canvas.height / 2;
            i === 0 ? ctx.moveTo(x, y) : ctx.lineTo(x, y);
            x += sliceW;
        }
        ctx.stroke();
    }
    frame();
}

// ─── Logout / utilities ────────────────────────────────────────────────────

function logout() {
    fetch('/api/logout', { method: 'POST', credentials: 'same-origin' })
        .finally(() => { window.location.href = '/login.html?next=/command'; });
}

// ─── Body cam viewer ───────────────────────────────────────────────────────
// A unit whose handset reports its body cam on (server handset_viewer.go sets
// "bodycam" on the unit) can be watched here. Browsers cannot play RTSP, RTMP
// or SRT, so the video comes through this server (the relay player below) or,
// with a viewer address set, over WebRTC (WHEP) straight from the media
// server: this server then only says where, and with which login (the one the
// handset publishes with). One unit at a time. The login stays in memory and
// goes only in the Authorization header; the address is shown masked (XX),
// and Copy copies it whole. The page may connect only to the media servers
// its policy named when it loaded (connect-src): a stream from a new one
// needs the console reloaded.

const BC_RETRIES = [2000, 4000, 8000, 16000];
// A WebRTC address that does not answer in this time is passed over for the
// next (a port behind a firewall hangs rather than refusing); the last one
// gets longer.
const BC_TRY_TIMEOUT = 4000;
const BC_LAST_TIMEOUT = 15000;
// The address that worked, per media server (its candidate origins), for
// the rest of this page: tried first next time.
const bcGoodOrigin = new Map();
let bc = null;                  // { agency, user, info, pc, stream, resource, tries, timer, closed, blocked, cspBlocked, noAudio }
let bcSound = false;            // the dispatcher unmuted body cam sound: kept until the page reloads

function bodycamOn(agency, user) {
    const u = units.find(x => x.agency_id === agency && x.username === user);
    return !!(u && u.bodycam);
}

// The body cam icon: on the map marker and the unit list's button alike.
const BC_CAM_SVG = '<svg class="cam-icon" viewBox="0 0 16 16" width="12" height="12" aria-hidden="true" focusable="false">'
    + '<rect x="1" y="4" width="10" height="8" rx="1.5" fill="currentColor"/><path d="M11.5 7.2 15 5v6l-3.5-2.2z" fill="currentColor"/></svg>';

// The marker's badge while the unit's body cam is on (dimmed while it
// reconnects); a click opens the viewer instead of the popup.
function bodycamBadge(u) {
    if (!u || !u.bodycam) return '';
    const rec = u.bodycam === 'reconnecting';
    return `<div class="unit-cam${rec ? ' dim' : ''}" title="${rec ? 'Body cam reconnecting' : 'Body cam on'}: click to watch" `
        + `onclick="event.stopPropagation(); openBodycam('${escAttr(u.agency_id)}', '${escAttr(u.username)}')">${BC_CAM_SVG}</div>`;
}

function bodycamButton(u, style) {
    if (!u || !u.bodycam) return '';
    const label = u.bodycam === 'reconnecting' ? 'Body cam (reconnecting)' : 'Body cam';
    const on = bc && bc.agency === u.agency_id && bc.user === u.username;
    const cls = style === 'mini' ? 'mini-btn bc-btn' : 'bc-btn';
    const btn = `<button class="${cls}${on ? ' on' : ''}${u.bodycam === 'reconnecting' ? ' dim' : ''}" onclick="event.stopPropagation(); openBodycam('${escAttr(u.agency_id)}', '${escAttr(u.username)}')" title="Watch this unit's body cam">${BC_CAM_SVG}${label}</button>`;
    return style === 'mini' ? `<div>${btn}</div>` : btn;
}

function bcSetState(text, kind) {
    const el = document.getElementById('bc-state');
    el.textContent = text;
    el.className = 'bc-state' + (kind ? ' ' + kind : '');
}

function openBodycam(agency, user) {
    if (bc) bcStop(bc);
    bc = { agency, user, tries: 0, closed: false, cspBlocked: new Set() };
    if (map) map.closePopup();
    const video = document.getElementById('bc-video');
    video.srcObject = null;
    video.removeAttribute('src');
    bcUnduck();
    video.muted = !bcSound;
    const mute = document.getElementById('bc-mute');
    mute.style.display = 'none';
    mute.textContent = bcSound ? 'Mute' : 'Unmute';
    const open = document.getElementById('bc-open');
    open.removeAttribute('href');
    open.style.display = 'none';
    document.getElementById('bc-info').style.display = 'none';
    document.getElementById('bc-addr').textContent = '';
    document.getElementById('bc-copy').textContent = 'Copy address';
    document.getElementById('bc-title').textContent = 'Body cam: ' + user;
    document.getElementById('bc-panel').style.display = '';
    bcConnect(bc);
    renderUnits();
}

function closeBodycam() {
    if (bc) bcStop(bc);
    bc = null;
    bcUnduck();
    document.getElementById('bc-panel').style.display = 'none';
    document.getElementById('bc-video').srcObject = null;
    renderUnits();
}

function toggleBodycamMute() {
    const video = document.getElementById('bc-video');
    bcSound = !bcSound;                     // the dispatcher's choice, also during a pause
    if (!bcDuckTimer) video.muted = !bcSound;
    document.getElementById('bc-mute').textContent = bcSound ? 'Mute' : 'Unmute';
    bcShowDuck();
}

// ─── No double voice ───────────────────────────────────────────────────────
// The handset's body cam records its microphone, which also carries the
// user's radio transmissions (PTT, the emergency open mic). While this
// console is playing radio audio from the unit it is watching (playOpus:
// a frame of that unit decoded and sent to the speaker, any channel it
// hears, the EMERGENCY channel and direct replies included, with the
// console's sound running and its volume above zero), the viewer's sound is
// paused, and it comes back BC_DUCK_HOLD_MS after that unit's last radio
// frame. The viewer plays a little behind the radio, so the pause outlasts
// the radio audio by the viewer's delay. The dispatcher's choice (bcSound)
// is never changed by it.
const BC_DUCK_HOLD_MS = 1000;
let bcDuckTimer = null;

function bcRadioFrom(agency, user) {
    if (!bc || bc.closed || bc.agency !== agency || bc.user !== user || !bcSound) return;
    const video = document.getElementById('bc-video');
    clearTimeout(bcDuckTimer);
    bcDuckTimer = setTimeout(() => bcUnduck(true), BC_DUCK_HOLD_MS);
    if (!video.muted) video.muted = true;
    bcShowDuck();
}

// Ends a pause; apply: back to the dispatcher's choice.
function bcUnduck(apply) {
    if (!bcDuckTimer) return;
    clearTimeout(bcDuckTimer);
    bcDuckTimer = null;
    if (apply) document.getElementById('bc-video').muted = !bcSound;
    bcShowDuck();
}

function bcShowDuck() {
    const el = document.getElementById('bc-duck');
    if (el) el.style.display = bcDuckTimer && bcSound ? '' : 'none';
}

// Ends a session: the peer connection and, when the media server gave one,
// its session resource (DELETE). Safe to call twice.
function bcStop(s) {
    s.closed = true;
    clearTimeout(s.timer);
    bcHangUp(s);
}

function bcHangUp(s) {
    if (s.pc) { try { s.pc.close(); } catch (_) {} s.pc = null; }
    if (s.ws) { const ws = s.ws; s.ws = null; ws.onclose = null; ws.onmessage = null; try { ws.close(); } catch (_) {} }
    if (s.objUrl) {
        URL.revokeObjectURL(s.objUrl);
        s.objUrl = null;
        const video = document.getElementById('bc-video');
        video.removeAttribute('src');
        try { video.load(); } catch (_) {}
    }
    s.ms = null;
    if (s.resource) {
        const headers = {};
        if (s.info && s.info.user) headers.Authorization = bcAuth(s.info);
        fetch(s.resource, { method: 'DELETE', headers, credentials: 'omit', keepalive: true }).catch(() => {});
        s.resource = null;
    }
    s.stream = null;
}

// Basic login from the decoded user and password (UTF-8, so any character
// the handset sent encodes; btoa alone throws past Latin-1).
function bcAuth(info) {
    const bytes = new TextEncoder().encode(info.user + ':' + (info.pass || ''));
    let bin = '';
    bytes.forEach(b => { bin += String.fromCharCode(b); });
    return 'Basic ' + btoa(bin);
}

function copyBodycamAddress() {
    const s = bc;
    if (!s || !s.info || !s.info.stream_url) return;
    const btn = document.getElementById('bc-copy');
    const done = (ok) => {
        btn.textContent = ok ? 'Copied' : 'Copy failed';
        setTimeout(() => { if (bc === s) btn.textContent = 'Copy address'; }, 2000);
    };
    if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(s.info.stream_url).then(() => done(true), () => done(false));
    } else {
        done(false);
    }
}

function bcOrigin(u) {
    try { return new URL(u).origin; } catch (_) { return ''; }
}

// The WebRTC addresses to try, in the server's order (handset_viewer.go:
// the agency's viewer address, else the stream host on 443 then 8889), the
// one that worked before for this media server first.
function bcCandidates(info) {
    let list = (Array.isArray(info.candidates) && info.candidates.length ? info.candidates : [{ whep_url: info.whep_url, page_url: info.page_url }])
        .filter(c => c && /^https:\/\//.test(c.whep_url || ''));
    const key = list.map(c => bcOrigin(c.whep_url)).join(' ');
    const good = bcGoodOrigin.get(key);
    if (good) list = list.filter(c => bcOrigin(c.whep_url) === good).concat(list.filter(c => bcOrigin(c.whep_url) !== good));
    return { key, list };
}

// One WHEP offer, given up after ms.
async function bcPost(url, headers, sdp, ms) {
    const ac = new AbortController();
    const t = setTimeout(() => ac.abort(), ms);
    try {
        return await fetch(url, { method: 'POST', headers, body: sdp, credentials: 'omit', cache: 'no-store', signal: ac.signal });
    } finally {
        clearTimeout(t);
    }
}

// The page's connect-src refused a media server address: the unit was not
// streaming (or not from that server) when the console loaded. Noted here;
// when no address works, the viewer says to reload instead of retrying.
document.addEventListener('securitypolicyviolation', (e) => {
    const s = bc;
    if (!s || s.closed || !s.info || !/^connect-src/.test(e.effectiveDirective || e.violatedDirective || '')) return;
    const blocked = bcOrigin(e.blockedURI);
    if (blocked && bcCandidates(s.info).list.some(c => bcOrigin(c.whep_url) === blocked)) s.cspBlocked.add(blocked);
});

// Another try while the unit still reports its camera on.
function bcRetry(s, why) {
    if (s !== bc || s.closed || s.blocked) return;
    bcHangUp(s);
    if (!bodycamOn(s.agency, s.user)) { bcSetState('Stream ended', ''); return; }
    if (s.tries >= BC_RETRIES.length) { bcSetState('Could not connect: ' + why, 'error'); return; }
    const delay = BC_RETRIES[s.tries++];
    bcSetState(`Could not connect: ${why}. Trying again in ${Math.round(delay / 1000)} s`, 'error');
    s.timer = setTimeout(() => bcConnect(s), delay);
}

async function bcConnect(s) {
    if (s !== bc || s.closed) return;
    bcSetState('Connecting', '');
    let info;
    try {
        const r = await fetch(`/api/dispatch/bodycam?agency=${encodeURIComponent(s.agency)}&unit=${encodeURIComponent(s.user)}`, { cache: 'no-store' });
        info = await r.json().catch(() => ({}));
        if (!r.ok) {
            if (s === bc && !s.closed) bcSetState(r.status === 404 ? 'Not streaming: ' + (info.error || 'the body cam is off') : 'Could not connect: ' + (info.error || r.status), 'error');
            return;
        }
    } catch (e) {
        bcRetry(s, 'this server did not answer');
        return;
    }
    if (s !== bc || s.closed) return;
    s.info = info;
    const open = document.getElementById('bc-open');
    if (/^https:\/\//.test(info.page_url || '')) { open.href = info.page_url; open.style.display = ''; }
    const relay = info.mode === 'relay';
    // Published over SRT or RTMP: this server reads it back over RTSP.
    const via = info.read_protocol && info.read_protocol !== info.protocol ? `read over ${info.read_protocol} and ` : '';
    document.getElementById('bc-proto').textContent = relay
        ? `Publishing over ${info.protocol || 'RTSP'}, ${via}shown here through this server`
        : `Publishing over ${info.protocol || 'its own protocol'}, shown here over WebRTC`;
    document.getElementById('bc-addr').textContent = info.display_url || '';
    document.getElementById('bc-addr').title = info.display_url || '';
    document.getElementById('bc-info').style.display = '';
    if (relay) { bcPlayRelay(s); return; }

    let pc;
    try {
        pc = new RTCPeerConnection();
    } catch (e) {
        bcSetState('Could not connect: this browser cannot play WebRTC', 'error');
        return;
    }
    s.pc = pc;
    pc.addTransceiver('video', { direction: 'recvonly' });
    pc.addTransceiver('audio', { direction: 'recvonly' });
    pc.ontrack = (e) => {
        if (s !== bc || s.pc !== pc) return;
        const video = document.getElementById('bc-video');
        if (!s.stream) { s.stream = new MediaStream(); video.srcObject = s.stream; }
        s.stream.addTrack(e.track);
        if (e.track.kind === 'audio') document.getElementById('bc-mute').style.display = '';
        if (e.track.kind === 'video') e.track.addEventListener('ended', () => { if (s.pc === pc) bcRetry(s, 'the stream ended'); });
        video.play && video.play().catch(() => {});
    };
    pc.onconnectionstatechange = () => {
        if (s !== bc || s.pc !== pc) return;
        if (pc.connectionState === 'connected') { s.tries = 0; bcSetState('Live', 'live'); }
        else if (pc.connectionState === 'failed') bcRetry(s, 'the network connection failed');
    };
    const gone = () => s !== bc || s.pc !== pc;
    let sdp;
    try {
        await pc.setLocalDescription(await pc.createOffer());
        await bcIceGathered(pc);
        sdp = pc.localDescription.sdp;
    } catch (e) {
        bcRetry(s, 'this browser could not start WebRTC');
        return;
    }
    if (gone()) return;
    const headers = { 'Content-Type': 'application/sdp' };
    if (info.user) headers.Authorization = bcAuth(info);
    // Each address in turn: not reachable, no answer in time, or 404, 405,
    // 502, 503 -> the next. A refused login stops here: another address of
    // the same media server would refuse it too.
    const { key, list } = bcCandidates(info);
    let why = 'the media server could not be reached';
    for (let i = 0; i < list.length; i++) {
        const c = list[i];
        let r;
        try {
            r = await bcPost(c.whep_url, headers, sdp, i === list.length - 1 ? BC_LAST_TIMEOUT : BC_TRY_TIMEOUT);
        } catch (e) {
            if (gone()) return;
            why = e && e.name === 'AbortError' ? 'the media server did not answer' : 'the media server could not be reached';
            continue;
        }
        if (gone()) return;
        if (r.status === 401 || r.status === 403) { bcHangUp(s); bcSetState('Could not connect: login refused by the media server', 'error'); return; }
        if ([404, 405, 502, 503].includes(r.status)) {
            why = r.status === 404 ? 'not streaming on the media server' : 'the media server answered ' + r.status;
            continue;
        }
        if (!r.ok) { bcRetry(s, 'the media server answered ' + r.status); return; }
        bcGoodOrigin.set(key, bcOrigin(c.whep_url));
        if (/^https:\/\//.test(c.page_url || '')) document.getElementById('bc-open').href = c.page_url;
        // The session resource, for the DELETE on close: relative to the
        // address actually used (a proxy's "/<path>/whep/<id>" included).
        const loc = r.headers.get('Location');
        if (loc) { try { s.resource = new URL(loc, c.whep_url).href; } catch (_) {} }
        try {
            const answer = await r.text();
            if (gone()) return;
            await pc.setRemoteDescription({ type: 'answer', sdp: answer });
        } catch (e) {
            bcRetry(s, 'the media server sent an answer this browser could not use');
        }
        return;
    }
    // None worked. A connect-src refusal also lands here; its event may come
    // a moment after the failed request and must win over a retry.
    await new Promise(r => setTimeout(r, 150));
    if (gone()) return;
    if (s.cspBlocked.size) {
        s.blocked = true;
        bcHangUp(s);
        bcSetState('Reload the console to view this stream', 'error');
        return;
    }
    bcRetry(s, why);
}

// ─── Relay player ──────────────────────────────────────────────────────────
// A stream with no WebRTC address set is read by this server over RTSP
// (bodycam_relay.go) and sent here as fragmented MP4 over a WebSocket on
// this page's own address: a text message {codec, width, height, and audio
// when the stream has sound}, the init segment, then the fragments. Played
// with Media Source Extensions (ManagedMediaSource on iPhone), kept near the
// live edge. A browser that cannot play the sound asks again for video only
// (audio=0).

// Server messages that no retry can fix.
const BC_RELAY_FINAL = [
    "This stream's video format cannot be shown in the console",
    'The media server refused the stream login',
    'You can no longer see this unit',
    'Too many body cams are being watched for this agency',
    'Too many consoles are watching this body cam',
];
const BC_LIVE_LAG = 2;      // seconds behind the newest frame before jumping ahead
const BC_KEEP_BEHIND = 10;  // seconds of played video kept in the buffer

function bcPlayRelay(s) {
    const MS = window.MediaSource || window.ManagedMediaSource;
    if (!MS) { bcSetState('Could not connect: this browser cannot play this video', 'error'); return; }
    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    let ws;
    try {
        ws = new WebSocket(`${proto}//${location.host}/api/dispatch/bodycam/stream?agency=${encodeURIComponent(s.agency)}&unit=${encodeURIComponent(s.user)}${s.noAudio ? '&audio=0' : ''}`);
    } catch (e) {
        bcRetry(s, 'this server did not answer');
        return;
    }
    ws.binaryType = 'arraybuffer';
    s.ws = ws;
    const video = document.getElementById('bc-video');
    const queue = [];
    let sb = null, gotInit = false, live = false, serverErr = '';
    const mine = () => s === bc && s.ws === ws && !s.closed;
    const pump = () => {
        if (!mine() || !sb || sb.updating || !queue.length) return;
        try {
            // The live edge from what the video element can play (with sound,
            // where both tracks are buffered); trimming from the buffer itself.
            const vb = video.buffered;
            const b = sb.buffered;
            const lb = vb && vb.length ? vb : b;
            if (lb.length) {
                const start = lb.start(lb.length - 1), end = lb.end(lb.length - 1);
                if (video.currentTime < start || end - video.currentTime > BC_LIVE_LAG) video.currentTime = Math.max(start, end - 0.3);
            }
            if (b.length) {
                if (video.currentTime - b.start(0) > BC_KEEP_BEHIND + 5) {
                    sb.remove(b.start(0), video.currentTime - BC_KEEP_BEHIND);   // updateend pumps again
                    return;
                }
            }
            sb.appendBuffer(queue.shift());
        } catch (e) {
            if (e && e.name === 'QuotaExceededError') { queue.length = 0; return; }
            bcHangUp(s);
            bcRetry(s, 'this browser could not play the video');
        }
    };
    ws.onmessage = (e) => {
        if (!mine()) return;
        if (typeof e.data === 'string') {
            let m;
            try { m = JSON.parse(e.data); } catch (_) { return; }
            if (m.error) { serverErr = String(m.error); return; }
            if (m.codec && !s.ms) {
                const clean = (c) => String(c).replace(/[^A-Za-z0-9.]/g, '');
                const videoMime = `video/mp4; codecs="${clean(m.codec)}"`;
                const audio = m.audio && !s.noAudio ? clean(m.audio) : '';
                const mime = audio ? `video/mp4; codecs="${clean(m.codec)}, ${audio}"` : videoMime;
                if (audio && MS.isTypeSupported && !MS.isTypeSupported(mime) && MS.isTypeSupported(videoMime)) {
                    // The sound cannot play here: the video alone, at once.
                    s.noAudio = true;
                    bcHangUp(s);
                    bcPlayRelay(s);
                    return;
                }
                if (MS.isTypeSupported && !MS.isTypeSupported(mime)) {
                    bcHangUp(s);
                    bcSetState("Could not connect: this browser cannot play this stream's video format", 'error');
                    return;
                }
                const mute = document.getElementById('bc-mute');
                mute.style.display = audio ? '' : 'none';
                mute.textContent = bcSound ? 'Mute' : 'Unmute';
                const ms = new MS();
                s.ms = ms;
                if (MS !== window.MediaSource) video.disableRemotePlayback = true;   // ManagedMediaSource needs it
                video.srcObject = null;
                s.objUrl = URL.createObjectURL(ms);
                video.src = s.objUrl;
                ms.addEventListener('sourceopen', () => {
                    if (!mine() || s.ms !== ms) return;
                    try {
                        sb = ms.addSourceBuffer(mime);
                        sb.mode = 'segments';
                        sb.addEventListener('updateend', pump);
                    } catch (err) {
                        bcHangUp(s);
                        bcSetState("Could not connect: this browser cannot play this stream's video format", 'error');
                        return;
                    }
                    pump();
                }, { once: true });
            }
            return;
        }
        queue.push(e.data);
        if (!gotInit) { gotInit = true; } else if (!live) {
            live = true;
            s.tries = 0;
            bcSetState('Live', 'live');
            video.play && video.play().catch(() => {});
        }
        pump();
    };
    ws.onclose = () => {
        if (!mine()) return;
        s.ws = null;
        if (serverErr && BC_RELAY_FINAL.includes(serverErr)) {
            bcHangUp(s);
            bcSetState('Could not connect: ' + serverErr, 'error');
            return;
        }
        bcRetry(s, serverErr ? serverErr.charAt(0).toLowerCase() + serverErr.slice(1) : 'the connection to this server closed');
    };
}

// Waits until the offer has its ICE candidates (at most 2 s).
function bcIceGathered(pc) {
    if (pc.iceGatheringState === 'complete') return Promise.resolve();
    return new Promise(resolve => {
        const done = () => { clearTimeout(t); pc.removeEventListener('icegatheringstatechange', check); resolve(); };
        const check = () => { if (pc.iceGatheringState === 'complete') done(); };
        const t = setTimeout(done, 2000);
        pc.addEventListener('icegatheringstatechange', check);
    });
}

// The unit list changed: a unit whose body cam went off (or that went
// offline) ends its viewer.
function bodycamUnitsChanged() {
    if (!bc || bc.closed || bodycamOn(bc.agency, bc.user)) return;
    bcStop(bc);
    bcSetState('Stream ended', '');
}

window.addEventListener('pagehide', () => { if (bc) bcStop(bc); });

function escHtml(str) {
    return String(str ?? '').replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');
}
// For values inside a single-quoted JS string in an HTML attribute.
function escAttr(str) {
    return escHtml(String(str ?? '').replace(/\\/g, '\\\\').replace(/'/g, "\\'"));
}
