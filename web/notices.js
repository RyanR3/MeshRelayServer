// Security notices for super admins (security_notices.go): one banner per
// notice at the top of every page, for as long as the server reports it.
// Other roles get 403 from the API and see nothing. Admins of an agency
// also see the self-service phone page's notice and the setup invites'
// notice for their agency (/api/self-enroll/notices, self_enroll.go).
(function () {
    // Paths shown in a notice's list at most (the rest are counted).
    const MAX_PATHS = 50;
    // The self-service notices, shown after the security notices (kept when
    // an action re-renders those alone).
    let enrollNotices = [];

    function render(notices, message) {
        notices = (notices || []).concat(enrollNotices);
        let box = document.getElementById('security-notices');
        const main = document.querySelector('main.main-content');
        if (!main) return;
        if (!box) {
            box = document.createElement('div');
            box.id = 'security-notices';
            main.insertBefore(box, main.firstChild);
        }
        box.textContent = '';
        if (message) {
            // A short result line (after Delete or Check again).
            const done = document.createElement('div');
            done.className = 'update-banner';
            done.dataset.notice = 'result';
            const msg = document.createElement('div');
            msg.className = 'update-banner-text';
            msg.textContent = message;
            done.appendChild(msg);
            box.appendChild(done);
        }
        (notices || []).forEach(n => {
            const banner = document.createElement('div');
            banner.className = 'update-banner';
            banner.dataset.notice = n.id;
            const content = document.createElement('div');
            content.className = 'update-banner-content';
            const icon = document.createElement('div');
            icon.className = 'update-banner-icon';
            icon.textContent = '⚠';
            const text = document.createElement('div');
            text.className = 'update-banner-text';
            const title = document.createElement('strong');
            title.textContent = n.title;
            const body = document.createElement('span');
            body.textContent = n.text;
            text.appendChild(title);
            text.appendChild(body);
            if (Array.isArray(n.paths) && n.paths.length) {
                // One path per line, as text (a file name is never markup).
                const list = document.createElement('div');
                list.className = 'notice-paths';
                list.style.maxHeight = '12em';
                list.style.overflowY = 'auto';
                list.style.fontFamily = 'monospace';
                list.style.marginTop = '0.5em';
                n.paths.slice(0, MAX_PATHS).forEach(p => {
                    const line = document.createElement('div');
                    line.textContent = p;
                    list.appendChild(line);
                });
                if (n.paths.length > MAX_PATHS) {
                    const more = document.createElement('div');
                    more.textContent = 'and ' + (n.paths.length - MAX_PATHS) + ' more';
                    list.appendChild(more);
                }
                text.appendChild(list);
            }
            content.appendChild(icon);
            content.appendChild(text);
            if (n.action === 'delete_old_credentials') {
                const btn = document.createElement('button');
                btn.className = 'btn-primary';
                btn.textContent = 'Delete these files';
                btn.addEventListener('click', () => deleteOldCredentials(btn));
                content.appendChild(btn);
            }
            if (n.action === 'rescan_old_credentials') {
                const btn = document.createElement('button');
                btn.className = 'btn-primary';
                btn.textContent = 'Check again';
                btn.addEventListener('click', () => rescanOldCredentials(btn));
                content.appendChild(btn);
            }
            if (n.action === 'replace_damaged_file') {
                const btn = document.createElement('button');
                btn.className = 'btn-primary';
                btn.textContent = 'Allow replacing it';
                btn.addEventListener('click', () => replaceDamaged(btn, n.file, n.confirm));
                content.appendChild(btn);
            }
            if (n.action === 'tak_pin_review') {
                const ok = document.createElement('button');
                ok.className = 'btn-primary';
                ok.textContent = 'This is expected';
                ok.addEventListener('click', () => reviewTakPin(ok, n, 'ok'));
                content.appendChild(ok);
                const no = document.createElement('button');
                no.className = 'btn-primary';
                no.textContent = 'This was not me';
                no.addEventListener('click', () => {
                    if (!confirm('Clear the pinned key and turn this TAK link off? Turn it on again once you have checked the TAK server and the network path to it.')) return;
                    reviewTakPin(no, n, 'not_me');
                });
                content.appendChild(no);
            }
            if (n.action === 'dismiss_self_enroll') {
                const btn = document.createElement('button');
                btn.className = 'btn-primary';
                btn.textContent = 'Dismiss';
                btn.addEventListener('click', () => dismissSelfEnroll(btn, n.id));
                content.appendChild(btn);
            }
            if (n.action === 'show_dsync_skipped' && window.dirSyncShowSkipped) {
                const btn = document.createElement('button');
                btn.className = 'btn-primary';
                btn.textContent = 'Show the list';
                btn.addEventListener('click', () => window.dirSyncShowSkipped('skipped'));
                content.appendChild(btn);
            }
            if (n.action === 'accept_new_identity') {
                const btn = document.createElement('button');
                btn.className = 'btn-primary';
                btn.textContent = 'Accept a new identity';
                btn.addEventListener('click', () => acceptIdentity(btn, n.confirm));
                content.appendChild(btn);
            }
            banner.appendChild(content);
            box.appendChild(banner);
        });
    }

    function getNotices(url) {
        return fetch(url, { credentials: 'same-origin' })
            .then(r => (r.ok ? r.json() : null))
            .then(d => (d && Array.isArray(d.notices) ? d.notices : []))
            .catch(() => []);
    }

    function load() {
        Promise.all([getNotices('/api/security-notices'), getNotices('/api/self-enroll/notices')])
            .then(([security, enroll]) => {
                enrollNotices = enroll;
                render(security);
            });
    }

    // Dismisses the entries of one notice: the self-service page's, or the
    // setup invites' (self_enroll.go, setup_invites.go).
    function dismissSelfEnroll(btn, id) {
        btn.disabled = true;
        fetch('/api/self-enroll/notices/dismiss', {
            method: 'POST',
            credentials: 'same-origin',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ id: id || '' })
        })
            .then(r => r.json())
            .then(d => {
                if (d.error) alert('Not dismissed: ' + d.error);
                load();
            })
            .catch(() => { btn.disabled = false; });
    }

    function deleteOldCredentials(btn) {
        if (!confirm('Delete the old credential files now? Check first that phones and dashboard logins work: the files are the only way back to the stored values from before the upgrade.')) return;
        btn.disabled = true;
        fetch('/api/security-notices/old-credentials/delete', {
            method: 'POST',
            credentials: 'same-origin',
            headers: { 'Content-Type': 'application/json' },
            body: '{}'
        })
            .then(r => r.json())
            .then(d => {
                const n = (d.deleted || []).length;
                let msg = 'Deleted ' + n + ' file(s).';
                if (d.error) msg += ' Not all files could be deleted: ' + d.error;
                if (Array.isArray(d.notices)) render(d.notices, msg);
                else { alert(msg); load(); }
            })
            .catch(() => { btn.disabled = false; });
    }

    // Check again: the server scans the data folder for copies now.
    function rescanOldCredentials(btn) {
        btn.disabled = true;
        fetch('/api/security-notices/old-credentials/rescan', {
            method: 'POST',
            credentials: 'same-origin',
            headers: { 'Content-Type': 'application/json' },
            body: '{}'
        })
            .then(r => r.json())
            .then(d => {
                if (d.error) {
                    alert('Not checked: ' + d.error);
                    btn.disabled = false;
                    return;
                }
                const msg = d.found
                    ? 'Checked again: ' + d.found + ' file(s) still hold old sign-in values.'
                    : 'Checked again: no other files hold old sign-in values.';
                render(d.notices, msg);
            })
            .catch(() => { btn.disabled = false; });
    }

    // The dashboard form of the accept-new-identity-key file: only after a
    // typed confirmation (checked again by the server, which logs who did it).
    function acceptIdentity(btn, phrase) {
        const typed = prompt('Accepting a new server identity cannot be undone from here. Every phone password made for the old key stops ' +
            'working and must be set again, and every QR-enrolled phone must be enrolled again. If you still have the old key file, restore ' +
            'it instead and restart the server.\n\nType ' + phrase + ' to confirm.');
        if (typed === null) return;
        btn.disabled = true;
        fetch('/api/security-notices/identity/accept', {
            method: 'POST',
            credentials: 'same-origin',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ confirm: typed.trim() })
        })
            .then(r => r.json())
            .then(d => {
                if (d.error) alert('Not accepted: ' + d.error);
                else alert('New identity accepted. Fingerprint: ' + d.fingerprint);
                load();
            })
            .catch(() => { btn.disabled = false; });
    }

    function replaceDamaged(btn, file, phrase) {
        const typed = prompt('The server will write over the damaged file with what it has loaded (a copy of the damaged file stays next to it). ' +
            'If you have a good backup, restore it instead and restart the server.\n\nType ' + phrase + ' to confirm.');
        if (typed === null) return;
        btn.disabled = true;
        fetch('/api/security-notices/damaged-file/replace', {
            method: 'POST',
            credentials: 'same-origin',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ file: file, confirm: typed.trim() })
        })
            .then(r => r.json())
            .then(d => {
                if (d.error) alert('Not changed: ' + d.error);
                load();
            })
            .catch(() => { btn.disabled = false; });
    }

    function reviewTakPin(btn, n, action) {
        btn.disabled = true;
        fetch('/api/security-notices/tak-pin', {
            method: 'POST',
            credentials: 'same-origin',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ link: n.link, key: n.key, action: action })
        })
            .then(r => r.json())
            .then(d => {
                if (d.error) alert('Not changed: ' + d.error);
                load();
            })
            .catch(() => { btn.disabled = false; });
    }

    document.addEventListener('DOMContentLoaded', load);
})();
