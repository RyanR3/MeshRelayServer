// Fake server for webtest/headless/run-dashboard.sh: a headless check of the
// dashboard (web/index.html + app.js) as a super admin, with the API answered
// in the page. No network, no real server.
window.__calls = [];
window.__errors = [];
window.addEventListener('error', (e) => window.__errors.push(String(e.message)));
window.addEventListener('unhandledrejection', (e) => window.__errors.push('rejection: ' + String(e.reason && e.reason.message || e.reason)));
window.Chart = function () { return { update() {}, destroy() {}, data: { labels: [], datasets: [{ data: [] }, { data: [] }] }, options: {} }; };
window.QRCode = function () {};
window.confirm = () => true;
window.__alerts = [];
window.alert = (m) => { window.__alerts.push(String(m)); };
const json = (v, status) => new Response(JSON.stringify(v), { status: status || 200, headers: { 'Content-Type': 'application/json' } });
const PLAN = {
  source: { server_version: 'v4.8.0', exported_at: '2026-11-26T01:00:00Z', exported_by: 'root', scope: '', has_identity_key: true },
  plan: {
    counts: { agency_create: 1, user_new: 1, user_replace: 0, user_skip: 1, dashboard_skip: 1 },
    identity: { in_file: true, fingerprint: 'aaaabbbbccccdddd1111', current: 'eeeeffff00001111', replace: false, same: false, stale_imported: 1, stale_here: 0 },
    items: [
      { kind: 'agency', agency: 'fire', name: 'Fire <b>Dept</b>', action: 'create' },
      { kind: 'user', agency: 'fire', name: 'medic', display: 'Medic "One"', role: 'user', phones: 1, action: 'new' },
      { kind: 'user', agency: 'fire', name: '<img src=x onerror=window.__xss=1>', role: 'user', action: 'skip', reason: 'not valid: username must not contain "<"' },
      { kind: 'dashboard', agency: 'fire', name: 'chief', role: 'agency_admin', action: 'skip', reason: 'dashboard accounts are not imported (option off)' }
    ]
  }
};
// LMR bridges (super admin list and an agency admin's list) and mutual aid.
// A list GET answers with the state as it was when the request came in, after
// the next delay in __listDelays (ms), so a test can make an older answer
// arrive after a newer one.
window.__listDelays = [];
const sleep = (ms) => new Promise(r => setTimeout(r, ms));
const snap = (v) => JSON.parse(JSON.stringify(v));
window.__lmr = [
  { id: 'b1', name: 'County VHF', channel: 100, channel_name: 'VHF A', username: 'gw1', agencies: ['fire', 'ems'], agency_names: ['Fire Dept', 'EMS'],
    enabled: true, online: true, show_in_atak: true, lat: 41.1, lon: -74.1,
    feeds_shared: { id: 'd2', name: 'Open <b>County</b>', number: 25001, transmit: true, enabled: true, every_agency: true,
                    keyed_by: 'every agency on <i>this</i> server' },
    atak_marker: [{ agency_id: 'fire', name: 'Fire Dept', tak: 'none', master: 'connected', sent: 'master' },
                  { agency_id: 'ems', name: 'EMS', tak: 'connected', master: 'same_server', sent: 'own' }],
    owner_agency_id: 'fire', tx_policy: 'owner', reach: [{ id: 'fire', name: 'Fire Dept' }, { id: 'ems', name: 'EMS' }] },
  { id: 'b2', name: 'Fire UHF', channel: 101, channel_name: 'UHF B', username: 'gw2', agencies: ['fire'], agency_names: ['Fire Dept'],
    enabled: true, online: true, show_in_atak: false, owner_agency_id: 'fire', reach: [{ id: 'fire', name: 'Fire Dept' }],
    gateway_on_shared: { number: 25000, name: 'County <b>1</b>', id: 'd1' } }
];
window.__myLmr = [
  { id: 'a1', name: 'County VHF', channel: 100, channel_name: 'VHF A', enabled: true, allow_guests: false, access: 'owner', username: 'gw1',
    online: true, shared_with: [], show_in_atak: true, lat: 41.1, lon: -74.1, atak_tak: 'none', atak_master: 'connected', atak_sent: 'master',
    tx_policy: 'selected', share_all: true, tx_summary: 'You can transmit', tx_reach: [{ id: 'fire', name: 'Fire Dept' }, { id: 'ems', name: 'E<b>MS</b>' }],
    tx_agencies: [{ id: 'fire', name: 'Fire Dept' }], tx_users: [{ key: 'fire:bob', username: 'bob', agency_id: 'fire' }], tx_hidden: 2,
    gateway_on_shared: { number: 25009 } },
  { id: 'a2', name: 'Bravo VHF', channel: 102, channel_name: 'VHF C', enabled: true, allow_guests: false, access: 'shared', owner_name: 'Bravo',
    show_in_atak: false, tx_policy: 'owner', share_all: true, tx_summary: 'Listen only: only the owning agency can transmit' }
];
window.__txBodies = [];
window.__idBodies = [];
// Shared channels (server admin list): one listen only, one open to everyone.
window.__dir = [
  { id: 'd1', number: 25000, name: 'County <b>1</b>', area: 'North', service: 'fire', enabled: true, owner_agency_id: 'fire', image_id: 'ffeeddccbbaa99887766554433221100',
    owner_name: 'Fire Dept', access: 'owner', share_all: false, allow_guests: false, tx_policy: 'none', agencies: [],
    tx_reach: [{ id: 'fire', name: 'Fire Dept' }], tx_agencies: [], tx_users: [],
    show_on_map: true, lat: 39.8283, lon: -98.5795, map_state: 'on', map_counts: { own: 2, master: 1, both: 0, none: 3 },
    radio_choices: [{ id: 'b1', name: 'VHF <i>A</i>', channel: 100, linked_to: 'Open County (25001)' }, { id: 'b2', name: 'UHF B', channel: 101 }] },
  { id: 'd2', number: 25001, name: 'Open County', area: 'South', service: '', enabled: true, owner_agency_id: 'fire',
    owner_name: 'Fire Dept', access: 'owner', share_all: true, allow_guests: false, tx_policy: 'everyone', agencies: [], duplicate: true,
    tx_reach: [{ id: 'fire', name: 'Fire Dept' }, { id: 'ems', name: 'EMS' }], tx_agencies: [], tx_users: [],
    radio_linked: true, radio_tx: true,
    radio_choices: [{ id: 'b1', name: 'VHF <i>A</i>', channel: 100 }, { id: 'b2', name: 'UHF B', channel: 101 }],
    radio: { bridge_id: 'b1', bridge_name: 'VHF <i>A</i>', channel: 100, transmit: true, keep_bridge_marker: false, state: 'online',
             bridge_tx: 'only chosen agencies and users', bridge_shared: 'your agency and 1 other agency',
             can_key: 'every agency on this server', can_key_if_on: 'every agency on this server', key_every_agency: true } }
];
window.__dirBodies = [];
// Map markers (dir_markers.go): the plan and the areas found in the channels.
window.__dirAreas = {
  plan: { marker_mode: 'channels', channel_markers: 2101, channel_marker_cap: 2000, capped: true, many_hint: true },
  areas: [
    { name: 'North', channels: 1, enabled: 1, lat: 39.7, lon: -98.4, show_on_map: true, record: true, published: false },
    { name: 'South <img src=x onerror=window.__xss3=1>', channels: 1, enabled: 1, lat: null, lon: null, show_on_map: false, record: false, published: false }
  ]
};
// Zello bridges: a super admin list and an agency admin's list. Mappings
// carry no transmit choice, as on a server just upgraded: listen only.
window.__zello = [
  { id: 'zb1', name: 'County <b>Zello</b>', network: 'net', username: 'bot', agency_id: 'fire', owner_agency_id: 'fire',
    enabled: true, status: 'disconnected', mappings: [{ zello_channel: 'Ops', mesh_channel: 150, agency_id: 'fire' }],
    transmit: [{ zello_channel: 'Ops', mesh_channel: 150, tx_policy: 'none', share_all: false,
                 tx_reach: [{ id: 'fire', name: 'Fire Dept' }, { id: 'ems', name: 'EMS' }], tx_agencies: [], tx_users: [] }] }
];
window.__myZello = [
  { id: 'zm1', name: 'Our Zello', enabled: true, status: 'connected', access: 'owner', network: 'net',
    mappings: [{ zello_channel: 'Ops', mesh_channel: 150 }], shared_with: [],
    transmit: [{ zello_channel: 'Ops', mesh_channel: 150, tx_policy: 'none', share_all: false, tx_summary: 'Listen only: nobody can transmit on this channel',
                 tx_reach: [{ id: 'fire', name: 'Fire Dept' }], tx_agencies: [], tx_users: [] }] },
  { id: 'zm2', name: 'Their Zello', enabled: true, status: 'connected', access: 'shared', owner_name: 'Bravo',
    channels: [{ channel: 151, name: 'Dispatch', share_all: true }],
    transmit: [{ zello_channel: 'Dispatch', mesh_channel: 151, tx_policy: 'owner', share_all: true,
                 tx_summary: 'Listen only: only the owning agency can transmit' }] }
];
async function listAnswer(v) {
  const body = snap(v);
  await sleep(window.__listDelays.length ? window.__listDelays.shift() : 0);
  return json(body);
}
// Channel images (channel_images.go): the Channels page and uploads.
window.__imgId = 'a1b2c3d4e5f60718a1b2c3d4e5f60718';
window.__imgForms = [];
window.__chans = [{ agency_id: 'fire', agency_name: 'Fire Dept', count: 3, limit: 50, default: 5, names: ['Ops', '', 'Tac'],
  images: [window.__imgId, '', '"><img src=x onerror=window.__xss2=1>'], logo: window.__imgId }];
