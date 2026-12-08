// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems
//
// Incident-event guest page: name -> Join -> the event's channels, one
// hold-to-talk button, who is talking, and an optional GPS switch.
//
// Audio is 16 kHz Opus both ways, decoded and encoded here with WebCodecs
// (AudioDecoder / AudioEncoder) exactly as the /command console does
// (dispatch.js), so the server never transcodes. Wire protocol: web_guest.go.

'use strict';

const FRAME_AUDIO_OUT = 0xA0;   // server -> page: channel audio
const FRAME_AUDIO_IN = 0xB0;    // page -> server: our microphone
const OPUS_RATE = 16000;
const OPUS_FRAME = 320;         // 20 ms at 16 kHz
const PREBUFFER_MS = 80;
const MAX_QUEUE_MS = 600;
const FIX_EVERY_MS = 3000;
const OPUS_CONFIG = { codec: 'opus', sampleRate: OPUS_RATE, numberOfChannels: 1 };
const ENC_CONFIG = { codec: 'opus', sampleRate: OPUS_RATE, numberOfChannels: 1, bitrate: 24000, opus: { frameDuration: 20000, complexity: 5 } };

const $ = (id) => document.getElementById(id);
const token = decodeURIComponent((location.hash || '').replace(/^#/, ''));

let ws = null;
let joined = false;
let wantOnline = false;     // reconnect after a dropped connection
let retryTimer = null;
let myName = '';
let channels = [];
let channel = null;
let canListen = false, canTalk = false;

// ─── What this browser can do ───────────────────────────────────────────────

async function checkCodecs() {
    const has = typeof AudioDecoder !== 'undefined' && typeof AudioEncoder !== 'undefined'
        && typeof AudioWorkletNode !== 'undefined' && typeof EncodedAudioChunk !== 'undefined' && typeof AudioData !== 'undefined';
    if (has) {
        try { canListen = !!(await AudioDecoder.isConfigSupported(OPUS_CONFIG)).supported; } catch (_) { canListen = false; }
        try { canTalk = !!(await AudioEncoder.isConfigSupported(ENC_CONFIG)).supported; } catch (_) { canTalk = false; }
    }
    const el = $('g-codec');
    if (!canListen && !canTalk) {
        el.textContent = 'This browser cannot play or send MeshRelay audio (it has no Opus audio support for web pages). '
            + 'Open this link in a current Chrome on Android, or Safari 26 or later on iPhone.';
        el.hidden = false;
    } else if (!canTalk) {
        el.textContent = 'This browser can listen but cannot send audio (no Opus encoder). You will hear the channel but cannot talk.';
        el.hidden = false;
    } else if (!canListen) {
        el.textContent = 'This browser can send audio but cannot play it (no Opus decoder). You can talk but will not hear the channel.';
        el.hidden = false;
    }
    if (location.protocol !== 'https:' && location.hostname !== 'localhost' && location.hostname !== '127.0.0.1') {
        el.textContent = (el.hidden ? '' : el.textContent + ' ')
            + 'This page is not on HTTPS, so the browser will not allow the microphone or location.';
        el.hidden = false;
    }
}

// ─── Audio out (playback) ───────────────────────────────────────────────────

let audioCtx = null, playerNode = null, workletReady = null;
const talkers = new Map();

// Must first run inside a tap (browsers keep audio off until then).
function ensureAudio() {
    if (audioCtx && audioCtx.state !== 'closed') {
        if (audioCtx.state === 'suspended') audioCtx.resume().catch(() => {});
        return workletReady;
    }
    audioCtx = new (window.AudioContext || window.webkitAudioContext)({ latencyHint: 'interactive' });
    audioCtx.resume().catch(() => {});
    workletReady = audioCtx.audioWorklet.addModule('/guest/guest-worklet.js').then(() => {
        const rate = audioCtx.sampleRate;
        playerNode = new AudioWorkletNode(audioCtx, 'mr-guest-player', {
            numberOfInputs: 0, numberOfOutputs: 1, outputChannelCount: [1],
            processorOptions: { prebuffer: Math.round(rate * PREBUFFER_MS / 1000), maxQueue: Math.round(rate * MAX_QUEUE_MS / 1000) },
        });
        playerNode.connect(audioCtx.destination);
    });
    return workletReady;
}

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

function onAudioFrame(buf) {
    // [0xA0][u32 channel][u16 len|sender][u16 len|agency][opus]
    if (buf.byteLength < 9) return;
    const v = new DataView(buf);
    let o = 1;
    const ch = v.getUint32(o); o += 4;
    const sl = v.getUint16(o); o += 2;
    if (o + sl + 2 > buf.byteLength) return;
    const sender = new TextDecoder().decode(new Uint8Array(buf, o, sl)); o += sl;
    const al = v.getUint16(o); o += 2 + al;
    if (o >= buf.byteLength || ch !== channel) return;
    showTalker(sender);
    if (canListen) playOpus(sender, new Uint8Array(buf, o));
}

function playOpus(id, opus) {
    if (!audioCtx || !playerNode || audioCtx.state !== 'running') return;
    let t = talkers.get(id);
    if (!t) {
        t = { ts: 0, lastHeard: 0 };
        t.decoder = new AudioDecoder({
            output: (data) => {
                try {
                    const pcm = new Float32Array(data.numberOfFrames);
                    data.copyTo(pcm, { planeIndex: 0, format: 'f32-planar' });
                    const samples = resample(pcm, data.sampleRate, audioCtx.sampleRate);
                    playerNode.port.postMessage({ id, samples }, [samples.buffer]);
                } finally { data.close(); }
            },
            error: () => { talkers.delete(id); },
        });
        t.decoder.configure(OPUS_CONFIG);
        talkers.set(id, t);
    }
    t.lastHeard = performance.now();
    try {
        t.decoder.decode(new EncodedAudioChunk({ type: 'key', timestamp: t.ts, data: opus }));
        t.ts += 20000;
    } catch (_) {}
}

setInterval(() => {
    const now = performance.now();
    for (const [id, t] of talkers) {
        if (now - t.lastHeard > 10000) { try { t.decoder.close(); } catch (_) {} talkers.delete(id); }
    }
}, 5000);

let talkerTimer = null;
function showTalker(name) {
    const el = $('g-talker');
    el.textContent = name === myName ? 'You are talking' : name + ' is talking';
    el.classList.add('live');
    if (talkerTimer) clearTimeout(talkerTimer);
    talkerTimer = setTimeout(() => { el.textContent = 'Channel is quiet'; el.classList.remove('live'); }, 1200);
}

// ─── Microphone + push to talk ──────────────────────────────────────────────

let micStream = null, micSource = null, micNode = null, micSink = null;
let encoder = null, encTs = 0, encBuf = new Float32Array(OPUS_FRAME), encFill = 0;
let isPTT = false;

// Asked for only on the Join tap or a push-to-talk press (a gesture).
async function requestMic() {
    if (micStream || !canTalk) return !!micStream;
    try {
        if (!navigator.mediaDevices || !navigator.mediaDevices.getUserMedia) throw new Error('no mediaDevices');
        micStream = await navigator.mediaDevices.getUserMedia({
            audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true, autoGainControl: true },
        });
        return true;
    } catch (_) {
        setMsg('g-main-msg', 'The microphone is blocked. Allow it for this page in the browser settings to talk; listening still works.', true);
        return false;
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
        error: () => stopPTT(),
    });
    enc.configure(ENC_CONFIG);
    return enc;
}

