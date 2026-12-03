(function () {
  const out = []; let fail = 0;
  const ok = (cond, name) => { out.push((cond ? 'PASS ' : 'FAIL ') + name); if (!cond) fail++; };
  let plays = 0, fakeAudio = false;
  window.alarm = () => { plays++; };           // count patterns instead of sounding them
  window.audioRunning = () => fakeAudio;
  const $ = (id) => document.getElementById(id);
  const shown = () => $('emerg-banner').style.display !== 'none';
  const cards = () => [...document.querySelectorAll('#emerg-banner .eb-card')];
  const card = (user) => cards().find(c => c.dataset.key === 'ag|' + user);
  const wait = (ms) => new Promise(r => setTimeout(r, ms));
  const reload = location.hash === '#reload';
  async function run() {
    await wait(500);
    if (reload) {
      ok(shown() && cards().length === 2, 'reload: both active emergencies re-shown from the server re-send');
      fakeAudio = true; await wait(400);
      ok(plays >= 1, 'reload: alarm runs once audio is allowed');
      return;
    }
    ok(!shown(), 'no banner with no emergency');
    const T = Date.now();
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: true, at: T, lat: 41.7, lon: -74.8 });
    await wait(300);
    ok(shown() && cards().length === 1, 'banner appears for a new emergency');
    const c = card('Medic5');
    ok(c && /Medic5/.test(c.textContent) && /Test County/.test(c.textContent) && /MeshRelay emergency/.test(c.textContent) && /Fire Dispatch/.test(c.textContent), 'card shows unit, agency, kind, channel: ' + (c && c.textContent.replace(/\s+/g, ' ').trim()));
    ok(plays === 0 && $('emerg-banner-audio').style.display !== 'none', 'audio blocked: no sound yet, blocked note shown');
    fakeAudio = true; await wait(400);
    ok(alarmTimer !== null && plays === 1 && $('emerg-banner-audio').style.display === 'none', 'alarm plays as soon as audio is allowed (no new event)');
    await wait(4000);
    ok(plays === 2, 'alarm repeats after ALARM_REPEAT_MS (plays=' + plays + ')');
    const loc = c.querySelector('.eb-locate');
    ok(!loc.disabled && loc.textContent === 'Locate unit', 'Locate unit enabled when the unit has a position');
    loc.click();
    const pt = map.latLngToContainerPoint([41.7, -74.8]), mr = map.getContainer().getBoundingClientRect(), br = $('emerg-banner').getBoundingClientRect();
    ok(Math.abs(pt.x - mr.width / 2) < 2 && mr.top + pt.y > br.bottom && pt.y < mr.height, 'Locate unit centres the map on the unit, below the banner (y=' + Math.round(mr.top + pt.y) + ' bannerBottom=' + Math.round(br.bottom) + ')');
    __emit({ type: 'emergency', agency: 'ag', channel: -1, user: 'Bravo (TAK)', active: true, tak: true, alert: '911 Alert', at: T + 1000 });
    await wait(100);
    ok(cards().length === 2, 'second emergency gets its own card');
    const b = card('Bravo (TAK)');
    ok(b && /911 Alert/.test(b.textContent) && b.querySelector('.eb-locate').disabled && b.querySelector('.eb-locate').textContent === 'No position', 'TAK card: alert name, "No position" disabled');
    document.body.click(); $('emerg-banner').click();
    await wait(50);
    ok(cards().length === 2, 'clicking elsewhere does not dismiss');
    card('Medic5').querySelector('.eb-ack').click();
    await wait(50);
    ok(cards().length === 1 && card('Bravo (TAK)'), 'acknowledge closes only that card');
    const p0 = plays; await wait(4100);
    ok(plays > p0, 'alarm continues for the remaining unacknowledged emergency');
    // websocket drop + reconnect: server re-sends both active emergencies
    const n0 = window.__wsCount;
    __server.sockets[__server.sockets.length - 1].drop();
    await wait(3500);
    ok(window.__wsCount === n0 + 1, 'websocket reconnected');
    ok(cards().length === 1 && card('Bravo (TAK)') && !card('Medic5'), 'after reconnect: unacked still shown, acked stays acknowledged');
    ok(alarmTimer !== null, 'alarm still scheduled after reconnect');
    // TAK repeat of the same alert does not reset anything
    __emit({ type: 'emergency', agency: 'ag', channel: -1, user: 'Bravo (TAK)', active: true, tak: true, alert: '911 Alert', at: T + 9000 });
    await wait(50);
    ok(cards().length === 1, 'repeat of an active alert does not add a card');
    // cleared by the unit, never acknowledged
    __emit({ type: 'emergency', agency: 'ag', channel: -1, user: 'Bravo (TAK)', active: false, tak: true, at: T + 10000 });
    await wait(50);
    ok(!shown(), 'unit clear closes its card and the banner');
    const p1 = plays; await wait(5000);
    ok(alarmTimer === null && plays === p1, 'alarm stopped after the last open emergency cleared');
    const btn = $('ptt-btn').getBoundingClientRect();
    const hit = document.elementFromPoint(btn.left + btn.width / 2, btn.top + btn.height / 2);
    ok(hit && hit.closest('#ptt-btn'), 'PTT button is clickable after the banner closes (hit=' + (hit && (hit.id || hit.className)) + ' rect=' + JSON.stringify(btn) + ')');
    // new emergency later starts it again
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Engine1', active: true, at: Date.now() });
    await wait(400);
    ok(shown() && card('Engine1') && plays === p1 + 1, 'a later emergency shows again and restarts the alarm');
    ok(card('Engine1').querySelector('.eb-locate').disabled, 'unit with no live marker and no lat/lon: No position');
    // Medic5 acked earlier, clears and re-raises -> alerts again
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: false });
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: true, lat: 41.7, lon: -74.8 });
    await wait(100);
    ok(cards().length === 2, 'a re-raised emergency is unacknowledged again');
    ok(!/[\u{1F300}-\u{1FAFF}☀-➿]/u.test($('emerg-banner').textContent), 'no emoji in banner');
    // Messages to TAK users: one delivered, one not.
    __emit({ type: 'message', id: 'm1', at: Date.now(), agency: 'ag', dir: 'out', from: 'desk', to: 'Echo-1 (TAK)', text: 'sent one', sent: 1, tak_uid: 'ANDROID-1' });
    __emit({ type: 'message', id: 'm2', at: Date.now(), agency: 'ag', dir: 'out', from: 'desk', to: 'Echo-2 (TAK)', text: 'unsent one', tak_uid: 'ANDROID-2', tak_source: 'master', not_sent: 'master TAK not connected' });
    await wait(100);
    const msgs = [...document.querySelectorAll('#msg-list .msg')];
    const m1 = msgs.find(m => /sent one/.test(m.textContent) && !/unsent/.test(m.textContent)), m2 = msgs.find(m => /unsent one/.test(m.textContent));
    ok(m1 && !/not delivered/.test(m1.textContent), 'delivered TAK message not flagged');
    ok(m2 && /not delivered \(master TAK not connected\)/.test(m2.textContent), 'undelivered TAK message flagged with the reason: ' + (m2 && m2.textContent));
    // The console sends the callsign it showed along with the uid.
    const sock = __server.sockets[__server.sockets.length - 1], sentMsgs = [];
    sock.send = (d) => sentMsgs.push(JSON.parse(d));
    messageTak('ag', 'ANDROID-9', 'Echo-9', 'master');
    $('msg-text').value = 'hello'; sendMessage();
    const sm = sentMsgs.find(m => m.type === 'message');
    ok(sm && sm.tak && sm.tak.uid === 'ANDROID-9' && sm.tak.source === 'master' && sm.tak.callsign === 'Echo-9', 'TAK message carries the shown callsign: ' + JSON.stringify(sm));

    // Shared channels: find, add, the row, listen only, removal.
    sock.send = (d) => window.__sent.push(JSON.parse(d));
    ok(window.__sent.some(m => m.type === 'shared_keep'), 'console sends its kept list on (re)connect');
    ok(/Shared channels/.test($('channel-tree').textContent) && $('channel-tree').querySelector('.shared-find'), 'channel list has a Shared channels group with Find');
    $('channel-tree').querySelector('.shared-find').click();
    await wait(200);
    ok($('shared-picker').style.display !== 'none', 'Find opens the picker');
    const items = () => [...document.querySelectorAll('#shared-results .shared-item')];
    ok(items().length === 2, 'picker lists the shared channels the server returned');
    ok(!items()[1].querySelector('img') && window.__xss === undefined && items()[1].textContent.includes('<img'), 'a channel name with markup is shown as text');
    ok(/Shared · North/.test(items()[0].textContent) && /listen only/.test(items()[0].textContent), 'picker row: "Shared · area" and listen only');
    const pimg = items()[0].querySelector('img.ch-icon');
    ok(pimg && pimg.getAttribute('src') === '/api/channel-image/0123456789abcdef0123456789abcdef' && pimg.getAttribute('width') === '18' && pimg.getAttribute('loading') === 'lazy' && /image/.test(pimg.alt),
       'picker row shows the channel image: ' + (pimg && pimg.outerHTML));
    ok(!items()[1].querySelector('img'), 'a malformed image id shows no image');
    ok(items()[0].querySelector('.ch-radio') && /your talk here does not go out/.test(items()[0].querySelector('.ch-radio').title)
       && !items()[1].querySelector('.ch-radio'), 'picker marks the channel with a radio behind it');
    $('shared-search').value = 'south'; onSharedSearchInput(); onSharedSearchInput();
    await wait(500);
    ok(items().length === 1 && window.__sharedQueries.filter(q => q === 'south').length === 1, 'search is debounced (one request) and filtered by the server');
    $('shared-search').value = ''; searchShared(true);
    await wait(100);
    window.__sent.length = 0;
    items()[0].querySelector('button').click();
    const keep = window.__sent.find(m => m.type === 'shared_keep');
    ok(keep && keep.ids.length === 1 && keep.ids[0] === 'sh1', 'Add sends the kept list: ' + JSON.stringify(keep));
    __emit({ type: 'shared_kept', ids: ['sh1'], max: 50 });
    const row = { agency: 'ag', agency_name: 'Test County', channel: 25000, name: 'County North', kind: 'shared', units: 3, id: 'sh1', area: 'North', owner: 'Example Fire', can_talk: false, image: '0123456789abcdef0123456789abcdef', radio: true };
    __emit({ type: 'update', data: Object.assign({}, UPDATE.data, { channels: UPDATE.data.channels.concat([row]) }) });
    await wait(100);
    ok(items()[0].querySelector('button').textContent === 'Remove' && /1 of 50 kept/.test($('shared-kept-count').textContent), 'picker shows it kept');
    closeSharedPicker();
    if (!expandedAgencies.has('\u0000shared')) toggleAgency('\u0000shared');
    const srow = $('channel-tree').querySelector('.ch-row.shared-ch');
    ok(srow && /County North/.test(srow.textContent) && /Shared · North/.test(srow.textContent) && /listen only/.test(srow.textContent), 'kept shared channel row: name, "Shared · area", listen only: ' + (srow && srow.textContent.replace(/\s+/g, ' ').trim()));
    ok(!$('channel-tree').querySelector('.agency-group:not(.shared-group) .shared-ch'), 'shared row not repeated in the agency group');
    ok(srow.querySelector('img.ch-icon[src="/api/channel-image/0123456789abcdef0123456789abcdef"][width="18"]'), 'shared channel row shows its image');
    srow.click();
    ok(txKey === 'ag:25000' && /Listen only/.test($('tx-channel-meta').textContent), 'transmit panel says Listen only: ' + $('tx-channel-meta').textContent);
    ok(srow.querySelector('.ch-radio') && /Radio \(listen\)/.test($('tx-channel-meta').textContent), 'row and transmit panel show the radio: ' + $('tx-channel-meta').textContent);
    __emit({ type: 'shared_removed', id: 'sh1', channel: 25000, name: 'County North' });
    await wait(50);
    ok(!$('channel-tree').querySelector('.ch-row.shared-ch') && txKey === '' && !sharedKept.includes('sh1'), 'a withdrawn channel drops from the console at once');

    // An emergency of another agency's unit on a channel this console shares
    // with it (server emergency_cross.go): its own agency named, as text.
    const fuser = 'Medic1 [Other <b>Agency</b>]';
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: fuser, active: true, at: Date.now(),
      foreign: true, from_agency: 'other', from_agency_name: 'Other <b>Agency</b>' });
    await wait(100);
    const fcard = card(fuser);
    ok(fcard && /Other <b>Agency<\/b>/.test(fcard.textContent) && !fcard.querySelector('b') && /other agency/.test(fcard.textContent) && !/Test County/.test(fcard.textContent),
      'foreign emergency card names the unit\'s agency, escaped: ' + (fcard && fcard.textContent.replace(/\s+/g, ' ').trim()));
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: fuser, active: false, foreign: true, from_agency: 'other' });
    await wait(100);
    ok(!card(fuser), 'its clear removes the card');

    // FLOOR_PREEMPTED from the server's transmit limit on a radio: the
    // console says what happened and what to do; another preemption keeps
    // "Interrupted by <name>".
    const preempt = (by) => {
      const name = new TextEncoder().encode(by);
      const b = new Uint8Array(1 + 4 + 2 + name.length + 1);
      const v = new DataView(b.buffer);
      v.setUint8(0, 0x23); v.setInt32(1, 100); v.setUint16(5, name.length); b.set(name, 7); v.setUint8(7 + name.length, 0);
      return b.buffer;
    };
    const txText = () => $('transmitting-text').textContent;
    isPTT = true; setPttUi('granted');
    onControlPacket(preempt('Transmit limit'));
    ok(txText() === 'Transmit limit: 60 seconds on a radio channel. Release, wait 2 seconds and key again.' && !isPTT,
      'transmit limit: plain words, PTT released: ' + txText());
    await wait(3000);
    ok(/^Transmit limit: 60 seconds/.test(txText()), 'transmit limit text stays readable for longer than a busy notice');
    await wait(3500);
    ok($('status-transmitting').style.display === 'none', 'then back to ready');
    isPTT = true; setPttUi('granted');
    onControlPacket(preempt('Chief <b>1</b>'));
    ok(txText() === 'Interrupted by Chief <b>1</b>' && !$('transmitting-text').querySelector('b'), 'other preemption unchanged, as text: ' + txText());
    await wait(3000);
    // A busy refusal keeps the talker's name on screen too.
    const denied = (reason, holder) => {
      const name = new TextEncoder().encode(holder);
      const b = new Uint8Array(1 + 4 + 2 + 2 + name.length);
      const v = new DataView(b.buffer);
      v.setUint8(0, 0x22); v.setInt32(1, 100); v.setUint8(5, reason); v.setUint8(6, 0); v.setUint16(7, name.length); b.set(name, 9);
      return b.buffer;
    };
    isPTT = true; setPttUi('requested');
    onControlPacket(denied(0, 'Engine 2'));
    ok(txText() === 'Channel busy — Engine 2 is talking', 'busy refusal names the talker: ' + txText());
    await wait(3000);
    await directTalk(txText, preempt, denied);
  }

  // "Talk to unit" (server dispatch_direct.go): one unit, not the channel.
  async function directTalk(txText, preempt, denied) {
    const lastSent = (type) => [...window.__sent].reverse().find(m => m.type === type);
    const rowOf = (name) => [...document.querySelectorAll('#units-list .unit-row')].find(r => r.querySelector('.unit-name').textContent.trim().startsWith(name));
    const QNAME = `Unit 'Q" 7<b>`;
    selectTx('ag', 2);
    renderUnits();
    ok(rowOf('Engine1') && rowOf('Engine1').querySelector('.direct-btn') && rowOf('Engine1').querySelector('.direct-btn').textContent === 'Talk to unit', 'units list: Talk to unit on a phone');
    ok(rowOf('Gateway1') && !rowOf('Gateway1').querySelector('.direct-btn'), 'units list: no Talk to unit on a gateway login');
    // Popup: the four actions in order; disabled for a gateway.
    const pop = document.createElement('div'); pop.innerHTML = unitPopup('ag|Medic5');
    const labels = [...pop.querySelectorAll('.popup-actions button')].map(b => b.textContent.trim());
    ok(JSON.stringify(labels) === JSON.stringify(['Talk on channel', 'Talk to unit', 'Monitor', 'Message']), 'popup actions: ' + labels.join(' | '));
    const gpop = document.createElement('div'); gpop.innerHTML = unitPopup('ag|Gateway1');
    const gbtn = [...gpop.querySelectorAll('.popup-actions button')].find(b => b.textContent.trim() === 'Talk to unit');
    ok(gbtn && gbtn.disabled, 'popup: Talk to unit disabled for a gateway login');
    // A name with quotes and markup: the click sends it exactly, shown as text.
    const qbtn = rowOf(QNAME).querySelector('.direct-btn');
    qbtn.click();
    await wait(50);
    const d = lastSent('direct');
    ok(d && d.agency === 'ag' && d.user === QNAME, 'click sends the exact name: ' + JSON.stringify(d));
    ok(!window.__xss && !$('tx-channel-name').querySelector('b'), 'no markup from the name');
    ok($('tx-channel-name').textContent === 'Direct: ' + QNAME, 'transmit area says Direct: ' + $('tx-channel-name').textContent);
    ok(document.querySelector('.tx-panel').classList.contains('direct') && $('tx-direct-back').style.display !== 'none'
      && $('tx-direct-back').textContent === 'Back to Fire Dispatch', 'direct look + back button: ' + $('tx-direct-back').textContent);
    ok(document.querySelector('#ptt-btn .ptt-label-text').textContent === 'HOLD TO TALK TO UNIT', 'PTT label says unit');
    ok(rowOf(QNAME).classList.contains('direct-target'), 'unit row marked as the target');
    // Transmit texts while direct.
    isPTT = true; setPttUi('granted');
    ok(txText() === 'Talking to ' + QNAME + ' only', 'granted text: ' + txText());
    onControlPacket(preempt('Transmit limit'));
    ok(txText() === 'Transmit limit: 60 seconds talking to a unit. Release, wait 2 seconds and key again.', 'direct transmit limit text: ' + txText());
    await wait(6500);
    isPTT = true; setPttUi('requested');
    onControlPacket(denied(1, 'Engine1: not signed in'));
    ok(txText() === 'Cannot talk to Engine1: not signed in', 'direct refusal text: ' + txText());
    await wait(3000);
    // Back to the channel.
    $('tx-direct-back').click();
    await wait(50);
    const b = lastSent('direct');
    ok(b && b.user === '' && directTarget === null && $('tx-channel-name').textContent === 'Fire Dispatch'
      && !document.querySelector('.tx-panel').classList.contains('direct'), 'back to channel: ' + JSON.stringify(b) + ' ' + $('tx-channel-name').textContent);
    // PTT (Space) goes out while a unit is the target; the server routes it.
    talkToUnit('ag', 'Engine1');
    await wait(20);
    if (audioSupported()) {
      const before = window.__sent.length;
      micStream = {};
      document.dispatchEvent(new KeyboardEvent('keydown', { code: 'Space' }));
      await wait(50);
      ok(window.__sent.slice(before).some(m => m.type === 'ptt' && m.down === true) && directTarget && directTarget.user === 'Engine1', 'Space keys while talking to a unit');
      document.dispatchEvent(new KeyboardEvent('keyup', { code: 'Space' }));
      micStream = null;
      await wait(50);
    } else {
      out.push('SKIP Space PTT (no WebCodecs here)');
    }
    // The unit goes offline: back to the channel, with a notice.
    const sock = __server.sockets[__server.sockets.length - 1];
    const upd = JSON.parse(JSON.stringify(window.__UPDATE_FOR_TEST));
    upd.data.clients = upd.data.clients.filter(c => c.username !== 'Engine1');
    sock.push(upd);
    await wait(50);
    ok(directTarget === null && $('tx-channel-name').textContent === 'Fire Dispatch', 'offline unit: back to the channel');
    ok($('tx-notice').style.display !== 'none' && /Engine1 went offline\. Talking on Fire Dispatch again\./.test($('tx-notice').textContent), 'offline notice: ' + $('tx-notice').textContent);
    sock.push(window.__UPDATE_FOR_TEST);
    await wait(50);
    // Server ends it (direct_end) / refuses it (ok:false).
    talkToUnit('ag', 'Medic5');
    sock.push({ type: 'direct_end', agency: 'ag', user: 'Medic5', why: 'offline' });
    await wait(20);
    ok(directTarget === null && /Medic5 went offline/.test($('tx-notice').textContent), 'direct_end: back to the channel');
    talkToUnit('ag', 'Medic5');
    sock.push({ type: 'direct', ok: false, agency: 'ag', user: 'Medic5', why: 'account disabled' });
    await wait(20);
    ok(directTarget === null && /Cannot talk to Medic5: account disabled/.test($('tx-notice').textContent), 'refused: back to the channel, says why');
    // A unit's direct reply: who is talking, and Reply.
    const frame = (sender, agency) => {
      const s = new TextEncoder().encode(sender), a = new TextEncoder().encode(agency);
      const b = new Uint8Array(1 + 2 + s.length + 2 + a.length + 3);
      const v = new DataView(b.buffer);
      v.setUint8(0, 0xA1); v.setUint16(1, s.length); b.set(s, 3); v.setUint16(3 + s.length, a.length); b.set(a, 5 + s.length);
      b.set([0xF8, 1, 2], 5 + s.length + a.length);
      return b.buffer;
    };
    const logLen = radioLog.length;
    sock.onmessage({ data: frame(QNAME, 'ag') });
    await wait(20);
    ok($('status-direct-from').style.display !== 'none' && $('status-direct-from').textContent.includes('Direct from ' + QNAME) && !$('status-direct-from').querySelector('b b'), 'reply shown: ' + $('status-direct-from').textContent);
    ok(radioLog.length === logLen, 'direct reply is not put in the radio log');
    $('status-direct-from').querySelector('button').click();
    await wait(20);
    const r = lastSent('direct');
    ok(directTarget && directTarget.user === QNAME && r.user === QNAME, 'Reply selects that unit');
    ok(!window.__xss, 'no script from names');
    talkOnChannelAgain();
  }
  run().catch(e => { out.push('FAIL exception ' + e.stack); fail++; }).finally(() => {
    const pre = document.createElement('pre'); pre.id = 'harness-result';
    pre.textContent = '\n===RESULT===\n' + out.join('\n') + '\n' + (fail ? fail + ' FAILED' : 'ALL PASSED') + '\n===END===\n';
    document.body.appendChild(pre);
  });
})();