// The server refuses state-changing requests whose body a cross-site form
// could send (web_csrf.go): every JSON body the dashboard sends must say
// application/json; file uploads go as FormData.
window.__ctViolations = [];
window.__hsBodies = [];
window.__hsProfile = { agency_id: 'fire', agency_name: 'Fire <b>Dept</b>', version: 3, has_profile: true, size: 412, max_size: 1100,
  sd7: { values: { top_display: true, key_front_press: 'flashlight' }, locked: ['top_display', 'sos_key'] },
  bodycam: { enabled: true, protocol: 'srt', host: 'media.example.org', port: 8890, path: '{callsign}',
    user: '"><img src=x onerror=window.__xssHs=1>', pass_set: true, passphrase_set: false, quality: 'medium', keep_copy: true, audio: true, locked: true },
  viewer: { url: 'https://media.example.org:8889', read_protocol: 'rtsp', read_port: 8554 } };
window.__hsList = [
  { login: 'alice', callsign: '<img src=x onerror=window.__xssHs2=1>', make: 'Siyata', model: 'SD7', android: 34, app: '4.4.44', vc: 139,
    batt: 87, chg: true, net: 'wifi', sig: 3, cam: 'live', profile: 2, last_seen: new Date().toISOString(), online: true,
    assigned: { username: 'jsmith', name: 'Jane <i>Smith</i>', disabled: true }, callsign_offered: 'ALICE-SMITH', assigned_why: '' },
  { login: 'bob', callsign: 'bob', make: 'Siyata', model: 'SD7 <i>x</i>', android: 34, app: '4.4.44', vc: 139,
    batt: 40, chg: false, net: 'lte', sig: 1, cam: 'off', profile: 3, last_seen: new Date(Date.now() - 3600e3).toISOString(), online: false }];
