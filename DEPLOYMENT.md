# MeshRelay Server - Deployment Guide

`sudo ./install.sh` (README.md, "Quick Install") does all of this on Ubuntu or
Debian and is the recommended way. The steps below are the manual equivalent.
Before the server is used for real, work through the **hardening checklist**
at the end of this page.

## Step 1: Copy Files to Server

From your Mac, copy the entire PTTServer directory to your Ubuntu server:

```bash
# Replace with your server details
scp -r /path/to/PTTServer user@your-ubuntu-server:/home/user/
```

## Step 2: Install Go on Ubuntu Server

`sudo ./install.sh` (see README.md) installs a suitable Go by itself and does the
remaining steps. By hand: install at least the Go version on the `toolchain` line of
`go.mod` from https://go.dev/dl/ (distribution packages such as `golang-go` on Ubuntu 22.04
or Debian 12 are too old), then:

```bash
ssh user@your-ubuntu-server

# Verify installation
go version
```

## Step 3: Build the Server

```bash
cd PTTServer

# Run the build script
./build.sh

# Or build manually (go.mod and go.sum exactly as committed)
GOFLAGS=-mod=readonly go mod download
GOFLAGS=-mod=readonly CGO_ENABLED=0 go build -trimpath -buildvcs=false -o ptt-server .
```

## Step 4: Test the Server

Run the server to make sure it works:

```bash
./ptt-server
```

You should see:
```
=== PTT Server Starting ===
PTT Port: 5000
Web GUI: http://localhost:8080
Max Clients: 1000
Max Channels: 100
PTT server listening on UDP port 5000
Web GUI server starting on http://localhost:8080
```

Press `Ctrl+C` to stop it.

## Step 5: Set Up as a System Service

Create the systemd service file:

```bash
sudo nano /etc/systemd/system/ptt-server.service
```

Paste this content (update paths if needed):

```ini
[Unit]
Description=PTT Relay Server
After=network.target

[Service]
Type=simple
User=ptt
WorkingDirectory=/opt/MeshRelayServer
ExecStart=/opt/MeshRelayServer/ptt-server
LimitCORE=0
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

Run it as a dedicated system user with no login and no sudo
(`sudo useradd --system --no-create-home --shell /usr/sbin/nologin ptt`), never
as your own account or one with sudo, and adjust the paths to your folder.

The server keeps its data files (`config.json`, `users.json`,
`web_admins.json`, `agencies.json`, `server_identity.key`, `tls/`,
`recordings/`, ...) in its working folder, so the service user must be able to
write there and must own those files, readable by it only:

```bash
sudo chgrp ptt /opt/MeshRelayServer && sudo chmod g+rwx,+t /opt/MeshRelayServer
cd /opt/MeshRelayServer
for f in config.json users.json web_admins.json agencies.json server_identity.key; do
  [ -f "$f" ] && [ ! -L "$f" ] && sudo chown ptt:ptt "$f" && sudo chmod 600 "$f"
done
```

When you move or restore a server, put `server_identity.key` and `users.json`
back **together, from the same backup, before the first start** (see "Files
and backups" below).

Enable and start the service:

```bash
sudo systemctl daemon-reload
sudo systemctl enable ptt-server
sudo systemctl start ptt-server
```

Check status:

```bash
sudo systemctl status ptt-server
```

View logs:

```bash
journalctl -u ptt-server -f
```

## Step 6: Configure Firewall

Open UDP 5000 to everyone (phones) and the dashboard to your own networks only:

```bash
# If using UFW
sudo ufw allow 5000/udp comment 'PTT Server'
sudo ufw allow from 192.168.0.0/16 to any port 8080 proto tcp comment 'PTT Dashboard (LAN)'