function onMicSamples(samples) {
    if (!isPTT || !encoder) return;
    const pcm = resample(samples, audioCtx.sampleRate, OPUS_RATE);
    let i = 0;
    while (i < pcm.length) {
        const n = Math.min(OPUS_FRAME - encFill, pcm.length - i);
        encBuf.set(pcm.subarray(i, i + n), encFill);
        encFill += n; i += n;
        if (encFill === OPUS_FRAME) {
            const frame = new AudioData({ format: 'f32', sampleRate: OPUS_RATE, numberOfFrames: OPUS_FRAME, numberOfChannels: 1, timestamp: encTs, data: encBuf });
            encTs += 20000;
            try { encoder.encode(frame); } finally { frame.close(); }
            encBuf = new Float32Array(OPUS_FRAME);
            encFill = 0;
        }
    }
}

async function startPTT(e) {
    if (e) e.preventDefault();
    if (isPTT || !joined || !canTalk) return;
    if (!ws || ws.readyState !== WebSocket.OPEN) return;
    ensureAudio();
    if (!micStream) { await requestMic(); return; }   // the permission prompt took this press
    isPTT = true;
    setPtt('requested', 'Asking for the channel...');
    ws.send(JSON.stringify({ type: 'ptt', down: true }));
    try {
        await workletReady;
        if (!isPTT) return;
        encoder = makeEncoder();
        encTs = 0; encFill = 0;
        micSource = audioCtx.createMediaStreamSource(micStream);
        micNode = new AudioWorkletNode(audioCtx, 'mr-guest-capture', { numberOfInputs: 1, numberOfOutputs: 1 });
        micNode.port.onmessage = (ev) => onMicSamples(ev.data);
        micSink = audioCtx.createGain();
        micSink.gain.value = 0;
        micSource.connect(micNode).connect(micSink).connect(audioCtx.destination);
    } catch (_) {
        stopPTT();
    }
}

