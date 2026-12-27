// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

// One unit's body cam in a window of its own: /bodycam?agency=<id>&unit=<callsign>
// (&sound=1: the dispatcher had its sound on), opened by the Command
// console's Pop out (dispatch.js popOutBodycam). Only the viewer: no console
// socket, no radio audio, no map. It asks the server where the stream is and
// plays it through the server (bodycam-player.js); the server checks the
// session and the unit as it does for the console.

const bcParams = new URLSearchParams(location.search);
const bcAgency = bcParams.get('agency') || '';
const bcUnit = bcParams.get('unit') || '';
let bcActive = false;           // connecting or playing
let bcWasLive = false;

function bcSetState(text, kind) {
    const el = document.getElementById('bc-state');
    el.textContent = text;
    el.className = 'bc-state' + (kind ? ' ' + kind : '');
    if (kind === 'live') bcWasLive = true;
    bcActive = kind === 'live' || text === 'Connecting';
    document.getElementById('bc-again').style.display = bcActive ? 'none' : '';
}

// No unit list here: the server's answer to the next try says if it is on.
function bodycamOn() { return true; }

function bcHangUp(s) { bcCloseRelay(s); }

async function bcConnect(s) {
    if (s !== bc || s.closed) return;
    bcSetState('Connecting', '');
    let r, info;
    try {
        r = await fetch(`/api/dispatch/bodycam?agency=${encodeURIComponent(s.agency)}&unit=${encodeURIComponent(s.user)}`, { cache: 'no-store' });
        info = await r.json().catch(() => ({}));
    } catch (e) {
        bcRetry(s, 'this server did not answer');
        return;
    }
    if (s !== bc || s.closed) return;
    if (r.status === 401) { bcSetState('Signed out. Sign in on the Command console, then try again', 'error'); return; }
    if (r.status === 404) {
        if (bcWasLive) bcSetState('Stream ended', '');
        else bcSetState('Not streaming: ' + (info.error || 'the body cam is off'), 'error');
        return;
    }
    if (!r.ok) { bcSetState('Could not connect: ' + (info.error || r.status), 'error'); return; }
    if (info.mode !== 'relay') { bcSetState('This stream no longer plays through this server. Open it from the Command console', 'error'); return; }
    bcPlayRelay(s);
}

// Plays from the start (also called by the console: Pop out pressed again).
function bcStart() {
    if (bc) { bc.closed = true; clearTimeout(bc.timer); bcHangUp(bc); }
    bcUnduck();
    document.getElementById('bc-video').muted = !bcSound;
    bc = { agency: bcAgency, user: bcUnit, tries: 0, closed: false };
    bcConnect(bc);
}

// For the console: is this window showing the unit?
function bcWatching() { return bcActive; }

bcSound = bcParams.get('sound') === '1';
document.title = bcUnit + ' - Body cam';
document.getElementById('bc-title').textContent = 'Body cam: ' + bcUnit;
document.getElementById('bc-mute').addEventListener('click', toggleBodycamMute);
document.getElementById('bc-again').addEventListener('click', bcStart);
// The console plays radio audio from this unit: no double voice.
if (bcChannel) bcChannel.onmessage = (e) => {
    if (e.data && e.data.type === 'radio') bcDuck(e.data.agency, e.data.user);
};
window.addEventListener('pagehide', () => { if (bc) { bc.closed = true; clearTimeout(bc.timer); bcHangUp(bc); } });
bcStart();