# If using iptables
sudo iptables -A INPUT -p udp --dport 5000 -j ACCEPT
sudo iptables -A INPUT -p tcp -s 192.168.0.0/16 --dport 8080 -j ACCEPT
sudo iptables-save | sudo tee /etc/iptables/rules.v4
```

Never port-forward the dashboard to the internet; use a VPN or an address
allow-list. [docs/HARDENING.md](docs/HARDENING.md) has rules with a per-source
UDP rate limit and the full operator checklist.

## Step 7: Access the Dashboard

From your web browser, navigate to:

```
https://YOUR_SERVER_IP:8080
```

(`http://` if you did not turn on HTTPS; a new `install.sh` install uses the
server's own self-signed certificate: compare the fingerprint it printed with
the one your browser shows.) You should see the PTT Server dashboard!

## Troubleshooting

### Server won't start

Check logs:
```bash
journalctl -u ptt-server -n 50
```

### Can't access dashboard

1. Check if service is running: `sudo systemctl status ptt-server`
2. Check if port is open: `sudo ufw status`
3. Try accessing from server itself: `curl http://localhost:8080`

### Firewall issues

Check if ports are open:
```bash
sudo netstat -tulpn | grep 5000
sudo netstat -tulpn | grep 8080
```

## Server Management Commands

```bash
# Start server
sudo systemctl start ptt-server

# Stop server
sudo systemctl stop ptt-server

# Restart server
sudo systemctl restart ptt-server

# View status
sudo systemctl status ptt-server

# View logs (live)
journalctl -u ptt-server -f

# View last 100 log lines
journalctl -u ptt-server -n 100
```

## Hardening checklist (for the agency's IT department)

Paths assume the `install.sh` layout: install folder `/opt/MeshRelayServer`,
service `ptt-server`, service user `ptt`. [docs/HARDENING.md](docs/HARDENING.md)
has the firewall rules and the systemd sandbox in full.

### What the server is, and what it can read

- MeshRelay encrypts the traffic between each phone and the server. It is
  **not end-to-end encrypted**: the server decrypts every packet, and it can
  hear, record and transcribe all audio and read all text messages.
- Recordings (`recordings/`) and transcripts are stored as plain files on the
  server's disk (owner-only, `0600` in `0700` folders). Anyone with root on the
  server, or a copy of its disk or backups, can play them. Set the recording
  retention (`recording_retention_days`, default 30) to what your policy needs
  and no longer, and use full-disk encryption if the machine or its cloud
  volume could be taken.

### Right after installing or upgrading

1. Check that phones and dashboard logins work. After an upgrade from v4.14.0
   or older, the server keeps the old sign-in values in
   `users.json.before-verifiers-*` and `web_admins.json.before-verifiers-*`;
   **each value in them still signs in as its account**. Super admins see a
   notice on the dashboard with a "Delete these files" button (it deletes
   every file of those two name patterns in the data folder, whatever it
   holds: keep nothing else under such a name); the log warns at
   every start; the server deletes them by itself 14 days after the upgrade
   (`old_credential_files_delete_days`, 0 = never) once phones have signed in.
   Also delete every copy of them in your backups, and any older copy of
   `users.json` or `.mrusers` export from before the upgrade. The same notice
   lists user-import backups that still hold old values (deletable there) and
   names other files in the data folder that hold them (`.bak`, renamed or
   sub-folder copies) for you to delete. If one may have left the server, set
   new passwords and issue new QR codes.
2. Read every notice the dashboard shows super admins at the top of the
   page: a missing or mismatched identity key (phone sign-in may be off), a
   damaged account file or one that cannot be saved, a TAK certificate that
   was accepted, a replaced dashboard key or a temporary dashboard
   certificate. Only super admins see these notices: agency admins see
   nothing on the dashboard while their phones cannot sign in for one of
   these reasons, so a super admin (or the log) must be watched.
3. Phones whose callsign is a name the server uses as a sender (`Server`,
   `System`, `Dispatch`, `Dispatch (<anything>)`, `MeshRelay`, `MeshRelay
   Server`, or one of these wrapped in punctuation or followed by a word
   such as Notice, Alert, Message or Center) are refused at JOIN with a text
   saying why: their users must pick another callsign. `Admin`,
   `Administrator` and `Dispatcher` are allowed.
4. If the log says `running without TLS` (the dashboard also shows a notice),
   turn HTTPS on (below).

### Network and firewall

