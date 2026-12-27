// The body cam window (web/bodycam.html) against the fake server of
// harness-pre.js, opened with &sound=1.
(function () {
  const out = []; let fail = 0;
  const ok = (cond, name) => { out.push((cond ? 'PASS ' : 'FAIL ') + name); if (!cond) fail++; };
  const $ = (id) => document.getElementById(id);
  const wait = (ms) => new Promise(r => setTimeout(r, ms));
  const last = () => window.__relaySockets[window.__relaySockets.length - 1];
  const video = $('bc-video'), again = () => $('bc-again').style.display !== 'none';
  async function run() {
    // The first start (before this script) got the WebRTC answer.
    await wait(100);
    ok(/no longer plays through this server/.test($('bc-state').textContent) && again() && !bcWatching(), 'window: a WebRTC stream is not played here: ' + $('bc-state').textContent);
    ok(document.title === 'Medic5 - Body cam' && $('bc-title').textContent === 'Body cam: Medic5', 'window: title ' + document.title);
    window.__bc.relay = 'ok'; window.__bc.srt = true; window.__bc.relayAudio = 'mp4a.40.2';
    $('bc-again').click();
    ok($('bc-state').textContent === 'Connecting' && !again(), 'window: Connecting');
    await wait(400);
    ok($('bc-state').textContent === 'Live' && bcWatching() && !again() && window.__mse.appended >= 3, 'window: plays: ' + $('bc-state').textContent);
    ok(/\/api\/dispatch\/bodycam\/stream\?agency=ag&unit=Medic5$/.test(last().url) && window.__relaySockets.length === 1, 'window: one relay socket: ' + last().url);
    ok(window.__server.sockets.length === 0 && window.__bc.posts.length === 0, 'window: no console socket, no WebRTC');
    ok(!/w0rd|phrase-0/.test(document.documentElement.innerHTML), 'window: no login on the page');
    const r = video.getBoundingClientRect(), bar = document.querySelector('.bc-window-bar').getBoundingClientRect();
    ok(r.width === innerWidth && Math.abs(r.height + bar.height - innerHeight) < 1 && bar.height < 40 && getComputedStyle(video).objectFit === 'contain'
       && document.documentElement.scrollHeight <= innerHeight, `window: the video fills it: ${r.width}x${r.height} of ${innerWidth}x${innerHeight}`);
    ok(!video.muted && $('bc-mute').textContent === 'Mute' && $('bc-mute').style.display === '', 'window: the sound choice came along');
    // Radio audio of the unit in the console: no double voice.
    // (Delivery is not on the test's virtual clock: a second listener, after
    // the page's own, says when each message is in.)
    const ch = new BroadcastChannel('meshrelay-bodycam'), echo = new BroadcastChannel('meshrelay-bodycam');
    const tell = (user) => new Promise(r => { echo.onmessage = () => r(); ch.postMessage({ type: 'radio', agency: 'ag', user }); });
    await tell('Engine1');
    ok(!video.muted, 'window: another unit on the radio does not pause it');
    await tell('Medic5');
    ok(video.muted && bcSound && $('bc-duck').style.display === '', 'window: the unit on the radio pauses the sound');
    await wait(1200);
    ok(!video.muted && $('bc-duck').style.display === 'none', 'window: sound back after the hold');
    ch.close(); echo.close();
    $('bc-mute').click();
    ok(video.muted && $('bc-mute').textContent === 'Unmute', 'window: Mute');
    // A browser that refuses sound without a click here: muted, Unmute shown.
    $('bc-mute').click();
    const realPlay = video.play; let plays = 0;
    video.play = () => { plays++; return video.muted ? Promise.resolve() : Promise.reject(new DOMException('no', 'NotAllowedError')); };
    bcPlay(video);
    await wait(20);
    ok(plays === 2 && video.muted && !bcSound && $('bc-mute').textContent === 'Unmute', 'window: sound refused, plays muted');
    video.play = realPlay;
    // The camera goes off: the relay says so, the next try finds it off.
    const n = window.__relaySockets.length;
    window.__bc.refuse = 404;
    last().onmessage({ data: JSON.stringify({ error: "The unit's body cam is not on" }) });
    last().onclose();
    ok(/Trying again in 2 s/.test($('bc-state').textContent) && again(), 'window: relay closed, tries again: ' + $('bc-state').textContent);
    await wait(2200);
    ok($('bc-state').textContent === 'Stream ended' && again() && !bcWatching() && window.__relaySockets.length === n, 'window: Stream ended, no more tries');
    window.__bc.refuse = 401;
    bcStart();
    await wait(50);
    ok(/^Signed out/.test($('bc-state').textContent), 'window: signed out: ' + $('bc-state').textContent);
    window.__bc.refuse = 0;
    window.__bc.relay = 'The media server refused the stream login';
    bcStart();
    await wait(3000);
    ok($('bc-state').textContent === 'Could not connect: The media server refused the stream login' && window.__relaySockets.length === n + 1, 'window: refused login, not retried');
    window.__bc.relay = 'ok';
    bcStart();
    await wait(300);
    ok($('bc-state').textContent === 'Live', 'window: Pop out pressed again plays it again');
    window.dispatchEvent(new Event('pagehide'));
    ok(last().closed, 'window: closing it ends the viewer');
  }
  run().catch(e => { out.push('FAIL exception ' + e.stack); fail++; }).finally(() => {
    const pre = document.createElement('pre');
    pre.textContent = '\n===RESULT===\n' + out.join('\n') + '\n' + (fail ? fail + ' FAILED' : 'ALL PASSED') + '\n===END===\n';
    document.body.appendChild(pre);
  });
})();
