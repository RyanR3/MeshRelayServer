// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) 2026 R3 Systems
//
// Phone setup page (/setup, setup_invites.go). The dashboard's Invite window
// builds a link /setup#v1.<base64url(JSON)>: the JSON has the fields of the
// dashboard's QR code (server, port, username, agency_id, spk) and, unless
// the admin sends it separately, password = the one-time setup code. The
// fragment never reaches the server; this script reads it, checks every
// field, and shows them as text only (nothing from the link is ever parsed
// as markup). The page asks the server for nothing.
(function () {
    'use strict';

    const APP_PACKAGE = 'com.pushtotalk.app';
    const APP_RELEASES = 'https://github.com/RyanR3/MeshRelay/releases/latest';
    const MAX_FRAGMENT = 4096;

    function $(id) { return document.getElementById(id); }

    // base64url (no padding) -> UTF-8 text, or null.
    function fromB64url(s) {
        try {
            let b = s.replace(/-/g, '+').replace(/_/g, '/');
            while (b.length % 4) b += '=';
            const bin = atob(b);
            const bytes = new Uint8Array(bin.length);
            for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
            return new TextDecoder('utf-8', { fatal: true }).decode(bytes);
        } catch (e) {
            return null;
        }
    }

    function toB64url(text) {
        const bytes = new TextEncoder().encode(text);
        let bin = '';
        for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
        return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
    }

    // printable: a string of 1..max characters with no control characters.
    function printable(v, max) {
        return typeof v === 'string' && v.length >= 1 && v.length <= max && !/[\u0000-\u001f\u007f]/.test(v);
    }

    // parse returns the checked setup details of the fragment, or null.
    function parse(hash) {
        if (typeof hash !== 'string' || hash.length > MAX_FRAGMENT) return null;
        if (hash.charAt(0) === '#') hash = hash.slice(1);
        if (hash.indexOf('v1.') !== 0) return null;
        const body = hash.slice(3);
        if (!/^[A-Za-z0-9_-]+$/.test(body)) return null;
        const text = fromB64url(body);
        if (text === null) return null;
        let o;
        try { o = JSON.parse(text); } catch (e) { return null; }
        if (!o || typeof o !== 'object' || Array.isArray(o)) return null;
        const out = {};
        // Server: a host name, IPv4 or IPv6 address.
        if (!printable(o.server, 253) || !/^[A-Za-z0-9.:\[\]-]+$/.test(o.server)) return null;
        out.server = o.server;
        if (typeof o.port !== 'number' || !Number.isInteger(o.port) || o.port < 1 || o.port > 65535) return null;
        out.port = o.port;
        if (!printable(o.username, 64)) return null;
        out.username = o.username;
        if (o.password !== undefined) {
            if (!printable(o.password, 64) || !/^[A-Za-z0-9-]+$/.test(o.password)) return null;
            out.password = o.password;
        }
        if (o.agency_id !== undefined) {
            if (!printable(o.agency_id, 64) || !/^[A-Za-z0-9][A-Za-z0-9_.-]*$/.test(o.agency_id)) return null;
            out.agency_id = o.agency_id;
        }
        if (o.spk !== undefined) {
            if (typeof o.spk !== 'string' || !/^[0-9a-fA-F]{64}$/.test(o.spk)) return null;
            out.spk = o.spk;
        }
        return out;
    }

    // The code as people read it: xxxxx-xxxxx.
    function shownCode(c) {
        return /^[a-z0-9]{10}$/.test(c) ? c.slice(0, 5) + '-' + c.slice(5) : c;
    }

    // The QR code of the dashboard's QR button, field for field.
    function qrPayload(d) {
        const q = { server: d.server, port: d.port, username: d.username };
        if (d.password) q.password = d.password;
        if (d.agency_id) q.agency_id = d.agency_id;
        if (d.spk) q.spk = d.spk;
        return JSON.stringify(q);
    }

    // The app link: the same v1 payload, rebuilt from the checked fields
    // only. On Android an intent: address, so that only the MeshRelay app
    // can take it (and a browser without it goes to the releases page).
    function appLink(d) {
        const payload = 'v1.' + toB64url(JSON.stringify(d));
        if (/Android/i.test(navigator.userAgent || '')) {
            return 'intent://setup?d=' + payload + '#Intent;scheme=meshrelay;package=' + APP_PACKAGE +
                ';S.browser_fallback_url=' + encodeURIComponent(APP_RELEASES) + ';end';
        }
        return 'meshrelay://setup?d=' + payload;
    }

    function show(d) {
        $('setup-missing').hidden = !!d;
        $('setup-ready').hidden = !d;
        if (!d) return;
        $('setup-open').setAttribute('href', appLink(d));
        $('setup-server').textContent = d.server;
        $('setup-port').textContent = String(d.port);
        $('setup-agency').textContent = d.agency_id || '(leave empty)';
        $('setup-username').textContent = d.username;
        if (d.password) {
            $('setup-code').textContent = shownCode(d.password);
        } else {
            $('setup-code').textContent = 'Ask your administrator for the setup code.';
            $('setup-code').classList.add('setup-ask');
        }
        const box = $('setup-qr');
        box.textContent = '';
        if (typeof QRCode === 'function') {
            new QRCode(box, {
                text: qrPayload(d),
                width: 220,
                height: 220,
                colorDark: '#000000',
                colorLight: '#ffffff',
                correctLevel: QRCode.CorrectLevel.L
            });
        } else {
            box.textContent = 'The QR code could not be drawn. Reload the page.';
        }
    }

    function load() { show(parse(window.location.hash)); }
    window.addEventListener('hashchange', load);
    load();
})();