function stopPTT(keepUi) {
    if (!isPTT) return;
    isPTT = false;
    if (ws && ws.readyState === WebSocket.OPEN) ws.send(JSON.stringify({ type: 'ptt', down: false }));
    try {
        if (micNode) { micNode.port.onmessage = null; micNode.disconnect(); }
        if (micSource) micSource.disconnect();
        if (micSink) micSink.disconnect();
        if (encoder && encoder.state !== 'closed') { const en = encoder; en.flush().catch(() => {}).finally(() => { try { en.close(); } catch (_) {} }); }
    } catch (_) {}
    micNode = micSource = micSink = null;
    encoder = null;
    if (!keepUi) setPtt('', '');
}

function setPtt(state, sub) {
    const b = $('g-ptt');
    b.classList.remove('requested', 'talking', 'denied');
    if (state) b.classList.add(state);
    $('g-ptt-label').textContent = state === 'talking' ? 'Talking' : 'Hold to talk';
    $('g-ptt-sub').textContent = sub || '';
}

// Floor packets: the layout the apps and the console receive.
function onControlPacket(buf) {
    const v = new DataView(buf);
    const type = v.getUint8(0);
    let o = 1;
    const str = () => { const n = v.getUint16(o); o += 2; const s = new TextDecoder().decode(new Uint8Array(buf, o, n)); o += n; return s; };
    try {
        if (type === 0x21) {            // granted: [i32 ch][str user][u16 dur][u8 queuePos]
            o += 4; str(); o += 2;
            const queuePos = v.getUint8(o);
            if (isPTT) setPtt(queuePos > 0 ? 'requested' : 'talking', queuePos > 0 ? 'Waiting for the channel (' + queuePos + ' ahead)' : 'Release to stop');
        } else if (type === 0x22) {     // denied: [i32 ch][u8 reason][u8 queuePos][str holder]
            o += 4;
            o += 1; const queuePos = v.getUint8(o++); const holder = str();
            if (!isPTT) return;
            if (queuePos > 0) { setPtt('requested', 'Waiting for the channel (' + queuePos + ' ahead)'); return; }
            stopPTT(true);
            setPtt('denied', holder ? 'Not sent: ' + holder : 'Not sent: the channel is busy');
            setTimeout(() => { if (!isPTT) setPtt('', ''); }, 3000);
        } else if (type === 0x23) {     // preempted: [i32 ch][str by][u8 pri]
            o += 4; const by = str();
            if (!isPTT) return;
            stopPTT(true);
            setPtt('denied', by === 'Transmit limit' ? 'Transmit limit reached. Release, wait 2 seconds and talk again.' : 'Interrupted by ' + by);
            setTimeout(() => { if (!isPTT) setPtt('', ''); }, 4000);
        } else if (type === 0x25) {     // taken: [i32 ch][str holder][u8 pri]
            o += 4; const holder = str();
            if (holder) showTalker(holder);
        }
    } catch (_) {}
}

