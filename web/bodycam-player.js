// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

// The body cam player shared by the Command console (dispatch.js: its viewer
// panel) and the window it pops out (bodycam.js). Both pages have the
// elements bc-video, bc-mute and bc-duck, and define what differs:
//   bcConnect(s)      asks the server about the stream and plays it
//   bcHangUp(s)       ends what bcConnect started
//   bcSetState(t, k)  shows the state line
//   bodycamOn(a, u)   whether another try makes sense

const BC_RETRIES = [2000, 4000, 8000, 16000];
let bc = null;                  // { agency, user, info, pc, stream, resource, tries, timer, closed, blocked, cspBlocked, noAudio }
let bcSound = false;            // the dispatcher unmuted body cam sound: kept until the page reloads

// Between this browser's console and its body cam windows (same origin only).
const bcChannel = window.BroadcastChannel ? new BroadcastChannel('meshrelay-bodycam') : null;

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

function bcDuck(agency, user) {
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

// Ends the relay's socket and playback. Safe to call twice.
function bcCloseRelay(s) {
    if (s.ws) { const ws = s.ws; s.ws = null; ws.onclose = null; ws.onmessage = null; try { ws.close(); } catch (_) {} }
    if (s.objUrl) {
        URL.revokeObjectURL(s.objUrl);
        s.objUrl = null;
        const video = document.getElementById('bc-video');
        video.removeAttribute('src');
        try { video.load(); } catch (_) {}
    }
    s.ms = null;
}

// Starts playback. A browser that refuses sound without a click in this
// window plays it muted, with Unmute showing.
function bcPlay(video) {
    if (!video.play) return;
    video.play().catch((e) => {
        if (!e || e.name !== 'NotAllowedError' || video.muted) return;
        bcSound = false;
        video.muted = true;
        document.getElementById('bc-mute').textContent = 'Unmute';
        bcShowDuck();
        video.play().catch(() => {});
    });
}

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
            bcPlay(video);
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
