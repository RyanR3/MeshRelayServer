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
      ok(bc && bc.user === 'Medic5' && $('bc-panel').style.display === '' && window.__relaySockets.length === 1 && $('bc-video').muted,
         'reload: an emergency with its body cam on opens the viewer, muted');
      const s0 = __server.sockets[__server.sockets.length - 1];
      s0.push(window.__UPDATE_FOR_TEST);
      for (const m of window.__server.active.values()) s0.push(m);
      await wait(300);
      ok(window.__relaySockets.length === 1, 'reload: opened once, not again on the next update');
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

    // "In use": a bridge that is connected always shows; the rest as before.
    {
      const box = $('channels-active-only'), was = box.checked, wasOpen = expandedAgencies.has('ag');
      if (!wasOpen) toggleAgency('ag');
      const ch = (channel, name, kind, more) => Object.assign({ agency: 'ag', agency_name: 'Test County', channel, name, kind, units: 0 }, more);
      const bridges = (up) => __emit({ type: 'update', data: Object.assign({}, UPDATE.data, { channels: UPDATE.data.channels.concat([
        ch(5, 'Quiet Talkgroup', 'talkgroup'), ch(6, 'Busy Talkgroup', 'talkgroup', { units: 1 }),
        ch(100, 'Bridge Alpha', 'lmr', { online: up }), ch(101, 'Bridge Bravo', 'lmr'), ch(120, 'Zello Charlie', 'zello', { online: up }), ch(121, 'Zello Delta', 'zello')]) }) });
      const shows = () => ['Quiet Talkgroup', 'Busy Talkgroup', 'Bridge Alpha', 'Bridge Bravo', 'Zello Charlie', 'Zello Delta'].filter(n => $('channel-tree').textContent.includes(n)).join(', ');
      box.checked = true; bridges(true); await wait(50);
      ok(shows() === 'Busy Talkgroup, Bridge Alpha, Zello Charlie', 'In use: connected bridges always show, others only in use: ' + shows());
      bridges(false); await wait(50);
      ok(shows() === 'Busy Talkgroup', 'In use: a bridge that goes offline is filtered again: ' + shows());
      __emit({ type: 'talk', agency: 'ag', channel: 101, user: 'Radio user' }); renderChannels();
      ok(shows() === 'Busy Talkgroup, Bridge Bravo', 'In use: an offline bridge with talk shows: ' + shows());
      box.checked = false; renderChannels();
      ok(shows().split(', ').length === 6, 'In use off: every channel');
      ok(/bridges/.test(box.closest('label').title), 'In use: the hint mentions bridges');
      box.checked = was;
      __emit({ type: 'update', data: UPDATE.data }); await wait(50);
      if (!wasOpen) toggleAgency('ag');
    }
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
    // The person assigned to a handset (handset_assign.go): in the list and the popup, escaped.
    const med = units.find(u => u.username === 'Medic5');
    med.assigned = { username: 'jsmith', name: 'Jane <i>Smith</i>' };
    renderUnits(); pop.innerHTML = unitPopup('ag|Medic5');
    ok(/Jane <i>Smith<\/i> \(jsmith\)/.test(rowOf('Medic5').textContent) && /Assigned to Jane <i>Smith<\/i> \(jsmith\)/.test(pop.textContent)
       && !pop.querySelector('i') && !/Assigned/.test(unitPopup('ag|Engine1')), 'assigned person in the units list and popup');
    med.assigned = { username: 'jsmith', name: 'Jane Smith', agency_id: 'x', agency: 'EMS <u>Co</u>' };
    pop.innerHTML = unitPopup('ag|Medic5'); renderUnits();
    ok(/Jane Smith \(jsmith\), EMS <u>Co<\/u>/.test(rowOf('Medic5').textContent) && /Assigned to Jane Smith \(jsmith\), EMS <u>Co<\/u>/.test(pop.textContent)
       && !pop.querySelector('u'), 'assigned person of another agency: the agency is named');
    delete med.assigned; renderUnits();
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
    await bodycamChecks(rowOf, QNAME);
  }

  // Body cam viewer: a unit flagged by the server can be watched over WHEP.
  async function bodycamChecks(rowOf, QNAME) {
    const sock = __server.sockets[__server.sockets.length - 1];
    const withCam = (cam) => {
      const upd = JSON.parse(JSON.stringify(window.__UPDATE_FOR_TEST));
      upd.data.clients.forEach(c => { if (cam && (c.username === 'Medic5' || c.username === QNAME)) c.bodycam = cam; });
      return upd;
    };
    sock.push(withCam(null));
    await wait(50);
    ok(!document.querySelector('#units-list .bc-btn'), 'body cam: no button without the flag');
    sock.push(withCam('live'));
    await wait(50);
    const btn = rowOf('Medic5') && rowOf('Medic5').querySelector('.bc-btn');
    ok(btn && btn.textContent === 'Body cam' && !rowOf('Engine1').querySelector('.bc-btn'), 'body cam: button on the flagged unit only');
    const pop = document.createElement('div'); pop.innerHTML = unitPopup('ag|Medic5');
    ok(pop.querySelector('.bc-btn'), 'body cam: in the unit popup');
    btn.click();
    await wait(300);
    const post = window.__bc.posts[window.__bc.posts.length - 1];
    const auth = post && post.opts.headers.Authorization;
    let login = '';
    try { login = new TextDecoder().decode(Uint8Array.from(atob(auth.replace(/^Basic /, '')), c => c.charCodeAt(0))); } catch (_) {}
    ok(post && post.url === 'https://media.example.org/units/medic5/whep' && post.opts.method === 'POST' &&
       post.opts.headers['Content-Type'] === 'application/sdp' && post.opts.body === 'v=0 offer' && post.opts.credentials === 'omit',
       'body cam: WHEP offer posted: ' + (post && post.url));
    ok(login === 'cam:pa@ss: w0rd', 'body cam: Basic login is the decoded one: ' + login);
    ok(window.__bc.pc && window.__bc.pc.kinds.join() === 'video:recvonly,audio:recvonly', 'body cam: receive-only transceivers');
    ok($('bc-panel').style.display !== 'none' && $('bc-title').textContent === 'Body cam: Medic5', 'body cam: panel open with the callsign');
    ok($('bc-state').textContent === 'Live', 'body cam: state Live: ' + $('bc-state').textContent);
    ok($('bc-proto').textContent === 'Publishing over RTSP, shown here over WebRTC', 'body cam: protocol line: ' + $('bc-proto').textContent);
    ok($('bc-addr').textContent === 'rtsp://cam:XX@media.example.org:8554/units/medic5', 'body cam: address masked: ' + $('bc-addr').textContent);
    ok(!document.body.innerHTML.includes('w0rd') && !document.body.innerHTML.includes('pa%40ss'), 'body cam: the password is nowhere on the page');
    ok($('bc-pop').style.display === 'none' && $('bc-open').style.display === '', 'body cam: WebRTC keeps Open in new tab, no Pop out');
    ok($('bc-open').href === 'https://media.example.org/units/medic5/' && !$('bc-open').href.includes('@'), 'body cam: open in new tab, no login: ' + $('bc-open').href);
    ok($('bc-video').muted && $('bc-mute').style.display === 'none', 'body cam: muted, no mute button without audio');
    $('bc-copy').click();
    await wait(50);
    ok(window.__clip[0] === 'rtsp://cam:pa%40ss%3A%20w0rd@media.example.org:8554/units/medic5', 'body cam: Copy copies the real address');
    // Camera off: the session resource is deleted, the panel says so.
    sock.push(withCam(null));
    await wait(100);
    const del = window.__bc.deletes[window.__bc.deletes.length - 1];
    ok(del && del.url === 'https://media.example.org/units/medic5/whep/session-1' && del.opts.credentials === 'omit', 'body cam: DELETE on camera off: ' + (del && del.url));
    ok($('bc-state').textContent === 'Stream ended' && window.__bc.pc.closed, 'body cam: Stream ended: ' + $('bc-state').textContent);
    closeBodycam();
    ok($('bc-panel').style.display === 'none', 'body cam: Close hides the panel');
    // Login refused: says so, no retry.
    sock.push(withCam('live'));
    await wait(50);
    window.__bc.mode = '401';
    let n = window.__bc.posts.length;
    openBodycam('ag', 'Medic5');
    await wait(5000);
    ok(window.__bc.posts.length === n + 1 && $('bc-state').textContent === 'Could not connect: login refused by the media server', 'body cam: 401 refused, no retry, no next address: ' + $('bc-state').textContent);
    // Not streaming yet on the media server: retried with backoff.
    window.__bc.mode = '404';
    n = window.__bc.posts.length;
    openBodycam('ag', 'Medic5');
    await wait(200);
    ok(/Trying again in 2 s/.test($('bc-state').textContent), 'body cam: 404 retried: ' + $('bc-state').textContent);
    await wait(2500);
    ok(window.__bc.posts.length === n + 4 && window.__bc.posts.slice(n).map(p => p.url.includes(':8889') ? 8889 : 443).join() === '443,8889,443,8889',
       'body cam: 404 on both addresses, second try after 2 s, both again');
    // A media server the page's policy did not name: reload, no retry.
    window.__bc.mode = 'blocked';
    openBodycam('ag', 'Medic5');
    await wait(600);
    n = window.__bc.posts.length;
    ok($('bc-state').textContent === 'Reload the console to view this stream', 'body cam: blocked origin says reload: ' + $('bc-state').textContent);
    await wait(5000);
    ok(window.__bc.posts.length === n, 'body cam: blocked origin not retried');
    closeBodycam();
    // A name with quotes and markup: asked for exactly.
    window.__bc.mode = 'ok';
    rowOf(QNAME).querySelector('.bc-btn').click();
    await wait(300);
    const ask = window.__bc.infoAsks[window.__bc.infoAsks.length - 1];
    ok(ask.unit === QNAME && ask.agency === 'ag' && $('bc-title').textContent === 'Body cam: ' + QNAME && !$('bc-title').querySelector('b'), 'body cam: exact name, shown as text');
    // Leaving the page ends the session.
    const d0 = window.__bc.deletes.length;
    window.dispatchEvent(new Event('pagehide'));
    await wait(50);
    ok(window.__bc.deletes.length === d0 + 1 && bc.closed, 'body cam: pagehide hangs up');
    closeBodycam();
    // The 443 address down: the 8889 one is used, its relative Location
    // resolved against it, and it is tried first from then on.
    window.__bc.host = 'cam2.example.org'; window.__bc.first = 'down';
    n = window.__bc.posts.length;
    openBodycam('ag', 'Medic5');
    await wait(400);
    let urls = window.__bc.posts.slice(n).map(p => p.url);
    ok(urls.join() === 'https://cam2.example.org/units/medic5/whep,https://cam2.example.org:8889/units/medic5/whep' && $('bc-state').textContent === 'Live',
       'body cam: 443 down, 8889 used: ' + urls.join() + ' ' + $('bc-state').textContent);
    ok($('bc-open').href === 'https://cam2.example.org:8889/units/medic5/', 'body cam: open in new tab follows the address used: ' + $('bc-open').href);
    let d1 = window.__bc.deletes.length;
    closeBodycam();
    ok(window.__bc.deletes[d1] && window.__bc.deletes[d1].url === 'https://cam2.example.org:8889/units/medic5/whep/session-1',
       'body cam: session resource relative to the address used: ' + (window.__bc.deletes[d1] && window.__bc.deletes[d1].url));
    n = window.__bc.posts.length;
    openBodycam('ag', 'Medic5');
    await wait(300);
    ok(window.__bc.posts.length === n + 1 && window.__bc.posts[n].url.includes(':8889/') && $('bc-state').textContent === 'Live',
       'body cam: the address that worked is tried first next time');
    closeBodycam();
    // The 443 address hangs: given up after 4 s, then 8889.
    window.__bc.host = 'cam3.example.org'; window.__bc.first = 'hang';
    n = window.__bc.posts.length;
    openBodycam('ag', 'Medic5');
    await wait(3000);
    ok(window.__bc.posts.length === n + 1 && $('bc-state').textContent === 'Connecting', 'body cam: waiting on the 443 address: ' + $('bc-state').textContent);
    await wait(2000);
    ok(window.__bc.posts.length === n + 2 && window.__bc.posts[n + 1].url.includes(':8889/') && $('bc-state').textContent === 'Live',
       'body cam: 443 timed out, 8889 used: ' + $('bc-state').textContent);
    closeBodycam();
    // The 443 address refuses the login: no fall through to 8889.
    window.__bc.host = 'cam4.example.org'; window.__bc.first = '401';
    n = window.__bc.posts.length;
    openBodycam('ag', 'Medic5');
    await wait(5000);
    ok(window.__bc.posts.length === n + 1 && $('bc-state').textContent === 'Could not connect: login refused by the media server',
       'body cam: 401 on 443 does not fall through: ' + $('bc-state').textContent);
    closeBodycam();
    // 404 on 443 (another server answering there): 8889 tried.
    window.__bc.host = 'cam5.example.org'; window.__bc.first = '404';
    n = window.__bc.posts.length;
    openBodycam('ag', 'Medic5');
    await wait(400);
    ok(window.__bc.posts.length === n + 2 && $('bc-state').textContent === 'Live', 'body cam: 404 on 443, 8889 used');
    closeBodycam();
    window.__bc.host = 'media.example.org'; window.__bc.first = '';
    sock.push(window.__UPDATE_FOR_TEST);
    await wait(50);
    ok(!window.__xss, 'body cam: no script from names');
    await relayChecks();
    await emergencyCamChecks();
    await duckChecks();
    await popOutChecks();
  }

  // Pop out: the relayed stream in a window of its own (dispatch.js
  // popOutBodycam). window.open is replaced; the window itself is checked by
  // bodycam-run.js.
  async function popOutChecks() {
    const QNAME = `Unit 'Q" 7<b>`;
    const sock = __server.sockets[__server.sockets.length - 1];
    const upd = JSON.parse(JSON.stringify(window.__UPDATE_FOR_TEST));
    upd.data.clients.forEach(c => { if (c.username === 'Medic5' || c.username === QNAME) c.bodycam = 'live'; });
    sock.push(upd);
    window.__bc.relay = 'ok'; window.__bc.srt = true; window.__bc.relayAudio = 'mp4a.40.2';
    const realOpen = window.open, opened = [], wins = new Map();
    let blocked = true;
    window.open = (url, name, features) => {
      opened.push({ url, name, features });
      if (blocked) return null;
      if (!wins.has(name)) wins.set(name, { closed: false, focused: 0, urls: [], starts: 0, focus() { this.focused++; }, location: { replace: (u) => wins.get(name).urls.push(u) } });
      return wins.get(name);
    };
    openBodycam('ag', 'Medic5');
    await wait(300);
    const btn = $('bc-pop');
    ok(btn.style.display === '' && btn.textContent === 'Pop out' && btn.closest('.bc-tools') && $('bc-open').style.display === 'none', 'pop out: button for a relayed (SRT) stream');
    btn.click();
    ok(bc && $('bc-panel').style.display === '' && /blocked the window/.test($('bc-state').textContent), 'pop out: blocked, said in the panel, which stays: ' + $('bc-state').textContent);
    blocked = false;
    const rs = window.__relaySockets[window.__relaySockets.length - 1];
    btn.click();
    const o = opened[opened.length - 1], w = wins.get(o.name);
    ok(w.urls.join() === '/bodycam?agency=ag&unit=Medic5' && /width=960,height=560/.test(o.features) && w.focused === 1, 'pop out: a sized window at ' + w.urls.join() + ' ' + o.features);
    ok(!bc && rs.closed && $('bc-panel').style.display === 'none', 'pop out: the panel closes and stops playing');
    // The window is up and playing.
    w.active = true; w.bcWatching = () => w.active; w.bcStart = () => { w.starts++; w.active = true; };
    let n = window.__relaySockets.length;
    openBodycam('ag', 'Medic5');
    await wait(100);
    ok(!bc && w.focused === 2 && w.urls.length === 1 && window.__relaySockets.length === n, 'pop out: Body cam brings the window to the front, no second player');
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: true, at: Date.now() });
    await wait(100);
    ok(!bc && window.__relaySockets.length === n, 'pop out: an emergency does not play it twice');
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: false, at: Date.now() });
    // Radio audio from the unit: the window is told, not for every frame.
    const heard = [], ch = new BroadcastChannel('meshrelay-bodycam');
    const first = new Promise(r => { ch.onmessage = (e) => { heard.push(e.data); r(); }; });
    for (let i = 0; i < 10; i++) { bcRadioFrom('ag', 'Medic5'); await wait(20); }
    await first;
    await wait(100);
    ok(heard.length >= 1 && heard.length <= 3 && heard[0].type === 'radio' && heard[0].agency === 'ag' && heard[0].user === 'Medic5', 'pop out: the window is told of radio audio: ' + heard.length);
    ch.close();
    // The window stopped (stream ended): the panel is used again, and Pop
    // out starts the same window again.
    w.active = false;
    openBodycam('ag', 'Medic5');
    await wait(300);
    ok(bc && bc.user === 'Medic5', 'pop out: a stopped window does not keep the panel shut');
    if (!bcSound) toggleBodycamMute();
    btn.click();
    ok(w.starts === 1 && w.urls.length === 1 && w.focused === 3 && !bc, 'pop out: the same window plays again');
    w.closed = true;
    openBodycam('ag', 'Medic5');
    ok(!!bc, 'pop out: after closing the window the panel opens');
    closeBodycam();
    // Another unit: its own window, the name escaped, the sound choice kept.
    openBodycam('ag', QNAME);
    await wait(300);
    btn.click();
    const o2 = opened[opened.length - 1], w2 = wins.get(o2.name), q = new URLSearchParams(w2.urls[0].split('?')[1]);
    ok(o2.name !== o.name && q.get('unit') === QNAME && q.get('sound') === '1' && [...q.keys()].length === 3, 'pop out: another unit has its own window: ' + w2.urls[0]);
    toggleBodycamMute();
    window.open = realOpen;
    window.__bc.relay = ''; window.__bc.srt = false; window.__bc.relayAudio = '';
    sock.push(window.__UPDATE_FOR_TEST);
    await wait(50);
  }

  // No double voice: radio audio played from the watched unit pauses the
  // viewer's sound (dispatch.js bcRadioFrom).
  async function duckChecks() {
    const sock = __server.sockets[__server.sockets.length - 1];
    const realCtx = audioCtx, realNode = playerNode, realDecoder = window.AudioDecoder;
    audioCtx = { state: 'running', sampleRate: 48000 };
    playerNode = { port: { postMessage() {} } };
    window.AudioDecoder = class { configure() {} decode() {} close() {} };
    const frame = (user, channel) => {
      const enc = new TextEncoder(), s = enc.encode(user), a = enc.encode('ag');
      const buf = new ArrayBuffer(1 + 4 + 2 + s.length + 2 + a.length + 3), v = new DataView(buf);
      let o = 0; v.setUint8(o++, 0xA0); v.setUint32(o, channel); o += 4;
      v.setUint16(o, s.length); o += 2; new Uint8Array(buf, o, s.length).set(s); o += s.length;
      v.setUint16(o, a.length); o += 2; new Uint8Array(buf, o, a.length).set(a); o += a.length;
      new Uint8Array(buf, o, 3).set([0xfc, 0xff, 0xfe]);
      return buf;
    };
    const talk = async (user, channel, ms) => { for (let t = 0; t < ms; t += 20) { onAudioFrame(frame(user, channel)); await wait(20); } };
    const video = $('bc-video'), duckLine = () => $('bc-duck').style.display !== 'none';
    window.__bc.relay = 'ok';
    const u = JSON.parse(JSON.stringify(window.__UPDATE_FOR_TEST));
    u.data.clients.forEach(c => { if (c.username === 'Medic5' || c.username === 'Engine1') c.bodycam = 'live'; });
    sock.push(u);
    await wait(100);
    openBodycam('ag', 'Medic5');
    await wait(300);
    if (video.muted) toggleBodycamMute();
    ok(!video.muted && bcSound, 'no double voice: viewer unmuted to start');
    await talk('Medic5', 2, 300);
    ok(video.muted && bcSound && duckLine() && $('bc-mute').textContent === 'Mute', 'no double voice: the unit on the radio pauses the viewer sound, the choice kept');
    await wait(600);
    ok(video.muted, 'no double voice: still paused just after the radio audio (viewer delay)');
    await wait(600);
    ok(!video.muted && !duckLine(), 'no double voice: sound back after the hold');
    await talk('Engine1', 2, 200);
    ok(!video.muted, 'no double voice: another unit on the radio does not pause it');
    for (let i = 0; i < 10; i++) { sock.push({ type: 'talk', agency: 'ag', channel: 3, user: 'Medic5' }); await wait(20); }
    ok(!video.muted, 'no double voice: the unit talking where this console does not hear it: not paused');
    audioCtx.state = 'suspended';
    await talk('Medic5', 2, 200);
    ok(!video.muted, 'no double voice: console sound not running: not paused');
    audioCtx.state = 'running';
    const vol0 = volumeLevel;
    setVolume(0);
    await talk('Medic5', 2, 200);
    ok(!video.muted, 'no double voice: console volume at zero: not paused');
    setVolume(vol0);
    await talk('Medic5', EMERGENCY_CHANNEL, 200);
    ok(video.muted && duckLine(), 'no double voice: EMERGENCY channel audio from the unit pauses it');
    toggleBodycamMute();   // the dispatcher mutes during the pause
    ok(video.muted && !bcSound && !duckLine() && $('bc-mute').textContent === 'Unmute', 'no double voice: Mute during the pause is the new choice');
    await wait(1200);
    ok(video.muted, 'no double voice: stays muted after the pause (their choice)');
    await talk('Medic5', 2, 200);
    ok(video.muted && !duckLine(), 'no double voice: muted by choice stays muted, no pause shown');
    toggleBodycamMute();   // Unmute while the unit is still on the radio
    await talk('Medic5', 2, 100);
    ok(video.muted && bcSound && duckLine(), 'no double voice: Unmute during radio audio waits for the pause to end');
    await wait(1200);
    ok(!video.muted && bcSound, 'no double voice: then plays');
    toggleBodycamMute();
    closeBodycam();
    audioCtx = realCtx; playerNode = realNode; window.AudioDecoder = realDecoder;
    window.__bc.relay = '';
    sock.push(window.__UPDATE_FOR_TEST);
    await wait(50);
  }

  // A unit's emergency opens its body cam (once per emergency).
  async function emergencyCamChecks() {
    const sock = __server.sockets[__server.sockets.length - 1];
    for (const m of [...window.__server.active.values()]) __emit(Object.assign({}, m, { active: false }));
    closeBodycam();
    window.__bc.relay = 'ok';
    const withCam = (names, cam) => {
      const u = JSON.parse(JSON.stringify(window.__UPDATE_FOR_TEST));
      u.data.clients.forEach(c => { if (names.includes(c.username)) c.bodycam = cam || 'live'; });
      return u;
    };
    let T = Date.now();
    // Emergency first, the camera a moment later.
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: true, at: T });
    await wait(100);
    ok(!bc, 'emergency cam: nothing opens before the camera is on');
    sock.push(withCam(['Medic5']));
    await wait(300);
    ok(bc && bc.user === 'Medic5' && $('bc-panel').style.display === '' && $('bc-video').muted, 'emergency cam: emergency then camera opens the viewer, muted');
    const row = [...document.querySelectorAll('#emerg-list .emerg-item')].find(r => /Medic5/.test(r.textContent));
    ok(row && row.querySelector('.bc-btn svg.cam-icon'), 'emergency cam: Body cam button on the emergency row');
    ok(card('Medic5') && card('Medic5').querySelector('.eb-cam svg.cam-icon'), 'emergency cam: Body cam button on the banner card');
    // Closed by the dispatcher: not again for this emergency.
    closeBodycam();
    sock.push(withCam(['Medic5']));
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: true, at: T });
    await wait(300);
    ok(!bc, 'emergency cam: closed stays closed for the same emergency');
    // A new emergency of the same unit: opens again.
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: false });
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: true, at: T + 5000 });
    await wait(300);
    ok(bc && bc.user === 'Medic5', 'emergency cam: a new emergency opens it again');
    // Emergency cleared: the viewer stays.
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: false });
    await wait(100);
    ok(bc && bc.user === 'Medic5' && $('bc-panel').style.display === '', 'emergency cam: the viewer stays when the emergency clears');
    closeBodycam();
    // Camera first, then the emergency.
    sock.push(withCam(['Medic5', 'Engine1']));
    await wait(100);
    ok(!bc, 'emergency cam: a camera alone opens nothing');
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Engine1', active: true, at: Date.now() });
    await wait(300);
    ok(bc && bc.user === 'Engine1', 'emergency cam: camera then emergency opens the viewer');
    // Another emergency while one emergency's video shows: not stolen.
    const n = window.__relaySockets.length;
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: true, at: Date.now() });
    await wait(300);
    ok(bc && bc.user === 'Engine1' && window.__relaySockets.length === n, 'emergency cam: another emergency does not take the video');
    const camBtn = card('Medic5') && card('Medic5').querySelector('.eb-cam');
    ok(camBtn, 'emergency cam: its banner card offers the video');
    camBtn.click();
    await wait(300);
    ok(bc && bc.user === 'Medic5', 'emergency cam: the banner button opens it');
    // A viewer on a unit with no emergency is switched.
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Engine1', active: false });
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: false });
    openBodycam('ag', 'Engine1');
    await wait(200);
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Medic5', active: true, at: Date.now() + 1 });
    await wait(300);
    ok(bc && bc.user === 'Medic5', 'emergency cam: a viewer on a unit without an emergency switches to it');
    closeBodycam();
    // Units this console does not see (no flag) and TAK alerts: nothing.
    __emit({ type: 'emergency', agency: 'ag', channel: 2, user: 'Ladder9', active: true, at: Date.now() });
    __emit({ type: 'emergency', agency: 'ag', channel: -1, user: 'Bravo (TAK)', active: true, tak: true, alert: '911 Alert', at: Date.now() });
    await wait(300);
    ok(!bc && !card('Ladder9').querySelector('.eb-cam') && !card('Bravo (TAK)').querySelector('.eb-cam'), 'emergency cam: a unit not seen, or a TAK alert, opens nothing');
    for (const m of [...window.__server.active.values()]) __emit(Object.assign({}, m, { active: false }));
    window.__bc.relay = '';
    sock.push(window.__UPDATE_FOR_TEST);
    await wait(50);
  }

  // An RTSP stream with no WebRTC address: played through this server.
  async function relayChecks() {
    const sock = __server.sockets[__server.sockets.length - 1];
    const upd = JSON.parse(JSON.stringify(window.__UPDATE_FOR_TEST));
    upd.data.clients.forEach(c => { if (c.username === 'Medic5') c.bodycam = 'live'; });
    sock.push(upd);
    await wait(50);
    window.__bc.relay = 'ok';
    let posts = window.__bc.posts.length;
    openBodycam('ag', 'Medic5');
    await wait(400);
    const rs = window.__relaySockets[window.__relaySockets.length - 1];
    ok(rs && rs.url === (location.protocol === 'https:' ? 'wss:' : 'ws:') + '//' + location.host + '/api/dispatch/bodycam/stream?agency=ag&unit=Medic5',
       'relay: socket on this page\'s own address: ' + (rs && rs.url));
    ok(window.__bc.posts.length === posts, 'relay: no WebRTC request');
    ok($('bc-proto').textContent === 'Publishing over RTSP, shown here through this server', 'relay: protocol line: ' + $('bc-proto').textContent);
    ok(window.__mse.mimes[window.__mse.mimes.length - 1] === 'video/mp4; codecs="avc1.42c028"', 'relay: source buffer type: ' + window.__mse.mimes.join());
    ok(window.__mse.appended >= 3 && $('bc-state').textContent === 'Live', 'relay: init and fragments appended, Live: ' + window.__mse.appended + ' ' + $('bc-state').textContent);
    ok($('bc-open').style.display === 'none' && $('bc-addr').textContent === 'rtsp://cam:XX@media.example.org:8554/units/medic5', 'relay: no media server link, address masked');
    ok($('bc-mute').style.display === 'none' && $('bc-video').muted, 'relay: no sound, no Unmute button');
    // Camera off: the socket is closed.
    sock.push(window.__UPDATE_FOR_TEST);
    await wait(50);
    ok(rs.closed && $('bc-state').textContent === 'Stream ended', 'relay: camera off closes the socket');
    closeBodycam();
    sock.push(upd);
    await wait(50);
    // Published over SRT: the same player, the label says how it is read.
    window.__bc.srt = true;
    posts = window.__bc.posts.length;
    openBodycam('ag', 'Medic5');
    await wait(400);
    ok($('bc-proto').textContent === 'Publishing over SRT, read over RTSP and shown here through this server'
       && $('bc-state').textContent === 'Live' && window.__bc.posts.length === posts, 'relay: SRT stream: ' + $('bc-proto').textContent + ' / ' + $('bc-state').textContent);
    ok($('bc-addr').textContent === 'srt://media.example.org:8890?streamid=publish:units/medic5:cam:XX&passphrase=XX'
       && !/w0rd|phrase-0/.test($('bc-panel').innerHTML), 'relay: SRT address masked: ' + $('bc-addr').textContent);
    closeBodycam();
    window.__bc.srt = false;
    // A reason no retry helps: shown, not retried.
    window.__bc.relay = 'The media server refused the stream login';
    let n = window.__relaySockets.length;
    openBodycam('ag', 'Medic5');
    await wait(5000);
    ok(window.__relaySockets.length === n + 1 && $('bc-state').textContent === 'Could not connect: The media server refused the stream login',
       'relay: login refused, no retry: ' + $('bc-state').textContent);
    // The stream ended: retried while the camera is on.
    window.__bc.relay = 'The stream ended';
    n = window.__relaySockets.length;
    openBodycam('ag', 'Medic5');
    await wait(200);
    ok(/the stream ended\. Trying again in 2 s/.test($('bc-state').textContent), 'relay: ended, retried: ' + $('bc-state').textContent);
    window.__bc.relay = 'ok';
    await wait(2500);
    ok(window.__relaySockets.length === n + 2 && $('bc-state').textContent === 'Live', 'relay: back after the retry: ' + $('bc-state').textContent);
    // Close: socket closed.
    const last = window.__relaySockets[window.__relaySockets.length - 1];
    closeBodycam();
    ok(last.closed, 'relay: Close closes the socket');
    // With sound: both codecs in the type, muted, Unmute shown.
    window.__bc.relayAudio = 'mp4a.40.2';
    openBodycam('ag', 'Medic5');
    await wait(400);
    const video = $('bc-video');
    ok(window.__mse.mimes[window.__mse.mimes.length - 1] === 'video/mp4; codecs="avc1.42c028, mp4a.40.2"' && $('bc-state').textContent === 'Live',
       'relay sound: source buffer type: ' + window.__mse.mimes[window.__mse.mimes.length - 1]);
    ok(!/audio=0/.test(window.__relaySockets[window.__relaySockets.length - 1].url), 'relay sound: sound asked for');
    ok(video.muted && $('bc-mute').style.display === '' && $('bc-mute').textContent === 'Unmute', 'relay sound: muted, Unmute shown');
    toggleBodycamMute();
    ok(!video.muted && $('bc-mute').textContent === 'Mute', 'relay sound: Unmute plays the sound');
    closeBodycam();
    openBodycam('ag', 'Medic5');
    await wait(400);
    ok(!video.muted && $('bc-mute').textContent === 'Mute' && $('bc-mute').style.display === '', 'relay sound: unmuted stays for the page session');
    toggleBodycamMute();
    closeBodycam();
    openBodycam('ag', 'Medic5');
    await wait(400);
    ok(video.muted && $('bc-mute').textContent === 'Unmute', 'relay sound: muted again stays muted');
    closeBodycam();
    // A browser that cannot play the sound: video only, asked again at once.
    window.__mseNoAudio = true;
    n = window.__relaySockets.length;
    openBodycam('ag', 'Medic5');
    await wait(500);
    const vo = window.__relaySockets[window.__relaySockets.length - 1];
    ok(window.__relaySockets.length === n + 2 && window.__relaySockets[n].closed && /&audio=0$/.test(vo.url),
       'relay sound: unsupported sound -> audio=0: ' + vo.url);
    ok(window.__mse.mimes[window.__mse.mimes.length - 1] === 'video/mp4; codecs="avc1.42c028"' && $('bc-state').textContent === 'Live'
       && $('bc-mute').style.display === 'none', 'relay sound: video only plays, no Unmute: ' + $('bc-state').textContent);
    closeBodycam();
    window.__mseNoAudio = false;
    window.__bc.relayAudio = '';
    // The map marker's body cam badge follows the pushed unit list.
    const medic = () => { const m = markers.get(unitKey({ agency_id: 'ag', username: 'Medic5' })); return m && m.marker.getElement(); };
    const badge = () => { const el = medic(); return el && el.querySelector('.unit-cam'); };
    ok(badge() && !badge().classList.contains('dim') && badge().querySelector('svg.cam-icon') && !/[^\x00-\x7F]/.test(badge().textContent),
       'map badge: shown while live, an inline icon');
    ok(medic().querySelector('.unit-dot') && medic().querySelector('.unit-marker').classList.contains('cam-live'), 'map badge: the marker itself is kept');
    const listBtn = document.querySelector('#units-list .bc-btn, .unit-right .bc-btn');
    ok(listBtn && listBtn.querySelector('svg.cam-icon') && listBtn.textContent.trim() === 'Body cam', 'unit list: the same icon on its button');
    const rec = JSON.parse(JSON.stringify(upd));
    rec.data.clients.forEach(c => { if (c.username === 'Medic5') c.bodycam = 'reconnecting'; });
    sock.push(rec);
    await wait(50);
    ok(badge() && badge().classList.contains('dim'), 'map badge: dimmed while reconnecting');
    sock.push(upd);
    await wait(50);
    ok(badge() && !badge().classList.contains('dim'), 'map badge: back to full when live again');
    map.closePopup();
    n = window.__relaySockets.length;
    badge().click();
    await wait(400);
    ok(bc && bc.user === 'Medic5' && $('bc-panel').style.display === '' && window.__relaySockets.length === n + 1,
       'map badge: a click opens the viewer');
    ok(!document.querySelector('.leaflet-popup'), 'map badge: the click does not open the popup');
    // Camera off: pushed list without the flag -> badge gone, viewer ends.
    sock.push(window.__UPDATE_FOR_TEST);
    await wait(50);
    ok(!badge() && medic() && $('bc-state').textContent === 'Stream ended', 'map badge: gone with the camera, viewer ended');
    closeBodycam();
    sock.push(upd);
    await wait(50);
    window.__bc.relay = '';
    sock.push(window.__UPDATE_FOR_TEST);
    await wait(50);

    // A handset's callsign changed (handset_rename.go): the list, the map and
    // the talker have the new name only.
    const ren = (from, to, person) => { const d = JSON.parse(JSON.stringify(window.__UPDATE_FOR_TEST));
      const c = (d.data || d).clients.find(x => x.username === 'Medic5'); c.username = to; if (person) c.assigned = person; return d; };
    sock.push(ren('', 'Medic5-SMITH', { username: 'jsmith', name: 'Jane Smith' }));
    sock.push({ type: 'talk', agency: 'ag', channel: 3, user: 'Medic5-SMITH' });
    await wait(300);
    const named = n => units.filter(u => u.username === n).length + (markers.has('ag|' + n) ? 1 : 0);
    ok(named('Medic5-SMITH') === 2 && /Jane Smith/.test(document.getElementById('units-list').textContent), 'renamed handset: listed and on the map with its person');
    await wait(1500);
    sock.push(ren('', 'Medic5-NEW'));
    for (let i = 0; i < 3; i++) { sock.push({ type: 'talk', agency: 'ag', channel: 3, user: 'Medic5-NEW' }); await wait(100); }
    await wait(300);
    ok(named('Medic5-NEW') === 2 && named('Medic5-SMITH') === 0 && !/SMITH|Jane Smith/.test(document.getElementById('units-list').textContent), 'renamed handset: nothing under the old name');
    ok([...talkState.values()].map(t => t.user).join() === 'Medic5-NEW', 'renamed handset: one talker: ' + [...talkState.values()].map(t => t.user).join());
    sock.push(window.__UPDATE_FOR_TEST);
    await wait(50);

    // A recording's pauses (placeSound): where they were, in Replay, in the
    // WAV download and in the copy of a transmission that was heard here.
    {
      // A stand-in decoder (the real one does not keep to the page's virtual
      // time): as browsers do, it numbers what comes out without the pauses.
      const realDec = window.AudioDecoder;
      window.AudioDecoder = class {
        constructor(o) { this.o = o; this.q = []; this.n = 0; }
        configure() {} close() {}
        decode() { this.q.push(this.n++ * 20000); }
        async flush() {
          await wait(1);
          for (const timestamp of this.q.splice(0)) this.o.output({ timestamp, numberOfFrames: 320, sampleRate: 16000, close() {}, copyTo: (b) => b.fill(0.4) });
        }
      };
      const pk = Array.from({ length: 100 }, () => new Uint8Array(40).fill(7));
      const file = (at) => { const out = []; for (let i = 0; i < 100; i++) { const h = new DataView(new ArrayBuffer(6)); h.setUint32(0, at(i)); h.setUint16(4, pk[i].length); out.push(...new Uint8Array(h.buffer), ...pk[i]); } return new Uint8Array(out); };
      // "length: from-to from-to" of the sound, in ms, to the nearest 10.
      const where = (s, rate) => { const w = rate / 100, on = []; let from = -1;
        for (let i = 0; i <= s.length; i += w) { let e = 0; for (let k = 0; k < w && i + w <= s.length; k++) e += s[i + k] ** 2;
          const loud = e / w > 0.005; if (loud && from < 0) from = i; if (!loud && from >= 0) { on.push(from / w * 10 + '-' + i / w * 10); from = -1; } }
        return Math.round(s.length / w) * 10 + ': ' + on.join(' '); };
      const wobble = [0, 7, -6, 15, 3, -9, 12, 0, 18, -4];
      const cases = {
        pause: [(i) => i < 50 ? i * 20 : 1000 + i * 20, '3000: 0-1000 2000-3000'],
        lost: [(i) => i < 50 ? i * 20 : 200 + i * 20, '2200: 0-1000 1200-2200'],
        steady: [(i) => i * 20, '2000: 0-2000'],
        wobble: [(i) => i ? i * 20 + wobble[i % 10] : 0, '2000: 0-2000'],
        stall: [(i) => i >= 25 && i < 45 ? 900 : i * 20, '2000: 0-2000'],
        'damaged time': [(i) => i === 50 ? 0xFFFFFFF0 : i * 20, '2000: 0-2000'],
        'damaged last time': [(i) => i === 99 ? 0xFFFFFFF0 : i * 20, '2000: 0-2000'],
        'last time 9 minutes on': [(i) => i === 99 ? 540000 : i * 20, '2000: 0-2000'],
        'time gone back': [(i) => i === 50 ? 0 : i < 70 ? i * 20 : 500 + i * 20, '2500: 0-1400 1900-2500'],
      };
      window.__recordings = {};
      for (const [name, [at, want]] of Object.entries(cases)) {
        window.__recordings.r1 = file(at);
        const got = where(await decodeRecording(await fetchRecording('r1'), 16000), 16000);
        ok(got === want, 'recording, ' + name + ': ' + got);
      }
      window.__recordings.r1 = file(cases.pause[0]);
      const real = { startPlayback, audioCtx, ensureAudio }, played = [];
      startPlayback = (key, pcm) => played.push(where(pcm, 48000));
      audioCtx = { sampleRate: 48000 }; ensureAudio = async () => {};
      await playRecording('r1');
      const entry = { pcm: [], pcmLen: 0 };
      for (let i = 0; i < 50; i++) { entry.pcm.push({ at: 5000 + i * 20 + (i < 25 ? 0 : 700), pcm: new Float32Array(960).fill(0.4) }); entry.pcmLen += 960; }
      replayEntry(entry, 'log:t');
      ({ startPlayback, audioCtx, ensureAudio } = real);
      stopPlayback();
      ok(played[0] === cases.pause[1], 'recording, Replay: ' + played[0]);
      ok(played[1] === '1700: 0-500 1200-1700', 'heard here, Replay: ' + played[1]);
      const realRows = historyRows, realUrl = URL.createObjectURL, realClick = HTMLAnchorElement.prototype.click;
      let zip = null;
      URL.createObjectURL = (b) => { zip = b; return 'blob:x'; }; HTMLAnchorElement.prototype.click = () => {};
      historyRows = [{ id: 'r1', agency: 'ag', channel: 2, user: 'Medic5', start: Date.now(), duration_ms: 3000 }];
      histSelected.clear(); histSelected.add('r1');
      await downloadSelectedRecordings();
      URL.createObjectURL = realUrl; HTMLAnchorElement.prototype.click = realClick;
      historyRows = realRows; histSelected.clear(); window.__recordings = null; window.AudioDecoder = realDec;
      const z = new DataView(await zip.arrayBuffer()), wav = 30 + z.getUint16(26, true);
      const s = new Float32Array(z.getUint32(wav + 40, true) / 2).map((_, i) => z.getInt16(wav + 44 + i * 2, true) / 32768);
      ok(where(s, z.getUint32(wav + 24, true)) === cases.pause[1], 'recording, WAV download: ' + where(s, 16000));
    }

    // The admin changed the agency on the dashboard (agency_switch.go): this
    // console loads again, once the new cookie is there, never the sign-in.
    await fetch('/api/header-test');
    ok(window.__pageHeader === null, 'agency header: not for a dispatcher');
    currentRole = 'agency_admin';
    await fetch('/api/header-test');
    ok(window.__pageHeader === 'ag', 'agency header: names the agency of the page');
    let loads = 0, asked = 0;
    loadForNewAgency = () => { loads++; };
    window.__session = () => ++asked < 3 ? new Response('{}', { status: 401 })
      : new Response(JSON.stringify({ role: 'agency_admin', agency_id: 'ag2', username: 'disp' }), { status: 200 });
    sock.push({ type: 'closed', reason: 'switched' });
    sock.drop();
    await wait(2000);
    ok(loads === 1 && asked === 3, 'agency switched: the console loads again when the new session is there');
    clearTimeout(wsReconnectTimer); ws = null;
    connectDispatchWS();                     // and stays connected for what follows
    await wait(100);
    ok(/\/ws\/dispatch\?session_agency=ag$/.test(ws.url), 'agency switched: the socket names the agency of the page');
    window.__session = null; currentRole = 'dispatch';
  }
  run().catch(e => { out.push('FAIL exception ' + e.stack); fail++; }).finally(() => {
    const pre = document.createElement('pre'); pre.id = 'harness-result';
    pre.textContent = '\n===RESULT===\n' + out.join('\n') + '\n' + (fail ? fail + ' FAILED' : 'ALL PASSED') + '\n===END===\n';
    document.body.appendChild(pre);
  });
})();
