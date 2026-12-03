# Hardening a MeshRelay Server

`install.sh` gives a working, reasonably safe server: a dedicated service
user (`ptt`) with no login shell and no sudo except restarting its own
service, data files readable by that user only, the dashboard on HTTPS with
the server's own certificate, and the dashboard port open to local networks
only. This page is the rest: what to do before the server faces the
internet, and how to keep it that way. Each section stands on its own.

Paths below assume the install folder `/opt/MeshRelayServer`; use yours.

## 1. Service account

- Run the service as its own system user, never as a login user with sudo.
  `install.sh` creates `ptt` (`useradd -r -s /bin/false`) and a sudo rule
  that allows exactly one command, so the dashboard's updater can restart the
  service:

  ```
  ptt ALL=(root) NOPASSWD: /usr/bin/systemctl restart ptt-server
  ```

  If your server runs as `pi`, `ubuntu` or another user in the `sudo` group
  (a hand-made unit file), anything that takes over the server process is
  root. Re-run `install.sh` from the checkout to move to `ptt`.
- Radio bridge programs (the Java LMR/Zello bridges) each get their own user
  too, not the server's.
- The checkout belongs to the user who cloned it; the service only writes its
  own files (see the top of `install.sh`).
- If you do not use the dashboard's built-in updater, remove
  `/etc/sudoers.d/ptt-server` and update with `git pull && sudo ./install.sh`.

## 2. systemd sandbox

`ptt-server.service.d/hardening.conf.example` in the repository is a drop-in
that confines the service (no new privileges, read-only system, private
`/tmp` and devices, a system-call filter, memory and task limits, no core
dumps). It was checked against a running server: phones, audio,
recordings and the dashboard all worked, and
`systemd-analyze security ptt-server` went from about 9.2 ("unsafe") to
about 1.6.

```sh
sudo mkdir -p /etc/systemd/system/ptt-server.service.d
sudo cp ptt-server.service.d/hardening.conf.example /etc/systemd/system/ptt-server.service.d/hardening.conf
sudo nano /etc/systemd/system/ptt-server.service.d/hardening.conf   # set ReadWritePaths= to your install folder
sudo systemctl daemon-reload && sudo systemctl restart ptt-server
systemd-analyze security ptt-server
```

**Trade-off:** `NoNewPrivileges=yes` stops `sudo` inside the service, so the
dashboard's **Update Server** button can download and install an update but
cannot restart the service. With the drop-in, either update with
`git pull && sudo ./install.sh`, or restart by hand after a dashboard update
(`sudo systemctl restart ptt-server`). That is why `install.sh` does not
install the drop-in for you.

If speech-to-text stops working, remove `MemoryDenyWriteExecute=yes`.

## 3. Firewall

Phones need UDP 5000 from anywhere. Nobody outside needs the dashboard.

- Rate-limit UDP per source. One phone sends at most 50-60 packets a second
  while talking; 400/s with a burst of 800 leaves room for consoles and radio
  gateways and stops one address from flooding the server.