window.__hsAssigns = [];
// A handset's body cam videos (handset_video_web.go).
window.__hvPosts = [];
window.__hv = { agency_id: 'fire', login: 'alice', callsign: 'alice', online: true, net: 'lte', state: '', shown: false, list: '', files: [], items: [], file_max: 2147483648 };
window.__adhoc = [
  { agency_id: 'fire', channel: 52, name: 'Car <b>wash</b>', id: 'g1', created_by: 'unit7', created_at: '2026-12-02T10:00:00Z', members: 3, units: [
      { agency_id: 'fire', agency: 'Fire Dept', username: 'unit7', creator: true, online: true }, { agency_id: 'ems', agency: 'Amb <i>A</i>', username: 'medic<i>9</i>', online: true },
      { agency_id: 'fire', agency: 'Fire Dept', username: 'unit8', invited: true, online: true }] },
  { agency_id: 'ems', channel: 51, name: 'Ambulance 2', created_by: 'medic1', created_at: '2026-12-02T09:00:00Z', members: 1 }
];
window.__adhocDeletes = [];
window.__configBodies = [];
window.__takPinBodies = [];
window.fetch = async (url, opts) => {
  url = String(url);
  const method = (opts && opts.method) || 'GET';
  window.__calls.push(method + ' ' + url);
  if (method !== 'GET' && opts && opts.body !== undefined && opts.body !== null && !(opts.body instanceof FormData)) {
    const ct = new Headers(opts.headers || {}).get('Content-Type') || '';
    if (!/^application\/json/.test(ct)) window.__ctViolations.push(method + ' ' + url + ' (' + (ct || 'no Content-Type') + ')');
  }
  if (url === '/api/adhoc-groups' && method === 'GET') return json(snap(window.__adhoc));
  // Guest events: an app event and an incident (web browser) event.
  if (url === '/api/guest-events' && method === 'GET') return json([
    { id: 'e1', name: 'Parade', agency_id: 'event-1', agency_name: 'Parade', channel: 3, username: 'guest-1', token: 'apptok', connected: 0, created_at: '2026-11-01T00:00:00Z' },
    { id: 'e2', name: 'Flood <b>2</b>', type: 'incident', agency_id: 'fire', agency_name: 'Fire Dept', channel: 0, channels: [0, 1],
      channel_names: ['Main', 'Ops <i>x</i>'], web_token: 'webtok', connected: 2, max_guests: 50, created_at: '2026-11-01T00:00:00Z' },
    { id: 'e4', name: 'Fair', app: true, web: true, agency_id: 'event-4', agency_name: 'Fair', channel: 60, username: 'guest-4', token: 'bothapp',
      web_token: 'bothweb', web_agency_id: 'fire', channels: [60, 1], channel_names: ['Fair', 'Ops'], connected: 1, web_connected: 2,
      created_at: '2026-11-01T00:00:00Z' }]);
  if (url === '/api/guest-events/agencies') return json([{ id: 'fire', name: 'Fire Dept' }, { id: 'ems', name: 'EMS' }]);
  if (url.startsWith('/api/guest-events/channels')) {
    window.__incidentChanURL = url;
    return json([{ channel: 0, name: 'Main' }, { channel: 1, name: 'Ops' }, { channel: 100, name: 'County VHF' }]);
  }
  if (url === '/api/guest-events' && method === 'POST') {
    const b = window.__guestEventBody = JSON.parse(opts.body);
    window.__guestEventBodies = (window.__guestEventBodies || []).concat([b]);
    if (b.web && b.app) return json({ status: 'ok', id: 'e5', name: b.name, username: 'guest-5', token: 'newapp', channel: 61,
      agency_id: 'event-5', web_token: 'newweb', web_agency_id: 'fire', channels: [61].concat(b.channels) });
    return json({ status: 'ok', id: 'e3', name: b.name, type: 'incident', web_token: 'newtok_-1', channels: b.channels, agency_id: 'fire' });
  }
  const aq = url.match(/^\/api\/adhoc-groups\/([^/]+)\/(\d+)\/(people|members|members\/remove)$/);   // adhoc_members.go
  if (aq && aq[3] === 'people') return json([{ agency_id: 'ems', agency: 'Amb <i>A</i>', username: 'medic1', online: true },
    { agency_id: 'fire', agency: 'Fire Dept', username: 'x<b>1</b>', online: true }, { agency_id: 'fire', agency: 'Fire Dept', username: 'unit8', invited: true, online: true }]);
  if (aq) {
    (window.__adhocPosts = window.__adhocPosts || []).push([url, JSON.parse(opts.body)]);
    return json(aq[3] === 'members' ? { invited: 2, not_online: ['gone<b>1</b>'] } : { ok: true });
  }
  const am = url.match(/^\/api\/adhoc-groups\/([^/]+)\/(\d+)$/);
  if (am && method === 'DELETE') {
    window.__adhocDeletes.push(decodeURIComponent(am[1]) + ':' + am[2]);
    window.__adhoc = window.__adhoc.filter(g => !(g.agency_id === decodeURIComponent(am[1]) && String(g.channel) === am[2]));
    return json({ ok: true });
  }
  if (url === '/api/config' && method === 'GET') return json({ max_clients: 100, min_client_versions: { android: '4.3.0' }, refuse_unversioned_clients: false });
  if (url === '/api/config' && method === 'POST') { window.__configBodies.push(JSON.parse(opts.body)); return json({ status: 'ok' }); }
  let m;
  // Single sign-on (sso_switch.go): Switch to single sign-on, and a role
  // change linked to the person's single sign-on login.
  if (/^\/api\/users\/[^/?]+\/sso-dispatch/.test(url)) {
    window.__idBodies.push(method + ' ' + url + ' ' + opts.body);
    return window.__dispatchRefuse ? json({ error: 'this <b>account</b> is disabled' }, 409) : json({ status: 'ok', dispatcher: true });
  }
  if (/^\/api\/users\/[^/?]+\/switch-to-sso/.test(url)) {
    window.__idBodies.push(method + ' ' + url);
    return json({ status: 'ok', retired_role: 'agency_admin', retired_agency: 'police' });
  }
  if (/^\/api\/users\/vic\/role/.test(url)) {
    window.__idBodies.push(method + ' ' + url + ' ' + opts.body);
    return JSON.parse(opts.body).password ? json({ status: 'ok', role: 'admin' }) : json({ error: 'needs_dashboard_password' }, 400);
  }
  if (/^\/api\/users\/jdoe\/role/.test(url)) {
    window.__idBodies.push(method + ' ' + url + ' ' + opts.body);
    return json({ status: 'ok', role: 'super_admin', sso: true });
  }
  // Identity (identity_api.go): disable / enable / release / external IDs.
  if (/^\/api\/users\/[^/?]+\/(disable|enable|former-logins\/release)/.test(url) || /\/external-id/.test(url)) {
    window.__idBodies.push(method + ' ' + url + ' ' + (opts && opts.body || ''));
    if (/former-logins/.test(url)) return json({ status: 'ok', phones_removed: 1 });
    if (/guest-eve\/enable/.test(url)) return json({ status: 'ok', disabled: false, guests: 0, still_disabled_by_inviter: 'bob' });
    if (/bob\/disable/.test(url)) return json({ status: 'ok', disabled: true, guests: 2, invites_cancelled: 1 });
    if (/external-id/.test(url) && JSON.parse(opts.body).external_id === 'dup') return json({ error: 'conflict: already linked' }, 409);
    return json({ status: 'ok' });
  }
  if (url === '/api/my-agency/channels' && method === 'GET') return json(window.__chans);
  // Handsets (handsets.go): the profile (write-only password) and the device list.
  if (url.startsWith('/api/my-agency/handset-profile/clear') && method === 'POST') {
    window.__hsBodies.push('CLEAR ' + opts.body);
    return json(Object.assign({}, window.__hsProfile, { version: 0, has_profile: false, sd7: null, bodycam: null, size: 0 }));
  }
  if (url.startsWith('/api/my-agency/handset-profile') && method === 'PUT') {
    window.__hsBodies.push(opts.body);
    return json(Object.assign({}, window.__hsProfile, { version: window.__hsProfile.version + 1 }));
  }
  if (url.startsWith('/api/my-agency/handset-profile')) { window.__hsURL = url; return json([window.__hsProfile]); }
  if (url === '/api/my-agency/callsign' && method === 'POST') {   // custom_callsign.go
    const b = JSON.parse(opts.body);
    (window.__csPosts = window.__csPosts || []).push(b);
    const why = b.callsign === 'TAKEN' ? 'TAKEN is already <b>another</b> account\'s callsign' : '';
    if (why && !b.preview) return new Response(JSON.stringify({ error: 'callsign not changed: ' + why }), { status: 409 });
    return json({ agency_id: 'fire', username: b.username, callsign: b.callsign, automatic: b.username.toUpperCase(), why, phones: 1 });
  }
  if (url.startsWith('/api/my-agency/handsets/video')) {   // handset_video_web.go
    if (method === 'GET') { window.__hvURL = url; return json(window.__hv); }
    const b = JSON.parse(opts.body);
    window.__hvPosts.push([url.split('/').pop(), b]);
    if (window.__hvRefuse) return new Response(JSON.stringify({ error: window.__hvRefuse }), { status: 409 });
    if (window.__hvNext) { window.__hv = Object.assign({}, window.__hv, window.__hvNext); window.__hvNext = null; }
    return json(window.__hv);
  }
  if (url === '/api/my-agency/handsets/people') return json(window.__hsUsers || []);
  if (url === '/api/my-agency/handsets/assign' && method === 'POST') {   // handset_assign.go
    const b = JSON.parse(opts.body);
    window.__hsAssigns.push(b);
    if (!b.preview && window.__hsAssignRefuse) return new Response(JSON.stringify({ error: 'not assigned: <b>taken</b>' }), { status: 409 });
    return json({ agency_id: 'fire', login: b.login, user: b.user, name: b.user ? 'Jane <b>Smith</b>' : '',
      callsign: b.user ? 'BOB-SMITH' : 'BOB', why: b.user === 'clash' ? 'BOB-CLASH is already another account\'s callsign' : '' });
  }
  if (url.startsWith('/api/my-agency/handsets')) return json([{ agency_id: 'fire', agency_name: 'Fire Dept', version: 3, handsets: window.__hsList }]);
  if (url === '/api/channel-images' && method === 'POST') {
    const f = {}; for (const [k, v] of opts.body.entries()) f[k] = typeof v === 'string' ? v : 'file:' + v.name;
    window.__imgForms.push(f);
    return json({ image: window.__imgId, type: 1, bytes: 900 });
  }
  if (url === '/api/channel-images/remove') { window.__imgForms.push(JSON.parse(opts.body)); return json({ status: 'ok' }); }
  if (url === '/api/lmr-bridges' && method === 'GET') return listAnswer(window.__lmr);
  if ((m = url.match(/^\/api\/lmr-bridges\/([^/]+)\/toggle$/))) {
    const b = window.__lmr.find(x => x.id === m[1]); b.enabled = !b.enabled; return json({ status: 'ok', enabled: b.enabled });
  }
  if ((m = url.match(/^\/api\/(?:my-agency\/)?lmr-bridges\/([^/]+)\/atak$/))) {
    const req = JSON.parse(opts.body);
    const b = window.__lmr.concat(window.__myLmr).find(x => x.id === m[1]);
    Object.assign(b, { show_in_atak: req.show_in_atak, lat: req.lat, lon: req.lon });
    return json({ status: 'ok', show_in_atak: req.show_in_atak, lat: req.lat, lon: req.lon, enabled: b.enabled, atak_marker: [] });
  }
  if (url === '/api/my-agency/lmr-bridges' && method === 'GET') return listAnswer(window.__myLmr);
  if (url === '/api/dir-channels' && method === 'GET') return listAnswer(window.__dir);
  if (url === '/api/dir-areas' && method === 'GET') return json(window.__dirAreas);
  if (url.startsWith('/api/dir-areas') && method !== 'GET') {
    window.__dirBodies.push(method + ' ' + url + ' ' + (opts.body || ''));
    if (window.__mapFail) return json({ error: 'saving failed (test)' }, 400);
    return json({ status: 'ok', updated: 1 });
  }
  // Custom maps for the console and the dashboard's Place on map view: a
  // name that must be escaped in the layer control.
  if (url === '/api/dispatch/maps') return json([{ id: 'm1', name: 'Parcels <img src=x onerror=window.__xss4=1>', kind: 'overlay',
    url: 'https://tiles.example.org/{z}/{x}/{y}.png', max_zoom: 18 }]);
  if (url.startsWith('/api/dir-channels') && method !== 'GET') {
    window.__dirBodies.push(method + ' ' + url + ' ' + (opts.body || ''));
    // A linked radio with transmit on (radio_keyers.go): a change that lets
    // more people key it is answered 409 until it is confirmed.
    if ((m = url.match(/^\/api\/dir-channels\/([^/]+)(\/transmit|\/share|)$/)) && method !== 'DELETE') {
      const d = window.__dir.find(x => x.id === m[1]); const req = JSON.parse(opts.body || '{}');
      const r = d && d.radio;
      if (r && r.transmit) {
        const radio = r.bridge_name + ' (channel ' + r.channel + ')';
        if (m[2] === '/transmit' && req.share_all === true && !d.share_all && !req.confirm_every_agency) {
          return json({ error: 'This lets people of every agency on this server key the radio ' + radio + ': everyone who can talk on this channel can key it.',
            confirm: 'confirm_every_agency', radio_keyers: 'every agency on this server' }, 409);
        }
        const widens = (m[2] === '/share') || (m[2] === '' && req.allow_guests === true) || (m[2] === '/transmit' && req.tx_policy === 'everyone');
        if (widens && !req.confirm_radio && !req.confirm_every_agency) {
          return json({ error: 'This also lets them key the radio ' + radio + ': everyone who can talk on this channel can key it, which would then be your agency and <b>EMS</b>.',
            confirm: 'confirm_radio', radio_keyers: 'your agency and <b>EMS</b>' }, 409);
        }
      }
    }
    if ((m = url.match(/^\/api\/dir-channels\/([^/]+)\/transmit$/))) {
      const d = window.__dir.find(x => x.id === m[1]); const req = JSON.parse(opts.body);
      if (req.tx_policy !== undefined) d.tx_policy = req.tx_policy;
      if (req.share_all !== undefined) d.share_all = req.share_all;
      return json({ status: 'ok', channel: d });
    }
    if ((m = url.match(/^\/api\/dir-channels\/([^/]+)\/map$/))) {
      if (window.__mapFail) return json({ error: 'saving failed (test)' }, 400);
      const d = window.__dir.find(x => x.id === m[1]); const req = JSON.parse(opts.body);
      Object.assign(d, { show_on_map: req.show_on_map, lat: req.lat, lon: req.lon, map_state: req.show_on_map ? 'on' : 'off' });
      return json({ status: 'ok', channel: d });
    }
    if (url === '/api/dir-channels/map-bulk') return json({ status: 'ok', updated: 2 });
    if (url === '/api/dir-channels/map-settings') { window.__dirAreas.plan.marker_mode = JSON.parse(opts.body).marker_mode; return json({ status: 'ok', plan: window.__dirAreas.plan }); }
    if (url === '/api/dir-channels' || url === '/api/dir-channels/bulk') return json({ status: 'ok', channels: [{ number: 25002 }], duplicates: 0 });
    return json({ status: 'ok' });
  }
  if (url === '/api/zello-bridges' && method === 'GET') return listAnswer(window.__zello);
  if (url === '/api/my-agency/zello-bridges' && method === 'GET') return listAnswer(window.__myZello);
  if ((m = url.match(/^\/api\/(?:my-agency\/)?zello-bridges\/([^/]+)\/transmit$/))) {
    const req = JSON.parse(opts.body);
    window.__txBodies.push(url + ' ' + opts.body);
    const b = window.__zello.concat(window.__myZello).find(x => x.id === m[1]);
    const t = b.transmit.find(x => x.zello_channel === req.zello_channel);
    if (req.tx_policy !== undefined) t.tx_policy = req.tx_policy;
    if (req.share_all !== undefined) t.share_all = req.share_all;
    return json({ status: 'ok', transmit: t });
  }
  if ((m = url.match(/^\/api\/(?:my-agency\/)?lmr-bridges\/([^/]+)\/transmit$/))) {
    const req = JSON.parse(opts.body);
    window.__txBodies.push(url + ' ' + opts.body);
    const b = window.__lmr.concat(window.__myLmr).find(x => x.id === m[1]);
    if (req.tx_policy !== undefined) b.tx_policy = req.tx_policy;
    if (req.share_all !== undefined) b.share_all = req.share_all;
    return json({ status: 'ok', tx_policy: b.tx_policy, share_all: !!b.share_all });
  }
  if ((m = url.match(/^\/api\/my-agency\/lmr-bridges\/([^/]+)\/(toggle|guests)$/))) {
    const b = window.__myLmr.find(x => x.id === m[1]);
    if (m[2] === 'toggle') b.enabled = !b.enabled; else b.allow_guests = !b.allow_guests;
    return json({ status: 'ok', enabled: b.enabled, allow_guests: b.allow_guests });
  }
  if (url === '/api/mutual-aid' && method === 'GET') {
    return listAnswer([{ id: 'm1', channel: 50, channel_name: 'Mutual One', agencies: ['fire', 'ems'], agency_names: ['Fire Dept', 'EMS'] }]);
  }
  if (url.startsWith('/api/my-agency/discovery')) return json({ discoverable: true, agency_name: 'Fire Dept' });
  if (url === '/api/session/agency' && method === 'POST') {
    window.__agencyPosts.push({ body: JSON.parse(opts.body), page: new Headers(opts.headers).get('X-MeshRelay-Agency') });
    return window.__agencyRefuse ? json({ error: 'you are not an agency admin of <b>that</b> agency' }, 403) : json({ status: 'ok' });
  }
  if (url.startsWith('/api/session') && window.__agencySession) return json(window.__agencySession);
  if (url.startsWith('/api/session')) return json({ authenticated: true, valid: true, role: 'super_admin', agency_id: '', username: 'root', ptt_port: 5000, setup_invite_max_hours: 48 });
  if (url.startsWith('/api/agencies')) return json([{ id: 'fire', name: 'Fire Dept', external_source: 'directory', external_id: 'g-<b>7</b>' }, { id: 'ems', name: 'EMS' }]);
  if (url.startsWith('/api/user-migration/export')) {
    window.__exportBody = JSON.parse(opts.body);
    return new Response('{"format":"meshrelay-user-export"}', { status: 200, headers: { 'Content-Disposition': 'attachment; filename="meshrelay-users-all-test.mrusers"' } });
  }
  if (url.startsWith('/api/user-migration/preview')) {
    const f = opts.body; window.__previewForm = {}; for (const [k, v] of f.entries()) window.__previewForm[k] = typeof v === 'string' ? v : 'FILE:' + v.name;
    if (window.__previewForm.passphrase === 'wrong') return json({ error: 'wrong passphrase, or the file was changed or damaged' }, 400);
    return json(PLAN);
  }
  if (url.startsWith('/api/user-migration/import')) {
    return json(Object.assign({ status: 'ok', agencies_created: 1, users: 1, dashboard: 0, replaced: 0, skipped: 2, sessions_ended: 0, identity_replaced: false, backups: [] }, PLAN));
  }
  if (url.startsWith('/api/tak-master/home')) {
    window.__homeBody = JSON.parse(opts.body);
    return json({ configured: true, status: 'connected', home_agency: window.__homeBody.agency_id, effective_home_agency: window.__homeBody.agency_id,
      home_agency_how: 'chosen', agencies: [{ id: 'ems', name: 'EMS' }, { id: 'fire', name: 'Fire <b>Dept</b>' }],
      sharing: [{ agency_id: 'ems', name: 'EMS', same_server: false, home: window.__homeBody.agency_id === 'ems' }] });
  }
  if (url.startsWith('/api/tak-master')) {
    if (method === 'PUT') window.__takMasterBody = JSON.parse(opts.body);
    return json({ configured: true, host: 'tak.example.org', stream_port: 8089, enroll_port: 8446, api_port: 8443, username: 'svc',
      callsign: 'MeshRelay', color: 'Yellow', colors: ['White', 'Yellow', 'Cyan'], enabled: true, enrolled: true, status: 'connected', tak_users: 3,
      sharing: [{ agency_id: 'fire', name: 'Fire <b>Dept</b>', same_server: true, home: true }, { agency_id: 'ems', name: 'EMS', same_server: false }],
      home_agency: '', effective_home_agency: 'fire', home_agency_how: 'fallback',
      agencies: [{ id: 'ems', name: 'EMS' }, { id: 'fire', name: 'Fire <b>Dept</b>' }] });
  }
  if (url.startsWith('/api/my-agency/tak/share-master')) {
    window.__shareBody = JSON.parse(opts.body);
    return json({ agency_id: 'fire', configured: true, share_master: window.__shareBody.share, master: { configured: true, status: 'connected', home_agency_name: 'EMS' }, same_server_as_master: true, master_home: false });
  }
  if (url.startsWith('/api/my-agency/tak/groups')) {
    if (method === 'PUT') { window.__takGroupsBody = JSON.parse(opts.body); return json({ groups: [], selected: window.__takGroupsBody.groups }); }
    return json({ groups: [
      { name: 'Fire <b>Ops</b>', active: true, active_in: true, active_out: true },
      { name: 'County', description: 'Everyone', active: true, active_in: false, active_out: true }], selected: ['Fire <b>Ops</b>', 'County'] });
  }
  // "Send MeshRelay positions to TAK" (tak_positions.go).
  window.__takPos = window.__takPos || { enabled: false, include_guests: true, include_app: true, color: 'Cyan', contacts: false,
    colors: ['White', 'Cyan', 'Green', 'Blue'], units: 0, events: 0, last_sent: '', via: ['master', 'own'] };
  if (url.startsWith('/api/my-agency/tak/positions')) {
    const b = window.__takPosBody = JSON.parse(opts.body);
    Object.assign(window.__takPos, { enabled: b.enabled, include_guests: b.include_guests, include_app: b.include_app, color: b.color, contacts: b.contacts,
      directory_callsign: b.directory_callsign });
    if (b.enabled) Object.assign(window.__takPos, { units: 3, last_sent: '2026-12-01T14:05:00Z' });
    return json({ agency_id: 'fire', configured: true, positions: snap(window.__takPos) });
  }
  if (url.startsWith('/api/my-agency/tak')) {
    let pending = window.__takPinBodies.length ? '' : 'bb'.repeat(32);
    if (method === 'PUT') { const b = JSON.parse(opts.body); if (b.accept_server_pin) { window.__takPinBodies.push(b); pending = ''; } }
    return json({ agency_id: 'fire', configured: true, host: 'tak.example.org', stream_port: 8089, enrolled: false, status: pending ? 'error' : 'connected',
      error: pending ? 'the TAK server\'s certificate changed' : '', server_pin: pending ? 'aa'.repeat(32) : 'bb'.repeat(32), server_pin_pending: pending, server_trust: pending ? '' : 'pinned',
      share_master: false, master: { configured: true, status: 'connected', home_agency_name: 'EMS' }, same_server_as_master: true, master_home: false,
      positions: snap(window.__takPos) });
  }
  // Single sign-on (sso_switch.go), a list of its own (a page holds ten):
  // a super admin through single sign-on whose phone account is a User, a
  // password admin who can be switched, a single sign-on role whose agency
  // needs escaping, and an account with neither.
  // What the server sends an agency admin: no super admin, merged or not.
  // Setup invites (setup_invites.go): create and cancel.
  if (/^\/api\/users\/[^/?]+\/invite\?/.test(url)) {
    window.__inviteCalls.push(method + ' ' + url + (opts && opts.body ? ' ' + opts.body : ''));
    if (method === 'POST') {
      const hours = JSON.parse(opts.body).hours;
      return json({ code: 'abcde-fgh23', expires_at: new Date(Date.now() + hours * 3600000).toISOString(),
                    username: decodeURIComponent(url.split('/')[3]), agency_id: 'fire', hours: hours });
    }
    return json({ status: 'ok' });
  }
  if (url.startsWith('/api/server-identity')) return json({ public_key: 'ab'.repeat(32), fingerprint: 'abababababababababab' });
  // Accounts the directory manages, with "Phone callsigns" AGENCY-NAME on
  // (phone_callsign.go): one offered a callsign, one with none and why, and
  // a local account.
  if (url.startsWith('/api/users') && window.__phoneCsUsers) return json([
    { username: 'jsmithacfd', name: 'J Smith', agency_id: 'fire', role: 'user', external_id: 'u-9', external_source: 'authentik', directory: true,
      directory_callsign: 'E<b>5</b>', phone_callsign: 'ACFD-JSMITH' },
    { username: 'jdoeacfd', agency_id: 'fire', role: 'user', external_id: 'u-10', external_source: 'authentik', directory: true,
      phone_callsign_none: 'same as <b>another</b> account' },
    { username: 'gw1', agency_id: 'fire', role: 'user' }]);
  if (url.startsWith('/api/users') && window.__ssoUsers === 'agency') return json([
    { username: 'zoe', agency_id: 'police', role: 'user' },
    { username: 'uma', agency_id: 'police', role: 'user', directory: true, can_sso_dispatch: true },
    { username: 'xia', agency_id: 'police', role: 'admin', directory: true },
    { username: 'ana', agency_id: 'police', role: 'user', sso_role: 'agency_admin', sso_agency: 'police' }]);
  if (url.startsWith('/api/users') && window.__ssoUsers) return json([
    { username: 'jdoe', agency_id: 'sar', role: 'user', sso_role: 'super_admin', sso_agency: '' },
    { username: 'olga', agency_id: 'police', role: 'admin', can_switch_to_sso: true },
    { username: 'ana', agency_id: 'police', role: 'user', sso_role: 'dispatch', sso_agency: 'p<b>x</b>' },
    { username: 'quinn', agency_id: 'police', role: 'user', sso_role: 'agency_admin', sso_agency: 'police', sso_role_source: 'takportal', sso_role_others: 'ems, <b>sar</b>' },
    { username: 'uma', agency_id: 'police', role: 'user', directory: true, can_sso_dispatch: true },
    { username: 'vic', agency_id: 'police', role: 'user', directory: true, sso_role: 'dispatch', sso_agency: 'police', sso_role_source: 'chosen',
      sso_dispatch: { by: 'ch<b>ief</b>', at: '2026-12-14T08:00:00Z' } },
    { username: 'wes', agency_id: 'police', role: 'user', directory: true, sso_dispatch: { by: 'chief', at: '2026-12-14T08:00:00Z', inactive: 'the directory was last read too long ago' } },
    { username: 'xia', agency_id: 'police', role: 'user', directory: true },
    { username: 'zoe', agency_id: 'police', role: 'user' }]);
  if (url.startsWith('/api/users')) return json([{ username: 'bob', name: 'Bob', agency_id: 'fire', role: 'user', invited_guests: 2, unused_guest_invites: 1, password_state: 'reset needed',
      // A pending setup invite (setup_invites.go), made by someone with a hostile name.
      setup_invite: { expires_at: new Date(Date.now() + 5 * 3600000 + 60000).toISOString(), created_at: '2026-12-14T08:00:00Z', created_by: 'ch<b>ief</b>' } },
    // Guests bob invited from the app (identity.go): one cut off only through
    // its inviter, one also disabled directly. They are in police: bob has
    // moved to fire since (the guests stay, still tied to him).
    { username: 'guest-dan', name: 'Dan (guest of bob)', agency_id: 'police', role: 'user', invited_by: 'bob', guest_expires_at: '2026-12-31T10:00:00Z',
      disabled: true, disabled_direct: false, disabled_by_inviter: 'b<i>o</i>b', disabled_by_inviter_agency: 'fire' },
    { username: 'guest-eve', name: 'Eve (guest of bob)', agency_id: 'police', role: 'user', invited_by: 'bob', guest_expires_at: '2026-12-31T10:00:00Z',
      disabled: true, disabled_direct: true, disabled_at: '2026-11-29T11:00:00Z', disabled_by: 'chief', disabled_reason: 'misuse',
      disabled_by_inviter: 'bob', disabled_by_inviter_agency: 'fire' },
    { username: 'carol', name: 'Carol', agency_id: 'police', role: 'user', disabled: true, disabled_at: '2026-11-29T10:00:00Z', disabled_by: 'root',
      disabled_reason: 'left <b>agency</b>', former_logins: [{ name: 'caro<i>l</i>', agency_id: 'police', phones: 1, changed_at: '2026-11-28T10:00:00Z' }],
      external_id: 'u-<b>1</b>', external_source: 'directory' },
    { username: 'gw1', agency_id: 'fire', role: 'user' }, { username: '<i>x</i>', agency_id: 'ems', role: 'user' },
    // Another person with the super admin's username (root), and root's own
    // phone account (self): only that one has no Disable button.
    { username: 'root', agency_id: 'police', role: 'user' }, { username: 'root', agency_id: 'sar', role: 'super_admin', self: true },
    { username: 'desk', agency_id: 'fire', role: 'dispatch' }]);
  if (url.startsWith('/api/activity')) return json([]);
  // Directory sync: agencies waiting (one with a hostile name), Approve all.
  if (url === '/api/directory-sync' && method === 'GET') return json({
    settings: Object.assign({ enabled: true, phone_callsigns: 'agency_name', takportal_agency_admins: false, sso_configured: true }, window.__dsyncExtra), synced_accounts: 0, meshrelay_agencies: [{ id: 'fire', name: 'Fire Dept' }],
    agencies: [
      { agency_id: 'dir-1', name: 'County <b>Fire</b>', users: 12, state: 'pending', proposed_id: 'county-fire' },
      { agency_id: 'dir-2', name: '<img src=x onerror=window.__xssDir=1>', users: 3, state: 'pending', proposed_id: 'img-src-x' },
      { agency_id: 'dir-3', name: 'Rescue', users: 0, state: 'pending', proposed_id: 'rescue' },
      { agency_id: 'dir-4', name: 'Linked one', users: 5, state: 'linked', meshrelay_agency: 'fire', portal_admins: 2 }]
  });
  if (url === '/api/directory-sync/skipped?page=1') return json({ items: [], page: 1, pages: 0, total: 0, by_kind: {} });
  if (url === '/api/directory-sync/settings' && method === 'PUT') { window.__dsyncSettings.push(JSON.parse(opts.body)); return json({ status: 'ok' }); }
  if (url === '/api/directory-sync/agencies/approve-all' && method === 'POST') {
    const b = JSON.parse(opts.body);
    window.__approveAll.push(b);
    if (window.__approveAll.length === 1) return json({ error: '1 of 2 agencies cannot be approved; nothing was changed',
      items: [{ index: 1, directory_id: b.agencies[1].directory_id, error: 'a MeshRelay agency <i>rescue</i> exists already' }] }, 409);
    return json({ status: 'ok', approved: b.agencies.map(a => ({ directory_id: a.directory_id, agency: a.id, max_users: 100 })) });
  }
  return json({});
};
window.__approveAll = [];
window.__agencyPosts = [];
window.__dsyncSettings = [];
window.__inviteCalls = [];
window.__printed = 0;
window.print = () => { window.__printed++; };
// The clipboard (a headless browser may never answer it).
window.__copied = [];
Object.defineProperty(navigator, 'clipboard', { value: { writeText: (t) => { window.__copied.push(t); return Promise.resolve(); } } });
class FakeWS { constructor() { this.readyState = 0; } send() {} close() {} }
FakeWS.OPEN = 1;
window.WebSocket = FakeWS;
