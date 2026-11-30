(function () {
  const out = []; let fail = 0;
  const ok = (cond, name) => { out.push((cond ? 'PASS ' : 'FAIL ') + name); if (!cond) fail++; };
  const $ = (id) => document.getElementById(id);
  const wait = (ms) => new Promise(r => setTimeout(r, ms));
  const status = () => ($('migration-status').textContent || '');
  async function run() {
    await wait(400);
    // Every page opens without a script error.
    document.querySelectorAll('.nav-item[data-page]').forEach(n => { try { navigateTo(n.dataset.page); } catch (e) { window.__errors.push(n.dataset.page + ': ' + e.message); } });
    await wait(300);
    navigateTo('settings');
    await wait(300);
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
    ok($('takm-host').value === 'tak.example.org' && /Connected/.test($('takm-state').textContent), 'master panel filled');
    ok(/Fire <b>Dept<\/b>/.test($('takm-sharing').textContent) && !document.querySelector('#takm-sharing b') &&
       /same server/.test($('takm-sharing').textContent) && /EMS/.test($('takm-sharing').textContent), 'sharing list, escaped: ' + $('takm-sharing').textContent);
    ok(/home agency/.test($('takm-sharing').textContent), 'home agency marked in the sharing list');
    ok($('takm-home-row').style.display !== 'none' && $('takm-home').value === 'fire' && $('takm-home').options.length === 2 &&
       /Fire <b>Dept<\/b>/.test($('takm-home').options[1].textContent) && /not chosen yet/.test($('takm-home-state').textContent), 'home selector: ' + $('takm-home-state').textContent);
    $('takm-home').value = 'ems'; saveTakMasterHome(); await wait(200);
    ok(window.__homeBody && window.__homeBody.agency_id === 'ems' && $('takm-home').value === 'ems' && /In effect: EMS$/.test($('takm-home-state').textContent), 'home PUT: ' + JSON.stringify(window.__homeBody));
    $('takm-password').value = 'pw-not-kept'; saveTakMaster(); await wait(200);
    ok(window.__takMasterBody && window.__takMasterBody.host === 'tak.example.org' && window.__takMasterBody.password === 'pw-not-kept' &&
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

    // Shared channels, server admin.
    navigateTo('shared-channels'); await wait(300);
    const dCards = () => document.querySelectorAll('#dir-list .ma-patch-card');
    ok(dCards().length === 2 && document.getElementById('dir-count').textContent === '2', 'shared channels listed: ' + dCards().length);
    ok(document.getElementById('dir-list').innerHTML.indexOf('<b>1</b>') < 0, 'shared channel name escaped');
    const dBox = (id) => document.querySelector('#dir-list .lmr-tx[data-bridge="' + id + '"][data-dir]');
    ok(dBox('d1').querySelector('.lmr-tx-policy').value === 'none' && /Who can talk/.test(dBox('d1').textContent), 'listen-only shared channel shows Nobody');
    ok(dBox('d2').querySelector('.lmr-tx-policy').value === 'everyone' && dBox('d2').querySelector('.lmr-tx-share-all').checked,
       'open shared channel: everyone + every agency');
    ok(/same name as another channel/.test(dCards()[1].textContent), 'duplicate name warned');
    window.__dirBodies = [];
    const dSel = dBox('d1').querySelector('.lmr-tx-policy');
    dSel.value = 'everyone'; lmrTxPolicyChanged(dSel); await wait(300);
    ok(/PUT \/api\/dir-channels\/d1\/transmit \{"tx_policy":"everyone"\}/.test(window.__dirBodies.join(' | ')), 'shared channel talk PUT: ' + window.__dirBodies.join(' | '));
    const dShare = dBox('d1').querySelector('.lmr-tx-share-all');
    dShare.checked = true; lmrTxShareAll(dShare); await wait(300);
    ok(/d1\/transmit \{"share_all":true\}/.test(window.__dirBodies.join(' | ')), 'share-all allowed with everyone talking on a shared channel');
    document.getElementById('dir-search').value = 'south'; renderDirChannels();
    ok(dCards().length === 1, 'search narrows the list');
    document.getElementById('dir-search').value = '';
    window.__dirBodies = [];
    document.getElementById('dir-new-owner').value = 'fire';
    document.getElementById('dir-bulk-lines').value = 'A, North\nB';
    dirCreate(true); await wait(300);
    ok(/POST \/api\/dir-channels\/bulk .*"lines":"A, North\\nB"/.test(window.__dirBodies.join(' | ')) && /"owner_agency_id":"fire"/.test(window.__dirBodies.join(' | ')),
       'bulk create body: ' + window.__dirBodies.join(' | '));

    // Map markers on shared channels: the owner's card, the server admin's panel.
    await wait(300);
    const mBox = (i) => dCards()[i].querySelector('.lmr-atak[data-kind="dir"]');
    ok(mBox(0) && mBox(0).querySelector('.lmr-atak-on').checked && mBox(0).querySelector('.lmr-atak-lat').value === '39.8283'
       && /Show on map/.test(mBox(0).textContent) && /even people whose agency cannot use the channel/.test(mBox(0).textContent),
       'shared channel card: map switch, position and the disclosure warning');
    ok(/Marker on\. Agencies: 2 on their own TAK server, 1 through the master TAK server, 3 not sent/.test(mBox(0).textContent),
       'super admin map delivery counts: ' + (mBox(0) && mBox(0).textContent.replace(/\s+/g, ' ')));
    ok(mBox(1) && !mBox(1).querySelector('.lmr-atak-on').checked && /Off: no marker is sent/.test(mBox(1).textContent), 'channel without a marker: off');
    window.__dirBodies = [];
    mBox(1).querySelector('.lmr-atak-on').checked = true; lmrAtakSave(mBox(1).querySelector('.lmr-atak-on')); await wait(100);
    ok(window.__dirBodies.length === 0 && !mBox(1).querySelector('.lmr-atak-on').checked, 'switching on without a position refused in the page');
    mBox(1).querySelector('.lmr-atak-lat').value = '40.5'; mBox(1).querySelector('.lmr-atak-lon').value = '-97.25';
    lmrAtakDraft(mBox(1).querySelector('.lmr-atak-lat'));
    mBox(1).querySelector('.lmr-atak-on').checked = true; lmrAtakSave(mBox(1).querySelector('.lmr-atak-on')); await wait(300);
    ok(/PUT \/api\/dir-channels\/d2\/map \{"show_on_map":true,"lat":40\.5,"lon":-97\.25\}/.test(window.__dirBodies.join(' | ')), 'map PUT body: ' + window.__dirBodies.join(' | '));
    document.getElementById('dir-map-bulk-lines').value = '25000, 39.1, -98.2';
    dirMapBulk(); await wait(300);
    ok(/POST \/api\/dir-channels\/map-bulk \{"lines":"25000, 39.1, -98.2"\}/.test(window.__dirBodies.join(' | ')), 'map bulk body');
    const hint = document.getElementById('dir-map-hint').textContent;
    ok(/2101 channel markers are switched on, more than this server allows \(2000/.test(hint) && /consider area markers/.test(hint), 'cap and many-markers hint: ' + hint);
    ok(document.getElementById('dir-map-mode').value === 'channels', 'marker mode shown');
    const aRows = document.querySelectorAll('#dir-areas .dir-area-row');
    ok(aRows.length === 2 && !window.__xss3 && aRows[0].querySelector('.ma-patch-remove') && !aRows[1].querySelector('.ma-patch-remove'),
       'area rows listed, names escaped, remove only for records');
    window.__dirBodies = [];
    aRows[1].querySelector('.dir-area-lat').value = '40'; aRows[1].querySelector('.dir-area-lon').value = '-75';
    aRows[1].querySelector('.dir-area-on').checked = true; dirAreaSave(aRows[1].querySelector('.btn-secondary')); await wait(300);
    ok(/POST \/api\/dir-areas \{"name":"South <img src=x onerror=window.__xss3=1>","lat":40,"lon":-75,"show_on_map":true\}/.test(window.__dirBodies.join(' | ')),
       'area save body: ' + window.__dirBodies.join(' | '));
    const modeSel = document.getElementById('dir-map-mode'); modeSel.value = 'areas'; dirMapMode(modeSel); await wait(300);
    ok(/PUT \/api\/dir-channels\/map-settings \{"marker_mode":"areas"\}/.test(window.__dirBodies.join(' | ')), 'mode PUT');
    document.getElementById('dir-area-bulk-lines').value = 'Example County, 39.83, -98.58';
    dirAreaBulk(); await wait(300);
    ok(/POST \/api\/dir-areas\/bulk \{"lines":"Example County, 39.83, -98.58"\}/.test(window.__dirBodies.join(' | ')), 'area bulk body');

    // Channel images on shared channels: the owner's card has the control.
    const dImg = dCards()[0].querySelector('.chimg img');
    ok(dImg && dImg.getAttribute('src') === '/api/channel-image/ffeeddccbbaa99887766554433221100' && dImg.getAttribute('width') === '28'
       && dCards()[0].querySelector('.chimg .btn-action'), 'shared channel card: thumbnail and Upload');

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
    window.__dir = window.__dir.slice(0, 2);

    ok(window.__errors.length === 0, 'no script errors: ' + window.__errors.join(' | '));
  }
  run().catch(e => { ok(false, 'harness threw: ' + e.message); }).finally(() => {
    const pre = document.createElement('pre');
    pre.textContent = '===RESULT===\n' + out.join('\n') + '\n' + (fail ? fail + ' FAILED' : 'ALL PASSED') + '\n===END===';
    document.body.appendChild(pre);
  });
})();
