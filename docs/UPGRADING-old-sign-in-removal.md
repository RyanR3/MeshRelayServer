# Upgrading: the old sign-in is removed

From v4.15.0 the server accepts only the encrypted sign-in
(docs/SECURE_PROTOCOL.md). Apps that still use the old sign-in can no longer
connect, and the stored passwords are converted to a safer form the first
time the server starts. Read this before upgrading.

## Which apps keep working

These sign in with the encrypted protocol and keep working unchanged:

| Client | Minimum version |
|---|---|
| MeshRelay for Android | 3.16.4 (4.0.4 and later are the public releases) |
| MeshRelay Lite (ATAK) | with the MeshRelay Android app 4.0.4 or later on the same phone |
| MeshRelay ATAK plugin | 1.2 |
| MeshRelay for iOS | 1.0.1 (build 5) |
| MeshRelay Gateway app | 1.5 |
| Pi bridge | builds from 2026-11-22 |
| MeshPTT firmware | 1.5.0 |

Dispatch consoles (the dashboard), the Zello bridge and TAK links are not
affected: none of them uses the phone sign-in.

## What users of older apps see

- Android apps from before November 2026 (before V3.14): the message
  **"Authentication failed: This server needs a newer MeshRelay app. Update
  MeshRelay."**, then "Authentication failed", each time they try to
  connect.
- Android V3.14 to V3.16.3 and other older clients: they cannot connect and
  show a connection timeout (or, for very long login names, the same update
  message). Nothing else is sent to them.

The server answers an old sign-in with that one short message at most, and
only when it is no larger than what the app sent. It keeps no record of it
and counts no failure for it.

A note on the oldest Android apps (before V3.14): when the server does not
answer their first sign-in step, they send the password's SHA-256 itself.
That value is also what the encrypted sign-in starts from. Anyone on the same
network path who recorded it could sign in as that user. If such phones were
used on networks you do not trust, set new passwords for those accounts after
their apps are updated.

## Before you upgrade (on the current server)

1. Find the accounts that still use the old sign-in. On v4.14.0 the dashboard
   marks them "Older protocol" under Connected Clients, and the log has one
   line per old sign-in:

   ```sh
   journalctl -u ptt-server --since "14 days ago" \
     | grep -E 'Auth \((device key, |enrollment token, |guest token, )?challenge-response\) success' \
     | sed -E 's/.*user "([^"]*)".*/\1/' | sort | uniq -c | sort -rn
   ```

   (Use your service name if it is not `ptt-server`. Encrypted sign-ins log
   `(secure)` instead.) Each name listed is a person to update first.
2. Update those apps (and gateways, Pi bridges, MeshPTT boards) to the
   versions above, and check that they show as "Secure" on the dashboard.
3. Back up the data directory (encrypted, off the server), in particular
   `users.json`, `web_admins.json` and `server_identity.key`.
4. Check that `server_identity.key` is present and readable by the service
   (servers since v4.7.0 have one; for an older server see "Upgrading from a
   server older than v4.7.0" below). If a server that had one lost it, and
   accounts with phone keys or converted credentials exist, or
   `server_identity.fingerprint` names a key, the upgraded server starts but
   creates no new key and keeps phone sign-in off, and says so in the log
   every hour and on the dashboard; restore the key from the same backup as
   `users.json`.

## Upgrading from a server older than v4.7.0

Servers older than v4.7.0 had no identity key: their data folder has no
`server_identity.key` and no `server_identity.fingerprint`, and `users.json`
holds old-format passwords only (no phone keys: QR enrolment came with the
key). Nothing depends on a key there, so at the first start the upgraded
server creates one, logs
`WARNING: a new server identity key was created at upgrade: there was no server identity key, no record of one ...`,
shows the same as a notice to super admins on the dashboard (it does not
turn phone sign-in off; accept it there, or it goes at the next start),
converts the passwords as described below, and phones sign in as before.
Nothing has to be done by hand. Step 4 above does not apply; back up the
folder as in step 3.

The same happens to a folder from v4.7.0 to v4.14.0 that lost its key file
but has only passwords (no QR-enrolled phone, no record file): its phones
then report that the server key changed, because they had pinned the old
key. Restore the old key before the first start to avoid that. A folder
from v4.15.0 or later holds converted passwords and is refused (step 4). A
`server_identity.fingerprint` that exists but is empty or damaged counts as
a record: no key is created and phone sign-in stays off until the key is
restored or a new identity is accepted.

## What happens at the first start

The stored phone passwords and phone keys were unsalted SHA-256 values, and
such a value signed in as its account. They are replaced by sign-in
verifiers that cannot sign in (docs/CREDENTIALS.md):

- The conversion runs once, at start-up, on all CPU cores. It takes about
  10-15 ms per password or phone key per core on a desktop and several times
  that on a Raspberry Pi (for 1,000 accounts, from seconds up to about a
  minute, depending on the board). Phones cannot sign in until it is done.
- The old file is kept as `users.json.before-verifiers-<date-time>` (0600).
  The log line `Stored credentials converted: …` names it. **That file holds
  the old values, which sign in as every account: delete it once phones sign
  in on the upgraded server.** Old unsalted dashboard password hashes, if
  any are left, are wrapped the same way, with a
  `web_admins.json.before-verifiers-<date-time>` backup.
- If the server stops halfway, nothing is lost: the file is replaced in one
  step, and the next start finishes the conversion.

## No downgrade

A server older than v4.15.0 cannot use the converted `users.json`:
every phone account would have no password. Going back means stopping the
server, restoring `users.json.before-verifiers-<date-time>` (and the
`web_admins.json` one, if made), and installing the old version, losing the
account changes made since. Keep the backup until you are sure you will stay
on v4.15.0, then delete it.

## What else changes for operators

- **Renaming an account** keeps its enrolled phones, but its phone password
  stops working under the new name: set a new password in the same edit, or
  afterwards. The dashboard warns and marks the account "Set a new
  password". Renaming it back restores the old password.
- **Moving users to another server** (Settings → Move users): the phone
  passwords and keys work there only when the server identity key goes with
  them ("Include this server's identity key" on export, "Use the server
  identity key from the file" on import). The import preview says how many
  accounts would need a new password or QR code otherwise. Exports made by
  v4.14.0 and earlier still import and keep working.
- Exports made by v4.15.0 and later cannot be imported by older servers.
- A dashboard password over 72 bytes is refused (it used to be stored as an
  unsalted SHA-256 instead).
- Packets outside a secure session are dropped and counted in the
  once-a-minute summary (`plaintext packet(s) dropped`), never logged one by
  one.

Other changes in v4.15.0 that operators may notice (README has the details):

- `max_clients` is enforced (1000 unless set; 0 = no limit): a JOIN of a new
  callsign past it is refused. The super admin's dashboard shows "N of MAX
  units" and can change the limit (Settings > Server Capacity).
- TAK links record the TAK server's key: a CA-signed server certificate is
  accepted (renewals included); anything else is pinned at the first connect
  after the upgrade, and a different key later is refused until an admin
  presses "Trust new certificate" (Settings > TAK Server).
- Scripts that POST, PUT, PATCH or DELETE JSON to the API must send
  `Content-Type: application/json`; a body labelled as a form or as text is
  refused (403).