| Port | Who needs it |
|---|---|
| UDP 5000 (`ptt_port`) | every phone, radio gateway and bridge: open to all, with a per-source limit (400 packets/s, burst 800) |
| TCP 8080 or 443 (`web_port`) | dashboard and dispatch consoles: admin networks or VPN only, **never forwarded from the internet** |
| TCP 80 | only during a Let's Encrypt request, closed after |
| SSH | admin networks only, keys only |

- `web_bind`: the address the dashboard listens on. Empty (the default) means
  every network interface. On a machine with several networks, set it to the
  management address; behind a reverse proxy on the same machine, set
  `"web_bind": "127.0.0.1"`. The UDP port is not affected.
- Behind a reverse proxy: also `"trust_proxy": true` and
  `"trusted_proxies": ["<the proxy's exact address>"]`. With nothing in front,
  leave `trust_proxy` off.
- The server connects out to: the TAK server (if linked); GitHub
  (`api.github.com` for the update check, `github.com` and its download hosts
  `release-assets.githubusercontent.com` / `objects.githubusercontent.com` for
  updates and the speech-to-text helper). The update check runs when an admin
  clicks "Check for Updates" **and automatically each time a super admin opens
  the dashboard**; updates and the helper download only when an admin asks.
  `huggingface.co` (and the download hosts it redirects to) for the
  speech-to-text models, when an admin installs or changes a model; Zello (if a
  Zello bridge is set up); and a single-sign-on provider (if configured).
  `install.sh` asks `api.ipify.org` for the public address once; skip that with
  `MESHRELAY_NO_IP_LOOKUP=1 sudo -E ./install.sh`; it also downloads Go from
  `go.dev` / `dl.google.com` when no suitable Go is installed, and the Go modules
  from `proxy.golang.org`.

### Dashboard HTTPS and certificate

