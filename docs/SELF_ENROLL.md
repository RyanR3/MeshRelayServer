# Self-service phone setup (`/enroll`)

A person who has a MeshRelay phone account can get their own one-time
enrolment QR code without an administrator: they open
`https://<meshrelay-host>/enroll`, sign in with their organisation account
(the single sign-on provider the dashboard already uses, for example
Authentik), and the page shows their QR code with short instructions.

The page gives nothing else: no dashboard, no role, no other person's data,
no password. It is off until a super admin turns it on, and it works only
for accounts linked to the person's single sign-on identity (see Turning it
on).

## What the person sees

1. `/enroll`: one button, "Sign in to get your phone code".
2. The provider's sign-in.
3. A page with **Show my code** and **Sign out**. Nothing is issued until
   the person presses **Show my code**.
4. Their QR code: the same code the dashboard's **QR Code** button makes for
   that account (same payload, so every released app scans it unchanged;
   15 minutes; one phone; the phone gets its own key at its first sign-in).
   The page counts down the expiry and has **Get a new code** and
   **Sign out**. Loading the page again shows the same code.

When the page is open on the phone being set up, that phone cannot scan it.
The page then says to open it on another screen, and also lists what to type
into MeshRelay's Settings by hand (server address, port, agency ID, login
username, and the one-time code as the password); the Android and iOS apps
take a code typed that way like a scanned one and replace it with the
phone's own key at the first sign-in. A code typed by hand does not carry
the server key, so the app trusts the server on first use; the page shows
the server key fingerprint to compare.

Pages that say why there is no code:

| Page | When |
|---|---|
| Phone setup needs single sign-on | the server has no OIDC provider configured |
| Phone setup is turned off | `self_enroll` is off |
| Not set up yet ("Your account is not set up for MeshRelay yet. Ask your agency administrator.") | no account is linked to the person (see Matching), or the linked account no longer exists. The same page whatever the reason |
| Account disabled | the account is disabled, or it is a guest whose inviter is disabled |
| Not for guest accounts | guests invited from the app, guest-event logins |
| Not for radio gateways | an LMR bridge's gateway login |
| Not for server admin accounts | a super admin's phone account, or a phone account whose dashboard login (password or single sign-on) is a super admin's (use the dashboard) |
| Turned off for your agency | the account's agency switched it off |
| You already have a phone set up | the agency set **First phone only** and the account already has an enrolled phone ("ask your administrator for a new code") |
| Start from this page | a sign-in was started from another site, not with the page's own button |
| Sign-in unavailable ("Sign-in is not available right now. Contact your administrator.", HTTP 503) | the server cannot use the sign-in (OIDC issuer) address: its certificate is not trusted, not issued for that name or expired, or the address cannot be reached. The page never says which (see "When the sign-in address cannot be used") |

Every refusal is also a line in the server log (at most one per reason and
address every 10 seconds).

## Turning it on

1. Single sign-on must be working for the dashboard (`MESHRELAY_OIDC_*`,
   see `oidc.go`). The page uses the same client and the same redirect
   address (`/api/oidc/callback`); nothing new is registered at the provider.
   The identity provider's address must have a certificate this server
   trusts (a public CA, or a private CA added to the server's system trust
   store). There is no setting to skip the certificate check.
2. Link people to their phone accounts. The page finds a person's account
   only through a link to their single sign-on identity, so every account
   that should use the page must be linked in one of two ways:
   - by the directory sync, when it runs on this server; or
   - by a super admin setting the account's external ID, with source
     `sso` and the person's subject (`sub`) as the ID
     (`PUT /api/users/{username}/external-id`, docs/IDENTITY.md). Such a
     hand link is never changed by the directory sync: it does not disable,
     delete, rename or lock the account. Do not use the source `authentik`
     for a hand link: that source is the directory sync's. (Hand links made
     earlier with `authentik` keep working on this page as long as the sync
     keeps no record of that ID; the sync treats them as hand links too, and
     a super admin can change their source to `sso`.)
   An account that is not linked gets the "Not set up yet" page. The page
   never matches by login name, display name or e-mail address.
