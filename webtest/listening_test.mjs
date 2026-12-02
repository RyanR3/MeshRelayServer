// Tests for the dispatch console's "N listening" figure (web/dispatch.js,
// listeningText; server channel_counts.go).
// Run: node --test webtest/listening_test.mjs
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

const src = readFileSync(fileURLToPath(new URL('../web/dispatch.js', import.meta.url)), 'utf8');
function grab(name) {
    const i = src.indexOf(`function ${name}(`);
    assert.ok(i >= 0, `${name} missing from dispatch.js`);
    const j = src.indexOf('\n}\n', i);
    return src.slice(i, j + 2);
}
const L = new Function(grab('escHtml') + grab('listeningText') + '\nreturn { listeningText };')();

test('an older server sends no count: nothing is shown', () => {
    assert.equal(L.listeningText({ units: 2 }), '');
    assert.equal(L.listeningText({ listening: '3' }), '');
});

test('a count is shown quietly, with the radio when there is one', () => {
    assert.match(L.listeningText({ listening: 0 }), /0 listening<\/span>$/);
    assert.match(L.listeningText({ listening: 4, listen_radio: true }), /4 listening \+ radio<\/span>$/);
    assert.match(L.listeningText({ listening: 4 }), /class="ch-heard"/);
});

test('odd values cannot inject markup', () => {
    const out = L.listeningText({ listening: 2.7 });
    assert.match(out, />2 listening</);
    assert.ok(!/<script|<img/i.test(L.listeningText({ listening: -1 })));
    assert.match(L.listeningText({ listening: -5 }), />0 listening</);
});