- The server never switches an existing install to HTTPS by itself (a proxy
  may be in front). To turn it on: add `"tls_self_signed": true` to
  `config.json` (the server's own certificate), or `"tls_cert_file"` and
  `"tls_key_file"` for a real one (Let's Encrypt through `install.sh`, or your
  internal CA), and restart. The address becomes `https://`. A real
  certificate is better: the server then also sends HSTS.
- Self-signed: the log prints the certificate's SHA-256 fingerprint and its
  public key's SHA-256 at every start. Compare one of them with what the
  browser shows before accepting it. The certificate is re-issued when the
  machine's addresses or `tls_hosts` change, with the **same key**, so the
  public key fingerprint stays the same; a changed public key fingerprint is a
  warning sign.
- The session cookie is marked `Secure` whenever the browser's connection is
  HTTPS (directly, or at a trusted proxy that sends `X-Forwarded-Proto: https`).
- Key files: readable by the service user only (`chmod 600`); the server warns
  at start when a supplied key is readable by others.
- If the self-signed certificate's key (`tls/selfsigned.key`) is damaged, the
  server makes a new pair at start (the damaged key is kept as
  `selfsigned.key.damaged-<time>`), logs a warning and shows super admins a
  notice: browsers will warn again, so compare the new fingerprint. A key that
  is valid but does not belong to `tls/selfsigned.crt` gets a new certificate
  for that key, and a key file the server cannot read is replaced by a new
  key; both are logged as warnings only, with no notice, so watch for
  `do not load together` in the log.
- If the certificate or key cannot be loaded at start (a damaged or
  mismatched pair you supplied in `tls_cert_file` / `tls_key_file`, for
  example after a renewal that stopped half-way, or a built-in pair that
  cannot be written), phones are served as usual and the dashboard serves
  HTTPS (never plain HTTP) with a temporary self-signed certificate made at
  that start and held in memory only. The log line starts with
  `WARNING: TLS: The dashboard's TLS certificate` and super admins see a
  notice with the fingerprint; browsers warn. Repair or renew the files: the
  dashboard switches to them within seconds of them changing on disk, without
  a restart. (Older versions exited, phones included.)

### Service user and sandbox

1. Run only as the `ptt` system user `install.sh` creates (no shell, no home;
   its one sudo right is restarting `ptt-server`, used by the dashboard's
   Update button). Never as `pi`, `ubuntu` or any user with sudo.
2. The unit `install.sh` writes disables core dumps (`LimitCORE=0`: a dump
   would hold every live session key). For a full sandbox, install
   `ptt-server.service.d/hardening.conf.example` as a drop-in, with
   `ReadWritePaths=` set to your folder; check with
   `systemd-analyze security ptt-server`. With the sandbox, the Update button
   cannot restart the service: update with `git pull && sudo ./install.sh`, and
   remove `/etc/sudoers.d/ptt-server`. `install.sh` writes that file at the
   first install only (and refreshes it while it exists): once you have removed
   it, later runs leave it removed.
3. `install.sh` builds from a clean copy of the tracked sources, never from
   the install folder the service can write to, and lists any Go file it finds
   there that is not part of the release. If it lists one you did not put
   there, treat the server as compromised. It runs as root in folders the
   service can write to, so it never follows a symbolic link there: it stops if
   `config.json`, `web/` or `transcribe/` is a link, changes owners without
   following links and modes as each file's owner, and writes new files under
   a temporary name and renames them into place. Without git (a copy of the
   files), it builds only the Go files at the top of the folder and leaves out,
   with a warning, one that is not Go source.

### Files and backups

- Secrets in the install folder: `server_identity.key`, `users.json`,
  `web_admins.json`, `tak_connections.json` and `tak_master.json` (TAK client
  certificate **and private key**), `guest_events.json` (guest QR tokens),
  `zello_bridges.json` (bot password and token), `directory_sync_token` (the
  directory sync's API token, when entered on the dashboard), `tls/`, `config.json`,
  `recordings/` and transcripts, any `.mrusers` export.
- `users.json` holds sign-in verifiers, not passwords. On its own it cannot
  sign in, but it allows guessing weak passwords offline. **`users.json`
  together with `server_identity.key` is as good as every account's
  password** to someone who can also get between a phone and the server.
- `server_identity.key` and `users.json` belong together: back them up
  together, and **restore them together, from the same backup, before the
  server's first start** on the restored folder. A server started first without
  them creates its own new key; a `users.json` restored afterwards does not fit
  it. The server never stops over this:
  - key missing (or damaged) while accounts exist: no new key is created and
    phone sign-in stays off until the key is back and the server restarted.
    The exception is a folder that never had a key (from a server older than
    v4.7.0): no `server_identity.fingerprint`, and `users.json` holds only
    old-format passwords, no phone key and no converted credential. Nothing
    depends on a key there, so one is created at start (logged) and phones
    sign in as before;
  - key present but none of the stored phone credentials fits it: the key is
    used, and those phones cannot sign in with their passwords or QR keys;
  - either way the log says so at start and every hour (with the files'
    absolute paths) and super admins see a notice. Restore the matching pair and
    restart. Only if the old key is lost for good, accept a new identity: the
    notice's "Accept a new identity" (type `NEW IDENTITY`; the log names who
    did it), or an empty file `accept-new-identity-key` next to the key and one
    start (the server deletes it first and ignores it if it cannot). Then set every phone password again and enrol every QR phone again.
    If the old key turns up later and is put back, the passwords set and the
    phones enrolled under the new identity stop working (the old ones work
    again), and no notice says so: do not swap keys back and forth.
  `server_identity.fingerprint` is only a record of the key's fingerprint; a
  damaged one is rewritten.
- A damaged `users.json`, `web_admins.json` or `agencies.json` is copied to
  `<file>.damaged-<time>` and never written over until you restore it and
  restart, or a super admin allows it in the dashboard notice (type
  `REPLACE`). The server starts with what it could read and says so in the log
  every hour. A damaged `web_admins.json` leaves the dashboard with no login:
  restore it, or move it away and restart to get a new `admin` account.
- `adhoc_groups.json` holds the groups phones made (channel number, members,
  open invites). It has no credentials, but it names units: back it up with
  `users.json`. A damaged one is copied to `adhoc_groups.json.damaged-<time>`
  and the server starts without groups.
- What the server's own copies contain: the dashboard updater keeps the
  previous program and dashboard files in `backups/<date>/` (no credentials;
  the newest five are kept). A user import keeps `*.before-import-<date>`
  copies of `agencies.json`, `users.json`, `web_admins.json` (and of the
  identity key when it is replaced, `server_identity.key.before-import-<date>`),
  `0600`: they are as sensitive as the live files; delete them once the import
  is checked. Import backups made by v4.14.0 or older hold the old sign-in
  values: the old-credentials notice lists them with a delete button, and
  names any other file in the data folder that holds such values (a `.bak`, a
  renamed copy, a sub-folder) for you to remove. `server_identity.key` copies
  are not listed: delete the ones you no longer need by hand.
- Back up off the server, encrypted (`age` or `gpg`), with a retention limit,
  and restrict who can read the backups. Store the encryption key or
  passphrase apart from the backups.

### Updates

- Subscribe to the release feed; install security releases within days.
- The Update button installs only the newest release from the project's
  GitHub page and checks every file against the release's `SHA256SUMS`. Its
  dialog says whether the release is also signature-checked: until a release
  signing key is built in (docs/RELEASE_SIGNING.md) it is **checked by
  checksum only**, which does not protect against a compromised release
  account. For the strongest check, update with `git pull && sudo ./install.sh`
  from a tag you have looked at, or rebuild the tag and compare the SHA-256.
- `update.sh` installs a `ptt-server` program and `web/` folder you already
  have (`./update.sh /path/to/files`, or `./update.sh --rollback` for the
  newest folder in `backups/`). It checks nothing about where the files came
  from. It copies them next to their places before it stops the service,
  starts the service again if a step fails, and never writes through a
  link. It refuses a backup that is a link when it checks, but `backups/`
  belongs to the service account, which could swap a file for a link
  between that check and the copy: before `--rollback` as root, look at
  the newest folder in `backups/` yourself. Run it as the owner of the
  install folder or as root.
  - The program `update.sh` installs belongs to whoever ran it, and the
    install folder has the sticky bit, so the dashboard's Update button
    (which runs as the service account) can no longer replace it. Give it
    back to the service account afterwards (`ptt` unless you changed it in
    `install.sh`):
    `sudo chown -h ptt:ptt /path/to/install/ptt-server`
    (or run `sudo ./install.sh` again).
  - No script can catch SIGKILL: if `update.sh` is killed that way (or the
    machine loses power) while it stops the service, the service can be
    left stopped. Start it with `sudo systemctl start ptt-server`, check
    `systemctl status ptt-server`, and delete leftover
    `.ptt-server.update.*` and `.web.update.*` files in the install folder.
- Never confirm a downgrade you did not ask for.

### TAK link

- Make the first connection of a new or re-enrolled link over a trusted
  network, then compare the fingerprint in Settings > TAK Server with the TAK
  server's certificate. Keep the link on a private network or VPN.
- A TAK user's client certificate is never accepted as the TAK server (a
  link that had exactly such a key recorded before this check keeps it, and
  super admins see a notice). Set `"tak_strict_server_cert": true` if your TAK
  server's certificate names the address you configured: then only a
  CA-signed server certificate naming that address is accepted on the CA, at
  the first connection too; anything else must be the key already recorded
  for the link, or waits for an admin to trust it in Settings > TAK Server (no
  trust on first use). Without strict mode, another server certificate from
  the same CA is accepted and becomes the recorded key.
