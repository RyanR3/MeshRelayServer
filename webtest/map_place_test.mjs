// Tests for the dashboard's "Place on map" logic (web/app.js, the block
// between "BEGIN map-place-logic" and "END map-place-logic").
// Run: node --test webtest/map_place_test.mjs
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { fileURLToPath } from 'node:url';

const src = readFileSync(fileURLToPath(new URL('../web/app.js', import.meta.url)), 'utf8');
const begin = src.indexOf('// BEGIN map-place-logic');
const end = src.indexOf('// END map-place-logic');
assert.ok(begin >= 0 && end > begin, 'logic markers missing from app.js');
const L = new Function(src.slice(begin, end) +
    '\nreturn { MP_UNDO_MAX, mpIsPlaced, mpChannelItem, mpAreaItem, mpOrder, mpMatches, mpCount, mpNextUnplaced, mpStateOf, mpActionKind, mpActionText, mpRequest, mpUndoPush, mpNormLatLng, mpParseLatLon };')();

const ch = (id, number, extra) => L.mpChannelItem(Object.assign({ id, number, name: 'Ch ' + number, area: 'North' }, extra || {}));
const placed = { show_on_map: true, lat: 39.5, lon: -98.5 };

test('placed means switched on with a position', () => {
    assert.equal(L.mpIsPlaced(ch('a', 25000, placed)), true);
    assert.equal(L.mpIsPlaced(ch('a', 25000, { show_on_map: false, lat: 39.5, lon: -98.5 })), false);
    assert.equal(L.mpIsPlaced(ch('a', 25000, { show_on_map: true })), false);
    assert.equal(L.mpIsPlaced(ch('a', 25000, { show_on_map: true, lat: 39.5, lon: null })), false);
    assert.equal(L.mpIsPlaced(ch('a', 25000, { show_on_map: true, lat: 0, lon: 0 })), true, '0,0 is a position');
});

test('the list puts unplaced first, then placed, each by number', () => {
    const items = [ch('d', 25003, placed), ch('b', 25001), ch('a', 25000, placed), ch('c', 25002)];
    assert.deepEqual(L.mpOrder(items).map(x => x.id), ['b', 'c', 'a', 'd']);
    assert.deepEqual(items.map(x => x.id), ['d', 'b', 'a', 'c'], 'input not reordered');
});

test('areas sort by name, case-insensitively', () => {
    const areas = [{ name: 'west' }, { name: 'East', show_on_map: true, lat: 1, lon: 1 }, { name: 'Central' }].map(L.mpAreaItem);
    assert.deepEqual(L.mpOrder(areas).map(x => x.name), ['Central', 'west', 'East']);
    assert.equal(areas[0].key, 'a:west');
});

test('count and search', () => {
    const items = [ch('a', 25000, placed), ch('b', 25001), ch('c', 25002, { area: 'South' })];
    assert.deepEqual(L.mpCount(items), { placed: 1, total: 3 });
    assert.deepEqual(items.filter(x => L.mpMatches(x, 'south')).map(x => x.id), ['c']);
    assert.deepEqual(items.filter(x => L.mpMatches(x, '25001')).map(x => x.id), ['b']);
    assert.equal(items.filter(x => L.mpMatches(x, '  ')).length, 3);
});

test('next unplaced: first one at the start, then onward in number order, wrapping', () => {
    const items = [ch('a', 25000), ch('b', 25001, placed), ch('c', 25002), ch('d', 25003)];
    assert.equal(L.mpNextUnplaced(items, null), 'c:a');
    assert.equal(L.mpNextUnplaced(items, 'c:a'), 'c:c', 'skips the placed one');
    assert.equal(L.mpNextUnplaced(items, 'c:d'), 'c:a', 'wraps round');
    assert.equal(L.mpNextUnplaced(items, 'c:b'), 'c:c', 'after a placed one');
    assert.equal(L.mpNextUnplaced(items, 'c:gone'), 'c:a', 'unknown key: the first');
});

test('next unplaced never returns the item just saved, and null when all are placed', () => {
    const items = [ch('a', 25000), ch('b', 25001, placed)];
    assert.equal(L.mpNextUnplaced(items, 'c:a'), null, 'only a itself is unplaced (its save not seen yet)');
    assert.equal(L.mpNextUnplaced([ch('a', 25000, placed)], 'c:a'), null);
    assert.equal(L.mpNextUnplaced([], null), null);
});

