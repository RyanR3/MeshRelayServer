# Setup invites

A setup invite sets up one phone for an account when the person is not in
front of the admin to scan a QR code. The admin sends a short code, or a
link that opens a setup page on the phone. Like the dashboard's QR code it
works once, and the phone that uses it gets its own device key. It lasts
longer than a QR code (hours instead of 15 minutes), so it can be sent by
e-mail or text.

## For the admin

Users page, the account's row, **Invite** (beside **QR Code**, for the same
accounts):

1. Choose how long it lasts: 1 hour, 24 hours (the default) or 72 hours,
   never more than the server's longest (`setup_invite_max_hours`).
2. Tick **Send the code separately** to leave the code out of the link
   (send the link one way and the code another, for example the link by
   e-mail and the code by phone).
3. **Create invite**. The window shows the code (`xxxxx-xxxxx`) and the link
   **once**, with **Copy link**, **Copy code**, **Email**, **Text** (opens
   the device's mail or messages app with the message filled in) and
   **Print setup sheet** (server, username, code, QR code and expiry, on a
   page of its own). Closing the window clears the code from the page: the
   server cannot show it again.

The row then says "Invite pending, expires in ..." with **Cancel**. The
activity log records every invite made, used, cancelled, expired, and ended
after too many wrong tries (never the code).

One pending invite per account: making a new one replaces the old one (the
old code stops working).

## For the person

The link opens `https://<dashboard address>/setup`, which shows:

- **Open in MeshRelay**: hands the setup details to the app (on Android
  only the MeshRelay app, `com.pushtotalk.app`, can take them; without it
  installed the browser goes to the download page).
- **Get the Android app**: https://github.com/RyanR3/MeshRelay/releases/latest
- What to type in MeshRelay's Settings by hand: server address, port,
  agency ID, login username, and the setup code as the password ("Ask your
  administrator for the setup code" when the link was made without it).
  The code may be typed with or without the dash.

**App versions.** The Android app opens setup links, and has a "Have a setup
code?" form on its welcome screen, from V4.4.7. Older Android apps, and apps
that do not open links yet, can still use an invite: type the details into
Settings as above (lower case, exactly as shown) or scan the page's QR code.
- **Setting up a different device?**: a QR code with the same details as
  the dashboard's QR code, to scan with MeshRelay on another device.

The phone signs in with the code exactly as with a QR code's one-time key:
no app change and no change to the sign-in protocol is needed. At the first
sign-in it gets its own key and the code stops working.

## How it works

- **The code**: 10 characters chosen at random (crypto/rand, without bias)
  from an alphabet without look-alike characters (no `0`/`o`, no
  `1`/`l`/`i`), shown as `xxxxx-xxxxx`: about 49 bits.
- **What the server keeps**: verifiers of the code (as for a password,
  docs/CREDENTIALS.md), one for the form with the dash and one without, and
  who made the invite, when, and when it expires. Never the code itself:
  the API returns it once, in the reply that makes the invite, and it is in
  no log line and no file.
- **Where**: on the account, in `users.json` (`setup_invite`). An invite
  survives a restart, and its use is saved in the same write as the device
  key it issues. A user export leaves it out and an import never brings one
  in (an invite is made on the server it is used on); an import that
  replaces an account ends its invite.
- **The link**: `https://<dashboard address>/setup#v1.<payload>`, where the
  payload is base64url of the JSON of the dashboard's QR code (`server`,
  `port`, `username`, `agency_id`, `spk`) plus `password` (the code) unless
  it is sent separately. The dashboard builds the link in the browser. The
  part after `#` is never sent to any server, so the code is not in the
  server's or a proxy's logs.
- **The page**: `/setup` is a static public page: no sign-in, no session,
  nothing read from or written to the server. Its script reads the link,
  checks every field (types, lengths, characters) and shows them as text
  only. Served with `Cache-Control: no-store`, `Referrer-Policy:
  no-referrer`, no framing, and a content security policy that allows only
  the page's own script and style files. The app link is
  `meshrelay://setup?d=v1.<payload>` (on Android
  `intent://setup?d=v1.<payload>#Intent;scheme=meshrelay;package=com.pushtotalk.app;...`).
  The payload passed on is rebuilt from the checked fields only.

## When it ends

An invite works once, until it expires. It ends earlier when:

- an admin cancels it, or makes a new one for the account;
- the account is disabled, deleted, renamed or moved to another agency;
- its password is reset by an admin;
- **Sign out phones** is used on the account;
- 20 sign-ins for the account's login name fail while it is pending (wrong
  passwords included). This is logged and in the activity log. The count is
  kept in memory, so a restart starts it again.

The sign-in's lockout of an address after wrong passwords applies as for a
QR code: a phone may still sign in with the code from a locked address, and
each wrong code from there is counted against the address (it stays locked)
and against the invite.

Expired invites are removed by the server's cleanup every minute.

When an invite sets up a phone for an account that already had an enrolled
phone, the dashboard shows a notice ("Phones added with a setup invite") to
super admins and that agency's admins, kept for 7 days or until dismissed.

## Who can make one

The same people, for the same accounts, as the **QR Code** button: a super
admin for any account; an agency admin for the accounts of their own agency
(another admin's account only through a super admin, their own phone
included). Never for a disabled account, a guest invited from the app, a
guest event's login, or a radio gateway's login (use its QR code).
Cancelling follows the same scope.

## Settings

| Setting | Default | Meaning |
|---|---|---|
| `setup_invite_max_hours` (`config.json`, `POST /api/config`) | 72 | The longest an invite may last, in hours (1-720). `MESHRELAY_SETUP_INVITE_MAX_HOURS` overrides it. |

## API

Same sign-in and cross-site rules as the other user routes (admins).

- `POST /api/users/{username}/invite?agency=ID` with `{"hours": N}` (default
  24) -> `{"code": "xxxxx-xxxxx", "expires_at": "...", "username": "...",
  "agency_id": "...", "hours": N}`. 400 when `hours` is not from 1 to the
  server's longest; 403 for another admin's account (agency admins); 404 for
  an account outside the caller's agency; 409 for a disabled, guest, guest
  event or gateway account.
- `DELETE /api/users/{username}/invite?agency=ID` cancels it (404 when none
  is pending).
- `GET /api/users` lists a pending invite as `setup_invite: {expires_at,
  created_at, created_by, created_by_agency}`.
- `GET /api/session` carries `setup_invite_max_hours`.