- Allow the dashboard (8080, or 443) only from your admin networks or a VPN.
- **Never port-forward the dashboard to the internet.** Use a VPN (WireGuard,
  Tailscale, your router's VPN), or a reverse proxy with single sign-on in
  front of it.

### nftables

`/etc/nftables.conf` (replace `192.0.2.0/24` with your admin networks):

```
table inet meshrelay {
  set admin_nets { type ipv4_addr; flags interval; elements = { 192.0.2.0/24 } }
  chain input {
    type filter hook input priority 0; policy drop;
    ct state established,related accept
    iif lo accept
    tcp dport 22 ip saddr @admin_nets accept
    tcp dport { 443, 8080 } ip saddr @admin_nets accept
    udp dport 5000 meter mr_src { ip saddr limit rate 400/second burst 800 packets } accept
    udp dport 5000 drop
    icmp type echo-request limit rate 5/second accept
    ip6 nexthdr icmpv6 accept
  }
}
```

`sudo systemctl enable --now nftables`. Make sure your own SSH address is in
`admin_nets` first.

### UFW

`install.sh` already opens UDP 5000 to all and the dashboard to the private
ranges only. To let one more admin address in:

```sh
sudo ufw allow from 203.0.113.7 to any port 8080 proto tcp
```

and to remove an older, wider rule: `sudo ufw delete allow 8080/tcp`.

UFW has no per-source packet limit of its own; add one in
`/etc/ufw/before.rules`, before the `COMMIT` line of the `*filter` table:

```
-A ufw-before-input -p udp --dport 5000 -m hashlimit --hashlimit-mode srcip --hashlimit-name meshrelay --hashlimit-above 400/second --hashlimit-burst 800 -j DROP
```

then `sudo ufw reload`.

## 4. Dashboard

- HTTPS only. A new install uses the server's own self-signed certificate
  (`"tls_self_signed": true`); compare the SHA-256 fingerprint `install.sh`
  printed (also in the log at every start) with what the browser shows before
  accepting it. With a domain, use a real certificate (`install.sh` can get a
  Let's Encrypt one) and the server also sends HSTS.
- Behind a reverse proxy: `"web_bind": "127.0.0.1"`, `"trust_proxy": true`
  and `"trusted_proxies": ["<the proxy's exact address>"]`.
- Change the first admin password at once (the server forces it). The
  one-time password is in `initial_admin_password.txt`, readable by the
  service user only, and deleted at the first sign-in; it is never logged.
- Settings changed from the dashboard or API are limited to run-time ones
  (README, `POST /api/config`); paths, ports and TLS stay in `config.json`.

## 5. Phones

- Enrol phones by QR code: it pins the server's identity key and gives each
  phone its own device key. Avoid typed passwords for first contact.
- The server accepts only the encrypted sign-in; apps that predate it are
  told to update (`docs/UPGRADING-old-sign-in-removal.md`).

## 6. TAK link

The server checks the TAK server's certificate on every connection and
refuses a changed one that is not a CA-signed server certificate until an
admin trusts it (README, "How the TAK server is recognised"). Still prefer a
private network or VPN between the two servers, and look at Settings > TAK
Server after the first connection: it shows the key fingerprint that was
recorded.

## 7. Files and backups

- Data files are written `0600`, folders `0700`. Keep it that way:
  `sudo chmod 600 /opt/MeshRelayServer/*.json` after copying files in by hand.
- Treat these as secrets: `users.json` (it holds sign-in verifiers: they
  cannot sign in, but each allows guessing that account's password offline
  and, with a position on a phone's path, posing as this server to it,
  docs/CREDENTIALS.md), `web_admins.json`, `server_identity.key`,
  `tak_connections.json`, `tak_master.json`, `tls/`, `recordings/` and
  transcripts.
- `users.json.before-verifiers-*` and `web_admins.json.before-verifiers-*`
  (made once when upgrading to verifiers) and any `users.json` or `.mrusers`
  file from an older server hold the old-format values, which DO sign in as
  each account: delete them once phones sign in on the upgraded server.
- Back up off the server, encrypted (for example `age` or `gpg`), with a
  retention limit. Do not leave old copies (`backup-*`, `*.bak*`) readable on
  the server.
- Clean up now and then: old binaries in `backups/`, `*.bak*` files and
  leftover `.*.tmp-*` files from interrupted saves.

## 8. Logs

- Limit the journal: in `/etc/systemd/journald.conf` set
  `SystemMaxUse=500M` and `MaxRetentionSec=30day`, then
  `sudo systemctl restart systemd-journald`.
- Ship logs to another machine if you can, so failed sign-ins cannot be
  pushed out by a flood of other lines.
- Only trusted people in the `adm` and `systemd-journal` groups.
- fail2ban: README has the pattern for phone sign-in failures
  (`Auth failed: ...`); add one for the dashboard: `Web login lockout: .* from <HOST>$`.

## 9. Updates

- Watch the release feed and update within days for security releases.
- The dashboard updater installs only the newest release, checks every file
  against its `SHA256SUMS`, and refuses an older version unless you confirm a
  downgrade (`confirm_downgrade` on `POST /api/update/apply`).
- To check a release yourself, rebuild it from the tag with the Go version in
  `go.mod` and compare SHA-256 values: `build.sh` builds reproducibly
  (`-trimpath`, `-buildvcs=false`, `CGO_ENABLED=0` for Linux). See also
  `docs/RELEASE_SIGNING.md`.

## 10. The host

- Unattended security upgrades on (`sudo apt install unattended-upgrades`).
- `net.ipv4.conf.all.accept_redirects=0` (in `/etc/sysctl.d/`).
- SSH with keys only: `PasswordAuthentication no` in `/etc/ssh/sshd_config`.
- No core dumps for the service (`LimitCORE=0`, in the drop-in): a dump holds
  every live session key.