3. Check the provider's subject mode. Only these are safe:
   - "Based on the User's UUID" (Authentik): `sub` is the same value the
     directory uses, and nobody can choose it.
   - "Based on the User's hashed ID" (Authentik's default), only when the
     external IDs you set are those hashed values.
   Never use a subject mode based on the username or the e-mail address:
   whoever can change their own username or e-mail at the provider (or
   whom an administrator there gives a new one) would then sign in as
   another person, and get that person's phone code.
4. Settings > Self-Service Phone Setup (super admin): turn on
   **Self-service page on this server**. Or in `config.json`:
   `"self_enroll": true`.
5. Each agency is on by default once the server switch is on. An agency admin
   (or a super admin choosing the agency) can switch it off for that agency in
   the same panel (`no_self_enroll` in `agencies.json`), and can turn on
   **First phone only** (`self_enroll_first_phone_only`): the page then sets
   up only an account's first phone.
6. Link people to the page. For TAK Portal: in "Setup My Device", add a
   custom client card of type **web** whose address is
   `https://<meshrelay-host>/enroll`, with instructions such as "Get your
   MeshRelay phone code", and set the card to show **no** ATAK enrollment QR.
   Do not put TAK Portal's `{token}` in the address: MeshRelay never needs
   the ATAK enrollment credential and must not be sent it.

## Settings

| Setting | Where | Default | Who changes it |
|---|---|---|---|
| `self_enroll` | `config.json` / Settings | off | super admin |
| `no_self_enroll` (per agency) | `agencies.json` / Settings | off (agency allowed) | agency admin for its agency, super admin |
| `self_enroll_first_phone_only` (per agency) | `agencies.json` / Settings | off | agency admin for its agency, super admin |

API: `GET /api/my-agency/self-enroll[?agency=ID]` and
`PUT /api/my-agency/self-enroll`
`{"enabled": bool, "first_phone_only": bool, "agency_id": "..."}` (either
or both of the two switches; agency admins: their own agency only); the
server switch through `POST /api/config`.

An earlier test version had a `self_enroll_match_username` setting (match by
login name). It is gone: a `config.json` that still has it starts normally,
and the server removes the key from the file at start-up.

## Matching a person to an account

Only by the provider's verified subject (`sub`), in this order:

1. through the directory sync's lookup;
2. as the external ID (source `sso`) of an account, set by a super admin;
3. as an older hand link: the external ID (source `authentik`) of an
   account the directory sync does not manage (no `directory_managed`
   mark, docs/DIRECTORY_SYNC.md).

Never by a login name, a display name or an e-mail address. When nothing
matches, the page is the same "not set up yet" page whatever the reason
(not linked, or linked to an account that no longer exists), so it tells
nobody whether an account exists. Only an account linked to the person can
get a page that says more (disabled, guest, and so on).

The enrolment session keeps the subject and matches it again on every page
load and button press: when the link is removed, or the subject now leads to
another account, the session ends and its unused code with it.

## Limits

- An enrolment session lasts 10 minutes (its own cookie, `meshrelay_enroll`),
  then the person signs in again.
- At most 3 codes per account per hour and 10 per day through this page,
  over all of the person's sign-ins and browsers. Signing in again does not
  reset them; a restart of the server does.
- A new code ends the previous unused code from this page (also one shown in
  another browser). It does not end a QR code an administrator is showing on
  the dashboard, and it does not remove the account's enrolled phones.
- At most 20 sign-ins started per address per 10 minutes (an IPv6 address
  counts with its whole /64). When the table of addresses is full, the
  address heard from least recently is forgotten to make room.
- Switching the page off for the server ends every unused code it gave;
  switching it off for an agency ends that agency's. A session that is
  refused later (account disabled, link removed, and so on) ends its unused
  code.

## What an administrator sees

Every code issued is an activity log entry for the account's agency
(Dashboard > Activity, visible to that agency's admins and super admins):

    jdoe: Self-service enrolment code issued for jdoe [fire] from 203.0.113.7

and a server log line `Self-service enrolment code issued for "jdoe" [fire]
from 203.0.113.7`. The phone's sign-in with the code is logged as for any QR
code ("QR used, device key issued"). Switching an agency's switches is in
the activity log too. The code itself is never logged.

When a code from the page sets up a phone:

- The account's phones that are online at that moment get a text from
  "Server": "A new phone was set up for your login from the self-service
  page. If this was not you, tell your administrator."
- When the account already had a phone (an enrolled phone, or one online),
  the dashboard shows a notice, "Phones added through the self-service
  page", to super admins (every agency) and to the agency's admins (their
  agency), listing the time, account and address of each. It keeps the
  last 50 for 7 days, in memory (a restart clears it), and has a
  **Dismiss** button (`GET /api/self-enroll/notices`,
  `POST /api/self-enroll/notices/dismiss`). The activity log has the same
  entry. To stop the page adding phones at all, turn on **First phone
  only** for the agency.

## When the sign-in address cannot be used

The server checks the identity provider's address (the OIDC issuer) at
start-up and at every sign-in. When it cannot use it, the person on `/enroll`
or on the dashboard login page is told only that sign-in is not available
right now (and, on the login page, to use their MeshRelay password or contact
their administrator): no address, certificate detail or error text. The
cause, with the address and what fixes it, is in:

- the server log, a line starting `SSO:` (at most one per cause and address
  every 10 seconds);
- the dashboard, for super admins: a banner "Single sign-on is not working"
  at the top of every page while the problem lasts, and the same text under
  Settings > Self-Service Phone Setup (agency admins see there only that single
  sign-on is not working and that a server admin sees the cause).

| Cause | What it says to do |
|---|---|
| The certificate is not trusted (self-signed, or from a private CA): `x509: certificate signed by unknown authority` | give the identity provider a certificate this server trusts, or add the CA that issued it to this server's system trust store (inside the container when MeshRelay runs in Docker), then restart MeshRelay |
| The certificate is not issued for that host name | set `MESHRELAY_OIDC_ISSUER` to a name the certificate is issued for, or use a certificate that includes this name |
| The certificate has expired or is not valid yet | renew it, and check the server's clock |
| The address cannot be reached (the name does not resolve, connection refused, timed out) | check the address, DNS, and the network or firewall between the two |
| Anything else (an HTTP error, a discovery document for another issuer) | the error text is shown |

The banner goes away once the provider answers again. A CA added to the
system trust store is read when MeshRelay starts, so restart it after adding
one. The answer stays HTTP 503 on `/enroll` (and a redirect to the login page
with the message on the dashboard), as before.

## Security notes

- What a sign-in is for (dashboard or enrolment) is kept in the server's own
  record of the sign-in, never in the address or anything else the browser
  sends; each kind has its own state cookie (`oidc_state`,
  `oidc_enroll_state`), so a sign-in started as one can never finish as the
  other, and the provider's groups give nothing on this page. A callback is
  good once (replays are refused) and only in the browser that started it.
- The enrolment cookie is HttpOnly, Secure and SameSite=Strict, path
  `/enroll`, and is not a dashboard session: every dashboard page and API
  route refuses it. An enrolment sign-in never creates or changes a dashboard
  login or session, and a dashboard session in the same browser is left
  alone.
- The account and its link are checked again on every page load and
  request: a session ends when the account is disabled, deleted, renamed or
  moved, when the subject is no longer linked to it, when its dashboard
  login becomes a super admin's, or when the page is switched off for the
  server or the agency.
- No page load issues a code, and a link cannot start a sign-in: the
  sign-in starts with a POST from the landing page's button (refused when
  Sec-Fetch-Site says cross-site or same-site, or Origin names another
  host; `GET /enroll/start` just shows the landing page), and a code comes
  only from **Show my code** / **Get a new code**. So a link from another
  site, even in a browser already signed in at the provider, cannot issue a
  code, end the person's code or use up their allowance.
- The pages are sent with `Cache-Control: no-store`, `frame-ancestors
  'none'` / `X-Frame-Options: DENY` and a content security policy that runs
  only the page's own script files. Every page has `Referrer-Policy:
  no-referrer`, except the landing page (`same-origin`, so its button sends
  its own origin to the server). The code is in the page body only: never
  in an address, a cookie or a log.
- The buttons (show my code, new code, sign out) are POST requests with
  the dashboard's cross-site checks (Sec-Fetch-Site, Origin, JSON body
  type) and the session's own token in a header. Sign-out takes the
  cross-site checks also when there is no session.
- There is no `next` parameter or other redirect target: the page only ever
  sends the browser to its own fixed addresses.
- Whoever controls the provider can sign in as anyone linked there and get
  that person's code. That is the nature of single sign-on; the limits, the
  text to the person's phones, the dashboard notice and the activity log
  make it visible, **First phone only** stops it adding phones, and an
  agency or the server can switch the page off.