function bindPtt() {
    const b = $('g-ptt');
    b.addEventListener('pointerdown', (e) => { try { b.setPointerCapture(e.pointerId); } catch (_) {} startPTT(e); });
    for (const ev of ['pointerup', 'pointercancel', 'lostpointercapture']) b.addEventListener(ev, () => stopPTT());
    b.addEventListener('contextmenu', (e) => e.preventDefault());
    b.addEventListener('keydown', (e) => { if ((e.key === ' ' || e.key === 'Enter') && !e.repeat) startPTT(e); });
    b.addEventListener('keyup', (e) => { if (e.key === ' ' || e.key === 'Enter') stopPTT(); });
    document.addEventListener('visibilitychange', () => { if (document.hidden) stopPTT(); });
    window.addEventListener('pagehide', () => stopPTT());
    window.addEventListener('blur', () => stopPTT());
}

// ─── Location ───────────────────────────────────────────────────────────────

let gpsWatch = null, lastFixSent = 0;

function setGps(on) {
    const state = $('g-gps-state');
    if (!on) {
        if (gpsWatch !== null) navigator.geolocation.clearWatch(gpsWatch);
        gpsWatch = null;
        state.textContent = 'Off';
        return;
    }
    if (!navigator.geolocation) { state.textContent = 'This browser has no location'; $('g-gps').checked = false; return; }
    state.textContent = 'Waiting for a position...';
    gpsWatch = navigator.geolocation.watchPosition((p) => {
        state.textContent = 'On, within ' + Math.round(p.coords.accuracy) + ' m';
        const now = Date.now();
        if (now - lastFixSent < FIX_EVERY_MS || !ws || ws.readyState !== WebSocket.OPEN || !joined) return;
        lastFixSent = now;
        ws.send(JSON.stringify({ type: 'location', lat: p.coords.latitude, lon: p.coords.longitude,
            acc: p.coords.accuracy || 0, speed: p.coords.speed || 0, heading: p.coords.heading || 0 }));
    }, (err) => {
        state.textContent = err.code === 1 ? 'Location is blocked for this page' : 'No position yet';
        if (err.code === 1) { $('g-gps').checked = false; setGps(false); }
    }, { enableHighAccuracy: true, maximumAge: 5000, timeout: 30000 });
}

// ─── Connection ─────────────────────────────────────────────────────────────

function setState(text, cls) {
    const el = $('g-state');
    el.textContent = text;
    el.className = 'g-sub' + (cls ? ' ' + cls : '');
}

function setMsg(id, text, error) {
    const el = $(id);
    el.textContent = text || '';
    el.classList.toggle('error', !!error);
}

