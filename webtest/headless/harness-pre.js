// Fake server for webtest/headless/run.sh: a headless check of the console's emergency banner/alarm.
window.__log = [];
window.__server = { active: new Map(), sockets: [] };
// Shared channels the fake server offers this console (dispatch_shared.go).
// The second name is markup: it must show as text, never run.
window.__shared = [
  { id: 'sh1', number: 25000, name: 'County North', area: 'North', service: 'fire', owner: 'Example Fire', can_talk: false, image: '0123456789abcdef0123456789abcdef', radio: true, radio_tx: false },
  { id: 'sh2', number: 25001, name: '<img src=x onerror="window.__xss=1">', area: 'South', service: '', owner: 'Example EMS', can_talk: true, image: '../x" onerror="window.__xss=1' },
];
window.__sharedQueries = [];
window.__sent = [];
// Body cam (dispatch.js openBodycam; server handset_viewer.go): the player
// endpoint and a fake WHEP media server. Candidates as the server gives them
// with no viewer address: https://<host> then https://<host>:8889.
// __bc.mode: 'ok', '401', '404', 'blocked' (as a connect-src refusal: fetch
// fails, then the violation event); __bc.first: what the 443 address does
// instead ('down' = fetch fails, 'hang' = never answers, '401', '404').
window.__bc = { mode: 'ok', first: '', host: 'media.example.org', posts: [], deletes: [], infoAsks: [] };
window.__bcInfo = (unit) => {
  const host = window.__bc.mode === 'blocked' ? 'new.example.org' : window.__bc.host;
  const candidates = ['https://' + host, 'https://' + host + ':8889'].map(b => ({ whep_url: b + '/units/medic5/whep', page_url: b + '/units/medic5/' }));
  if (window.__bc.relay && window.__bc.srt) {   // published over SRT, read back over RTSP
    return { agency_id: 'ag', callsign: unit, cam: 'live', protocol: 'SRT', mode: 'relay', read_protocol: 'RTSP',
      stream_url: 'srt://' + host + ':8890?streamid=publish:units/medic5:cam:pa%40ss%3A%20w0rd&passphrase=phrase-012345',
      display_url: 'srt://' + host + ':8890?streamid=publish:units/medic5:cam:XX&passphrase=XX',
      read_url: 'rtsp://cam:XX@' + host + ':8554/units/medic5' };
  }
  if (window.__bc.relay) {   // played through the server (bodycam_relay.go): no WebRTC fields, no login
    return { agency_id: 'ag', callsign: unit, cam: 'live', protocol: 'RTSP', mode: 'relay', read_protocol: 'RTSP',
      read_url: 'rtsp://cam:XX@' + host + ':8554/units/medic5',
      stream_url: 'rtsp://cam:pa%40ss%3A%20w0rd@' + host + ':8554/units/medic5',
      display_url: 'rtsp://cam:XX@' + host + ':8554/units/medic5' };
  }
  return { agency_id: 'ag', callsign: unit, cam: 'live', protocol: 'RTSP', mode: 'whep',
    stream_url: 'rtsp://cam:pa%40ss%3A%20w0rd@' + host + ':8554/units/medic5',
    display_url: 'rtsp://cam:XX@' + host + ':8554/units/medic5',
    whep_url: candidates[0].whep_url, page_url: candidates[0].page_url, candidates, user: 'cam', pass: 'pa@ss: w0rd' };
};
window.fetch = async (url, opts) => {
  opts = opts || {};
  if (String(url).startsWith('/api/dispatch/bodycam')) {
    const q = new URLSearchParams(String(url).split('?')[1] || '');
    window.__bc.infoAsks.push({ agency: q.get('agency'), unit: q.get('unit') });
    if (window.__bc.refuse) return new Response(JSON.stringify({ error: "the unit's body cam is not on" }), { status: window.__bc.refuse });
    return new Response(JSON.stringify(window.__bcInfo(q.get('unit'))), { status: 200 });
  }
  if (/^https:\/\/[a-z0-9]+\.example\.org/.test(String(url))) {
    if (opts.method === 'DELETE') { window.__bc.deletes.push({ url: String(url), opts }); return new Response('', { status: 200 }); }
    window.__bc.posts.push({ url: String(url), opts });
    if (window.__bc.first && !/:8889\//.test(String(url))) {
      if (window.__bc.first === 'down') throw new TypeError('Failed to fetch');
      if (window.__bc.first === 'hang') return new Promise((_, reject) => opts.signal.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError'))));
      return new Response('', { status: Number(window.__bc.first) });
    }
    if (window.__bc.mode === 'blocked') {
      setTimeout(() => document.dispatchEvent(new SecurityPolicyViolationEvent('securitypolicyviolation', {
        blockedURI: String(url), effectiveDirective: 'connect-src', violatedDirective: 'connect-src', originalPolicy: "connect-src 'self'",
        disposition: 'enforce', statusCode: 200 })), 20);
      throw new TypeError('Failed to fetch');
    }
    if (window.__bc.mode === '401') return new Response('', { status: 401 });
    if (window.__bc.mode === '404') return new Response('', { status: 404 });
    return new Response('v=0 answer', { status: 201, headers: { Location: '/units/medic5/whep/session-1' } });
  }
  if (String(url).startsWith('/api/session') && window.__session) return window.__session();
  if (String(url).startsWith('/api/session')) return new Response(JSON.stringify({ role: 'dispatch', agency_id: 'ag', username: 'disp' }), { status: 200 });
  if (window.__recordings && String(url).startsWith('/api/recordings/')) return new Response(window.__recordings[String(url).split('/')[3]], { status: 200 });
  if (url === '/api/header-test') { window.__pageHeader = new Headers(opts.headers || {}).get('X-MeshRelay-Agency'); return new Response('{}', { status: 200 }); }
  if (String(url).startsWith('/api/dispatch/shared-channels')) {
    const q = new URLSearchParams(String(url).split('?')[1] || '');
    window.__sharedQueries.push(q.get('q'));
    const items = window.__shared.filter(e => !q.get('q') || (e.name + ' ' + e.area).toLowerCase().includes(q.get('q').toLowerCase()));
    return new Response(JSON.stringify({ total: items.length, offset: 0, items, max_kept: 50 }), { status: 200 });
  }
  return new Response('[]', { status: 200 });
};
try { navigator.mediaDevices.getUserMedia = () => Promise.reject(new Error('test')); } catch (_) {}
window.__UPDATE_FOR_TEST = null;
const UPDATE = { type: 'update', data: {
  agencies: [{ id: 'ag', name: 'Test County' }],
  channels: [{ agency: 'ag', agency_name: 'Test County', channel: 2, name: 'Fire Dispatch', kind: 'channel' }],
  // direct: a phone or ATAK plugin the console may talk to directly (server
  // dispatch_direct.go); the gateway login has no "direct". A quote in a name
  // must survive the onclick attributes.
  clients: [{ agency_id: 'ag', username: 'Engine1', channel: 2, direct: true }, { agency_id: 'ag', username: 'Medic5', channel: 2, direct: true, location: { lat: 41.7, lon: -74.8 } },
    { agency_id: 'ag', username: 'Gateway1', channel: 2 }, { agency_id: 'ag', username: `Unit 'Q" 7<b>`, channel: 2, direct: true }],
  tak_units: [] } };
window.__UPDATE_FOR_TEST = UPDATE;
// The body cam relay socket: __bc.relay 'ok' sends the info, the init
// segment and a fragment every 50 ms; any other text is sent as the error
// before the close. __bc.relayAudio: the stream's sound codec (left out when
// the console asks for audio=0, as the server does).
window.__relaySockets = [];
class FakeRelayWS {
  constructor(url) { this.url = url; this.readyState = 0; window.__relaySockets.push(this);
    setTimeout(() => {
      if (this.readyState === 3) return;
      this.readyState = 1;
      if (window.__bc.relay !== 'ok') {
        this.onmessage && this.onmessage({ data: JSON.stringify({ error: window.__bc.relay }) });
        this.readyState = 3; this.onclose && this.onclose(); return;
      }
      const info = { codec: 'avc1.42c028', width: 1920, height: 1080 };
      if (window.__bc.relayAudio && !/[?&]audio=0(&|$)/.test(this.url)) info.audio = window.__bc.relayAudio;
      this.onmessage && this.onmessage({ data: JSON.stringify(info) });
      this.onmessage && this.onmessage({ data: new Uint8Array([0, 0, 0, 8, 0x66, 0x74, 0x79, 0x70]).buffer });
      this.timer = setInterval(() => { if (this.readyState === 1 && this.onmessage) this.onmessage({ data: new Uint8Array([0, 0, 0, 8, 0x6d, 0x6f, 0x6f, 0x66]).buffer }); }, 50);
    }, 20); }
  send() {}
  close() { this.readyState = 3; this.closed = true; clearInterval(this.timer); }
}
// Media Source Extensions stand-in: records what is appended.
window.__mse = { appended: 0, mimes: [], sources: 0 };
class FakeSourceBuffer {
  constructor() { this.updating = false; this.mode = 'segments'; this.ends = 0; this.listeners = {}; }
  get buffered() { const n = this.ends; return { length: n ? 1 : 0, start: () => 0, end: () => n * 0.05 }; }
  addEventListener(t, f) { this.listeners[t] = f; }
  appendBuffer(b) { this.updating = true; window.__mse.appended++; setTimeout(() => { this.ends++; this.updating = false; this.listeners.updateend && this.listeners.updateend(); }, 1); }
  remove() { this.updating = true; setTimeout(() => { this.updating = false; this.listeners.updateend && this.listeners.updateend(); }, 1); }
}
class FakeMediaSource {
  static isTypeSupported(m) { return /avc1\./.test(m) && !(window.__mseNoAudio && /mp4a/.test(m)); }
  constructor() { window.__mse.sources++; this.l = {}; }
  addEventListener(t, f) { this.l[t] = f; if (t === 'sourceopen') setTimeout(() => f(), 5); }
  addSourceBuffer(m) { window.__mse.mimes.push(m); return new FakeSourceBuffer(); }
}
window.MediaSource = FakeMediaSource;
const realCreateObjectURL = URL.createObjectURL.bind(URL);
URL.createObjectURL = (o) => o instanceof FakeMediaSource ? 'blob:fake-mse' : realCreateObjectURL(o);
URL.revokeObjectURL = () => {};
class FakeWS {
  constructor(url) { if (String(url).includes('/api/dispatch/bodycam/stream')) return new FakeRelayWS(url);
    this.url = url; this.readyState = 0; window.__server.sockets.push(this); window.__wsCount = (window.__wsCount || 0) + 1;
    setTimeout(() => { this.readyState = 1; this.onopen && this.onopen();
      this.push(UPDATE);
      for (const m of window.__server.active.values()) this.push(m);   // as web.go does on connect
    }, 20); }
  push(obj) { if (this.readyState === 1 && this.onmessage) this.onmessage({ data: JSON.stringify(obj) }); }
  send(d) { try { window.__sent.push(JSON.parse(d)); } catch (_) {} }
  close() { this.readyState = 3; }
  drop() { this.readyState = 3; this.onclose && this.onclose(); }
}
FakeWS.OPEN = 1; FakeWS.CONNECTING = 0;
window.WebSocket = FakeWS;
window.__emit = (m) => {               // server-side sendToConsoles + rememberEmergency
  const k = m.agency + '|' + m.user;
  if (m.active) window.__server.active.set(k, m); else window.__server.active.delete(k);
  for (const s of window.__server.sockets) s.push(m);
};
if (location.hash === '#reload') {
  // Medic5's body cam is on too: the console opens it once (dispatch.js bcAutoOpen).
  window.__bc.relay = 'ok';
  UPDATE.data.clients.forEach(c => { if (c.username === 'Medic5') c.bodycam = 'live'; });
  window.__server.active.set('ag|Medic5', { type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: true, at: Date.now() - 60000, lat: 41.7, lon: -74.8 });
  window.__server.active.set('ag|Bravo (TAK)', { type: 'emergency', agency: 'ag', channel: -1, user: 'Bravo (TAK)', active: true, tak: true, alert: '911 Alert', at: Date.now() - 30000 });
}
// A WebRTC peer that "connects" once given an answer and delivers a
// canvas video track.
class FakePC {
  constructor() { this.connectionState = 'new'; this.iceGatheringState = 'complete'; this.kinds = []; window.__bc.pc = this; }
  addTransceiver(kind, init) { this.kinds.push(kind + ':' + init.direction); }
  async createOffer() { return { type: 'offer', sdp: 'v=0 offer' }; }
  async setLocalDescription(d) { this.localDescription = d; }
  async setRemoteDescription(d) {
    this.remote = d;
    setTimeout(() => {
      const c = document.createElement('canvas'); c.width = 16; c.height = 9;
      const track = c.captureStream(1).getVideoTracks()[0];
      this.ontrack && this.ontrack({ track });
      this.connectionState = 'connected';
      this.onconnectionstatechange && this.onconnectionstatechange();
    }, 10);
  }
  addEventListener() {} removeEventListener() {}
  close() { this.connectionState = 'closed'; this.closed = true; }
}
window.RTCPeerConnection = FakePC;
window.__clip = [];
try { Object.defineProperty(navigator, 'clipboard', { value: { writeText: async (t) => { window.__clip.push(t); } }, configurable: true }); } catch (_) {}