- Whenever a link's recorded key is created or moves (first connection,
  renewal, another certificate accepted on the CA), super admins get a notice
  with the certificate's subject and key fingerprint. Check it with the TAK
  administrator; "This was not me" clears the key and turns the link off.
  Before turning the link back on, check its address and CA: turned on
  unchanged, it connects to the same server again and records its key again
  (with a new notice).
- Treat "certificate changed" (`REFUSED`) as an incident until the TAK
  administrator confirms a renewal.

### Host

- Unattended security upgrades on; SSH with keys only
  (`PasswordAuthentication no`, `PermitRootLogin no`); accurate time (NTP:
  certificate checks and sign-in time slots depend on it).
- Limit the journal (`SystemMaxUse=500M`, `MaxRetentionSec=30day`) and keep the
  `adm` and `systemd-journal` groups to trusted people.

### Log lines worth an alert

`journalctl -u ptt-server`, ideally shipped to another machine:

| Log text | Meaning |
|---|---|
| `Auth failed:`, `Auth lockout:` | password guessing against phones (README has a fail2ban pattern) |
| `Failed web login:`, `Web login lockout:` | password guessing against the dashboard |
| `not moved ...: too many moves`, many `moved` lines for one session | someone replaying a phone's packets from other addresses, or a very unstable network |
| `TAK [...]: REFUSED`, `key is now pinned (trust on first use)`, `TAK [...]: WARNING`, `TAK [...]: ... pinned`/`moved the pinned key` | the TAK server's identity changed, was accepted on first sight or on its CA, or was accepted with a warning: verify out of band |
| `Update:` lines, `signature not checked` | who updated, and how the release was checked |
| `WARNING: the server identity key` | the identity key is missing, damaged, or does not fit the stored accounts (repeated every hour): restore the matching key and `users.json` together, do not accept a new identity without a reason |
| `accepted a new server identity`, `was present: this server now uses identity key` | someone accepted a new identity: in the dashboard (first text) or with the override file `accept-new-identity-key` (second text) |
| `there was no server identity key, no record of one` | a key was created for a data folder that never had one (an upgrade from a server older than v4.7.0, or a v4.7.0 to v4.14.0 folder with passwords only that lost its key); super admins also see a notice; if this server did have a key, restore it |
| `could not be saved` ... `held in memory only` | `users.json`, `web_admins.json` or `agencies.json` cannot be written (full disk, permissions): changes since then are lost at a restart |
| `adhoc_groups.json could not be saved` | the groups phones made cannot be written (full disk, permissions); the server tries again every 15 seconds |
| `WARNING: TLS: The dashboard's TLS certificate` | the dashboard's certificate or key does not load; a temporary certificate is in use |
| `could not be loaded` ... `does not write over it` | an account file is damaged; it was kept as `.damaged-<time>` |
| `before-verifiers` | old credential files still present (or deleted) |
| `TLS: new self-signed dashboard certificate`, `this machine's addresses changed` | the certificate fingerprint changed (the public key should not) |
| `running without TLS` | the dashboard is on plain HTTP |
| `can be read by other users` | a TLS key or the recordings folder has loose permissions |
| `Directory sync (...) failed`, `Directory sync paused` | the Authentik directory sync could not read the directory (nothing was changed), or held a mass change for a super admin (docs/DIRECTORY_SYNC.md) |
| `Initial dashboard login` | a first-run admin account was created: expected once only |
| `Go files in ... that are not part of the release` (from `install.sh`) | something dropped source files into the install folder |