test('action kinds and texts', () => {
    const off = { show_on_map: false, lat: null, lon: null };
    assert.equal(L.mpActionKind(off, placed), 'place');
    assert.equal(L.mpActionKind({ show_on_map: false, lat: 1, lon: 2 }, placed), 'place', 'switched off with a kept position');
    assert.equal(L.mpActionKind(placed, { show_on_map: true, lat: 2, lon: 2 }), 'move');
    assert.equal(L.mpActionKind(placed, { show_on_map: false, lat: 39.5, lon: -98.5 }), 'remove');
    assert.equal(L.mpActionText('place', 'X'), 'Placed X');
});

test('requests: channel route per role, area set and remove', () => {
    const c = ch('id/1', 25000);
    assert.deepEqual(L.mpRequest(c, { show_on_map: true, lat: 1, lon: 2 }, '/api/my-agency/dir-channels'),
        { method: 'PUT', path: '/api/my-agency/dir-channels/id%2F1/map', body: { show_on_map: true, lat: 1, lon: 2 } });
    assert.deepEqual(L.mpRequest(c, { show_on_map: false, lat: null, lon: null }, '/api/dir-channels').body,
        { show_on_map: false, lat: null, lon: null });
    const a = L.mpAreaItem({ name: 'Example County' });
    assert.deepEqual(L.mpRequest(a, { show_on_map: true, lat: 1, lon: 2, record: true }, '/api/dir-channels'),
        { method: 'POST', path: '/api/dir-areas', body: { name: 'Example County', lat: 1, lon: 2, show_on_map: true } });
    assert.deepEqual(L.mpRequest(a, { show_on_map: false, lat: null, lon: null, record: false }, '/api/dir-channels'),
        { method: 'POST', path: '/api/dir-areas/remove', body: { name: 'Example County' } });
});

test('undo state: what a save replaces, areas remember whether they had a record', () => {
    assert.deepEqual(L.mpStateOf(ch('a', 25000, placed)), { show_on_map: true, lat: 39.5, lon: -98.5 });
    assert.deepEqual(L.mpStateOf(L.mpAreaItem({ name: 'X' })), { show_on_map: false, lat: null, lon: null, record: false });
});

test('undo stack keeps the last MP_UNDO_MAX actions, newest on top', () => {
    const s = [];
    for (let i = 0; i < L.MP_UNDO_MAX + 5; i++) L.mpUndoPush(s, { n: i });
    assert.equal(s.length, L.MP_UNDO_MAX);
    assert.equal(s[0].n, 5);
    assert.equal(s[s.length - 1].n, L.MP_UNDO_MAX + 4);
    assert.equal(s.pop().n, L.MP_UNDO_MAX + 4);
});

test('clicked points: longitude wrapped, 6 decimals', () => {
    assert.deepEqual(L.mpNormLatLng(39.1234567, -98.1234567), { lat: 39.123457, lon: -98.123457 });
    assert.deepEqual(L.mpNormLatLng(10, 261.5), { lat: 10, lon: -98.5 });
    assert.deepEqual(L.mpNormLatLng(10, -458.5), { lat: 10, lon: -98.5 });
    assert.deepEqual(L.mpNormLatLng(10, 180), { lat: 10, lon: 180 });
    assert.equal(L.mpNormLatLng(95, 0).lat, 90);
});

test('go to coordinates', () => {
    assert.deepEqual(L.mpParseLatLon('39.83, -98.58'), { lat: 39.83, lon: -98.58 });
    assert.deepEqual(L.mpParseLatLon(' 39.83 -98.58 '), { lat: 39.83, lon: -98.58 });
    assert.deepEqual(L.mpParseLatLon('39.83;-98.58'), { lat: 39.83, lon: -98.58 });
    assert.ok(L.mpParseLatLon('39.83').error);
    assert.ok(L.mpParseLatLon('north, west').error);
    assert.ok(L.mpParseLatLon('91, 0').error);
    assert.ok(L.mpParseLatLon('0, 181').error);
    assert.ok(L.mpParseLatLon('').error);
});
