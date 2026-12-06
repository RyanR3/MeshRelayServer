// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems
//
// Self-service phone enrolment page (self_enroll.go). Draws the one-time QR
// code with the same payload as the dashboard's "QR Code" button, counts down
// its expiry, and sends the page's requests (show my code / new code, sign
// out). A code is only issued by such a request, never by loading a page.
(function () {
    'use strict';

    const body = document.body;
    const csrf = body.getAttribute('data-csrf') || '';

    function say(text, isError) {
        const el = document.getElementById('enroll-msg');
        if (!el) return;
        el.textContent = text;
        el.className = 'enroll-msg' + (isError ? ' error' : '');
    }

    // The code is never put in an address: it is read from the page.
    const box = document.getElementById('enroll-qr');
    if (box) {
        const server = window.location.hostname;
        const qrObj = {
            server: server,
            port: parseInt(box.getAttribute('data-port'), 10) || 5000,
            username: box.getAttribute('data-username'),
            password: box.getAttribute('data-code')
        };
        const agency = box.getAttribute('data-agency');
        if (agency) qrObj.agency_id = agency;
        const spk = box.getAttribute('data-spk');
        if (spk) qrObj.spk = spk;
        const serverEl = document.getElementById('enroll-server');
        if (serverEl) serverEl.textContent = server;
        if (typeof QRCode === 'function') {
            new QRCode(box, {
                text: JSON.stringify(qrObj),
                width: 256,
                height: 256,
                colorDark: '#000000',
                colorLight: '#ffffff',
                correctLevel: QRCode.CorrectLevel.L
            });
        } else {
            box.textContent = 'The QR code could not be drawn. Reload the page.';
        }

        const expiresAt = parseInt(box.getAttribute('data-expires'), 10);
        const expiryEl = document.getElementById('enroll-expiry');
        if (expiryEl && expiresAt) {
            const tick = function () {
                const left = Math.round((expiresAt - Date.now()) / 1000);
                if (left <= 0) {
                    expiryEl.className = 'qr-expiry expired';
                    expiryEl.textContent = 'Expired. Get a new code.';
                    box.classList.add('enroll-qr-expired');
                    clearInterval(timer);
                    return;
                }
                const m = Math.floor(left / 60);
                const s = left % 60;
                const at = new Date(expiresAt).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
                expiryEl.className = 'qr-expiry ' + (left <= 120 ? 'expiring' : 'active');
                expiryEl.textContent = 'One phone only. Expires in ' + m + ':' + String(s).padStart(2, '0') + ' (at ' + at + ').';
            };
            const timer = setInterval(tick, 1000);
            tick();
        }
    }

    function post(path) {
        return fetch(path, {
            method: 'POST',
            credentials: 'same-origin',
            headers: { 'Content-Type': 'application/json', 'X-Enroll-CSRF': csrf },
            body: '{}'
        }).then(function (r) {
            return r.json().catch(function () { return {}; }).then(function (d) { return { ok: r.ok, data: d }; });
        });
    }

    // "Show my code" (no code yet) and "Get a new code" ask for a code the
    // same way.
    ['enroll-show', 'enroll-new'].forEach(function (id) {
        const btn = document.getElementById(id);
        if (!btn) return;
        btn.addEventListener('click', function () {
            btn.disabled = true;
            say('Getting your code...', false);
            post('/enroll/code/new').then(function (res) {
                if (res.ok) {
                    window.location.replace('/enroll/code');
                    return;
                }
                say((res.data && res.data.error) || 'No code was made.', true);
                btn.disabled = false;
            }).catch(function () {
                say('The server could not be reached.', true);
                btn.disabled = false;
            });
        });
    });

    const out = document.getElementById('enroll-signout');
    if (out) {
        out.addEventListener('click', function () {
            out.disabled = true;
            post('/enroll/signout').then(function () {
                window.location.replace('/enroll');
            }).catch(function () {
                say('The server could not be reached.', true);
                out.disabled = false;
            });
        });
    }
})();
