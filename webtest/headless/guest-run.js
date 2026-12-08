// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems

// Headless check of the incident guest page (web/guest.html + guest.js),
// appended to guest.js by TestWebGuestPageHeadless (web_guest_headless_test.go),
// which serves the page from a loopback test server. It joins, lists the
// channels, holds the talk button for a second, and POSTs what it saw to the
// test server's /headless-result (the page may only talk to its own origin).
(function () {
  const out = []; let fail = 0;
  const ok = (cond, name) => { out.push((cond ? 'PASS ' : 'FAIL ') + name); if (!cond) fail++; };
  const wait = (ms) => new Promise(r => setTimeout(r, ms));
  const el = (id) => document.getElementById(id);
  async function until(cond, ms) {
    for (let t = 0; t < ms; t += 50) { if (cond()) return true; await wait(50); }
    return cond();
  }
  async function run() {
    await wait(300);
    ok(!!token, 'token read from the URL fragment');
    ok(el('g-codec').hidden, 'Opus encode and decode available: ' + (el('g-codec').hidden ? 'yes' : el('g-codec').textContent));
    el('g-name').value = 'Headless';
    el('g-join-btn').click();
    ok(await until(() => !el('g-main').hidden, 5000), 'joined: ' + el('g-state').textContent + ' ' + el('g-join-msg').textContent);
    const names = [...document.querySelectorAll('#g-chan-list .g-chan')].map(b => b.textContent);
    ok(names.join('|') === 'Main|Ops', 'channels listed: ' + names.join('|'));
    ok(el('g-me').textContent.includes('Headless (Guest)'), 'shown as a guest: ' + el('g-me').textContent);
    // Hold to talk for a second (the fake microphone of --use-fake-device-for-media-stream).
    await until(() => !!micStream, 3000);
    ok(!!micStream, 'microphone opened');
    const b = el('g-ptt');
    b.dispatchEvent(new PointerEvent('pointerdown', { bubbles: true, pointerId: 1 }));
    ok(await until(() => b.classList.contains('talking'), 3000), 'talk granted');
    await wait(1200);
    b.dispatchEvent(new PointerEvent('pointerup', { bubbles: true, pointerId: 1 }));
    await wait(300);
    ok(!b.classList.contains('talking'), 'released');
    // The test's phone talks once the guest's audio reached it; the page shows who.
    ok(await until(() => el('g-talker').textContent.includes('alice'), 5000), 'phone talker shown: ' + el('g-talker').textContent);
    // Tune to the second channel.
    document.querySelectorAll('#g-chan-list .g-chan')[1].click();
    ok(await until(() => document.querySelector('#g-chan-list .g-chan.on') && document.querySelector('#g-chan-list .g-chan.on').textContent === 'Ops', 3000), 'tuned to Ops');
    report();
  }
  function report() {
    out.push(fail ? 'SOME FAILED' : 'ALL PASSED');
    fetch('/headless-result', { method: 'POST', body: out.join('\n') });
  }
  document.addEventListener('DOMContentLoaded', () => { run().catch(e => { out.push('FAIL exception ' + e); fail++; report(); }); });
})();
