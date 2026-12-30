(function () {
  const out = []; let fail = 0;
  const ok = (cond, name) => { out.push((cond ? 'PASS ' : 'FAIL ') + name); if (!cond) fail++; };
  const $ = (id) => document.getElementById(id);
  const wait = (ms) => new Promise(r => setTimeout(r, ms));
  const status = () => ($('migration-status').textContent || '');
  // The guest event create window keeps one size whatever is ticked, with
  // long lists too; the title and buttons stay in view and the body scrolls.
  async function guestWindowSize(label) {
    navigateTo('guest-events'); await wait(300);
    showCreateGuestEventModal(); await wait(300);
    const content = document.querySelector('#createGuestEventModal .modal-content');
    const box = () => { const r = content.getBoundingClientRect(); return [r.x, r.y, r.width, r.height].map(Math.round).join(','); };
    const sizes = [box()];
    $('guestEventWeb').checked = true; guestEventTypeChanged(); await wait(300);
    sizes.push(box());
    $('guestEventIncidentAgency').value = 'fire'; loadIncidentChannels(); await wait(300);
    const many = (n) => Array.from({ length: n }, (_, i) => `<label class="ge-agency-item"><input type="checkbox"><span class="ge-agency-name">Item ${i}</span></label>`).join('');
    $('guestEventChannelList').insertAdjacentHTML('beforeend', many(40));
    $('guestEventAgencyList').insertAdjacentHTML('beforeend', many(40));
    await wait(100);
    sizes.push(box());
    $('guestEventApp').checked = false; guestEventTypeChanged(); await wait(100);
    sizes.push(box());
    $('guestEventApp').checked = true; $('guestEventWeb').checked = false; guestEventTypeChanged(); await wait(100);
    sizes.push(box());
    ok(sizes.every(b => b === sizes[0]), label + ': create window one size at ' + innerWidth + 'x' + innerHeight + ': ' + sizes.join(' | '));
    $('guestEventWeb').checked = true; guestEventTypeChanged(); await wait(100);
    const m = content.getBoundingClientRect();
    const h2 = content.querySelector('h2').getBoundingClientRect();
    const btns = content.querySelector('.modal-actions').getBoundingClientRect();
    ok(m.left >= 0 && m.right <= innerWidth && m.top >= 0 && m.bottom <= innerHeight && h2.top >= m.top && btns.bottom <= m.bottom && btns.top >= h2.bottom,
       label + ': window, title and buttons in view: window ' + box() + ', title top ' + Math.round(h2.top) + ', buttons bottom ' + Math.round(btns.bottom));
    const body = content.querySelector('.ge-create-body');
    ok(body.scrollHeight > body.clientHeight && getComputedStyle(body).overflowY === 'auto', label + ': the long body scrolls inside the window');
    closeModal('createGuestEventModal');
  }

  async function run() {
    await wait(400);
    if (location.hash === '#guest-window-size') {
      // Run at a phone width by run-dashboard.sh: only the window size.
      await guestWindowSize('phone');
      // The Settings tab bar fits a phone: it scrolls inside itself, the page does not widen.
      navigateTo('settings'); await wait(300);
      const bar = $('settings-tabs').getBoundingClientRect();
      ok(!$('settings-tabs').hidden && bar.left >= 0 && bar.right <= innerWidth && document.documentElement.scrollWidth <= innerWidth,
         'phone: Settings tab bar inside the page: ' + Math.round(bar.left) + '..' + Math.round(bar.right) + ' of ' + innerWidth +
         ', page ' + document.documentElement.scrollWidth);
      return;
    }
    // Every page opens without a script error.
    document.querySelectorAll('.nav-item[data-page]').forEach(n => { try { navigateTo(n.dataset.page); } catch (e) { window.__errors.push(n.dataset.page + ': ' + e.message); } });
    await wait(300);
    navigateTo('settings');
    await wait(300);

    // Settings tabs (super admin): four tabs, one group shown at a time, the
    // choice remembered; every group's data loaded however the tabs stand.
    const stab = (k) => $('settings-tab-' + k);
    const sgroup = (k) => $('settings-group-' + k);
    const shownTabs = () => [...document.querySelectorAll('#settings-tabs .settings-tab')].filter(b => !b.hidden).map(b => b.dataset.settingsTab).join(',');
    const inView = (id) => !!$(id).closest('.panel').offsetParent;
    ok(!$('settings-tabs').hidden && shownTabs() === 'server,talk,phones,tak', 'super admin: all four Settings tabs: ' + shownTabs());
    ok(stab('server').classList.contains('active') && !sgroup('server').hidden && sgroup('talk').hidden && sgroup('phones').hidden && sgroup('tak').hidden,
       'Settings opens on the Server tab, other groups hidden');
    ok(inView('current-version') && inView('capacity-status') && inView('migration-status') && !inView('tak-status-msg'),
       'Server tab: version, capacity and move users in view, TAK not');
    ok($('update-banner').parentElement === $('page-settings'), 'update banner above the tabs, on every tab');
    const groupsOf = { server: ['current-version', 'capacity-status', 'migration-status'], talk: ['floor-control-status', 'recording-status', 'transcription-status-msg'],
      phones: ['self-enroll-status', 'guest-invites-status'], tak: ['tak-status-msg', 'takm-status-msg'] };
    for (const k of ['talk', 'phones', 'tak', 'server']) {
      stab(k).click(); await wait(20);
      const others = Object.keys(groupsOf).filter(o => o !== k);
      ok(stab(k).classList.contains('active') && stab(k).getAttribute('aria-selected') === 'true' && !sgroup(k).hidden &&
         others.every(o => sgroup(o).hidden && !stab(o).classList.contains('active')) &&
         groupsOf[k].every(inView) && others.every(o => groupsOf[o].every(id => !inView(id))),
         'clicking the ' + k + ' tab shows its group only');
      ok(localStorage.getItem('settingsTab') === JSON.stringify(k), k + ' tab remembered');
    }
    stab('tak').click(); settingsTab = ''; settingsApplyTabs();
    ok(!sgroup('tak').hidden && stab('tak').classList.contains('active'), 'remembered tab restored');
    const sentTo = (u) => window.__calls.some(c => c.indexOf(u) >= 0);
    ok(sentTo('/api/my-agency/floor-control') && sentTo('/api/my-agency/self-enroll') && sentTo('/api/my-agency/tak'),
       'Settings loads every group when opened, not per tab');
    ok(showSettingsTabFor('migration-panel') && !sgroup('server').hidden && sgroup('tak').hidden, 'showSettingsTabFor switches to the panel\'s tab');
    ok(!showSettingsTabFor('users-table-body') && !sgroup('server').hidden, 'showSettingsTabFor ignores elements outside Settings');
    stab('server').click();
    const opts = [...$('mig-export-agency').options].map(o => o.value);
    ok(opts.join(',') === ',fire,ems', 'export agency list filled: ' + opts.join(','));

    // Export: passphrase checks, then the request.
    $('mig-export-pass').value = 'short'; $('mig-export-pass2').value = 'short';
    migExport(); await wait(50);
    ok(/at least 12/.test(status()), 'short passphrase refused in the page');
    $('mig-export-pass').value = 'a long passphrase 1'; $('mig-export-pass2').value = 'a long passphrase 2';
    migExport(); await wait(50);
    ok(/not the same/.test(status()), 'mismatched passphrases refused');
    $('mig-export-pass2').value = 'a long passphrase 1';
    $('mig-export-agency').value = 'fire';
    $('mig-export-identity').checked = true;
    migExport(); await wait(300);
    ok(window.__exportBody && window.__exportBody.agency === 'fire' && window.__exportBody.include_identity_key === true &&
       window.__exportBody.passphrase === 'a long passphrase 1', 'export request carries agency, key choice, passphrase');
    ok(/Export downloaded/.test(status()) && $('mig-export-pass').value === '', 'export done, passphrase field cleared');

    // Import: preview needed first.
    ok($('mig-import-btn').disabled, 'Import disabled before a preview');
    const dt = new DataTransfer();
    dt.items.add(new File(['{"format":"meshrelay-user-export"}'], 'users.mrusers'));
    $('mig-import-file').files = dt.files;
    $('mig-import-pass').value = 'wrong';
    migPreview(); await wait(300);
    ok(/Preview failed: wrong passphrase/.test(status()) && $('mig-import-btn').disabled, 'wrong passphrase shown, Import stays off');
    $('mig-import-pass').value = 'the real passphrase';
    migPreview(); await wait(300);
    ok(window.__previewForm && window.__previewForm.file === 'FILE:users.mrusers' && window.__previewForm.mode === 'skip' &&
       window.__previewForm.create_agencies === '1' && window.__previewForm.import_web_admins === '', 'preview form fields: ' + JSON.stringify(window.__previewForm));
    const rows = [...document.querySelectorAll('#mig-preview-body tr')];
    ok(rows.length === 4, 'preview table rows: ' + rows.length);
    ok(!window.__xss && !document.querySelector('#mig-preview-body img') && !document.querySelector('#mig-preview-body b'), 'names in the preview are escaped');
    ok(rows[1] && /Medic "One"/.test(rows[1].textContent) && /1 phone key/.test(rows[1].textContent), 'user row text: ' + (rows[1] && rows[1].textContent));
    ok(!$('mig-use-identity').disabled, 'identity option offered when the file has a key');
    ok(/1 imported phone account\(s\) have a password or phone keys made for another server key/.test($('mig-preview-summary').textContent), 'preview counts credentials tied to another server key: ' + $('mig-preview-summary').textContent);
    ok(!$('mig-import-btn').disabled, 'Import enabled after the preview');
    $('mig-import-mode').value = 'replace'; migInputsChanged();
    ok($('mig-import-btn').disabled, 'changing an option needs a new preview');
    migPreview(); await wait(300);
    ok(!$('mig-import-btn').disabled && window.__previewForm.mode === 'replace', 'new preview with replace');
    migApply(); await wait(300);
    ok(/Import done: 1 agencies, 1 phone accounts/.test(status()), 'import result shown: ' + status());
    ok($('mig-import-btn').disabled && $('mig-import-pass').value === '', 'after import: button off, passphrase cleared');

    // TAK: the agency's share switch (master set up) and the master panel.
    await wait(200);
    ok($('tak-share-switch').style.display !== 'none' && !$('tak-share-master').checked, 'share switch shown, off');
    ok(/Master TAK server: connected/.test($('tak-share-state').textContent), 'master status on the agency page: ' + $('tak-share-state').textContent);
    ok($('tak-share-same').style.display !== 'none', 'same-server note shown');
    ok(/come back to the agency that wrote to them/.test($('tak-share-routing').textContent) && /go to EMS's console/.test($('tak-share-routing').textContent),
       'routing line: ' + $('tak-share-routing').textContent);
    ok(!$('tak-share-master').disabled && $('tak-share-home').style.display === 'none', 'not the home agency: switch free');
    renderTakShare({ share_master: true, master_home: true, master: { configured: true, status: 'connected', home_agency_name: 'Fire' } });
    ok($('tak-share-master').checked && $('tak-share-master').disabled && $('tak-share-home').style.display !== 'none', 'home agency: switch on, locked, reason shown');
    renderTakShare({ share_master: false, master_home: false, master: { configured: true, status: 'connected', home_agency_name: 'EMS' } });
    $('tak-share-master').checked = true; saveTakShareMaster(); await wait(200);
    ok(window.__shareBody && window.__shareBody.share === true && window.__shareBody.agency_id === 'fire', 'share switch PUT: ' + JSON.stringify(window.__shareBody));
    // Send MeshRelay positions to TAK: off at first, options locked; switched
    // on, the PUT carries the agency and the choices, the counters show.
    ok(!$('tak-pos-enabled').checked && $('tak-pos-state').textContent === 'Off' && $('tak-pos-guests').checked && $('tak-pos-app').checked
       && $('tak-pos-guests').disabled && $('tak-pos-color').value === 'Cyan' && !$('tak-pos-contacts').checked && $('tak-pos-contacts').disabled && $('tak-pos-dircs').disabled,
       'positions off: ' + $('tak-pos-state').textContent);
    $('tak-pos-enabled').checked = true; saveTakPositions(); await wait(200);
    ok(window.__takPosBody && window.__takPosBody.enabled === true && window.__takPosBody.agency_id === 'fire'
       && window.__takPosBody.include_guests === true && window.__takPosBody.color === 'Cyan', 'positions PUT: ' + JSON.stringify(window.__takPosBody));
    ok(/^Positions sent: 3 units, last at .+ \(through this agency's TAK connection and the master TAK server\)$/.test($('tak-pos-state').textContent)
       && !$('tak-pos-guests').disabled, 'positions counters: ' + $('tak-pos-state').textContent);
    $('tak-pos-guests').checked = false; $('tak-pos-color').value = 'Green'; saveTakPositions(); await wait(200);
    ok(window.__takPosBody.include_guests === false && window.__takPosBody.color === 'Green' && $('tak-pos-color').value === 'Green', 'positions options PUT: ' + JSON.stringify(window.__takPosBody));
    // List as TAK contacts: off by default, sent with the rest, its note shown.
    ok(window.__takPosBody.contacts === false && !$('tak-pos-contacts').disabled
       && /cannot message them from TAK/.test(document.querySelector('.tak-pos-contacts').textContent), 'contacts tick off');
    $('tak-pos-contacts').checked = true; saveTakPositions(); await wait(200);
    ok(window.__takPosBody.contacts === true && window.__takPosBody.color === 'Green' && $('tak-pos-contacts').checked, 'contacts PUT: ' + JSON.stringify(window.__takPosBody));
    // Name with the directory callsign: off by default, sent with the rest.
    ok(window.__takPosBody.directory_callsign === false && !$('tak-pos-dircs').checked && !$('tak-pos-dircs').disabled, 'directory callsign tick off');
    $('tak-pos-dircs').checked = true; saveTakPositions(); await wait(200);
    ok(window.__takPosBody.directory_callsign === true && window.__takPosBody.contacts === true && $('tak-pos-dircs').checked,
       'directory callsign PUT: ' + JSON.stringify(window.__takPosBody));
    // Groups per direction: send to / listen to, names escaped.
    loadTakGroups(); await wait(200);
    const tgRows = [...document.querySelectorAll('#tak-groups-list .tak-group-row')];
    ok(tgRows.length === 2 && !document.querySelector('#tak-groups-list b') && tgRows[0].querySelector('.tg-send').checked
       && !tgRows[1].querySelector('.tg-send').checked && tgRows[1].querySelector('.tg-listen').checked, 'group rows per direction');
    tgRows[1].querySelector('.tg-send').checked = true; tgRows[0].querySelector('.tg-listen').checked = false;
    saveTakGroups(); await wait(200);
    ok(window.__takGroupsBody && JSON.stringify(window.__takGroupsBody.groups) === '["County"]'
       && JSON.stringify(window.__takGroupsBody.send_groups) === '["Fire <b>Ops</b>","County"]' && window.__takGroupsBody.agency_id === 'fire',
       'groups PUT per direction: ' + JSON.stringify(window.__takGroupsBody));
    ok($('takm-host').value === 'tak.example.org' && /Connected/.test($('takm-state').textContent), 'master panel filled');
    ok($('takm-color').options.length === 3 && $('takm-color').value === 'Yellow', 'master team colour select filled');
    ok(/Fire <b>Dept<\/b>/.test($('takm-sharing').textContent) && !document.querySelector('#takm-sharing b') &&
       /same server/.test($('takm-sharing').textContent) && /EMS/.test($('takm-sharing').textContent), 'sharing list, escaped: ' + $('takm-sharing').textContent);
    ok(/home agency/.test($('takm-sharing').textContent), 'home agency marked in the sharing list');
    ok($('takm-home-row').style.display !== 'none' && $('takm-home').value === 'fire' && $('takm-home').options.length === 2 &&
       /Fire <b>Dept<\/b>/.test($('takm-home').options[1].textContent) && /not chosen yet/.test($('takm-home-state').textContent), 'home selector: ' + $('takm-home-state').textContent);
    $('takm-home').value = 'ems'; saveTakMasterHome(); await wait(200);
    ok(window.__homeBody && window.__homeBody.agency_id === 'ems' && $('takm-home').value === 'ems' && /In effect: EMS$/.test($('takm-home-state').textContent), 'home PUT: ' + JSON.stringify(window.__homeBody));
    $('takm-password').value = 'pw-not-kept'; $('takm-color').value = 'White'; saveTakMaster(); await wait(200);
    ok(window.__takMasterBody && window.__takMasterBody.host === 'tak.example.org' && window.__takMasterBody.password === 'pw-not-kept' &&
       window.__takMasterBody.color === 'White' &&
       $('takm-password').value === '', 'master save PUT, password field cleared');

    // LMR bridges, super admin: switches and toggles re-render the list once,
    // never twice, and an older reload answering late does not win.
    navigateTo('lmr-bridges'); await wait(300);
    const superCards = () => document.querySelectorAll('#lmr-bridges-list .ma-patch-existing').length;
    const superBuilders = () => document.querySelectorAll('#lmr-bridges-list .ma-patch-builder').length;
    ok(superCards() === 2 && superBuilders() === 1, 'LMR super list: ' + superCards() + ' bridges, ' + superBuilders() + ' builder');
    document.querySelector('#lmr-bridges-list .lmr-name').value = 'typed name';
    toggleLmrBridge('b1'); toggleLmrBridge('b1'); await wait(300);
    ok(superCards() === 2 && superBuilders() === 1, 'LMR super list after two quick toggles: ' + superCards() + ' bridges, ' + superBuilders() + ' builder');
    ok(document.querySelector('#lmr-bridges-list .lmr-name').value === 'typed name', 'open builder keeps what was typed');
    const sw1 = () => document.querySelector('#lmr-bridges-list .lmr-atak[data-bridge="b1"] .lmr-atak-on');
    window.__listDelays = [200, 10];          // the first reload answers last
    sw1().checked = false; lmrAtakSave(sw1()); await wait(30);
    sw1().checked = true; lmrAtakSave(sw1()); await wait(400);
    ok(superCards() === 2 && superBuilders() === 1, 'LMR super list after two quick ATAK switches: ' + superCards() + ' bridges');
    ok(sw1().checked === true && window.__lmr[0].show_in_atak === true, 'the newest answer wins (switch on, as saved last)');
    const b1State = document.querySelector('#lmr-bridges-list .lmr-atak[data-bridge="b1"]').textContent;
    ok(/Fire Dept: sent through the master TAK server\./.test(b1State) && /EMS: sent to its own TAK server\. Same server as the master, sent once\./.test(b1State)
       && !/no TAK connection/.test(b1State), 'super admin ATAK state: ' + b1State.replace(/\s+/g, ' '));

    // Who can transmit / share with every agency, super admin.
    const txBox = (id) => document.querySelector('#lmr-bridges-list .lmr-tx[data-bridge="' + id + '"]');
    const feeds = document.getElementById('lmr-card-b1');
    ok(feeds && /Feeds shared channel Open <b>County<\/b> \(25001\): its radio is heard there by every agency\. Also keyed from shared channel Open <b>County<\/b>: every agency on <i>this<\/i> server\. That channel's own talk settings decide this/.test(feeds.textContent)
       && feeds.innerHTML.indexOf('<b>County</b>') < 0 && feeds.innerHTML.indexOf('<i>this</i>') < 0, 'bridge card names the shared channel it feeds and who keys it from there, escaped');
    // A gateway tuned to a shared channel by hand: said on its card, escaped,
    // with the way to do it properly; not on a card whose gateway is fine.
    const gwLine = (sel) => document.querySelector(sel + ' .lmr-gw-shared');
    const b2Card = document.querySelectorAll('#lmr-bridges-list .ma-patch-existing')[1];
    ok(!gwLine('#lmr-card-b1'), 'no gateway-on-shared line when the gateway is on its channel');
    ok(b2Card && b2Card.querySelector('.lmr-gw-shared') && /Its gateway is on shared channel County <b>1<\/b> \(25000\), where a gateway hears nothing, so the radio is silent\. Set the gateway back to its bridge channel 101, and link this bridge to the shared channel instead/.test(b2Card.querySelector('.lmr-gw-shared').textContent)
       && !b2Card.querySelector('.lmr-gw-shared b') && /Open that channel's Radio tab/.test(b2Card.querySelector('.lmr-gw-shared a').textContent),
       'gateway on a shared channel: shown on the card, escaped, with a link');
    ok(txBox('b1') && txBox('b1').querySelector('.lmr-tx-policy').value === 'owner'
       && /Only the owning agency/.test(txBox('b1').textContent), 'super transmit control shows the policy');
    const b2Share = txBox('b2').querySelector('.lmr-tx-share-all');
    ok(!b2Share.disabled, 'super admin can switch share-all');
    window.__txBodies = [];
    b2Share.checked = true; lmrTxShareAll(b2Share); await wait(100);
    ok(window.__txBodies.length === 0 && /Choose who can transmit first/.test(document.getElementById('lmr-status').textContent),
       'share-all refused while everyone may transmit: ' + document.getElementById('lmr-status').textContent);
    const b1Sel = txBox('b1').querySelector('.lmr-tx-policy');
    b1Sel.value = 'none'; lmrTxPolicyChanged(b1Sel); await wait(300);
    ok(window.__txBodies.length === 1 && /\/api\/lmr-bridges\/b1\/transmit \{"tx_policy":"none"\}/.test(window.__txBodies[0]),
       'policy PUT: ' + window.__txBodies.join(' | '));
    const b2Sel = txBox('b2').querySelector('.lmr-tx-policy');
    b2Sel.value = 'selected'; lmrTxPolicyChanged(b2Sel); await wait(50);
    ok(txBox('b2').querySelectorAll('.lmr-tx-user').length === 1, 'super picker lists users of reached agencies, not the gateway or dispatch: '
       + txBox('b2').querySelectorAll('.lmr-tx-user').length);
    txBox('b2').querySelector('.lmr-tx-user').checked = true; lmrTxDraftPick(txBox('b2').querySelector('.lmr-tx-user'));
    renderLmrBridges(lmrSuperBridges);
    ok(txBox('b2').querySelector('.lmr-tx-user').checked, 'a choice survives a re-render');
    lmrTxSaveChosen(txBox('b2').querySelector('.lmr-tx-user')); await wait(300);
    ok(/b2\/transmit \{"tx_policy":"selected","tx_agencies":\[\],"tx_users":\["fire:bob"\]\}/.test(window.__txBodies.join(' ')),
       'chosen users PUT: ' + window.__txBodies.join(' | '));

    const snapZello = (v) => JSON.parse(JSON.stringify(v));
    // Channel kinds by number, both blocks; a Zello mapping stored on an
    // extension number keeps it in the select.
    ok(channelKindOf(49) === 'talkgroup' && channelKindOf(99) === 'emergency' && channelKindOf(10000) === 'mutual_aid'
       && channelKindOf(15000) === 'lmr' && channelKindOf(149) === 'lmr' && channelKindOf(24999) === 'zello'
       && channelKindOf(200) === '' && channelKindOf(25000) === '', 'channel kinds by number');
    const zsel = document.createElement('select'); zsel.innerHTML = meshChannelOptions(20005);
    ok(zsel.value === '20005' && zsel.options.length === 51, 'Zello select keeps an extension number: ' + zsel.value);
    zsel.innerHTML = meshChannelOptions(160);
    ok(zsel.value === '160' && zsel.options.length === 50, 'Zello select unchanged for 150-199');

    // Zello, super admin: every existing mapping shows "Nobody (listen only)".
    renderZelloBridges(snapZello(window.__zello));
    const zBox = () => document.querySelector('#zello-bridges-list .lmr-tx[data-bridge="zb1"][data-zch="Ops"]');
    ok(zBox() && zBox().querySelector('.lmr-tx-policy').value === 'none'
       && /Who can transmit into Ops/.test(zBox().textContent), 'Zello mapping shows Nobody (listen only)');
    ok(document.querySelector('#zello-bridges-list').innerHTML.indexOf('<b>Zello</b>') < 0, 'Zello bridge name escaped');
    const zShare = zBox().querySelector('.lmr-tx-share-all');
    window.__txBodies = [];
    zShare.checked = true; lmrTxShareAll(zShare); await wait(300);
    ok(/zello-bridges\/zb1\/transmit \{"zello_channel":"Ops","share_all":true\}/.test(window.__txBodies.join(' ')),
       'Zello share-all PUT (allowed with listen only): ' + window.__txBodies.join(' | '));
    window.__txBodies = [];
    renderZelloBridges(snapZello(window.__zello));
    const zSel = zBox().querySelector('.lmr-tx-policy');
    zSel.value = 'everyone'; lmrTxPolicyChanged(zSel); await wait(300);
    ok(window.__txBodies.length === 0, 'Zello: everyone refused locally while shared with every agency');
    window.__zello[0].transmit[0].share_all = false;
    renderZelloBridges(snapZello(window.__zello));
    const zSel2 = zBox().querySelector('.lmr-tx-policy');
    zSel2.value = 'everyone'; lmrTxPolicyChanged(zSel2); await wait(300);
    ok(/zb1\/transmit \{"zello_channel":"Ops","tx_policy":"everyone"\}/.test(window.__txBodies.join(' ')),
       'Zello policy PUT names the channel: ' + window.__txBodies.join(' | '));

    // Zello, agency admin: owner picker per channel; a recipient reads what it may do.
    zbBridges = snapZello(window.__myZello); zbRenderBridges();
    const zOwn = document.querySelector('#zb-agency-list .lmr-tx[data-bridge="zm1"][data-zch="Ops"]');
    ok(zOwn && zOwn.querySelector('.lmr-tx-policy').value === 'none' && /Only my agency/.test(zOwn.textContent)
       && zOwn.querySelector('.lmr-tx-share-all').disabled, 'Zello owner control: listen only, share-all locked');
    const zCards = document.querySelectorAll('#zb-agency-list .ma-patch-card');
    ok(zCards.length === 2 && !zCards[1].querySelector('.ma-patch-remove')
       && /Dispatch: Listen only: only the owning agency can transmit/.test(zCards[1].textContent)
       && !zCards[1].querySelector('.lmr-tx'), 'Zello recipient: read-only line, no leave on share-all');

    // Shared channels, server admin: a quiet list; details in a panel beside it.
    navigateTo('shared-channels'); await wait(300);
    const dRows = () => [...document.querySelectorAll('#dir-list .dir-row')];
    const rowOfId = (id) => document.querySelector('#dir-list .dir-row[data-dir-id="' + id + '"]');
    const pnl = () => $('dir-panel');
    const pbody = () => $('dir-panel-body');
    const tabNames = () => [...document.querySelectorAll('#dir-tabs .dir-tab')].map(t => t.textContent).join(',');
    const dbodies = () => window.__dirBodies.join(' | ');
    const key = (k) => document.dispatchEvent(new KeyboardEvent('keydown', { key: k, bubbles: true }));
    ok(dRows().length === 2 && $('dir-count').textContent === '2 channels', 'shared channels listed: ' + dRows().length + ', count ' + $('dir-count').textContent);
    ok(dRows().map(r => r.dataset.dirId).join(',') === 'd1,d2', 'rows sorted by name');
    ok(pnl().hidden && !$('dirNewModal').classList.contains('active') && !document.querySelector('#page-shared-channels .dir-edit-name, #page-shared-channels .lmr-tx'),
       'no forms on the page by default');
    const r1 = rowOfId('d1');
    ok($('dir-list').innerHTML.indexOf('<b>1</b>') < 0 && !document.querySelector('#dir-list b') && r1.querySelector('.dir-row-name').textContent === 'County <b>1</b>'
       && r1.querySelector('.dir-row-name').title === 'County <b>1</b>', 'row name escaped, full name in the tooltip');
    ok(/25000 · North · Fire Dept/.test(r1.textContent) && /Listen: Owner only/.test(r1.textContent) && /Talk: Listen only/.test(r1.textContent) && /On map/.test(r1.textContent),
       'row: number, area, owner, badges: ' + r1.textContent.replace(/\s+/g, ' '));
    const r2 = rowOfId('d2');
    ok(/Listen: Every agency/.test(r2.textContent) && /Talk: Everyone/.test(r2.textContent) && r2.querySelector('.dir-badge-on') && /Radio · talk reaches it/.test(r2.textContent)
       && /Same name/.test(r2.textContent) && !r2.querySelector('.dir-badge-off'), 'row badges: every agency, radio talk, duplicate');
    ok([...document.querySelectorAll('#dir-chips .dir-chip')].map(c => c.dataset.filter).join(',') === 'all,map,radio,disabled', 'server admin filter chips');
    document.querySelector('#dir-chips .dir-chip[data-filter="radio"]').click();
    ok(dRows().length === 1 && dRows()[0].dataset.dirId === 'd2' && $('dir-count').textContent === '1 of 2', 'Radio filter');
    dirSetFilter('map');
    ok(dRows().length === 1 && dRows()[0].dataset.dirId === 'd1', 'On map filter');
    dirSetFilter('disabled');
    ok(dRows().length === 0 && /No channel matches/.test($('dir-list').textContent), 'Disabled filter: empty, with a way back');
    dirClearFilters();
    $('dir-search').value = 'south'; renderDirChannels();
    ok(dRows().length === 1 && dRows()[0].dataset.dirId === 'd2', 'search narrows the list (area)');
    $('dir-search').value = '25000'; renderDirChannels();
    ok(dRows().length === 1 && dRows()[0].dataset.dirId === 'd1', 'search by number');
    $('dir-search').value = ''; renderDirChannels();
    dirSetGroup(true);
    ok(document.querySelectorAll('#dir-list .dir-group-head').length === 2 && localStorage.getItem('dirGroupByArea') === 'true', 'group by area, remembered');
    dirToggleGroup('North');
    ok(dRows().length === 1 && document.querySelector('#dir-list .dir-group-head[aria-expanded="false"]'), 'a group collapses');
    dirToggleGroup('North'); dirSetGroup(false);
    ok(dRows().length === 2 && localStorage.getItem('dirGroupByArea') === 'false', 'group off again');

    // The panel: General.
    rowOfId('d1').click(); await wait(50);
    ok(!pnl().hidden && $('dir-main').classList.contains('open') && rowOfId('d1').classList.contains('selected') && tabNames() === 'General,Access,Map,Radio',
       'row opens the panel beside the list: ' + tabNames());
    ok($('dir-panel-title').textContent === 'County <b>1</b>' && !pnl().querySelector('b') && /Channel 25000 · North · Fire Dept/.test($('dir-panel-subtitle').textContent),
       'panel header escaped');
    const dImg = pbody().querySelector('.chimg img');
    ok(dImg && dImg.getAttribute('src') === '/api/channel-image/ffeeddccbbaa99887766554433221100' && dImg.getAttribute('width') === '28'
       && pbody().querySelector('.chimg .btn-action'), 'General: picture thumbnail and Upload');
    window.__dirBodies = [];
    pbody().querySelector('.dir-edit-name').value = 'County One'; dirGenDraftInput();
    $('dir-save').click(); await wait(300);
    ok(/PUT \/api\/dir-channels\/d1 \{"name":"County One","area":"North","service":"fire","owner_agency_id":"fire"\}/.test(dbodies()), 'General save: ' + dbodies());
    ok(/Saved/.test($('dir-panel-status').textContent) && $('dir-panel-status').style.display !== 'none', 'message shown in the panel');
    window.__dirBodies = [];
    const en = pbody().querySelector('.dir-enabled'); en.checked = false; en.dispatchEvent(new Event('change')); await wait(300);
    ok(/PUT \/api\/dir-channels\/d1 \{"enabled":false\}/.test(dbodies()), 'Enabled switch: ' + dbodies());
    // Unsaved edits: Esc and opening another row ask first.
    pbody().querySelector('.dir-edit-area').value = 'Elsewhere'; dirGenDraftInput();
    window.confirm = () => false;
    key('Escape'); await wait(20);
    ok(!pnl().hidden && dirOpenId === 'd1', 'Esc with unsaved edits, Cancel: panel stays');
    dirOpen('d2');
    ok(dirOpenId === 'd1', 'another row with unsaved edits, Cancel: stays on the first');
    fetchDirChannels(); await wait(300);
    ok(pbody().querySelector('.dir-edit-area').value === 'Elsewhere', 'a reload keeps what was typed');
    window.confirm = () => true;
    key('Escape'); await wait(20);
    ok(pnl().hidden && !$('dir-main').classList.contains('open') && document.activeElement === rowOfId('d1'), 'Esc closes, focus back on the row');
    dirOpen('d1');
    ok(pbody().querySelector('.dir-edit-area').value === 'North', 'discarded edits are gone');

    // Access: who can listen, who can talk.
    dirSetTab('access');
    const dBox = (id) => { const p = document.querySelector('#dir-panel .lmr-tx[data-bridge="' + id + '"][data-dir] .lmr-tx-policy'); return p && p.closest('.lmr-tx'); };
    const shareBox = () => document.querySelector('#dir-panel .lmr-tx-share-all');
    ok(dBox('d1').querySelector('.lmr-tx-policy').value === 'none' && /Who can talk/.test(dBox('d1').textContent), 'Access: listen-only shared channel shows Nobody');
    window.__dirBodies = [];
    const dSel = dBox('d1').querySelector('.lmr-tx-policy');
    dSel.value = 'everyone'; lmrTxPolicyChanged(dSel); await wait(300);
    ok(/PUT \/api\/dir-channels\/d1\/transmit \{"tx_policy":"everyone"\}/.test(dbodies()), 'talk PUT: ' + dbodies());
    shareBox().checked = true; lmrTxShareAll(shareBox()); await wait(300);
    ok(/d1\/transmit \{"share_all":true\}/.test(dbodies()), 'share-all allowed with everyone talking on a shared channel');
    window.__dirBodies = [];
    const pick = pbody().querySelector('.dir-share-pick'); pick.value = 'ems';
    [...pbody().querySelectorAll('button')].find(b => b.textContent === 'Share').click(); await wait(300);
    ok(/POST \/api\/dir-channels\/d1\/share \{"agency_id":"ems"\}/.test(dbodies()), 'share with an agency: ' + dbodies());
    window.__dirBodies = [];
    const gs = pbody().querySelector('.dir-guests'); gs.checked = true; gs.dispatchEvent(new Event('change')); await wait(300);
    ok(/PUT \/api\/dir-channels\/d1 \{"allow_guests":true\}/.test(dbodies()), 'guests switch: ' + dbodies());
    ok(/Changes on this tab are saved as you make them/.test($('dir-panel-foot').textContent), 'Access footer says it saves at once');
    // Unsaved "who can talk" picks survive saving "share with every agency"
    // from the same box; saving the picks ends the draft.
    const pSel = dBox('d1').querySelector('.lmr-tx-policy');
    pSel.value = 'selected'; lmrTxPolicyChanged(pSel); await wait(50);
    let agPick = dBox('d1').querySelector('.lmr-tx-agency');
    ok(agPick && lmrTxDrafts['d1'], 'choosing "chosen agencies" opens a draft with agency picks');
    agPick.checked = !agPick.checked; lmrTxDraftPick(agPick);
    const picked = agPick.checked;
    window.__dirBodies = [];
    shareBox().checked = false; lmrTxShareAll(shareBox()); await wait(300);
    agPick = dBox('d1').querySelector('.lmr-tx-agency');
    ok(/d1\/transmit \{"share_all":false\}$/.test(dbodies()) && lmrTxDrafts['d1'] && dBox('d1').querySelector('.lmr-tx-policy').value === 'selected'
       && agPick && agPick.checked === picked, 'share-all saved, unsaved talk picks kept: ' + dbodies());
    window.__dirBodies = [];
    [...dBox('d1').querySelectorAll('button')].find(x => /Save/.test(x.textContent)).click(); await wait(300);
    ok(/d1\/transmit \{"tx_policy":"selected"/.test(dbodies()) && !lmrTxDrafts['d1'], 'saving the picks ends the draft: ' + dbodies());
    window.__dir.find(x => x.id === 'd1').tx_policy = 'everyone';
    shareBox().checked = true; lmrTxShareAll(shareBox()); await wait(300);
    dirOpen('d2', 'access');
    ok(dBox('d2').querySelector('.lmr-tx-policy').value === 'everyone' && shareBox().checked, 'open shared channel: everyone + every agency');
    dirOpen('d2', 'general');
    ok(/same name as another channel/.test(pbody().textContent), 'duplicate name warned in General');

    // Radio: link, transmit (every-agency confirmation), keep marker, unlink.
    const rBox = (id) => document.querySelector('#dir-panel .dir-radio[data-dir-id="' + id + '"]');
    dirOpen('d1', 'radio');
    ok(rBox('d1') && rBox('d1').querySelector('.dir-radio-pick').value === '' && !rBox('d1').querySelector('.dir-radio-tx'),
       'unlinked channel: Radio picker on None, no transmit switch');
    ok(rBox('d1').innerHTML.indexOf('<i>A</i>') < 0 && rBox('d1').querySelector('option[value="b1"]').disabled
       && /already feeds Open County \(25001\)/.test(rBox('d1').textContent), 'bridge names escaped, a bridge feeding another channel cannot be picked');
    window.__dirBodies = [];
    const rPick = rBox('d1').querySelector('.dir-radio-pick');
    rPick.value = 'b2'; dirRadioPick(rPick, 'd1'); await wait(300);
    ok(/PUT \/api\/dir-channels\/d1\/radio \{"bridge_id":"b2"\}$/.test(dbodies()), 'link PUT: ' + dbodies());
    dirOpen('d2', 'radio');
    ok(rBox('d2').querySelector('.dir-radio-pick').value === 'b1' && rBox('d2').querySelector('.dir-radio-tx').checked
       && /Gateway online: the radio is heard on this channel\. Everyone who can talk here can transmit/.test(rBox('d2').textContent)
       && /keys a real radio on a licensed frequency/.test(rBox('d2').textContent)
       && /Can key the radio now: every agency on this server/.test(rBox('d2').textContent)
       && /"Who can transmit" \(only chosen agencies and users\) apply only to the bridge's own channel 100/.test(rBox('d2').textContent),
       'linked channel: state, transmit switch, who can key it now and the bridge note');
    window.__dirBodies = [];
    let rTx = rBox('d2').querySelector('.dir-radio-tx');
    rTx.checked = false; dirRadioTx(rTx, 'd2'); await wait(300);
    rTx = rBox('d2').querySelector('.dir-radio-tx');
    let txConfirms = [];
    window.confirm = (m) => { txConfirms.push(m); return true; };
    rTx.checked = true; dirRadioTx(rTx, 'd2'); await wait(300);
    window.confirm = () => true;
    ok(/d2\/radio \{"transmit":false\} \| PUT \/api\/dir-channels\/d2\/radio \{"transmit":true,"confirm_radio":true,"confirm_every_agency":true\}$/.test(dbodies()),
       'transmit off, then on with both confirmations: ' + dbodies());
    ok(txConfirms.length === 2 && /Everyone who can talk on this channel can key this radio: every agency on this server\./.test(txConfirms[0])
       && /EVERY agency/.test(txConfirms[1]), 'turning transmit on says who can key the radio: ' + txConfirms.join(' / '));
    window.__dirBodies = [];
    const rMark = rBox('d2').querySelector('.dir-radio-marker');
    rMark.checked = true; dirRadioMarker(rMark, 'd2'); await wait(300);
    ok(/d2\/radio \{"keep_bridge_marker":true\}$/.test(dbodies()), 'keep marker PUT');
    // Another radio in place of a transmitting one: only the bridge is sent
    // (the server starts it listen only) and the confirmation says so.
    let lastConfirm = '';
    window.confirm = (m) => { lastConfirm = m; return true; };
    window.__dirBodies = [];
    const rSwap = rBox('d2').querySelector('.dir-radio-pick');
    rSwap.value = 'b2'; dirRadioPick(rSwap, 'd2'); await wait(300);
    ok(/d2\/radio \{"bridge_id":"b2"\}$/.test(dbodies()) && /^Replace VHF <i>A<\/i> with UHF B on "Open County"/.test(lastConfirm)
       && /turned off for the new radio until you turn it on again/.test(lastConfirm) && /Radio changed: listen only/.test($('dir-panel-status').textContent),
       'swap: ' + dbodies() + ' / ' + lastConfirm);
    window.confirm = () => true;
    window.__dirBodies = [];
    const r2Pick = rBox('d2').querySelector('.dir-radio-pick');
    r2Pick.value = ''; dirRadioPick(r2Pick, 'd2'); await wait(300);
    ok(/d2\/radio \{"bridge_id":""\}$/.test(dbodies()), 'unlink PUT');
    // Sharing with every agency while people there may key the radio asks first.
    const rd1 = window.__dir.find(x => x.id === 'd1');
    rd1.radio = { bridge_id: 'b2', bridge_name: 'UHF B', channel: 101, transmit: true, state: 'offline', bridge_tx: 'only the owning agency', bridge_shared: 'only your agency' };
    rd1.share_all = false;
    dirOpen('d1', 'radio'); fetchDirChannels(); await wait(300);
    ok(/Gateway not connected/.test(rBox('d1').textContent), 'offline gateway shown');
    window.__dirBodies = [];
    dirSetTab('access');
    ok(/Radio UHF B is linked with transmit on: everyone who can talk here also keys it/.test(pbody().textContent), 'Access tab says the radio is keyed from here');
    let accConfirms = [];
    window.confirm = (m) => { accConfirms.push(m); return true; };
    shareBox().checked = true; lmrTxShareAll(shareBox()); await wait(300);
    ok(/d1\/transmit \{"share_all":true\} \| PUT \/api\/dir-channels\/d1\/transmit \{"share_all":true,"confirm_every_agency":true\}$/.test(dbodies())
       && accConfirms.some(m => /every agency on this server key the radio UHF B \(channel 101\)/.test(m)), 'share-all asks about the radio, then confirms: ' + dbodies());
    rd1.share_all = false;
    // Letting guests talk: the server's question, then the same request confirmed.
    window.__dirBodies = []; accConfirms = [];
    dirGuests('d1', true, null); await wait(300);
    ok(/d1 \{"allow_guests":true\} \| PUT \/api\/dir-channels\/d1 \{"allow_guests":true,"confirm_radio":true\}$/.test(dbodies())
       && accConfirms.some(m => /This also lets them key the radio UHF B/.test(m)), 'guests: asked about the radio, then confirmed: ' + dbodies());
    // Declined: nothing is resent and the status says nothing changed.
    window.__dirBodies = [];
    window.confirm = (m) => !/key the radio/.test(m);
    dirCall('POST', '/api/dir-channels/d1/share', { agency_id: 'ems' }, 'Shared'); await wait(300);
    ok(/d1\/share \{"agency_id":"ems"\}$/.test(dbodies()) && /Not changed: This also lets them key the radio UHF B/.test($('dir-panel-status').textContent)
       && $('dir-panel-status').innerHTML.indexOf('<b>EMS</b>') < 0, 'declined radio question: not resent, escaped: ' + dbodies());
    window.confirm = () => true;
    delete rd1.radio;
    fetchDirChannels(); await wait(300);

    // Map tab: switch, position and the disclosure warning.
    const mBox = () => document.querySelector('#dir-panel .lmr-atak[data-kind="dir"]');
    dirOpen('d1', 'map');
    ok(mBox() && mBox().querySelector('.lmr-atak-on').checked && mBox().querySelector('.lmr-atak-lat').value === '39.8283'
       && /Show on map/.test(mBox().textContent) && /even people whose agency cannot use the channel/.test(mBox().textContent),
       'Map tab: map switch, position and the disclosure warning');
    ok(/Marker on\. Agencies: 2 on their own TAK server, 1 through the master TAK server, 3 not sent/.test(mBox().textContent),
       'super admin map delivery counts: ' + mBox().textContent.replace(/\s+/g, ' '));
    dirOpen('d2', 'map');
    ok(!mBox().querySelector('.lmr-atak-on').checked && /Off: no marker is sent/.test(mBox().textContent), 'channel without a marker: off');
    window.__dirBodies = [];
    mBox().querySelector('.lmr-atak-on').checked = true; lmrAtakSave(mBox().querySelector('.lmr-atak-on')); await wait(100);
    ok(window.__dirBodies.length === 0 && !mBox().querySelector('.lmr-atak-on').checked && /Set the channel's position/.test($('dir-panel-status').textContent),
       'switching on without a position refused in the page');
    mBox().querySelector('.lmr-atak-lat').value = '40.5'; mBox().querySelector('.lmr-atak-lon').value = '-97.25';
    lmrAtakDraft(mBox().querySelector('.lmr-atak-lat'));
    ok(dirPanelDirty(), 'a typed position counts as unsaved');
    $('dir-save').click(); await wait(300);
    ok(/PUT \/api\/dir-channels\/d2\/map \{"show_on_map":false,"lat":40\.5,"lon":-97\.25\}/.test(dbodies()) && !dirPanelDirty(), 'Save position (footer): ' + dbodies());
    mBox().querySelector('.lmr-atak-on').checked = true; lmrAtakSave(mBox().querySelector('.lmr-atak-on')); await wait(300);
    ok(/PUT \/api\/dir-channels\/d2\/map \{"show_on_map":true,"lat":40\.5,"lon":-97\.25\}/.test(dbodies()), 'map switch PUT: ' + dbodies());

    // Delete: from the bottom of General.
    dirOpen('d2', 'general');
    window.__dirBodies = [];
    [...pbody().querySelectorAll('button')].find(b => b.textContent === 'Delete channel').click(); await wait(300);
    ok(/DELETE \/api\/dir-channels\/d2/.test(dbodies()) && pnl().hidden && /Channel deleted/.test($('dir-status').textContent), 'delete: request, panel closed, page message');

    // New channel dialog: one, then many.
    $('dir-new-btn').click();
    ok($('dirNewModal').classList.contains('active') && !$('dir-new-one').hidden && $('dir-new-bulk').hidden, 'New channel opens the dialog');
    window.__dirBodies = [];
    $('dir-new-owner').value = 'fire'; $('dir-new-name').value = '';
    $('dir-new-create').click(); await wait(100);
    ok(window.__dirBodies.length === 0 && /Enter a channel name/.test($('dir-new-status').textContent), 'empty name refused in the dialog');
    $('dir-new-name').value = 'Fire Ground 9'; $('dir-new-area').value = 'North'; $('dir-new-talk').value = 'owner';
    $('dir-new-create').click(); await wait(300);
    ok(/POST \/api\/dir-channels \{"service":"","tx_policy":"owner","share_all":false,"owner_agency_id":"fire","name":"Fire Ground 9","area":"North"\}/.test(dbodies())
       && !$('dirNewModal').classList.contains('active') && /Created channel 25002/.test($('dir-status').textContent), 'create one: ' + dbodies());
    dirToggleMenu();
    const items = [...document.querySelectorAll('#dir-more-menu [role="menuitem"]')].filter(b => b.style.display !== 'none');
    ok(!$('dir-more-menu').hidden && items.length === 3 && document.activeElement === items[0], 'More menu: three items for the server admin, first focused');
    key('Escape');
    ok($('dir-more-menu').hidden && document.activeElement === $('dir-more-btn'), 'Esc closes the menu');
    dirMenuPick('many');
    ok($('dirNewModal').classList.contains('active') && $('dir-new-many').checked && $('dir-new-one').hidden && !$('dir-new-bulk').hidden
       && $('dir-new-create').textContent === 'Create all', 'Create many: the dialog with the multi-line box');
    window.__dirBodies = [];
    $('dir-bulk-lines').value = 'A, North\nB';
    $('dir-new-create').click(); await wait(300);
    ok(/POST \/api\/dir-channels\/bulk .*"lines":"A, North\\nB"/.test(dbodies()) && /"owner_agency_id":"fire"/.test(dbodies()), 'bulk create body: ' + dbodies());
    dirOpenNew(false); key('Escape');
    ok(!$('dirNewModal').classList.contains('active'), 'Esc closes the dialog');

    // Paste coordinates.
    dirMenuPick('coords');
    ok($('dirMapBulkModal').classList.contains('active'), 'Paste coordinates dialog');
    window.__dirBodies = [];
    $('dir-map-bulk-lines').value = '25000, 39.1, -98.2';
    dirMapBulk(); await wait(300);
    ok(/POST \/api\/dir-channels\/map-bulk \{"lines":"25000, 39.1, -98.2"\}/.test(dbodies()) && !$('dirMapBulkModal').classList.contains('active'), 'map bulk body');

    // Map marker settings (server admin).
    dirMenuPick('markers'); await wait(200);
    ok($('dirMarkersModal').classList.contains('active'), 'Map marker settings dialog');
    const hint = $('dir-map-hint').textContent;
    ok(/2101 channel markers are switched on, more than this server allows \(2000/.test(hint) && /consider area markers/.test(hint), 'cap and many-markers hint: ' + hint);
    ok($('dir-map-mode').value === 'channels', 'marker mode shown');
    const aRows = document.querySelectorAll('#dir-areas .dir-area-row');
    ok(aRows.length === 2 && !window.__xss3 && !document.querySelector('#dir-areas img') && aRows[0].querySelector('.ma-patch-remove') && !aRows[1].querySelector('.ma-patch-remove'),
       'area rows listed, names escaped, remove only for records');
    window.__dirBodies = [];
    aRows[1].querySelector('.dir-area-lat').value = '40'; aRows[1].querySelector('.dir-area-lon').value = '-75';
    aRows[1].querySelector('.dir-area-on').checked = true; dirAreaSave(aRows[1].querySelector('.btn-secondary')); await wait(300);
    ok(/POST \/api\/dir-areas \{"name":"South <img src=x onerror=window.__xss3=1>","lat":40,"lon":-75,"show_on_map":true\}/.test(dbodies())
       && /Area saved/.test($('dir-markers-status').textContent), 'area save body, message in the dialog: ' + dbodies());
    const modeSel = $('dir-map-mode'); modeSel.value = 'areas'; dirMapMode(modeSel); await wait(300);
    ok(/PUT \/api\/dir-channels\/map-settings \{"marker_mode":"areas"\}/.test(dbodies()), 'mode PUT');
    $('dir-area-bulk-lines').value = 'Example County, 39.83, -98.58';
    dirAreaBulk(); await wait(300);
    ok(/POST \/api\/dir-areas\/bulk \{"lines":"Example County, 39.83, -98.58"\}/.test(dbodies()), 'area bulk body');
    closeModal('dirMarkersModal');

    // Hostile names: rows, badges, tooltips and the panel stay text.
    window.__dir.push({ id: 'dx', number: 25009, name: '"><img src=x onerror=window.__xss5=1>', area: '<i>A</i>"', service: '', enabled: false,
      owner_agency_id: 'fire', owner_name: 'Fire <b>Dept</b>', access: 'owner', share_all: false, tx_policy: 'none',
      agencies: [{ id: 'ems', name: 'E<b>MS</b>' }], tx_reach: [], tx_agencies: [], tx_users: [] });
    fetchDirChannels(); await wait(300);
    const rx = rowOfId('dx');
    ok(rx && !document.querySelector('#dir-list img, #dir-list i, #dir-list b') && !window.__xss5 && rx.querySelector('.dir-row-name').title === '"><img src=x onerror=window.__xss5=1>'
       && rx.querySelector('.dir-badge-off') && /Listen: 1 agency/.test(rx.textContent), 'hostile row escaped, Disabled badge');
    dirOpen('dx', 'access');
    ok(!pnl().querySelector('img, b, i') && !window.__xss5 && /E<b>MS<\/b>/.test(pbody().textContent), 'hostile panel escaped');
    dirClosePanel();
    window.__dir = window.__dir.filter(x => x.id !== 'dx');
    fetchDirChannels(); await wait(300);

    // Channel images on the Channels page.
    navigateTo('channels'); await wait(300);
    const chRows = [...document.querySelectorAll('#channels-agencies .chn-row')];
    ok(chRows.length === 3, 'channel rows: ' + chRows.length);
    const thumb = (r) => r.querySelector('.chimg img');
    ok(thumb(chRows[0]) && thumb(chRows[0]).getAttribute('src') === '/api/channel-image/' + window.__imgId && !thumb(chRows[0]).classList.contains('chimg-fallback')
       && /Remove/.test(chRows[0].textContent), 'own image: thumbnail + Upload + Remove');
    ok(thumb(chRows[1]) && thumb(chRows[1]).classList.contains('chimg-fallback') && !/Remove/.test(chRows[1].textContent), 'no own image: the agency logo, faint, no Remove');
    ok(!document.querySelector('#channels-agencies img[src="x"]') && window.__xss2 === undefined && thumb(chRows[2]).classList.contains('chimg-fallback'),
       'a malformed image id is never put in the page');
    ok(document.querySelector('#channels-agencies .chn-logo .chimg img'), 'agency logo control in the header');
    ok(![...document.querySelectorAll('#channels-agencies .btn-action')].some(b => /[\u{1F300}-\u{1FAFF}]/u.test(b.textContent)), 'no emoji on the controls');
    // Remove sends the target.
    window.__imgForms = [];
    chRows[0].querySelector('.btn-action.delete').click(); await wait(100);
    ok(window.__imgForms.length === 1 && window.__imgForms[0].kind === 'talkgroup' && window.__imgForms[0].channel === 0 && window.__imgForms[0].agency_id === 'fire',
       'Remove posts the talkgroup target: ' + JSON.stringify(window.__imgForms));
    // Upload: the file picker's file goes as multipart with the target.
    const realCreate = document.createElement.bind(document);
    let picker = null;
    document.createElement = (tag) => { const el = realCreate(tag); if (tag === 'input') { picker = el; el.click = () => {}; } return el; };
    chRows[1].querySelector('.btn-action').click();
    document.createElement = realCreate;
    const file = new File([new Uint8Array([137, 80, 78, 71])], 'shield.png', { type: 'image/png' });
    Object.defineProperty(picker, 'files', { value: [file] });
    window.__imgForms = [];
    picker.onchange(); await wait(200);
    const f = window.__imgForms[0] || {};
    ok(f.kind === 'talkgroup' && f.channel === '1' && f.agency_id === 'fire' && f.image === 'file:shield.png', 'Upload sends multipart with the target: ' + JSON.stringify(f));

    // Handsets: device list and the SD7 profile editor.
    navigateTo('handsets'); await wait(400);
    const hsRows = [...document.querySelectorAll('#hs-table-body tr')];
    ok(hsRows.length === 2 && /charging/.test(hsRows[0].textContent) && /Wi-Fi/.test(hsRows[0].textContent) && /Live/.test(hsRows[0].textContent),
       'handsets: rows with battery, network, body cam: ' + hsRows.length);
    ok(/not current/.test(hsRows[0].textContent) && !/not current/.test(hsRows[1].textContent) && /Online/.test(hsRows[0].textContent) && /Offline/.test(hsRows[1].textContent),
       'handsets: old profile flagged, online/offline');
    ok(!document.querySelector('#page-handsets img[src="x"]') && window.__xssHs === undefined && window.__xssHs2 === undefined
       && !document.querySelector('#hs-table-body i'), 'handsets: values from handsets and admins are escaped');
    // The person assigned to a handset (handset_assign.go).
    ok(/Jane <i>Smith<\/i>/.test(hsRows[0].textContent) && /jsmith \(disabled\)/.test(hsRows[0].textContent) && /becomes ALICE-SMITH/.test(hsRows[0].textContent)
       && /Nobody/.test(hsRows[1].textContent), 'handsets: assigned person shown, escaped');
    // Nobody any more, the handset still on under the old name (handset_rename.go).
    window.__hsList[0] = { ...window.__hsList[0], callsign: 'ALICE-SMITH', assigned: null, callsign_offered: 'ALICE' };
    fetchHandsetList(); await wait(200);
    ok(/Nobody\s*becomes ALICE(?!-)/.test(document.querySelector('#hs-table-body tr').cells[1].textContent), 'handsets: cleared, becomes its own name');
    window.__hsList[0] = { ...window.__hsList[0], callsign: 'ALICE' };
    fetchHandsetList(); await wait(200);
    ok(!/becomes|SMITH/i.test(document.querySelector('#hs-table-body tr').textContent), 'handsets: cleared and back, nothing of the person left');
    // A handset's custom name (custom_callsign.go).
    showHandsetName(0); await wait(100);
    ok($('handsetNameModal').classList.contains('active') && $('hs-name-mode').value === 'auto' && $('hs-name-input').style.display === 'none'
       && /shown as ALICE\./.test($('hs-name-preview').textContent), 'handsets: name dialog, automatic: ' + $('hs-name-preview').textContent);
    $('hs-name-mode').value = 'custom'; handsetNameChanged(); await wait(100);
    ok($('hs-name-save').disabled && /Type a name/.test($('hs-name-preview').textContent), 'handsets: no save without a name');
    $('hs-name-input').value = 'taken'; handsetNameChanged(); await wait(100);
    ok($('hs-name-save').disabled && /Can't be used: TAKEN is already <b>/.test($('hs-name-preview').textContent) && !$('hs-name-preview').querySelector('b'), 'handsets: a taken name says why');
    $('hs-name-input').value = 'engine-7'; handsetNameChanged(); await wait(100);
    ok(!$('hs-name-save').disabled && /shown as ENGINE-7\. Automatic is ALICE\./.test($('hs-name-preview').textContent), 'handsets: custom name previewed with the automatic one');
    saveHandsetName(); await wait(150);
    const nmPost = window.__csPosts[window.__csPosts.length - 1];
    ok(!$('handsetNameModal').classList.contains('active') && nmPost.callsign === 'ENGINE-7' && nmPost.username === 'alice' && nmPost.preview === false, 'handsets: custom name saved: ' + JSON.stringify(nmPost));
    const hsKeep = window.__hsList[0];
    window.__hsList[0] = { ...hsKeep, callsign: 'ENGINE-7', custom_callsign: 'ENGINE-7', callsign_automatic: 'ALICE-SMITH', assigned: { username: 'jsmith', name: 'Jane Smith' } };
    fetchHandsetList(); await wait(200);
    ok(/ENGINE-7\s*custom name \(automatic: ALICE-SMITH\)/.test(document.querySelector('#hs-table-body tr').cells[0].textContent)
       && /Jane Smith/.test(document.querySelector('#hs-table-body tr').cells[1].textContent), 'handsets: custom name shown, the person still assigned');
    window.__hsList[0] = { ...hsKeep, custom_callsign: 'X<i>', custom_callsign_why: 'taken <i>' };
    fetchHandsetList(); await wait(200);
    ok(/custom name X<i> not in use/.test(document.querySelector('#hs-table-body tr').cells[0].textContent) && !document.querySelector('#hs-table-body tr i'), 'handsets: a custom name that collides is flagged, escaped');
    window.__hsList[0] = hsKeep; fetchHandsetList(); await wait(200);
    window.__hsUsers = [{ username: 'jsmith', name: 'Pat Smith', agency_id: 'ems', agency: 'Amb & <u>EMS</u>' },
      { username: 'jsmith', name: 'Jane <b>Smith</b>', agency_id: 'fire', agency: 'Fire Dept' }, { username: 'clash', name: 'Al Clash', agency_id: 'fire', agency: 'Fire Dept' }];
    hsRows[1].querySelector('.hs-assign-btn').click(); await wait(200);
    const asSel = $('hs-assign-user'), asPrev = $('hs-assign-preview');
    ok($('handsetAssignModal').classList.contains('active') && [...asSel.options].map(o => o.value).join() === ',fire|clash,fire|jsmith,ems|jsmith' && asSel.value === ''
       && !asSel.querySelector('b,u') && asSel.options[3].textContent === 'Pat Smith (jsmith) \u2014 Amb & <u>EMS</u>', 'handsets: assign dialog lists every agency\'s people, the own agency first: ' + [...asSel.options].map(o => o.value).join());
    asSel.value = 'fire|clash'; asSel.dispatchEvent(new Event('change')); await wait(100);
    ok(/Can't be assigned: BOB-CLASH is already/.test(asPrev.textContent) && $('hs-assign-save').disabled, 'handsets: a name that is taken says why, no save');
    const asShown = () => [...asSel.options].map(o => o.value).join();
    $('hs-assign-search').value = 'ems'; renderHandsetAssignUsers();
    const byAgency = asShown();
    $('hs-assign-search').value = 'pat amb'; renderHandsetAssignUsers();
    ok(byAgency === ',fire|clash,ems|jsmith' && asShown() === byAgency, 'handsets: people found by agency and by name with agency: ' + asShown());
    const was = hsAssign.users;
    hsAssign.users = Array.from({ length: 900 }, (_, i) => ({ key: 'ems|u' + i, username: 'u' + i, name: '', agency: 'EMS' }));
    $('hs-assign-search').value = ''; renderHandsetAssignUsers();
    ok(asSel.options.length === 302 && asSel.options[301].disabled && /600 more/.test(asSel.options[301].textContent), 'handsets: a long list is cut, the search finds the rest');
    hsAssign.users = was;
    $('hs-assign-search').value = 'smi'; renderHandsetAssignUsers();
    asSel.value = 'ems|jsmith'; asSel.dispatchEvent(new Event('change')); await wait(100);
    ok(/will be shown as BOB-SMITH/.test(asPrev.textContent) && !$('hs-assign-save').disabled && window.__hsAssigns.every(b => b.preview === true),
       'handsets: the name is shown before saving');
    window.__hsAssignRefuse = true; $('hs-assign-save').click(); await wait(100);
    ok($('handsetAssignModal').classList.contains('active') && /<b>taken<\/b>/.test(asPrev.textContent) && !asPrev.querySelector('b'), 'handsets: a refusal keeps the dialog open');
    window.__hsAssignRefuse = false; $('hs-assign-save').click(); await wait(200);
    const asPost = window.__hsAssigns[window.__hsAssigns.length - 1];
    ok(!$('handsetAssignModal').classList.contains('active') && asPost.login === 'bob' && asPost.user === 'jsmith' && asPost.user_agency === 'ems' && asPost.preview === false && asPost.agency_id === 'fire'
       && /shown as BOB-SMITH/.test($('handsets-status').textContent), 'handsets: assign saved: ' + JSON.stringify(asPost));
    // The person of another agency on the page; the dialog opens on them.
    window.__hsList[0] = { ...window.__hsList[0], assigned: { username: 'jsmith', name: 'Pat Smith', agency_id: 'ems', agency: 'Amb <u>EMS</u>' }, callsign_offered: 'ALICE' };
    fetchHandsetList(); await wait(200);
    const crossRow = document.querySelector('#hs-table-body tr');
    ok(/jsmith, Amb <u>EMS<\/u>/.test(crossRow.cells[1].textContent) && !crossRow.querySelector('u'), 'handsets: the person\'s other agency shown, escaped');
    crossRow.querySelector('.hs-assign-btn').click(); await wait(200);
    ok(asSel.value === 'ems|jsmith', 'handsets: the dialog opens on the person of the other agency');
    closeModal('handsetAssignModal'); hsAssign = null;
    window.__hsUsers = null;
    // Body cam videos (handset_video.go).
    window.__hsList[0] = { ...window.__hsList[0], video: { state: '', items: 0 } };
    window.__hsList[1] = { ...window.__hsList[1], online: true, video: { state: '', items: 0, why: 'The app on this handset is <i>too</i> old' } };
    fetchHandsetList(); await wait(200);
    const hvBtns = [...document.querySelectorAll('#hs-table-body .hs-video-btn')], hvEl = $('handsetVideoModal');
    ok(hvBtns.length === 2 && !hvBtns[0].disabled && hvBtns[1].disabled && /too<\/i> old/.test(hvBtns[1].title),
       'handsets: Videos button, disabled with its reason for an old app');
    for (const tr of document.querySelectorAll('#hs-table-body tr')) {
        const acts = [...tr.querySelectorAll('td.hs-act')], rects = acts.map(td => td.querySelector('button').getBoundingClientRect());
        const mid = (r) => (r.top + r.bottom) / 2, row = tr.getBoundingClientRect();
        const clear = acts.every((td, n) => {
            const r = document.createRange(); r.selectNodeContents(td.querySelector('.hs-text'));
            return r.getBoundingClientRect().right <= rects[n].left - 11 && rects[n].right <= td.getBoundingClientRect().right - 10;
        });
        ok(rects.length === 3 && rects.every(r => r.height === rects[0].height && Math.abs(mid(r) - mid(row)) <= 1) && clear, 'handsets: the buttons of a row on its centre line, beside the text');
    }
    ok(['.hs-name-btn', '.hs-assign-btn', '.hs-video-btn'].every(c => new Set([...document.querySelectorAll('#hs-table-body ' + c)].map(b => Math.round(b.getBoundingClientRect().right))).size === 1),
       'handsets: each kind of button in one column');
    window.__hv = { ...window.__hv, last: 'the access was ended by <b>x</b>', wait: 9 };
    hvBtns[0].click(); await wait(200);
    ok(hvEl.classList.contains('active') && $('hv-request').disabled && /ended by <b>x<\/b>/.test($('hv-access').textContent) && !$('hv-access').querySelector('b')
       && /login=alice&agency=fire$/.test(window.__hvURL), 'videos: how the last one ended, not again at once: ' + $('hv-access').textContent);
    window.__hv = { ...window.__hv, wait: 0 }; hvFetch(); await wait(100);
    window.__hvRefuse = 'handsets upload over <i>HTTPS</i> only'; $('hv-request').click(); await wait(100);
    ok($('hv-status').textContent === window.__hvRefuse, 'videos: a refusal is shown as text');
    window.__hvRefuse = ''; window.__hvNext = { state: 'asking', by: 'admin', seconds: 119, last: '' };
    $('hv-request').click(); await wait(100);
    ok(window.__hvPosts.at(-1)[0] === 'request' && window.__hvPosts.at(-1)[1].login === 'alice' && window.__hvPosts.at(-1)[1].agency_id === 'fire'
       && /Reaching the handset.*1:59 left/.test($('hv-access').textContent) && /Withdraw/.test($('hv-access').textContent), 'videos: asked: ' + $('hv-access').textContent);
    window.__hv = { ...window.__hv, seconds: 80 }; hvFetch(); await wait(100);
    ok(/not on the handset's screen yet: it may be in use.*1:20 left/.test($('hv-access').textContent), 'videos: a handset that has not shown the question');
    window.__hv = { ...window.__hv, shown: true }; hvFetch(); await wait(100);
    ok(/on the handset's screen/.test($('hv-access').textContent), 'videos: the question is shown there');
    window.__hv = { ...window.__hv, state: 'open', seconds: 3500, list: 'loading' }; hvFetch(); await wait(100);
    ok(/Access is open for another 58:20 /.test($('hv-access').textContent) && /Reading the list/.test($('hv-list').textContent), 'videos: open, list on its way');
    window.__hv = { ...window.__hv, list: 'ready', cut: true, files: [
      { id: 'f1', name: '"><img src=x onerror=window.__xssHv=1>.mp4', start: '2026-12-29T10:00:00Z', duration: 3725, size: 1073741824 },
      { id: 'f2', name: 'two.mp4', size: 52428800 }, { id: 'f3', name: 'three.mp4', size: 9e9, why: 'Larger than the 2.0 GB this server takes.' }] };
    hvFetch(); await wait(100);
    const hvChecks = () => [...$('hv-list').querySelectorAll('input[type=checkbox]')];
    ok(hvChecks().length === 3 && hvChecks()[2].disabled && !$('hv-list').querySelector('img') && window.__xssHv === undefined && /1:02:05/.test($('hv-list').textContent)
       && !/length/.test(hvChecks()[1].parentElement.textContent) && /Time unknown/.test($('hv-list').textContent) && /Older recordings on the handset are not shown/.test($('hv-list').textContent) && $('hv-get').disabled, 'videos: list with time, length and size, escaped');
    hvChecks()[0].click(); hvChecks()[1].click(); await wait(50);
    ok($('hv-total').textContent === "2 chosen, 1.0 GB. Handset network: LTE. This uses the handset's mobile data." && !$('hv-get').disabled, 'videos: total and mobile data: ' + $('hv-total').textContent);
    hvFetch(); await wait(100);
    ok(hvChecks()[0].checked && hvChecks()[1].checked, 'videos: a refresh keeps the choice');
    window.__hvNext = { items: [{ item: 'aa', file: 'f1', name: '<img src=x onerror=window.__xssHv=1>', size: 1000, state: 'uploading', got: 420, by: 'admin' },
      { item: 'bb', file: 'f2', name: 'two.mp4', size: 52428800, state: 'queued', got: 0, by: 'admin' }] };
    $('hv-get').click(); await wait(100);
    ok(JSON.stringify(window.__hvPosts.at(-1)[1].files) === '["f1","f2"]' && /Uploading 42%/.test($('hv-items').textContent) && /Queued/.test($('hv-items').textContent)
       && !$('hv-items').querySelector('img') && hvChecks().every(c => c.disabled) && /Nothing chosen/.test($('hv-total').textContent), 'videos: got one by one, with progress, escaped');
    window.__hv = { ...window.__hv, items: [{ ...window.__hv.items[0], why: 'paused: <b>radio</b>' }, { ...window.__hv.items[1], why: 'waiting for the end' }] };
    hvFetch(); await wait(100);
    ok(/Uploading 42%, paused: <b>radio<\/b>/.test($('hv-items').textContent) && /Queued, waiting for the end/.test($('hv-items').textContent) && !$('hv-items').querySelector('b'), 'videos: a pause and a wait say why, escaped');
    window.__hv = { ...window.__hv, items: [{ ...window.__hv.items[0], state: 'ready', until: '2026-12-30T10:00:00Z' }, { ...window.__hv.items[1], state: 'failed', why: 'the connection <b>broke</b> off' }] };
    hvFetch(); await wait(100);
    const hvLink = $('hv-items').querySelector('a');
    ok(hvLink && hvLink.getAttribute('href') === '/api/my-agency/handsets/video/file/aa' && hvLink.hasAttribute('download') && /Failed: the connection <b>broke<\/b> off/.test($('hv-items').textContent)
       && !$('hv-items').querySelector('b') && !hvChecks()[1].disabled, 'videos: ready to download, a failed one can be chosen again');
    const hvAsk = window.confirm; let hvAsked = 0; window.confirm = () => { hvAsked++; return hvAsked > 1; };
    const hvN = window.__hvPosts.length, hvRm = $('hv-items').querySelectorAll('button')[0];
    hvRm.click(); await wait(50); const hvKept = window.__hvPosts.length === hvN; hvRm.click(); await wait(100);
    ok(hvKept && window.__hvPosts.at(-1)[0] === 'remove' && window.__hvPosts.at(-1)[1].item === 'aa', 'videos: removing a copy nobody downloaded asks first');
    window.confirm = hvAsk;
    window.__hvNext = { state: '', files: [], list: '', last: 'the access was ended by admin' };
    $('hv-access').querySelector('button').click(); await wait(100);
    ok(window.__hvPosts.at(-1)[0] === 'end' && !hvChecks().length && !$('hv-request').disabled, 'videos: access ended');
    const hvBox = hvEl.querySelector('.modal-content').getBoundingClientRect();
    ok(hvBox.left >= 0 && hvBox.right <= innerWidth && hvBox.bottom <= innerHeight, 'videos: the window fits');
    closeModal('handsetVideoModal');
    ok(/\?agency=fire$/.test(window.__hsURL || ''), 'handsets: super admin asks for the chosen agency: ' + window.__hsURL);
    ok(document.querySelectorAll('#hs-profile .hs-row').length === 12, 'handsets: 12 settings');
    const dia = document.querySelector('#hs-profile svg.hs-diagram');
    const diaLabels = dia ? [...dia.querySelectorAll('.hsd-prog .hsd-label')].map(t => t.textContent) : [];
    ok(dia && !dia.querySelector('rect[fill]') && ['Button 1', 'Button 2', 'Front button', 'Channel knob', 'SOS key', 'PTT'].every(n => diaLabels.includes(n)),
       'handsets: key drawing with the row names, no background: ' + diaLabels.join(','));
    const rowNames = [...document.querySelectorAll('#hs-profile .hs-label')].map(e => e.textContent);
    ok(['Button 1', 'Button 2', 'Front button', 'Channel knob', 'SOS key'].every(n => rowNames.some(r => r.startsWith(n))), 'handsets: rows use the drawing names');
    const b1row = [...document.querySelectorAll('#hs-profile .hs-row')].find(r => /^Button 1, press/.test(r.textContent.trim()));
    b1row.dispatchEvent(new MouseEvent('mouseover', { bubbles: true }));
    ok(dia.querySelector('[data-key="b1"]').classList.contains('on') && !dia.querySelector('[data-key="b2"]').classList.contains('on'), 'handsets: hovering a row lights its key');
    $('hs-grid').dispatchEvent(new MouseEvent('mouseleave'));
    ok(!dia.querySelector('.hsd-k.on'), 'handsets: leaving the rows clears it');
    const dr = dia.getBoundingClientRect(), pr = $('hs-profile').getBoundingClientRect();
    ok(dr.width > 0 && dr.right <= pr.right + 1, 'handsets: drawing fits the panel: ' + Math.round(dr.width) + ' of ' + Math.round(pr.width));
    ok($('hs-v-url').value === 'https://media.example.org:8889' && !$('hs-vpass') && !$('hs-v-user'), 'handsets: viewer address only, no viewer login');
    ok(/Leave empty to play through this server\. Set an address only to play by WebRTC from/.test($('page-handsets').textContent), 'handsets: viewer address hint says it is optional');
    ok(/A stream published over SRT or RTMP is read back on the read port below/.test($('page-handsets').textContent)
       && $('hs-v-read-proto').value === 'rtsp' && $('hs-v-read-port').value === '8554'
       && [...$('hs-v-read-proto').options].map(o => o.value).join() === 'rtsp,rtsps', 'handsets: read security and port, defaults');
    const st = (id) => $('hs-state-' + id).value;
    ok(st('top_display') === 'locked' && st('key_front_press') === 'set' && st('sos_key') === 'lockonly' && st('night_mode') === 'off'
       && $('hs-value-night_mode').disabled && !$('hs-value-key_front_press').disabled && $('hs-value-key_front_press').value === 'flashlight',
       'handsets: three states per setting');
    ok(![...$('hs-value-key_button1_press').options].some(o => /^handset_/.test(o.value)) && $('hs-value-key_button1_press').options.length === 12,
       'handsets: key slots offer the twelve actions, no hidden ones');
    for (const [act, label, want] of [['contacts', 'Contacts (direct talk)', 'button1_press,button1_hold,button2_press,button2_hold,front_press,front_hold'],
        ['dual', 'Dual PTT (channel B)', 'button1_press,button2_press,front_press']]) {
        const withAct = ['button1_press', 'button1_hold', 'button2_press', 'button2_hold', 'front_press', 'front_hold', 'knob_tap']
            .filter(k => [...$('hs-value-key_' + k).options].some(o => o.value === act && o.textContent === label));
        ok(withAct.join() === want && $('hs-value-key_knob_tap').options.length === 10 && $('hs-value-key_front_hold').options.length === 11,
           'handsets: ' + label + ' only on the keys that can have it: ' + withAct.join());
    }
    ok(/XX/.test($('hs-pass').placeholder) && $('hs-pass').value === '' && $('hs-passphrase-wrap').style.display !== 'none',
       'handsets: password shows XX, never a value; SRT passphrase shown for SRT');
    window.__hsBodies = [];
    $('hs-state-night_mode').value = 'set'; hsStateChanged('night_mode'); $('hs-value-night_mode').value = 'false';
    $('hs-state-key_button2_hold').value = 'set'; hsStateChanged('key_button2_hold'); $('hs-value-key_button2_hold').value = 'contacts';
    $('hs-value-key_front_press').value = 'dual';
    saveHandsetProfile(); await wait(200);
    let hb = JSON.parse(window.__hsBodies[0] || '{}');
    ok(hb.agency_id === 'fire' && hb.sd7 && hb.sd7.values.top_display === true && hb.sd7.values.night_mode === false
       && hb.sd7.values.key_front_press === 'dual' && hb.sd7.values.key_button2_hold === 'contacts' && !('sos_key' in hb.sd7.values)
       && hb.sd7.locked.includes('sos_key') && hb.sd7.locked.includes('top_display') && hb.sd7.locked.length === 2,
       'handsets: save sends values and locks: ' + window.__hsBodies[0]);
    ok(hb.bodycam && !('pass' in hb.bodycam) && !('passphrase' in hb.bodycam) && hb.bodycam.port === 8890 && hb.bodycam.quality === 'medium',
       'handsets: untouched password left out (kept)');
    const wmSel = $('hs-bc-watermark');
    ok(wmSel && wmSel.value === '' && [...wmSel.options].map(o => o.textContent).join('|') === 'Handset decides|On|Off'
       && /Callsign, date\/time and GPS position burned into the video/.test(wmSel.parentElement.textContent) && !('watermark' in hb.bodycam),
       'handsets: watermark row, Handset decides leaves it out');
    const auSel = $('hs-bc-audio');
    ok(auSel && auSel.value === 'on' && [...auSel.options].map(o => o.textContent).join('|') === 'Handset decides|On|Off'
       && auSel.parentElement.textContent.includes("Includes the handset microphone in the stream. Check your agency's recording policy.")
       && auSel.parentElement.previousElementSibling === wmSel.parentElement && hb.bodycam.audio === true,
       'handsets: audio row next to watermark, stored On shown and sent');
    const oeSel = $('hs-bc-emergency');
    ok(oeSel && oeSel.value === '' && [...oeSel.options].map(o => o.textContent).join('|') === 'Handset decides|On|Off'
       && oeSel.parentElement.textContent.includes('Starts the body cam when the user raises an emergency. It keeps running until they stop it.')
       && oeSel.parentElement.previousElementSibling === auSel.parentElement && !('on_emergency' in hb.bodycam),
       'handsets: start on emergency row after audio, Handset decides leaves it out');
    ok(hb.viewer && hb.viewer.url === 'https://media.example.org:8889' && hb.viewer.read_protocol === 'rtsp' && hb.viewer.read_port === 8554
       && Object.keys(hb.viewer).length === 3 && !('read_port' in hb.bodycam), 'handsets: viewer address and read settings sent, nothing else');
    $('hs-v-read-proto').value = 'rtsps'; hsReadProtocolChanged();
    ok($('hs-v-read-port').value === '8322', 'handsets: RTSPS moves the default read port');
    $('hs-v-read-port').value = '18554'; $('hs-v-read-proto').value = 'rtsp'; hsReadProtocolChanged();
    ok($('hs-v-read-port').value === '18554', 'handsets: a read port of its own stays');
    $('hs-v-read-proto').value = 'rtsps';
    window.__hsBodies = [];
    saveHandsetProfile(); await wait(200);
    hb = JSON.parse(window.__hsBodies[0] || '{}');
    ok(hb.viewer && hb.viewer.read_protocol === 'rtsps' && hb.viewer.read_port === 18554, 'handsets: read settings saved: ' + JSON.stringify(hb.viewer));
    const hsKept = hsProfile;   // a profile from before these settings
    hsProfile = Object.assign({}, hsKept, { viewer: null }); renderHandsetProfile();
    ok($('hs-v-url').value === '' && $('hs-v-read-proto').value === 'rtsp' && $('hs-v-read-port').value === '8554', 'handsets: a profile without read settings shows the defaults');
    hsProfile = hsKept; renderHandsetProfile();
    $('hs-bc-protocol').value = 'rtsp'; hsProtocolChanged();
    ok($('hs-bc-port').value === '8554' && $('hs-passphrase-wrap').style.display === 'none', 'handsets: protocol change moves the default port, hides the passphrase');
    window.__hsBodies = [];
    hsClearSecret('pass'); saveHandsetProfile(); await wait(200);
    hb = JSON.parse(window.__hsBodies[0] || '{}');
    ok(hb.bodycam && hb.bodycam.pass === '' && hb.bodycam.protocol === 'rtsp', 'handsets: Remove sends an empty password');
    for (const [v, want] of [['on', true], ['off', false]]) {
      window.__hsBodies = [];
      $('hs-bc-watermark').value = v; saveHandsetProfile(); await wait(200);
      hb = JSON.parse(window.__hsBodies[0] || '{}');
      ok(hb.bodycam && hb.bodycam.watermark === want, 'handsets: watermark ' + v + ' sent as ' + want);
    }
    for (const [v, want] of [['off', false], ['', undefined]]) {
      window.__hsBodies = [];
      $('hs-bc-audio').value = v; saveHandsetProfile(); await wait(200);
      hb = JSON.parse(window.__hsBodies[0] || '{}');
      ok(hb.bodycam && hb.bodycam.audio === want && (want !== undefined || !('audio' in hb.bodycam)),
         'handsets: audio ' + (v || 'Handset decides') + ' sent as ' + want);
    }
    for (const [v, want] of [['on', true], ['off', false]]) {
      window.__hsBodies = [];
      $('hs-bc-emergency').value = v; saveHandsetProfile(); await wait(200);
      hb = JSON.parse(window.__hsBodies[0] || '{}');
      ok(hb.bodycam && hb.bodycam.on_emergency === want, 'handsets: start on emergency ' + v + ' sent as ' + want);
    }
    window.__hsBodies = [];
    const hsConfirm = window.confirm; let asked = '';
    window.confirm = (t) => { asked = t; return true; };
    clearHandsetProfile(); await wait(200);
    window.confirm = hsConfirm;
    ok(/unlocked/.test(asked) && window.__hsBodies[0] === 'CLEAR {"agency_id":"fire"}', 'handsets: Remove profile asks, then clears: ' + window.__hsBodies[0]);

    // Mutual aid, super admin: the same list pattern.
    navigateTo('mutual-aid'); await wait(200);
    const maCards = () => document.querySelectorAll('#ma-patches .ma-patch-existing').length;
    fetchMutualAid(); fetchMutualAid(); await wait(200);
    ok(maCards() === 1 && document.querySelectorAll('#ma-patches .ma-patch-builder').length === 1, 'mutual aid list after reloads: ' + maCards());

    // LMR bridges, agency admin view (rendered directly; the harness signs in
    // as super admin): pause and guests, twice quickly each.
    fetchAgencyLmrBridges(); await wait(200);
    const agencyCards = () => document.querySelectorAll('#lmr-agency-list .ma-patch-card').length;
    ok(agencyCards() === 2, 'LMR agency list: ' + agencyCards());
    const a1Gw = document.querySelector('#lmr-agency-list .ma-patch-card .lmr-gw-shared');
    ok(a1Gw && /shared channel 25009, where/.test(a1Gw.textContent) && /bridge channel 100,/.test(a1Gw.textContent)
       && /Open Shared Channels/.test(a1Gw.querySelector('a').textContent), 'agency card: gateway on a shared channel it cannot open: ' + (a1Gw ? a1Gw.textContent.replace(/\s+/g, ' ') : 'none'));
    window.__listDelays = [150, 10];
    lmrToggle('a1', false); await wait(20); lmrToggle('a1', true); await wait(300);
    ok(agencyCards() === 2 && !document.querySelector('#lmr-agency-list .lmr-paused'), 'agency list after pause+resume: ' + agencyCards() + ' cards, not paused');
    lmrGuests('a1', false); lmrGuests('a1', true); await wait(200);
    ok(agencyCards() === 2, 'agency list after two guest switches: ' + agencyCards());
    // Who can transmit, agency admin: owner card with the picker; a recipient
    // sees the policy read-only and cannot leave a share-all bridge. (The
    // harness is signed in as super admin; the agency view is shown as fire's.)
    currentAgencyId = 'fire'; lmrRenderAgencyBridges();
    const a1Tx = document.querySelector('#lmr-agency-list .lmr-tx[data-bridge="a1"]');
    ok(a1Tx && a1Tx.querySelector('.lmr-tx-policy').value === 'selected' && a1Tx.querySelectorAll('.lmr-tx-agency').length === 2
       && a1Tx.querySelector('.lmr-tx-agency[value="fire"]').checked && /Only my agency/.test(a1Tx.textContent)
       && /2 more chosen by the server admin/.test(a1Tx.textContent), 'owner transmit picker');
    ok(a1Tx.innerHTML.indexOf('<b>MS</b>') < 0, 'agency names escaped in the picker');
    ok(a1Tx.querySelectorAll('.lmr-tx-user').length === 1 && a1Tx.querySelector('.lmr-tx-user').checked,
       'owner picker: own users, gateway left out, chosen user ticked');
    currentAgencyId = '';
    ok(!a1Tx.querySelector('.lmr-tx-share-all').disabled, 'owner can turn share-all off');
    const a2Card = document.querySelectorAll('#lmr-agency-list .ma-patch-card')[1];
    ok(!a2Card.querySelector('.ma-patch-remove') && /Listen only: only the owning agency can transmit/.test(a2Card.textContent)
       && /Shared with every agency/.test(a2Card.textContent), 'recipient sees the policy, no leave on a share-all bridge');
    const a1State = document.querySelector('#lmr-agency-list .lmr-atak[data-bridge="a1"] .lmr-atak-state').textContent;
    ok(a1State === 'Marker is being sent through the master TAK server.', 'agency ATAK state (master only): ' + a1State);

    // The agency admin's ATAK line for every combination of its own TAK link
    // and the master.
    const line = (tak, master, sent) => {
        const d = document.createElement('div');
        d.innerHTML = lmrAtakAgencyState({ show_in_atak: true, enabled: true, atak_tak: tak, atak_master: master, atak_sent: sent });
        return d.textContent;
    };
    const own = 'your agency has no TAK connection set up';
    [
        ['connected', 'not_shared', 'own', 'Marker is being sent to your TAK server.'],
        ['connected', 'none', 'own', 'Marker is being sent to your TAK server.'],
        ['none', 'connected', 'master', 'Marker is being sent through the master TAK server.'],
        ['none', 'connecting', 'none', 'Marker not being sent: ' + own + '; the master TAK server is not connected right now (sent when it connects).'],
        ['none', 'off', 'none', 'Marker not being sent: ' + own + '; the master TAK connection is switched off.'],
        ['none', 'not_shared', 'none', 'Marker not being sent: ' + own + '; your agency does not share with the master TAK server.'],
        ['connected', 'same_server', 'own', 'Marker is being sent to your TAK server. The master TAK server is the same server, so it is sent once.'],
        ['down', 'same_server', 'none', 'Marker not being sent: your TAK connection is down (sent again when it reconnects); the master TAK server is the same server as yours, so the marker goes on your own connection only.'],
        ['connected', 'connected', 'both', 'Marker is being sent to both your TAK server and the master TAK server.'],
        ['down', 'connected', 'master', 'Marker is being sent through the master TAK server, but not to your TAK server: your TAK connection is down (sent again when it reconnects).'],
        ['off', 'connected', 'master', 'Marker is being sent through the master TAK server, but not to your TAK server: your TAK connection is switched off.'],
        ['connected', 'connecting', 'own', 'Marker is being sent to your TAK server, but not through the master TAK server: the master TAK server is not connected right now (sent when it connects).'],
        ['none', 'none', 'none', 'Marker not being sent: ' + own + '.']
    ].forEach(([tak, master, sent, want]) => {
        const got = line(tak, master, sent);
        ok(got === want, 'ATAK line ' + tak + '/' + master + '/' + sent + ': ' + got);
    });
    // Place on map (app.js mp*): the split view over the Shared Channels page.
    const mkOwn = (id, number, name, extra) => Object.assign({ id, number, name, area: 'East', enabled: true, owner_agency_id: 'fire', owner_name: 'Fire Dept',
      access: 'owner', agencies: [], tx_reach: [], tx_agencies: [], tx_users: [], show_on_map: false, map_state: 'off' }, extra || {});
    window.__dir.push(mkOwn('d3', 25002, 'Third <b>3</b>'), mkOwn('d4', 25003, 'Fourth', { enabled: false }),
      { id: 'd5', number: 25004, name: 'Not ours', area: 'East', enabled: true, owner_agency_id: 'ems', owner_name: 'EMS', access: 'shared', tx_summary: 'Listen only' });
    navigateTo('shared-channels'); await wait(300);
    const bodies = () => window.__dirBodies.join(' | ');
    const mpRows = () => [...document.querySelectorAll('#mp-list .mp-row')];
    const mpPinCount = () => document.querySelectorAll('#mp-map .mp-pin').length;
    mpOpen(); await wait(1500);
    ok($('mp-overlay').style.display !== 'none' && typeof L !== 'undefined' && mpMap, 'view opens, Leaflet loaded from vendor/');
    ok(mpRows().map(r => r.dataset.key).join(',') === 'c:d3,c:d4,c:d1,c:d2', 'list: unplaced first, own channels only: ' + mpRows().map(r => r.dataset.key).join(','));
    ok($('mp-count').textContent === '2 of 4 placed', 'count: ' + $('mp-count').textContent);
    ok(mpRows()[0].classList.contains('selected') && /Selected: Third <b>3<\/b> \(25002\)/.test($('mp-selected').textContent) && !document.querySelector('#mp-list b, #mp-selected b'),
       'first unplaced selected, names as text');
    ok(/Channel 25003 · East · not placed · disabled/.test(mpRows()[1].textContent), 'row: number, area, state, disabled');
    ok(/Channel markers are not published now/.test($('mp-mode').textContent), 'marker mode "areas" is said in the view');
    ok(mpPinCount() === 2 && /Open County/.test($('mp-map').textContent), 'pins with names for the placed channels');
    ok(!window.__xss4 && !document.querySelector('.leaflet-control-layers img') && /Parcels <img/.test(document.querySelector('.leaflet-control-layers').textContent),
       'custom map from the Maps page listed, name escaped');

    window.__dirBodies = [];
    mpMap.fire('click', { latlng: L.latLng(39.2, -98.3) }); await wait(300);
    ok(/PUT \/api\/dir-channels\/d3\/map \{"show_on_map":true,"lat":39\.2,"lon":-98\.3\}/.test(bodies()), 'map click saves at once: ' + bodies());
    ok(mpSel === 'c:d4' && mpRows()[0].dataset.key === 'c:d4' && mpRows()[0].classList.contains('selected') && $('mp-count').textContent === '3 of 4 placed' && mpPinCount() === 3,
       'auto-advance to the next unplaced');
    ok(/Placed Third <b>3<\/b>\. Next: Fourth/.test($('mp-msg').textContent) && !$('mp-undo').disabled, 'message and Undo on: ' + $('mp-msg').textContent);

    window.__mapFail = true; window.__dirBodies = [];
    mpMap.fire('click', { latlng: L.latLng(39.3, -98.4) }); await wait(300);
    ok(/d4\/map/.test(bodies()) && /Not saved: saving failed \(test\)/.test($('mp-msg').textContent) && $('mp-msg').classList.contains('mp-msg-error')
       && mpSel === 'c:d4' && mpPinCount() === 3 && $('mp-count').textContent === '3 of 4 placed', 'failed save: shown, pin gone, no advance');
    let pin = mpPinByKey.get('c:d1'); pin.setLatLng([42, -75]); pin.fire('dragstart'); pin.fire('dragend'); await wait(300);
    ok(mpPinByKey.get('c:d1').getLatLng().lat === 39.8283, 'failed drag: the pin goes back');
    window.__mapFail = false; window.__dirBodies = [];
    pin = mpPinByKey.get('c:d1'); pin.setLatLng([39.7, -98.7]); pin.fire('dragstart'); pin.fire('dragend'); await wait(300);
    ok(/PUT \/api\/dir-channels\/d1\/map \{"show_on_map":true,"lat":39\.7,"lon":-98\.7\}/.test(bodies()) && mpSel === 'c:d4', 'drag saves on drop, selection stays');

    mpPinByKey.get('c:d2').fire('click'); await wait(50);
    ok(mpSel === 'c:d2' && /Take off map/.test($('mp-selected').textContent), 'pin click selects, offers Take off map');
    window.__dirBodies = [];
    [...$('mp-selected').querySelectorAll('button')].find(b => /Take off map/.test(b.textContent)).click(); await wait(300);
    ok(/PUT \/api\/dir-channels\/d2\/map \{"show_on_map":false,"lat":40\.5,"lon":-97\.25\}/.test(bodies()) && mpSel === 'c:d2' && $('mp-count').textContent === '2 of 4 placed'
       && /off the map \(position kept\)/.test(document.querySelector('#mp-list .mp-row[data-key="c:d2"]').textContent), 'take off: switched off, position kept, still selected');

    window.__dirBodies = [];
    mpUndo(); await wait(300); mpUndo(); await wait(300); mpUndo(); await wait(300);
    ok(/d2\/map \{"show_on_map":true,"lat":40\.5,"lon":-97\.25\} \| PUT \/api\/dir-channels\/d1\/map \{"show_on_map":true,"lat":39\.8283,"lon":-98\.5795\} \| PUT \/api\/dir-channels\/d3\/map \{"show_on_map":false,"lat":null,"lon":null\}$/.test(bodies()),
       'undo x3 restores remove, move, place in reverse order: ' + bodies());
    ok($('mp-count').textContent === '2 of 4 placed' && mpSel === 'c:d3' && $('mp-undo').disabled && /Undone: Placed Third/.test($('mp-msg').textContent), 'after undo: state back, Undo off');

    $('mp-goto').value = '40.25, -75.5'; mpGoto(); await wait(100);
    ok(Math.abs(mpMap.getCenter().lat - 40.25) < 0.01 && Math.abs(mpMap.getCenter().lng + 75.5) < 0.01, 'go to coordinates recentres: ' + JSON.stringify(mpMap.getCenter()) + ' z' + mpMap.getZoom());
    $('mp-goto').value = 'Main Street'; mpGoto();
    ok(/Enter latitude and longitude/.test($('mp-msg').textContent), 'go to: no address search');

    mpSetTab('areas'); await wait(100);
    ok(mpRows().length === 2 && mpRows()[0].dataset.key.startsWith('a:south') && !window.__xss3 && !/not published/.test($('mp-mode').textContent),
       'areas tab: unplaced first, names escaped, mode "areas" publishes them');
    window.__dirBodies = [];
    mpMap.fire('click', { latlng: L.latLng(40, -75) }); await wait(300);
    ok(/POST \/api\/dir-areas \{"name":"South <img src=x onerror=window.__xss3=1>","lat":40,"lon":-75,"show_on_map":true\}/.test(bodies())
       && mpSel === null && /Everything is placed/.test($('mp-msg').textContent) && /All 2 placed/.test($('mp-selected').textContent), 'area placed, nothing left to advance to');
    mpSetTab('channels'); await wait(100); mpUndo(); await wait(300);
    ok(/POST \/api\/dir-areas\/remove \{"name":"South <img src=x onerror=window.__xss3=1>"\}/.test(bodies()) && mpTab === 'areas', 'undo of a new area marker removes it (and shows its tab)');

    currentRole = 'agency_admin'; mpRenderTabs(); mpSetTab('channels'); mpSetTab('areas');
    ok($('mp-tabs').style.display === 'none' && mpTab === 'channels', 'agency admin: no Areas tab');
    currentRole = 'super_admin'; mpRenderTabs();
    mpClose(); await wait(300);
    ok($('mp-overlay').style.display === 'none' && !document.body.classList.contains('mp-noscroll'), 'Done closes the view');
    await wait(300);
    // From a channel's Map tab: the view opens on that channel.
    dirOpen('d2', 'map');
    [...$('dir-panel-body').querySelectorAll('button')].find(b => /Pick the position on a map/.test(b.textContent)).click(); await wait(800);
    ok($('mp-overlay').style.display !== 'none' && mpSel === 'c:d2' && mpTab === 'channels', 'Place on map focused on the open channel: ' + mpSel);
    document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })); await wait(300);
    ok($('mp-overlay').style.display === 'none' && dirOpenId === 'd2' && !$('dir-panel').hidden, 'Esc closes the map view only; the panel stays');
    dirClosePanel();

    // A channel merely shared with the agency: a read-only summary and Stop using.
    dirOpen('d5');
    const p5 = $('dir-panel-body');
    ok([...document.querySelectorAll('#dir-tabs .dir-tab')].map(t => t.textContent).join(',') === 'Summary'
       && !p5.querySelector('input, select, textarea') && /shared with your agency by EMS/.test(p5.textContent) && /Listen only/.test(p5.textContent)
       && $('dir-panel-foot').textContent.trim() === '', 'shared-with-us: Summary only, read only');
    window.__dirBodies = [];
    [...p5.querySelectorAll('button')].find(b => b.textContent === 'Stop using').click(); await wait(300);
    ok(/POST \/api\/dir-channels\/d5\/unshare \{\}/.test(bodies()) && $('dir-panel').hidden && /Left the channel/.test($('dir-status').textContent), 'Stop using: ' + bodies());
    window.__dir.find(x => x.id === 'd5').share_all = true; fetchDirChannels(); await wait(300);
    dirOpen('d5');
    ok(![...$('dir-panel-body').querySelectorAll('button')].some(b => b.textContent === 'Stop using') && /stays in your list/.test($('dir-panel-body').textContent),
       'no Stop using on a channel shared with every agency');
    dirClosePanel();

    // Agency admin: own and shared filters, no owner field, no marker settings.
    currentRole = 'agency_admin'; dirInitForm(); renderDirChannels();
    ok([...document.querySelectorAll('#dir-chips .dir-chip')].map(c => c.dataset.filter).join(',') === 'all,own,shared,map,radio,disabled', 'agency admin filter chips');
    dirSetFilter('shared');
    ok([...document.querySelectorAll('#dir-list .dir-row')].map(r => r.dataset.dirId).join(',') === 'd5', 'Shared with us filter');
    dirSetFilter('own');
    ok(document.querySelectorAll('#dir-list .dir-row').length === 4, 'Owned by us filter');
    dirSetFilter('all');
    ok(document.querySelector('#dir-more-menu .super-only-dir').style.display === 'none' && $('dir-new-owner').closest('.super-only-dir').style.display === 'none',
       'agency admin: no Map marker settings, no owner choice');
    dirOpenMarkers();
    ok(!$('dirMarkersModal').classList.contains('active'), 'marker settings refused for an agency admin');
    dirOpen('d1');
    ok(!$('dir-panel-body').querySelector('.dir-edit-owner') && /Saves name, area, service</.test($('dir-panel-foot').innerHTML), 'agency admin General: no owner field');
    dirClosePanel();
    currentRole = 'super_admin'; dirInitForm(); renderDirChannels();
    window.__dir = window.__dir.slice(0, 2);

    // Identity: disabled badge and filter, Disable with a reason, Enable,
    // former logins (release), external IDs on users and agencies.
    navigateTo('users'); await wait(400);
    const carolRow = () => [...document.querySelectorAll('#users-table-body tr')].find(r => /carol/.test(r.textContent) && !/user-group-row/.test(r.className));
    let cr = carolRow();
    ok(cr && cr.classList.contains('user-disabled') && cr.querySelector('.disabled-badge') && /Disabled/.test(cr.querySelector('.disabled-badge').textContent),
       'disabled user has the Disabled badge');
    ok(cr && /left <b>agency<\/b>/.test(cr.querySelector('.disabled-badge').title) && !cr.querySelector('b') && !cr.querySelector('i'),
       'reason and former login name are escaped');
    ok(cr && cr.querySelector('.former-badge') && /Formerly caro<i>l<\/i>/.test(cr.querySelector('.former-badge').textContent), 'former login badge');
    ok($('users-disabled').textContent === '3', 'disabled count (carol and two guests cut off through bob): ' + $('users-disabled').textContent);
    setUsersFilter('disabled'); await wait(50);
    const shown = [...document.querySelectorAll('#users-table-body tr')].map(r => r.textContent);
    ok(shown.length === 3 && shown.some(t => /carol/.test(t)) && shown.some(t => /guest-dan/.test(t)) && !shown.some(t => /Bob/.test(t.replace(/guest of bob/gi, ''))),
       'Disabled filter shows only disabled users: ' + shown.length);
    setUsersFilter('disabled'); await wait(50);
    // A guest cut off through its inviter: Disabled badge with the reason,
    // and no Enable that would do nothing — the button explains instead.
    const rowOf = (name) => [...document.querySelectorAll('#users-table-body tr')].find(r => r.textContent.includes(name) && !/user-group-row/.test(r.className));
    const danRow = rowOf('guest-dan');
    const danBadge = danRow && danRow.querySelector('.disabled-badge');
    ok(danBadge && danBadge.title === 'Disabled: inviter b<i>o</i>b is disabled' && !danRow.querySelector('i'), 'guest badge says the inviter is disabled (escaped): ' + (danBadge && danBadge.title));
    ok(danRow && ![...danRow.querySelectorAll('button')].some(b => b.textContent === 'Enable'), 'no plain Enable on a guest cut off through its inviter');
    const explain = danRow && [...danRow.querySelectorAll('button')].find(b => b.textContent === 'Enable…');
    ok(explain && /b<i>o<\/i>b \[fire\] is disabled/.test(explain.title), 'its Enable… button explains in a tooltip');
    window.__idBodies = []; window.__alerts = [];
    explain.click(); await wait(100);
    ok(window.__idBodies.length === 0 && /enable b<i>o<\/i>b \[fire\] to let this guest back in/.test(window.__alerts[0] || ''), 'Enable… explains and posts nothing: ' + window.__alerts[0]);
    // A guest also disabled directly: Enable is offered (it clears the
    // direct disable) and the result says it stays cut off.
    const eveRow = rowOf('guest-eve');
    ok(/misuse; also inviter bob is disabled/.test(eveRow.querySelector('.disabled-badge').title), 'direct + inviter tooltip: ' + eveRow.querySelector('.disabled-badge').title);
    [...eveRow.querySelectorAll('button')].find(b => b.textContent === 'Enable').click(); await wait(200);
    ok(/stays cut off while its inviter bob is disabled/.test($('user-status').textContent), 'enable result says still cut off: ' + $('user-status').textContent);
    const enableBtn = [...carolRow().querySelectorAll('button')].find(b => b.textContent === 'Enable');
    ok(!!enableBtn, 'disabled user offers Enable');
    window.__idBodies = [];
    enableBtn.click(); await wait(200);
    ok(/^POST \/api\/users\/carol\/enable\?agency=police/.test(window.__idBodies[0] || ''), 'Enable posts: ' + window.__idBodies[0]);
    const bobRow = [...document.querySelectorAll('#users-table-body tr')].find(r => /Bob/.test(r.textContent));
    ok(bobRow && /Set a new password/.test(bobRow.textContent), 'a phone password that signs in nowhere is marked');
    [...bobRow.querySelectorAll('button')].find(b => b.textContent === 'Disable').click(); await wait(50);
    ok($('disableUserModal').classList.contains('active') && $('disableUserTitle').textContent === 'bob', 'Disable opens the confirmation with the reason box');
    ok($('disableUserGuests').style.display !== 'none' && /^2 guests this account invited from the app will also be cut off until it is enabled again\. 1 guest invite nobody has used yet is cancelled\.$/.test($('disableUserGuests').textContent),
       'Disable dialog says how many invited guests are cut off: ' + $('disableUserGuests').textContent);
    window.__idBodies = [];
    $('disableUserReason').value = 'lost phone';
    confirmDisableUser(); await wait(200);
    ok(/^POST \/api\/users\/bob\/disable\?agency=fire \{"reason":"lost phone"\}$/.test(window.__idBodies[0] || '') && !$('disableUserModal').classList.contains('active'),
       'Disable posts the reason: ' + window.__idBodies[0]);
    const gwRow = [...document.querySelectorAll('#users-table-body tr')].find(r => /gw1/.test(r.textContent));
    ok(/2 invited guests cut off too/.test($('user-status').textContent), 'disable result counts the guests: ' + $('user-status').textContent);
    ok(gwRow && [...gwRow.querySelectorAll('button')].some(b => b.textContent === 'Disable'), 'gateway login can be disabled');
    gwRow.querySelectorAll('button').forEach(b => { if (b.textContent === 'Disable') b.click(); }); await wait(50);
    ok($('disableUserGuests').style.display === 'none', 'no guest line for an account without invited guests');
    closeModal('disableUserModal');
    // Disable is offered for another person with the caller's username, not
    // for the caller's own account (the server's "self").
    const rootRows = [...document.querySelectorAll('#users-table-body tr')].filter(r => /\broot\b/.test(r.textContent) && !/user-group-row/.test(r.className));
    const hasDisable = (r) => [...r.querySelectorAll('button')].some(b => b.textContent === 'Disable');
    ok(rootRows.length === 2 && rootRows.filter(hasDisable).length === 1, 'Disable on the other "root", not on self: ' + rootRows.map(hasDisable));
    // Moving with a rename onto another account's name warns first.
    ok(/"bob" is the name of another account in fire\. Phones of this account that still join as "bob" are refused there and told to use "bob-2"/.test(moveCallsignClash('bob', 'bob-2', 'fire')),
       'move warning when the old name is taken in the new agency');
    ok(moveCallsignClash('bob', 'bob-2', 'ems') === '' && moveCallsignClash('bob', 'BOB', 'fire') === '' && moveCallsignClash('bob', undefined, 'fire') === '',
       'no move warning otherwise');
    // Delete says the guests it invited go with it.
    const delMsg = deleteUserPrompt(allUsers.find(u => u.username === 'bob'), 'bob');
    ok(/2 guests it invited from the app are deleted too and signed out\. 1 guest invite nobody has used yet is cancelled\.$/.test(delMsg), 'Delete confirmation counts the guests: ' + delMsg);
    ok(!/guest/.test(deleteUserPrompt(allUsers.find(u => u.username === 'gw1'), 'gw1')), 'no guest line when it invited none');
    // Single sign-on (sso_switch.go): the role the person has through
    // single sign-on is shown on the row; Switch to single sign-on asks
    // first and posts; a role change linked to single sign-on asks for no
    // password.
    window.__ssoUsers = true; fetchUsers(); await wait(300);
    const jdoeRow = rowOf('jdoe');
    const jdoeRole = jdoeRow && jdoeRow.querySelector('.sso-role');
    ok(jdoeRole && jdoeRole.textContent === 'Super admin (single sign-on)' && !jdoeRow.querySelector('select.role-select')
       && /identity provider/.test(jdoeRole.title) && jdoeRow.querySelectorAll('.sso-badge').length === 1,
       'a single sign-on super admin\'s account reads as one: role shown, not editable: ' + (jdoeRole && jdoeRole.textContent));
    const anaRow = rowOf('ana');
    ok(anaRow && anaRow.querySelector('.sso-badge').textContent === 'Dispatch for p<b>x</b> (single sign-on)' && !anaRow.querySelector('.sso-badge b'),
       'single sign-on agency escaped');
    const quinnRow = rowOf('quinn');
    ok(quinnRow && quinnRow.querySelector('.sso-badge').textContent === 'Agency admin of police, ems, <b>sar</b> (TAK Portal)' && /several agencies/.test(quinnRow.querySelector('.sso-badge').title)
       && !quinnRow.querySelector('.sso-badge b'), 'role from TAK Portal labelled with every agency, escaped');
    const swBtn = (r) => r && [...r.querySelectorAll('button')].find(b => b.textContent === 'Switch to single sign-on');
    ok(!swBtn(rowOf('zoe')) && !swBtn(jdoeRow) && !rowOf('zoe').querySelector('.sso-badge'), 'Switch to single sign-on and the marker only where the server says');
    const olgaRow = rowOf('olga');
    ok(!!swBtn(olgaRow), 'Switch to single sign-on offered');
    const realConfirm = window.confirm;
    const confirms = [];
    window.confirm = (m) => { confirms.push(String(m)); return false; };
    window.__idBodies = [];
    swBtn(olgaRow).click(); await wait(200);
    ok(confirms.length === 1 && /password dashboard login is removed/.test(confirms[0]) && /every dashboard session/.test(confirms[0])
       && /identity provider groups/.test(confirms[0]) && window.__idBodies.length === 0, 'Switch asks first; Cancel posts nothing: ' + confirms[0]);
    window.confirm = (m) => { confirms.push(String(m)); return true; };
    swBtn(rowOf('olga')).click(); await wait(200);
    ok(window.__idBodies[0] === 'POST /api/users/olga/switch-to-sso?agency=police' && /now signs in to the dashboard through single sign-on/.test($('user-status').textContent),
       'Switch posts and reports: ' + window.__idBodies[0] + ' | ' + $('user-status').textContent);
    // Dispatchers through single sign-on, chosen here.
    // The choice is in the row's Role list.
    const sel = (n) => rowOf(n).querySelector('select.role-select');
    const opt = (n, v) => sel(n) && [...sel(n).options].find(o => o.value === v);
    const setRole = async (n, v) => { const x = sel(n); x.value = v; x.dispatchEvent(new Event('change')); await wait(200); };
    ok(sel('uma').value === 'user' && opt('uma', 'dispatch') && !opt('uma', 'dispatch').disabled && opt('uma', 'dispatch').textContent === 'Dispatch (console access only)'
       && sel('vic').value === 'dispatch' && sel('wes').value === 'dispatch', 'dispatcher: in the Role list, shown as the role');
    ok(!opt('zoe', 'dispatch') && !opt('olga', 'dispatch') && opt('xia', 'dispatch').disabled && /Needs an enabled account/.test(opt('xia', 'dispatch').title),
       'dispatcher: not offered on a local account, greyed out with a hint where not possible');
    ok(![...document.querySelectorAll('#users-table-body button')].some(b => /dispatcher/i.test(b.textContent)), 'dispatcher: no buttons');
    const vicBadge = rowOf('vic').querySelectorAll('.sso-badge');
    ok(vicBadge.length === 1 && vicBadge[0].textContent === 'Dispatcher (single sign-on)' && /Chosen by ch<b>ief<\/b>/.test(vicBadge[0].title), 'dispatcher: one marker, who chose it, escaped');
    ok(/not in effect/.test(rowOf('wes').querySelector('.sso-badge').textContent) && /last read too long ago/.test(rowOf('wes').querySelector('.sso-badge').title), 'dispatcher: not in effect, and why');
    setUsersGroup('role'); await wait(50);
    const dispGroup = [...document.querySelectorAll('#users-table-body .group-label')].find(g => g.textContent === 'Dispatch');
    ok(dispGroup && /^2 users/.test(dispGroup.nextElementSibling.textContent), 'dispatcher: grouped by role under Dispatch');
    setUsersGroup('none'); await wait(50);
    window.__idBodies = [];
    window.confirm = (m) => { confirms.push(String(m)); return false; };
    await setRole('uma', 'dispatch');
    ok(window.__idBodies.length === 0 && /Command console of this agency/.test(confirms[confirms.length - 1]) && sel('uma').value === 'user', 'dispatcher: asks first; Cancel puts the list back');
    await setRole('vic', 'user');
    ok(window.__idBodies.length === 0 && sel('vic').value === 'dispatch', 'dispatcher: removing asks first too');
    await setRole('vic', 'admin');
    ok(window.__idBodies.length === 0 && sel('vic').value === 'dispatch' && /admin instead/.test(confirms[confirms.length - 1]), 'dispatcher: raising asks first');
    window.confirm = () => true;
    await setRole('uma', 'dispatch');
    ok(window.__idBodies[0] === 'PUT /api/users/uma/sso-dispatch?agency=police {"dispatcher":true}' && /is a dispatcher now/.test($('user-status').textContent), 'dispatcher: made: ' + window.__idBodies[0]);
    await setRole('vic', 'user');
    ok(window.__idBodies[1] === 'PUT /api/users/vic/sso-dispatch?agency=police {"dispatcher":false}', 'dispatcher: removed: ' + window.__idBodies[1]);
    window.__dispatchRefuse = true;
    await setRole('uma', 'dispatch');
    ok(/Not changed: this <b>account<\/b> is disabled/.test($('user-status').textContent) && !$('user-status').querySelector('b') && sel('uma').value === 'user', 'dispatcher: a refusal is shown, escaped, and the list goes back');
    window.__dispatchRefuse = false;
    const prompt0 = window.prompt;
    window.__idBodies = [];
    window.prompt = () => null;
    await setRole('vic', 'admin');
    ok(window.__idBodies.length === 1 && sel('vic').value === 'dispatch', 'dispatcher: raised without a password: the list goes back');
    window.prompt = () => 'a-long-password-1';
    await setRole('vic', 'admin'); await wait(200);
    ok(window.__idBodies[2] === 'PUT /api/users/vic/role?agency=police {"role":"admin","password":"a-long-password-1"}', 'dispatcher: raised in one change: ' + window.__idBodies[2]);
    window.prompt = prompt0;
    window.confirm = realConfirm;
    const realPrompt = window.prompt;
    let prompted = 0;
    window.prompt = () => { prompted++; return null; };
    window.__idBodies = [];
    updateUserRole('jdoe', 'super_admin', 'sar'); await wait(200);
    ok(prompted === 0 && /^PUT \/api\/users\/jdoe\/role\?agency=sar \{"role":"super_admin"\}$/.test(window.__idBodies[0] || '')
       && /no dashboard password was set/.test($('user-status').textContent), 'role linked to single sign-on asks for no password: ' + $('user-status').textContent);
    window.prompt = realPrompt;
    // An agency admin's view: the server sends no super admin; the page
    // shows nothing that says super admin.
    const roleWas = currentRole;
    currentRole = 'agency_admin'; window.__ssoUsers = 'agency'; fetchUsers(); await wait(300);
    const agencyTable = $('users-table-body').textContent;
    ok(!/super admin/i.test(agencyTable) && !/jdoe/.test(agencyTable) && /zoe/.test(agencyTable) && /Agency admin of police \(single sign-on\)/.test(agencyTable),
       'agency admin\'s Users page: no super admin');
    ok(!sel('uma').disabled && !opt('uma', 'dispatch').disabled && opt('uma', 'admin').disabled && sel('xia').disabled && !sel('zoe').disabled && !opt('zoe', 'admin').disabled,
       'agency admin: User or Dispatch on a directory account, nothing more');
    currentRole = roleWas;
    window.__ssoUsers = false; fetchUsers(); await wait(300);
    // Edit: the identity panel, release, external ID.
    showEditUser('carol', 'police'); await wait(100);
    const panel = $('editIdentity');
    ok(/Former login names/.test(panel.textContent) && /caro<i>l<\/i>/.test(panel.textContent) && /directory\/u-<b>1<\/b>/.test(panel.textContent) && !panel.querySelector('b') && !panel.querySelector('i'),
       'edit panel shows former logins and external ID, escaped');
    window.__idBodies = [];
    [...panel.querySelectorAll('button')].find(b => b.textContent === 'Release').click(); await wait(200);
    ok(/former-logins\/release\?agency=police \{"agency_id":"police","name":"caro<i>l<\/i>"\}$/.test(window.__idBodies[0] || ''), 'Release posts: ' + window.__idBodies[0]);
    showEditUser('carol', 'police'); await wait(100);
    [...$('editIdentity').querySelectorAll('button')].find(b => b.textContent === 'Change').click(); await wait(50);
    ok($('externalIdSource').value === 'directory' && $('externalIdValue').value === 'u-<b>1</b>', 'external ID form filled');
    $('externalIdValue').value = 'dup'; window.__idBodies = [];
    saveExternalId(); await wait(200);
    ok(/conflict/.test($('user-status').textContent) && $('externalIdModal').classList.contains('active'), 'external ID conflict shown, form stays');
    $('externalIdValue').value = 'u-2';
    saveExternalId(); await wait(200);
    ok(/^PUT \/api\/users\/carol\/external-id\?agency=police \{"external_source":"directory","external_id":"u-2"\}$/.test(window.__idBodies[1] || ''), 'external ID saved: ' + window.__idBodies[1]);
    closeModal('editUserModal');
    showEditUser('gw1', 'fire'); await wait(50);
    ok(!$('editUsername').disabled, 'ordinary account name is editable');
    closeModal('editUserModal');
    navigateTo('agencies'); await wait(300);
    const agRow = [...document.querySelectorAll('#agencies-table-body tr')].find(r => /Fire Dept/.test(r.textContent));
    ok(agRow && /directory\/g-<b>7<\/b>/.test(agRow.textContent) && !agRow.querySelector('b'), 'agency external ID shown, escaped');
    [...agRow.querySelectorAll('button')].find(b => b.textContent === 'External ID').click(); await wait(50);
    $('externalIdValue').value = 'g-8'; window.__idBodies = [];
    saveExternalId(); await wait(200);
    ok(/^PUT \/api\/agencies\/fire\/external-id \{"external_source":"directory","external_id":"g-8"\}$/.test(window.__idBodies[0] || ''), 'agency external ID saved: ' + window.__idBodies[0]);

    // The gateway-on-shared link opens the channel's Radio tab.
    navigateTo('lmr-bridges'); await wait(300);
    document.querySelectorAll('#lmr-bridges-list .ma-patch-existing')[1].querySelector('.lmr-gw-shared a').click(); await wait(400);
    ok($('page-shared-channels').classList.contains('active') && dirOpenId === 'd1' && dirTab === 'radio',
       'gateway-on-shared link: Shared Channels, d1, Radio tab (' + dirOpenId + ', ' + dirTab + ')');

    // Ad-hoc groups (Mutual Aid page): listed, escaped, Remove dissolves one.
    navigateTo('mutual-aid'); await wait(300);
    let adhocRows = [...document.querySelectorAll('#adhoc-list .adhoc-row')];
    ok(adhocRows.length === 2 && $('adhoc-count').textContent === '2 live', 'ad-hoc groups listed: ' + adhocRows.length);
    ok(adhocRows.some(r => /Car <b>wash<\/b>/.test(r.textContent)) && !$('adhoc-list').querySelector('b'), 'ad-hoc group names escaped');
    ok(adhocRows.some(r => /channel 52/.test(r.textContent) && /started by unit7/.test(r.textContent) && /3 members/.test(r.textContent)), 'ad-hoc row details');
    // Its units, and inviting more (adhoc_members.go).
    const g52 = adhocRows.find(r => /channel 52/.test(r.textContent));
    ok(/medic<i>9<\/i> \(Amb <i>A<\/i>\)/.test(g52.textContent) && /unit8 \(invited\)/.test(g52.textContent) && !g52.querySelector('i')
       && g52.querySelectorAll('.adhoc-unit').length === 3 && !g52.querySelector('.adhoc-unit button').closest('.adhoc-unit').textContent.includes('unit7'), 'ad-hoc units listed, escaped, the maker without Remove');
    g52.querySelector('.adhoc-add').click(); await wait(200);
    const adBox = () => [...document.querySelectorAll('#adhoc-add-list label')];
    ok($('adhocAddModal').classList.contains('active') && adBox().length === 3 && /unit8/.test(adBox()[0].textContent) && /medic1/.test(adBox()[2].textContent)
       && !$('adhoc-add-list').querySelector('b,i') && $('adhoc-add-send').disabled, 'add members: own agency first, escaped, nothing chosen: ' + adBox().map(l => l.textContent.trim()).join('|'));
    adBox()[1].querySelector('input').click();
    $('adhoc-add-search').value = 'amb medic'; renderAdhocPeople();
    ok(adBox().length === 1, 'add members: search by agency and callsign');
    adBox()[0].querySelector('input').click();
    ok(/2 chosen/.test($('adhoc-add-status').textContent), 'add members: a choice survives the search');
    $('adhoc-add-send').click(); await wait(300);
    ok(JSON.stringify(window.__adhocPosts[0]) === JSON.stringify(['/api/adhoc-groups/fire/52/members', { id: 'g1', members: [{ agency_id: 'ems', username: 'medic1' }, { agency_id: 'fire', username: 'x<b>1</b>' }] }]),
       'add members: sent: ' + JSON.stringify(window.__adhocPosts[0]));
    ok(!$('adhocAddModal').classList.contains('active') && /Invited 2 units.*gone<b>1<\/b>/.test($('adhoc-status').textContent) && !$('adhoc-status').querySelector('b'), 'add members: result shown');
    const okd = window.confirm; window.confirm = () => true;
    document.querySelectorAll('#adhoc-list .adhoc-row')[1].querySelectorAll('.adhoc-unit button')[0].click(); await wait(200);
    window.confirm = okd;
    ok(window.__adhocPosts.length === 2 && window.__adhocPosts[1][0].endsWith('/members/remove') && window.__adhocPosts[1][1].username === 'medic<i>9</i>' && window.__adhocPosts[1][1].agency_id === 'ems',
       'remove member: sent: ' + JSON.stringify(window.__adhocPosts[1]));
    adhocRows = [...document.querySelectorAll('#adhoc-list .adhoc-row')];
    adhocRows.find(r => /channel 52/.test(r.textContent)).querySelector('.adhoc-remove').click(); await wait(300);
    ok(window.__adhocDeletes[0] === 'fire:52', 'Remove sends DELETE /api/adhoc-groups/fire/52: ' + window.__adhocDeletes.join(','));
    adhocRows = [...document.querySelectorAll('#adhoc-list .adhoc-row')];
    ok(adhocRows.length === 1 && /removed/.test($('adhoc-status').textContent), 'list refreshed after Remove');

    // Server capacity: N of MAX, warning at 80%, error at the limit, saved through /api/config.
    updateCapacity({ units_online: 40, max_clients: 100 });
    ok($('total-clients-sublabel').textContent === '40 of 100 units' && !/capacity-/.test($('total-clients-sublabel').className), 'capacity shown, no warning at 40%');
    updateCapacity({ units_online: 85, max_clients: 100 });
    ok(/capacity-high/.test($('total-clients-sublabel').className) && /80%/.test($('capacity-usage').textContent), 'warning at 85%');
    updateCapacity({ units_online: 100, max_clients: 100 });
    ok(/capacity-full/.test($('capacity-meter-fill').className) && /limit is reached/.test($('capacity-usage').textContent), 'error state at the limit');
    navigateTo('settings'); await wait(300);
    $('capacity-max').value = '12.5'; saveCapacity(); await wait(50);
    ok(window.__configBodies.length === 0 && /whole number/.test($('capacity-status').textContent), 'non-number refused in the page');
    $('capacity-max').value = '250'; saveCapacity(); await wait(200);
    ok(window.__configBodies.length === 1 && window.__configBodies[0].max_clients === 250 && Object.keys(window.__configBodies[0]).length === 1,
       'max_clients saved alone: ' + JSON.stringify(window.__configBodies));
    $('capacity-max').value = ''; saveCapacity(); await wait(200);
    ok(window.__configBodies[1] && window.__configBodies[1].max_clients === 0, 'blank = no limit (0)');
    // Minimum app versions: loaded from /api/config, checked in the page, saved together.
    ok($('minver-android').value === '4.3.0' && $('minver-ios').value === '' && !$('minver-unversioned').checked, 'minimum versions loaded');
    $('minver-ios').value = 'latest'; saveMinVersions(); await wait(50);
    ok(window.__configBodies.length === 2 && /numbers such as/.test($('capacity-status').textContent), 'bad version refused in the page');
    $('minver-android').value = '4.4.0'; $('minver-ios').value = '1.2.0'; $('minver-unversioned').checked = true; saveMinVersions(); await wait(200);
    const mv = window.__configBodies[2] || {};
    ok(mv.min_client_versions && mv.min_client_versions.android === '4.4.0' && mv.min_client_versions.ios === '1.2.0' && mv.refuse_unversioned_clients === true
       && mv.max_clients === undefined, 'minimum versions saved: ' + JSON.stringify(mv));

    // TAK: a changed server certificate is shown and can be trusted.
    await wait(200);
    ok($('tak-trust').style.display !== 'none' && /different certificate/.test($('tak-trust').textContent) && /BB:BB/.test($('tak-trust').textContent),
       'changed TAK certificate shown with its fingerprint');
    [...$('tak-trust').querySelectorAll('button')].find(b => /Trust new certificate/.test(b.textContent)).click(); await wait(300);
    ok(window.__takPinBodies.length === 1 && window.__takPinBodies[0].accept_server_pin === 'bb'.repeat(32), 'Trust sends accept_server_pin');
    ok(!/different certificate/.test($('tak-trust').textContent) && /pinned at the first connection/.test($('tak-trust').textContent), 'trusted key shown after accepting');

    // Guest events: one window with two tick boxes (app guests, web browser
    // guests); web only makes a link QR, both make an event with both QRs.
    navigateTo('guest-events'); await wait(300);
    const geRows = $('guest-events-table-body').textContent;
    ok(/Ch 3/.test(geRows) && /Web: Main, Ops <i>x<\/i>/.test(geRows) && !$('guest-events-table-body').querySelector('i'),
       'app and web events listed, names escaped: ' + geRows.replace(/\s+/g, ' ').slice(0, 120));
    showCreateGuestEventModal(); await wait(100);
    ok($('guestEventApp').checked && !$('guestEventWeb').checked && $('guestEventAppFields').style.display !== 'none'
       && $('guestEventIncidentFields').style.display === 'none', 'app guests ticked by default, as before');
    $('guestEventName').value = 'Flood';
    $('guestEventApp').checked = false;
    guestEventTypeChanged();
    createGuestEvent(); await wait(100);
    ok(!window.__guestEventBody && /Tick app guests, web browser guests, or both/.test($('guestEventError').textContent), 'nothing ticked: refused in the page');
    $('guestEventWeb').checked = true; guestEventTypeChanged(); await wait(200);
    ok($('guestEventAppFields').style.display === 'none' && $('guestEventIncidentFields').style.display !== 'none'
       && $('guestEventIncidentAgencyRow').style.display !== 'none' && $('guestEventEventChRow').style.display === 'none',
       'web only: channels and the agency choice for a super admin, no event channel');
    createGuestEvent(); await wait(100);
    ok(!window.__guestEventBody && /agency|channel/.test($('guestEventError').textContent), 'web only without a channel: refused in the page: ' + $('guestEventError').textContent);
    $('guestEventIncidentAgency').value = 'fire'; loadIncidentChannels(); await wait(200);
    ok(/agency_id=fire/.test(window.__incidentChanURL || ''), 'channels asked for the chosen agency');
    const boxes = [...document.querySelectorAll('#guestEventChannelList input[type="checkbox"]')];
    ok(boxes.length === 3, 'channels listed by name: ' + $('guestEventChannelList').textContent.replace(/\s+/g, ' '));
    // Record what each QR code encodes (the page's QR library does the drawing).
    const RealQR = window.QRCode;
    window.QRCode = function (el, o) { window.__qrTexts.push(o && o.text); return new RealQR(el, o); };
    window.QRCode.CorrectLevel = RealQR.CorrectLevel;
    window.__qrTexts = [];
    createGuestEvent(); await wait(100);
    ok(!window.__guestEventBody && /at least one channel/.test($('guestEventError').textContent), 'no channel chosen: refused in the page');
    boxes[0].checked = true; boxes[2].checked = true;
    createGuestEvent(); await wait(300);
    let geb = window.__guestEventBody || {};
    ok(geb.web === true && geb.app === false && JSON.stringify(geb.channels) === '[0,100]' && geb.agency_id === 'fire' && geb.name === 'Flood',
       'web-only request: ' + JSON.stringify(geb));
    const link = location.origin + '/guest#newtok_-1';
    ok(window.__qrTexts[0] === link && $('guestQRLink').textContent === link && $('guestQRWebDetails').style.display !== 'none'
       && $('guestQRAppDetails').style.display === 'none' && /Main, County VHF/.test($('guestQRChannels').textContent)
       && $('guestQRSwitch').style.display === 'none',
       'QR of the page link shown with its channels: ' + window.__qrTexts[0] + ' | ' + $('guestQRLink').textContent + ' | ' + $('guestQRChannels').textContent);
    closeModal('guestEventQRModal');

    // Both ticked: the channel the event creates is offered first and
    // ticked; one request; the app QR first, the web QR one click away.
    window.__qrTexts = []; window.__guestEventBody = null;
    showCreateGuestEventModal(); await wait(200);
    $('guestEventName').value = 'Fa'; $('guestEventName').dispatchEvent(new Event('input'));
    $('guestEventWeb').checked = true; guestEventTypeChanged(); await wait(200);
    ok($('guestEventAppFields').style.display !== 'none' && $('guestEventIncidentFields').style.display !== 'none'
       && $('guestEventEventChRow').style.display !== 'none' && $('guestEventEventCh').checked
       && $('guestEventEventChName').textContent === 'Event channel: Fa (created with this event)',
       'both: the event channel listed first and ticked: ' + $('guestEventEventChName').textContent);
    $('guestEventName').value = 'Fair'; $('guestEventName').dispatchEvent(new Event('input'));
    ok($('guestEventEventChName').textContent === 'Event channel: Fair (created with this event)', 'the entry follows the name as it is typed');
    const agencyBoxes = [...document.querySelectorAll('#guestEventChannelList input[type="checkbox"]')];
    ok(agencyBoxes.every(b => !b.checked), "the agency's own channels unticked");
    $('guestEventEventCh').checked = false;
    createGuestEvent(); await wait(100);
    ok(!window.__guestEventBody && /at least one channel/.test($('guestEventError').textContent), 'event channel unticked and nothing else: refused in the page');
    $('guestEventEventCh').checked = true;
    document.querySelector('#guestEventAgencyList input[value="ems"]').checked = true;
    createGuestEvent(); await wait(300);
    geb = window.__guestEventBody || {};
    ok(geb.app === true && geb.web === true && geb.event_channel === true && JSON.stringify(geb.channels) === '[]' && !('agency_id' in geb)
       && JSON.stringify(geb.agencies) === '["ems"]' && 'channel' in geb && window.__guestEventBodies.length === 2,
       'both, the event channel only: one request, no agency needed: ' + JSON.stringify(geb));
    ok(/"password":"newapp"/.test(window.__qrTexts[0] || '') && $('guestQRAppDetails').style.display !== 'none'
       && /App guests: Fair/.test($('guestQRTitle').textContent) && $('guestQRSwitch').textContent === 'Show web QR',
       'both: the app QR first, labelled: ' + $('guestQRTitle').textContent + ' | ' + window.__qrTexts[0]);
    $('guestQRSwitch').click(); await wait(100);
    ok(window.__qrTexts[1] === location.origin + '/guest#newweb' && /Web browser guests: Fair/.test($('guestQRTitle').textContent)
       && $('guestQRChannels').textContent === 'Fair' && $('guestQRSwitch').textContent === 'Show app QR',
       'both: then the web QR, labelled: ' + $('guestQRTitle').textContent + ' | ' + window.__qrTexts[1] + ' | ' + $('guestQRChannels').textContent);
    closeModal('guestEventQRModal');

    // The list: an app event's QR as before; both QRs on an event with both.
    window.__qrTexts = [];
    const geRowOf = (name) => [...$('guest-events-table-body').querySelectorAll('tr')].find(r => r.textContent.includes(name));
    [...geRowOf('Parade').querySelectorAll('button')].find(b => /QR/.test(b.textContent)).click(); await wait(100);
    ok($('guestQRAppDetails').style.display !== 'none' && $('guestQRWebDetails').style.display === 'none'
       && /Guest: Parade/.test($('guestQRTitle').textContent) && $('guestQRSwitch').style.display === 'none'
       && /"password":"apptok"/.test(window.__qrTexts[0] || ''), 'app event QR as before: ' + window.__qrTexts[0]);
    closeModal('guestEventQRModal');
    const fair = geRowOf('Fair');
    const fairButtons = [...fair.querySelectorAll('button')].map(b => b.textContent.trim());
    ok(/Ch 60/.test(fair.textContent) && /Web: Fair, Ops/.test(fair.textContent) && /3 online/.test(fair.textContent)
       && fairButtons.includes('App QR') && fairButtons.includes('Web QR'), 'both: listed with two labelled QR buttons: ' + fairButtons.join(','));
    [...fair.querySelectorAll('button')].find(b => b.textContent.trim() === 'Web QR').click(); await wait(100);
    ok(window.__qrTexts[1] === location.origin + '/guest#bothweb' && $('guestQRWebDetails').style.display !== 'none', 'both: Web QR button: ' + window.__qrTexts[1]);
    [...fair.querySelectorAll('button')].find(b => b.textContent.trim() === 'App QR').click(); await wait(100);
    ok(/"password":"bothapp"/.test(window.__qrTexts[2] || '') && $('guestQRAppDetails').style.display !== 'none', 'both: App QR button: ' + window.__qrTexts[2]);
    closeModal('guestEventQRModal');
    window.QRCode = RealQR;

    // Directory sync: Approve all lists every waiting agency (names as
    // text, never HTML), with editable proposed IDs and a tick per row; a
    // refusal is shown on its row and the window stays open.
    navigateTo('directory-sync'); await wait(400);
    const aaBtn = $('dsync-approve-all-btn');
    ok(aaBtn && /Approve all \(3\)/.test(aaBtn.textContent), 'directory sync: Approve all shown for 3 waiting: ' + (aaBtn && aaBtn.textContent));
    aaBtn.click(); await wait(100);
    const aaRows = [...$('dsync-approve-all-rows').querySelectorAll('tr')];
    ok($('dsyncApproveAllModal').classList.contains('active') && aaRows.length === 3, 'approve all: window open with 3 rows: ' + aaRows.length);
    ok(aaRows[0].textContent.includes('County <b>Fire</b>') && aaRows[1].textContent.includes('<img src=x') && !$('dsyncApproveAllModal').querySelector('img, b')
       && !window.__xssDir, 'approve all: directory names shown as text, escaped');
    ok(aaRows[0].textContent.includes('12') && aaRows.map(r => r.querySelector('input[type=text]').value).join(',') === 'county-fire,img-src-x,rescue',
       'approve all: user counts and proposed IDs: ' + aaRows.map(r => r.querySelector('input[type=text]').value).join(','));
    aaRows[1].querySelector('input[type=checkbox]').click();
    aaRows[2].querySelector('input[type=text]').value = ' rescue ';
    $('dsync-approve-all-ok').click(); await wait(200);
    ok(JSON.stringify(window.__approveAll[0]) === '{"agencies":[{"directory_id":"dir-1","id":"county-fire"},{"directory_id":"dir-3","id":"rescue"}]}',
       'approve all: unticked row left out, IDs trimmed: ' + JSON.stringify(window.__approveAll[0]));
    const rowErr = aaRows[2].querySelector('.dsync-row-error');
    ok($('dsyncApproveAllModal').classList.contains('active') && !rowErr.hidden && rowErr.textContent.includes('<i>rescue</i>') && !rowErr.querySelector('i')
       && aaRows[0].querySelector('.dsync-row-error').hidden && /nothing was changed/.test($('dsync-approve-all-msg').textContent),
       'approve all: refusal shown on its row (as text), window stays open');
    aaRows[2].querySelector('input[type=text]').value = 'rescue-2';
    $('dsync-approve-all-ok').click(); await wait(300);
    ok(!$('dsyncApproveAllModal').classList.contains('active') && /2 agencies created/.test($('dsync-status-msg').textContent)
       && JSON.parse(JSON.stringify(window.__approveAll[1])).agencies[1].id === 'rescue-2', 'approve all: confirmed, window closed: ' + $('dsync-status-msg').textContent);

    // Directory sync settings: Phone callsigns (phone_callsign.go), shown as
    // the server has it and sent with the other settings.
    const pcs = $('dsync-phone-cs');
    ok(pcs && pcs.value === 'agency_name' && [...pcs.options].map(o => o.value).join(',') === 'login,agency_name' &&
       /ACFD-JSMITH/.test(pcs.options[1].textContent) && /Login name/.test(pcs.options[0].textContent),
       'directory sync: Phone callsigns select shows AGENCY-NAME: ' + (pcs && pcs.value));
    pcs.value = 'login';
    [...document.querySelectorAll('#dsync-settings-panel button')].find(b => b.textContent === 'Save settings').click(); await wait(300);
    ok(window.__dsyncSettings.length === 1 && window.__dsyncSettings[0].phone_callsigns === 'login',
       'directory sync: Phone callsigns sent with the settings: ' + JSON.stringify(window.__dsyncSettings[0]));
    // TAK Portal agency admins (tak_portal_admins.go): off as the server has
    // it, asked about when ticked, sent with the settings.
    ok(window.__dsyncSettings[0].takportal_agency_admins === false && !$('dsync-portal-admins').checked, 'TAK Portal agency admins: off is shown and sent as off');
    ok(/TAK Portal then decides who administers each synced agency/.test($('dsync-settings-panel').textContent), 'TAK Portal agency admins: explained');
    ok(/Linked, 2 agency admins in TAK Portal/.test($('dsync-agencies-panel').textContent), 'agency row counts its TAK Portal agency admins');
    const paConfirm = window.confirm; let paAsked = '';
    window.confirm = (m) => { paAsked = String(m); return false; };
    $('dsync-portal-admins').click();
    ok(/Let TAK Portal decide/.test(paAsked) && !$('dsync-portal-admins').checked, 'TAK Portal agency admins: asks first, Cancel leaves it off');
    window.confirm = () => true;
    $('dsync-portal-admins').click();
    window.__dsyncExtra = { takportal_agency_admins: true };
    [...document.querySelectorAll('#dsync-settings-panel button')].find(b => b.textContent === 'Save settings').click(); await wait(300);
    ok(window.__dsyncSettings.length === 2 && window.__dsyncSettings[1].takportal_agency_admins === true && $('dsync-portal-admins').checked
       && /have not been read yet/.test(($('dsync-portal-admins-note') || {}).textContent || ''), 'TAK Portal agency admins: sent as on, shown as on');
    window.confirm = paConfirm;

    // Setup invites (setup_invites.go): the pending row with Cancel, and the
    // Invite window (expiry choices within the server's maximum, the code
    // sent separately or in the link, copy / e-mail / text / print).
    navigateTo('users'); await wait(400);
    const invRow = () => [...document.querySelectorAll('#users-table-body tr')].find(r => /Bob/.test(r.textContent) && !/user-group-row/.test(r.className));
    const pend = invRow().querySelector('.invite-badge');
    ok(pend && /^Invite pending, expires in 5h$/.test(pend.textContent) && /Made by ch<b>ief<\/b>/.test(pend.title) && !invRow().querySelector('.invite-pending b'),
       'pending invite on the row, creator escaped: ' + (pend && pend.textContent));
    ok(!/Invite pending/.test([...document.querySelectorAll('#users-table-body tr')].filter(r => /carol/.test(r.textContent)).map(r => r.textContent).join('')),
       'no pending invite on a row without one');
    window.__inviteCalls = [];
    invRow().querySelector('.invite-cancel').click(); await wait(200);
    ok(window.__inviteCalls[0] === 'DELETE /api/users/bob/invite?agency=fire' && /cancelled/.test($('user-status').textContent),
       'Cancel sends DELETE: ' + window.__inviteCalls[0]);
    const invBtn = [...invRow().querySelectorAll('button')].find(b => b.textContent === 'Invite');
    ok(invBtn && [...invRow().querySelectorAll('button')].some(b => b.textContent === 'QR Code'), 'Invite button beside QR Code');
    ok(!/>Invite</.test([...document.querySelectorAll('#users-table-body tr')].filter(r => /desk/.test(r.textContent)).map(r => r.innerHTML).join('')),
       'no Invite button for a dispatch login');
    invBtn.click(); await wait(100);
    ok($('setupInviteModal').classList.contains('active') && $('setupInviteTitle').textContent === 'bob', 'Invite window opens for bob');
    const hourOpts = [...$('setupInviteHours').options].map(o => o.value).join(',');
    ok(hourOpts === '1,24,48' && $('setupInviteHours').value === '24', 'expiry choices within the 48 h maximum: ' + hourOpts);
    ok(setupInviteHourChoices(72).join(',') === '1,24,72' && setupInviteHourChoices(12).join(',') === '1,12' && setupInviteHourChoices(1).join(',') === '1',
       'expiry choices for other maximums');
    const decode = (link) => {
      const m = /\/setup#v1\.([A-Za-z0-9_-]+)$/.exec(link || '');
      if (!m) return null;
      let b = m[1].replace(/-/g, '+').replace(/_/g, '/'); while (b.length % 4) b += '=';
      return JSON.parse(new TextDecoder().decode(Uint8Array.from(atob(b), c => c.charCodeAt(0))));
    };
    // Sent separately: the link and messages carry no code.
    $('setupInviteSeparate').checked = true;
    window.__inviteCalls = [];
    createSetupInvite(); await wait(300);
    ok(window.__inviteCalls[0] === 'POST /api/users/bob/invite?agency=fire {"hours":24}', 'create posts the hours: ' + window.__inviteCalls[0]);
    ok($('setupInviteResult').style.display !== 'none' && $('setupInviteForm').style.display === 'none' && $('setupInviteCode').textContent === 'abcde-fgh23',
       'the code is shown once created');
    const sep = decode($('setupInviteLink').value);
    ok(sep && sep.username === 'bob' && sep.agency_id === 'fire' && sep.port === 5000 && sep.spk === 'ab'.repeat(32) && !('password' in sep) && typeof sep.server === 'string',
       'separate: the link has the QR fields, no code: ' + JSON.stringify(sep));
    const mail = $('setupInviteEmail').getAttribute('href'), sms = $('setupInviteText').getAttribute('href');
    ok(/^mailto:\?subject=MeshRelay%20phone%20setup&body=/.test(mail) && !/abcde-fgh23/.test(decodeURIComponent(mail)) && /separate message/.test(decodeURIComponent(mail)),
       'separate: e-mail without the code');
    ok(/^sms:\?&body=/.test(sms) && !/abcde-fgh23/.test(decodeURIComponent(sms)), 'separate: text without the code');
    copySetupInvite('code'); await wait(50);
    copySetupInvite('link'); await wait(50);
    ok(window.__copied[0] === 'abcde-fgh23' && window.__copied[1] === $('setupInviteLink').value && $('setupInviteCopied').textContent === 'Link copied.',
       'copy code and link: ' + window.__copied.join(' | '));
    printSetupSheet(); await wait(50);
    ok(window.__printed === 1 && $('setupSheetCode').textContent === 'abcde-fgh23' && $('setupSheetUser').textContent === 'bob' && $('setupSheetAgency').textContent === 'fire'
       && $('setupSheetExpiry').textContent !== '', 'print: the sheet carries server, user, code and expiry');
    closeSetupInvite();
    ok(!$('setupInviteModal').classList.contains('active') && $('setupInviteCode').textContent === '' && $('setupInviteLink').value === '' && $('setupSheetCode').textContent === '',
       'closing clears the code from the page');
    // With the code in the link.
    showSetupInvite('bob', 'fire'); await wait(50);
    ok(!$('setupInviteSeparate').checked && $('setupInviteForm').style.display === '', 'the window starts over');
    $('setupInviteHours').value = '1';
    createSetupInvite(); await wait(300);
    const withCode = decode($('setupInviteLink').value);
    ok(window.__inviteCalls[1] === 'POST /api/users/bob/invite?agency=fire {"hours":1}' && withCode && withCode.password === 'abcde-fgh23',
       'with the code: the link carries it: ' + JSON.stringify(withCode));
    ok(/abcde-fgh23/.test(decodeURIComponent($('setupInviteEmail').getAttribute('href'))) && /abcde-fgh23/.test(decodeURIComponent($('setupInviteText').getAttribute('href'))),
       'with the code: e-mail and text carry it');
    closeSetupInvite();

    // Phone callsigns on the Users page (phone_callsign.go): the offered
    // callsign under the directory callsign, or why there is none; text
    // from the server escaped; the same in Edit.
    window.__phoneCsUsers = true; fetchUsers(); await wait(300);
    const dirRow = (name) => [...document.querySelectorAll('#users-table-body tr')].find(r => r.textContent.includes(name) && !/user-group-row/.test(r.className));
    const jsRow = dirRow('jsmithacfd'), jdRow = dirRow('jdoeacfd');
    const jsLine = jsRow && jsRow.querySelector('.phone-callsign'), jdLine = jdRow && jdRow.querySelector('.phone-callsign');
    ok(jsLine && jsLine.textContent === 'Phone callsign: ACFD-JSMITH' && jsLine.parentElement.textContent.startsWith('E<b>5</b>')
       && !jsLine.parentElement.querySelector('b'),
       'Users page: phone callsign under the directory callsign: ' + (jsLine && jsLine.textContent));
    ok(jdLine && jdLine.textContent === 'Phone callsign: login name (same as <b>another</b> account)' && !jdLine.querySelector('b'),
       'Users page: no phone callsign, reason shown as text: ' + (jdLine && jdLine.textContent));
    ok(!dirRow('gw1').querySelector('.phone-callsign'), 'Users page: no phone callsign line for an account the directory does not manage');
    showEditUser('jsmithacfd', 'fire'); await wait(100);
    ok($('editPhoneCallsign').style.display !== 'none' && $('editPhoneCallsign').value === 'Phone callsign: ACFD-JSMITH' && $('editPhoneCallsign').readOnly,
       'Edit: phone callsign shown read-only: ' + $('editPhoneCallsign').value);
    closeModal('editUserModal');
    showEditUser('gw1', 'fire'); await wait(100);
    ok($('editPhoneCallsign').style.display === 'none' && $('editPhoneCallsign').value === '', 'Edit: no phone callsign for a local account');
    // A custom callsign (custom_callsign.go), on a directory account too.
    ok($('editCallsignMode').value === 'auto' && $('editCallsign').style.display === 'none' && $('editCallsignBox').style.display === '', 'Edit: callsign Automatic');
    closeModal('editUserModal');
    window.__csPosts = [];
    showEditUser('jsmithacfd', 'fire'); await wait(100);
    ok(!$('editCallsignMode').disabled && /Automatic: ACFD-JSMITH/.test($('editCallsignHint').textContent), 'Edit: automatic callsign named: ' + $('editCallsignHint').textContent);
    $('editCallsignMode').value = 'custom'; editCallsignModeChanged();
    saveUserEdits(); await wait(50);
    ok(window.__csPosts.length === 0 && /Type a callsign/.test($('editCallsignHint').textContent), 'Edit: an empty custom callsign is not sent');
    $('editCallsign').value = 'taken'; saveUserEdits(); await wait(150);
    ok($('editUserModal').classList.contains('active') && /already <b>another<\/b>/.test($('editCallsignHint').textContent) && !$('editCallsignHint').querySelector('b'),
       'Edit: a refused callsign keeps the dialog open with the reason');
    $('editCallsign').value = ' medic-1 '; saveUserEdits(); await wait(200);
    const csSaved = window.__csPosts[window.__csPosts.length - 1];
    ok(!$('editUserModal').classList.contains('active') && csSaved.callsign === 'MEDIC-1' && csSaved.username === 'jsmithacfd' && csSaved.agency_id === 'fire' && csSaved.preview === false,
       'Edit: callsign saved: ' + JSON.stringify(csSaved));
    window.__phoneCsUsers = false; fetchUsers(); await wait(300);

    // The create window at this (laptop) size.
    await guestWindowSize('laptop');

    // Settings tabs as an agency admin (last: applyRoleUI hides super-admin
    // parts for good). The Server tab, whose panels are all hidden for the
    // role, goes; the remembered Server tab falls back to the first one left.
    navigateTo('settings'); await wait(200);
    stab('server').click();
    const roleBefore = currentRole;
    currentRole = 'agency_admin'; applyRoleUI();
    navigateTo('settings'); await wait(300);
    ok(!$('settings-tabs').hidden && shownTabs() === 'talk,phones,tak', 'agency admin: Settings tabs ' + shownTabs());
    ok(!sgroup('talk').hidden && sgroup('server').hidden && inView('recording-status') && !inView('transcription-status-msg'),
       'agency admin: falls back to the first tab left; Transcription not shown');
    ok(!inView('migration-status') && !inView('capacity-status') && !inView('current-version'), 'agency admin: server-only panels not shown');
    ok(inView('floor-control-status') && !$('floor-control-agency').closest('.settings-row').offsetParent, 'agency admin: Talk Floor Control shown, without the agency picker');
    stab('tak').click(); await wait(20);
    ok(inView('tak-status-msg') && !inView('takm-status-msg'), 'agency admin: TAK tab without the Master TAK Server panel');
    // A role that leaves a single group: no tab bar, that group shown.
    ['self-enroll-status', 'guest-invites-status', 'tak-status-msg'].forEach(id => { $(id).closest('.panel').style.display = 'none'; });
    settingsApplyTabs();
    ok($('settings-tabs').hidden && !sgroup('talk').hidden, 'one group left: tab bar hidden, that group shown');

    // The agency switcher: only with two agencies or more.
    const swBox = $('agency-switch'), swSel = $('agency-switch-select'), swErr = $('agency-switch-error');
    ok(swBox.hidden && !swBox.offsetParent, 'agency switcher: not shown to a super admin');
    currentAgencyId = 'fire';
    showAgencySwitch(undefined);
    ok(swBox.hidden, 'agency switcher: not shown with one agency');
    const two = [{ id: 'ems', name: 'EMS <b>x</b>' }, { id: 'fire', name: 'Fire Dept' }];
    window.__agencySession = { role: 'agency_admin', agency_id: 'fire', agencies: two };
    showAgencySwitch(two);
    ok(!swBox.hidden && swBox.offsetParent && swSel.value === 'fire' && swSel.options.length === 2 && swSel.options[0].textContent === 'EMS <b>x</b> (ems)'
       && !swSel.querySelector('b'), 'agency switcher: shows the agency worked in, names escaped');
    let loads = 0;
    const realLoad = loadForNewAgency;
    loadForNewAgency = () => { loads++; };
    window.__agencyRefuse = true;
    swSel.value = 'ems'; swSel.dispatchEvent(new Event('change')); await wait(300);
    ok(loads === 0 && swSel.value === 'fire' && !swSel.disabled && !swErr.hidden && /<b>that<\/b>/.test(swErr.textContent) && !swErr.querySelector('b'),
       'agency switcher: a refusal is shown and the choice goes back: ' + swErr.textContent);
    window.__agencyRefuse = false;
    swSel.value = 'ems'; swSel.dispatchEvent(new Event('change')); await wait(300);
    const post = window.__agencyPosts[window.__agencyPosts.length - 1];
    ok(loads === 1 && window.__agencyPosts.length === 2 && post.body.agency === 'ems' && Object.keys(post.body).length === 1 && post.page === 'fire',
       'agency switcher: posts the agency, names its own page, loads again');
    ok(/^done /.test(localStorage.getItem('meshrelay_agency_switch')), 'agency switcher: other tabs are told');
    // Another tab switched: this page loads again.
    agencySwitchUntil = 0; swSel.disabled = false; loads = 0;
    window.__agencySession = { role: 'agency_admin', agency_id: 'ems', agencies: two };
    window.dispatchEvent(new StorageEvent('storage', { key: 'meshrelay_agency_switch', newValue: 'done 1' })); await wait(200);
    ok(loads === 1, 'agency switcher: a switch in another tab loads this page again');
    // One agency lost: the control goes.
    window.__agencySession = { role: 'agency_admin', agency_id: 'fire' };
    await refreshAgencySwitch();
    ok(loads === 1 && swBox.hidden, 'agency switcher: gone when one agency is left');
    loadForNewAgency = realLoad; clearInterval(agencySwitchTimer);
    currentAgencyId = ''; window.__agencySession = null;
    currentRole = roleBefore;

    // Every JSON body the dashboard sent above was labelled application/json.
    ok(window.__ctViolations.length === 0, 'JSON bodies sent as application/json: ' + window.__ctViolations.join(' | '));
    ok(window.__errors.length === 0, 'no script errors: ' + window.__errors.join(' | '));
  }
  run().catch(e => { ok(false, 'harness threw: ' + e.message); }).finally(() => {
    const pre = document.createElement('pre');
    pre.textContent = '===RESULT===\n' + out.join('\n') + '\n' + (fail ? fail + ' FAILED' : 'ALL PASSED') + '\n===END===';
    document.body.appendChild(pre);
  });
})();