### Docker

The image runs as a non-root user with the dashboard published on loopback by
default. Its base images are referenced by tag (`golang:1.26-alpine`,
`alpine:3.20`), not by digest; Alpine 3.20 is past its end of support. Rebuild
on a supported Alpine release and pin the digests you have verified.

### Directory sync (Authentik / TAK Portal)

Off by default. To read users from Authentik (docs/DIRECTORY_SYNC.md), set
these in the service's environment or the `directory_sync` block of
`config.json`:

| Variable | Meaning |
|---|---|
| `MESHRELAY_DIRECTORY_SYNC` | `1` turns the sync on, `0` off |
| `MESHRELAY_DIRECTORY_URL` | Authentik's base address, e.g. `https://auth.example.org` |
| `MESHRELAY_DIRECTORY_TOKEN_FILE` | file holding the view-only API token: owned by the service user, `chmod 600` (a file the group or others can read is refused) |
| `MESHRELAY_DIRECTORY_TOKEN` | the token itself (removed from the environment once read); prefer the file |
| `MESHRELAY_DIRECTORY_CA_FILE` | PEM certificate(s) of a private CA that signed Authentik's certificate |

The token's Authentik account must be a service account allowed only to view
users. The server makes outbound HTTPS requests to that address only.

---

For detailed information, see [README.md](README.md)