function connect() {
    if (retryTimer) { clearTimeout(retryTimer); retryTimer = null; }
    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    ws = new WebSocket(proto + '//' + location.host + '/ws/guest');
    ws.binaryType = 'arraybuffer';
    setState('Connecting...');
    ws.onopen = () => ws.send(JSON.stringify({ type: 'join', token, name: myName }));
    ws.onmessage = (ev) => {
        if (typeof ev.data !== 'string') {
            const buf = ev.data;
            if (!buf.byteLength) return;
            const t = new Uint8Array(buf)[0];
            if (t === FRAME_AUDIO_OUT) onAudioFrame(buf);
            else if (t >= 0x21 && t <= 0x25) onControlPacket(buf);
            return;
        }
        let m;
        try { m = JSON.parse(ev.data); } catch (_) { return; }
        if (m.type === 'joined') onJoined(m);
        else if (m.type === 'tuned') { channel = m.channel; renderChannels(); }
        else if (m.type === 'refused') setMsg('g-main-msg', m.reason, true);
        else if (m.type === 'error') { wantOnline = false; showJoin(m.reason || 'Could not join.'); }
        else if (m.type === 'closed') {
            wantOnline = false;
            showJoin(m.reason === 'ended' ? 'This event has ended.' : 'You were disconnected by the server.');
        }
    };
    ws.onclose = () => {
        stopPTT();
        joined = false;
        if (wantOnline) {
            setState('Connection lost, reconnecting...', 'bad');
            $('g-ptt').disabled = true;
            retryTimer = setTimeout(connect, 3000);
        } else if (!$('g-join').hidden && !$('g-join-msg').textContent) {
            showJoin('Could not reach the server. Check your connection and try again.');
        }
    };
}

function onJoined(m) {
    joined = true;
    wantOnline = true;
    myName = m.name ? m.name.replace(/ \(Guest\)$/, '') : myName;
    channels = Array.isArray(m.channels) ? m.channels : [];
    if (channel === null || !channels.some(c => c.channel === channel)) channel = m.channel;
    else ws.send(JSON.stringify({ type: 'channel', channel }));   // back where we were
    $('g-event').textContent = m.event || 'MeshRelay';
    $('g-me').textContent = 'You appear as ' + (m.name || myName);
    $('g-join').hidden = true;
    $('g-main').hidden = false;
    $('g-ptt').disabled = !canTalk;
    if (!canTalk) $('g-ptt-sub').textContent = 'This browser cannot send audio';
    setState('Connected', 'ok');
    setMsg('g-main-msg', '');
    renderChannels();
}

function renderChannels() {
    const list = $('g-chan-list');
    list.textContent = '';
    for (const c of channels) {
        const b = document.createElement('button');
        b.type = 'button';
        b.className = 'g-chan' + (c.channel === channel ? ' on' : '');
        b.textContent = c.name;
        b.addEventListener('click', () => {
            if (c.channel === channel || !ws || ws.readyState !== WebSocket.OPEN) return;
            stopPTT();
            ws.send(JSON.stringify({ type: 'channel', channel: c.channel }));
        });
        list.appendChild(b);
    }
}

function showJoin(msg) {
    joined = false;
    stopPTT();
    if (ws) { try { ws.close(); } catch (_) {} }
    $('g-main').hidden = true;
    $('g-join').hidden = false;
    $('g-join-btn').disabled = !token;
    setState('Not connected', msg ? 'bad' : '');
    setMsg('g-join-msg', msg || '', !!msg);
}

function onJoinTap() {
    const name = $('g-name').value.trim();
    if (!name) { setMsg('g-join-msg', 'Type your name first.', true); return; }
    myName = name;
    try { localStorage.setItem('mr-guest-name', name); } catch (_) {}
    setMsg('g-join-msg', '');
    // This tap is the gesture that lets audio play and the microphone open.
    if (canListen || canTalk) ensureAudio();
    if (canTalk) requestMic();
    wantOnline = false;
    connect();
}

document.addEventListener('DOMContentLoaded', async () => {
    try { $('g-name').value = localStorage.getItem('mr-guest-name') || ''; } catch (_) {}
    $('g-join-btn').addEventListener('click', onJoinTap);
    $('g-name').addEventListener('keydown', (e) => { if (e.key === 'Enter') onJoinTap(); });
    $('g-gps').addEventListener('change', (e) => setGps(e.target.checked));
    bindPtt();
    await checkCodecs();
    if (!token) showJoin('This link is incomplete. Scan the event QR code again.');
});
