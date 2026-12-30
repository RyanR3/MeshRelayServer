# Accounts and identity (v4.14)

This page describes how MeshRelay Server identifies a person, and the three
pieces of groundwork added in v4.14 for a later sync from an outside directory
(Authentik, TAK Portal, ...): external IDs, renames that keep enrolled phones
working, and disabled accounts. The sync itself is not part of v4.14.

Code: `identity.go` (rules), `identity_api.go` (dashboard API), the sign-in
paths in `secure.go` and `server.go`. Tests: `identity_test.go` and the
headless dashboard test (`webtest/headless/`).

## The model

| Term | What it is | Where |
|---|---|---|
| **Login name** (username) | What a phone signs in with, together with an agency. An account is keyed `agencyID:username`. Unique per agency, compared without letter case when a name is given out. | `users.json` (phone accounts), `web_admins.json` (dashboard logins) |
| **Callsign** | What a phone JOINs a channel as after signing in. It can differ from the login name. A callsign that is the login name of an account in the agency (or a former login name, below) belongs to that account: nobody else may join under it. | in memory |
| **Device key** | A per-phone secret issued by a one-time enrollment QR. The phone stores it instead of the QR token. It signs in with the login name **it was enrolled under** plus this key. | `users.json`, `devices` |
| **External ID** | "This record is object X in outside system S": `external_source` + `external_id`. Optional. | `users.json`, `agencies.json` |

The secure sign-in (docs/SECURE_PROTOCOL.md) salts the password verifier with
the login name exactly as the phone sends it, and the phone keeps the name it
was enrolled with. So a phone cannot simply "follow" a rename: it keeps
sending its old name.

Phone accounts and dashboard logins are two stores. An agency admin normally
has both (same `agency:username`). Their passwords are separate hashes and are
never copied onto each other.

### Which phone account a dashboard login belongs to

Disable, the "your own account" rules and the Users list's `self` flag all
need to know which phone account a dashboard login belongs to
(`linkedUserLocked`, identity.go):

1. the account its `phone_account` names (an explicit link, `users.json`
   key), when set; else
2. the account at the login's own `agency:username` key (an agency admin);
   else
3. for a super admin login with no link (saved before v4.14, or a single
   sign-on super admin): the super-admin phone account of that name.

A **super admin's** dashboard login has no agency and is always keyed
`:name` (in memory exactly as in `web_admins.json`); when it belongs to a
phone account it stores `phone_account`. Older files are linked at start-up
where one super-admin phone account has that exact name. A rename, password
reset, role change or delete of the phone account finds the login through
this link. Super admin login names are unique (any letter case): a second
super admin of the same name in another agency is refused (409), because
its login would have the same key. A login that is not linked to the account
is somebody else's: raising a phone account to Super Admin next to a password
login of that name (the built-in `admin`, for example) is refused (409) and
changes neither, and so is renaming a super admin's account to such a name.
An import skips a super admin's phone account of such a name, unless the
import replaces the login as well. At the login page a super admin may
leave the agency empty or type the agency of its phone account.

A **single sign-on** login is named by the provider (its groups give the
agency and role, its username the name). It belongs to the phone account at
the same key, or to the account its `phone_account` names: a rename or move
of the phone account here stores the link on its SSO logins, and when the
provider changes the person's key (new groups or username) the link is
carried from the dropped SSO login to the new one. An SSO super admin
belongs to the super-admin phone account of the same name (rule 3): the
person whose phone account an admin disables loses the SSO dashboard too.
Deleting a phone account drops every link to it, so a new account later
made under that key is someone else.

### Single sign-on and password logins

Code: `sso_switch.go`. A person can reach the dashboard with a password login
(`web_admins.json`, bcrypt) or through single sign-on (a login the provider
names, `sso: true`). The two never replace each other by themselves:

- **A single sign-on never takes over a password login** at the same
  `agency:name` key (`oidc.go`). The provider's username alone does not
  prove that its person is the one who holds the password (another person
  can have, or be given, that name at the provider), and the password login
  is the break-glass way in while the provider is down. The sign-in is
  refused with "A MeshRelay password login with your name already exists, so
  single sign-on will not take it over. Sign in with its password, or ask a
  super admin to use Switch to single sign-on for your account on the Users
  page."
- **A password login is never written over a single sign-on login**: a
  role change on the Users page does not make one where the person's single
  sign-on login is (below).

**A single sign-on super admin and their phone account are one person.**
When a super admin signs in through single sign-on, and at start-up, their
login is linked (`phone_account`) to the phone account of the same name when
exactly one phone account on the server has that name (any agency, any
letter case). With two or more nothing is guessed: a super admin links one by
hand by raising it to Super Admin (below). Guests and radio gateway logins
are never linked. From then on:

- **The phone account is a super admin's account.** This is derived from the
  link and the login's role, not stored: the phone account's own `role`
  stays what it was. So the phone gains nothing (a phone account's role
  `admin`/`super_admin` makes the phone an emergency and floor supervisor;
  that does not change), its password opens no dashboard, and nothing about
  the person is sent to phones, consoles or TAK.
- **Only a super admin manages it**: delete, disable and enable, rename,
  move, display name, role, phone password, QR code, Sign out phones,
  releasing a former login. An agency admin gets the answers it gets for
  any super admin's phone account ("cannot edit this user" 403, or "user
  not found" 404 for a QR code), which never say why.
- **Agency admins do not see it**: the Users list leaves it out, as it leaves
  out super admins' phone accounts. The person still talks on channels and
  shows on the map as a unit of the agency, like any super admin with a
  phone account there.
- **The directory sync leaves it alone**: it never disables, deletes, renames
  or moves it, and lists it as skipped ("has the dashboard role (a dashboard
  login): the sync does not disable it; do it on the Users page").
- **Self-service phone setup refuses it** (server admin accounts get their
  QR code from the dashboard).
- **The super admin's Users page** shows the row's role as "Super admin
  (single sign-on)", not editable: the role comes from the provider's
  groups.
- **An agency admin cannot give out that name** (create, bulk create,
  rename) while the single sign-on super admin of that name has no phone
  account: the new account would become theirs. The answer is neutral
  ("the login name is not available; a server admin can create it"). A
  super admin can, and the new account is the person's at once.

The merge follows the provider: at the next single sign-on with a lower role
the login is re-keyed (the account is then the agency admin's or
dispatcher's, and agency admins see and manage it as before); with no
MeshRelay group at all the person's single sign-on logins are removed and
their sessions end (a disabled one is kept without a role, so the person
stays disabled). While single sign-on is not configured, nothing is merged.

What the link means when the provider's person is **not** the phone
account's holder (the provider creates a person with the name of an existing
phone user and puts them in the super-admin group): the provider's person is
a super admin by the provider's decision either way, and gains nothing over
the account that a super admin does not already have. The phone user gains
nothing either. The phone user loses: agency admins can no longer see or
manage the account (only super admins can), the directory sync stops
managing it, and self-service setup refuses it; disabling the phone account
also refuses the provider's person at single sign-on. A
super admin who sees such a link on the Users page should rename one of the
two.

**An agency admin through TAK Portal** (docs/DIRECTORY_SYNC.md, "TAK Portal
agency admins"; off by default) is a single sign-on login like any other: at
`agency:username`, belonging to the phone account at that key. When there is
none there, it is linked (`phone_account`) to the person's own synced
account, found by the token's permanent subject and never by name, which may
be in another agency; that account being disabled refuses the sign-in. The
login keeps where its role came from (`role_source`), and is removed by the
sync when TAK Portal no longer gives the role.

**Admins of several agencies.** A person who is agency admin of more than one
agency through single sign-on (several `meshrelay-<agency>-admins` groups,
TAK Portal, or both) works in one at a time. The dashboard shows **Working
in** with the agencies at the top of its menu, for these people only; choosing
one posts `POST /api/session/agency` and loads the dashboard again.

- The list is made at the sign-in and kept on the login (`sso_agencies` in
  `web_admins.json`: the agency and `source`). At a switch, and whenever the
  list is shown, an agency from TAK Portal counts only while the directory
  sync's last read is recent and still has the person as its agency admin; an
  agency from a `meshrelay-` group counts until the next sign-in, as every
  role from the ID token does. The agency must exist.
- A switch makes a **new session** (a new cookie, with what is left of the old
  one's lifetime) on the person's login in the other agency, and ends the old
  session with its open connections (dashboard, Command console, body cam
  pictures). A session never changes its agency, so nothing of the previous
  agency is reachable through the new one. The browser's other tabs load
  again for the new agency; body cam windows close their picture.
- The person has one login record per agency they have worked in, all with the
  same subject and linked to the same phone account. A sign-in keeps those of
  the agencies they still administer. One disabled account of the person ends
  and refuses all of them. A password login of the same name in the other
  agency refuses the switch, as it refuses a sign-in (**Switch to single
  sign-on** retires it).
- Pages name the agency they were loaded for (header `X-MeshRelay-Agency`, or
  `session_agency` on a WebSocket address). A request that names another
  agency than the session's is refused (409, `"code":"agency_changed"`), and so
  is a request of such a person that changes something and names none.
- What the person makes (users, setup and guest invites, bridges) belongs to
  the agency they were working in, and stays there.
- A switch is a server-level activity entry (super admins); the agency's own
  log has an ordinary single sign-on entry. Agency admins are not told which
  other agencies a person administers.
- Dispatchers (`meshrelay-<agency>-dispatch`) have one agency per sign-in, and
  a password login has one agency.

**A dispatcher chosen on the Users page** (docs/DIRECTORY_SYNC.md,
"Dispatchers chosen here") is a single sign-on login with `role_source`
`chosen`. Unlike the other single sign-on roles it is decided here: by the
mark `sso_dispatch` (`agency`, `ext`, `by`, `at`) on the person's phone
account. The login counts only while that mark is there, which is checked on
every request. The phone account stays an ordinary one with the role `user`,
managed by the sync. Raising it to Admin is refused until the mark is removed.

**Someone without a role** who signs in through single sign-on gets no login
and no session, and any MeshRelay session cookie of that browser is removed.
The sign-in page says they have no dashboard access and who can give it.

**What the Users page shows.** `GET /api/users` adds `sso_role` and
`sso_agency` to a phone account whose person has a single sign-on login,
for super admins; an agency admin gets them only for agency admins and
dispatchers through single sign-on (never a super admin's, see above). A
super admin's reads "Super admin (single sign-on)" in place of the role
control; another role is shown with a marker, e.g. "Agency admin of fire
(single sign-on)", next to the account's own role, or "(TAK Portal)" when the
role comes from there (`sso_role_source`). For an admin of several agencies a
super admin sees all of them (`sso_agency` and `sso_role_others`); an agency
admin gets these fields only for a login in their own agency. Nothing is shown while
single sign-on is not configured.

**Raising the role of such an account** (`PUT /api/users/{username}/role`):

- to the role the provider's groups give (Admin for an agency admin of the
  account's agency, Super Admin for a super admin): the account is linked to
  that single sign-on login (a super admin's stores `phone_account`). No
  password is asked for and no password login is made; the reply has
  `"sso": true` and the activity log says "dashboard through single sign-on,
  no password login";
- to another role: refused (409) with where the role comes from, e.g.
  "jdoe signs in to the dashboard through single sign-on as agency admin of
  fire. That role comes from the identity provider's groups, ... To make
  them super admin, add them to the group meshrelay-super-admins at the
  identity provider". The role is not changed here because the next single
  sign-on would set it back from the groups anyway; changing the groups is
  the change that lasts.
- A role change that would move an existing password login onto a single
  sign-on login's key, or use a single sign-on login that belongs to another
  phone account, is refused (409).
- An account with a password login and no single sign-on login, and every
  account while single sign-on is not configured, behaves as before
  (a first dashboard role asks for a dashboard password).

**Switch to single sign-on** (`POST /api/users/{username}/switch-to-sso?agency=ID`,
the Users page's **Switch to single sign-on** button, super admin only).
For a person who had a password login and now signs in through single
sign-on. It is a super admin's decision that the provider's person of that
name is the holder of the password login; afterwards their next single
sign-on is let in with the role and agency their groups give, exactly as on
a server where the password login never existed. It:

- removes the password dashboard login of the account: the phone account's
  (found as for a password reset), else a dispatch login at that key, else
  a super admin login of that name that belongs to no phone account (API
  only: such logins are not listed on the Users page);
- ends every dashboard session of that login and its known-device cookies;
- writes `dashboard_login_switched_to_sso` to the activity log and a server
  log line;
- does not change the phone account (role, password, phones) or any single
  sign-on login.

The page asks for confirmation first and says what happens. Refused:

| When | Answer |
|---|---|
| the caller is not a super admin | 403 (route table and handler) |
| single sign-on is not configured | 409: the password login is the person's only way in |
| the account has no password dashboard login | 404 |
| the caller's own login | 403: another super admin does it, once the caller's single sign-on works |
| the account is disabled (a dispatch login keeps its disabled state on itself, so retiring it would let the person in) | 409 |
| the last super admin who can sign in with a password (single sign-on super admins are not counted) | 409 |

Agency admins cannot use it: it removes a dashboard login, and an agency
admin may not take control of another admin's login (`accountControlRefusal`);
a person cannot use it on their own login either, as a borrowed session must
not be enough to remove its owner's password.

A person who is an agency admin through single sign-on counts as an admin
for the password, role and QR code rules, whatever their phone account's
own role (only a server admin resets another admin's password).

Activity log entries about a super admin made by these actions (a role
linked to a single sign-on super admin, a super admin's password login
retired) are server-level entries, which agency admins do not see.

## External IDs

- Optional on accounts (`users.json`) and agencies (`agencies.json`):
  `external_source` (1-32 lowercase letters, digits, `.`, `_`, `-`; stored
  lowercase) and `external_id` (1-256 characters of plain text). Both or none.
- Unique per (source, id) among accounts, and separately among agencies (a
  directory's user and group IDs are different namespaces). A duplicate is
  refused with HTTP 409 naming the record that holds it.
- Set and cleared by a **super admin** only. Agency admins see the value of
  their own agency's accounts on the Users page, read-only. Never sent to a
  phone, a console or TAK.
- It stays with the record: a rename or a move to another agency keeps it (it
  names the person, not the login); an agency rename keeps it; deleting the
  record deletes it. Export/import carries it (an import whose external ID
  already belongs to another record on the new server is skipped, with the
  reason shown in the preview).
- Lookups for sync code: `LookupUserByExternalID(source, id)` and
  `LookupAgencyByExternalID(source, id)` (identity.go).
- Sources in use: `authentik` (accounts of the directory sync,
  docs/DIRECTORY_SYNC.md), `takportal` (agencies linked by it) and `sso` (an
  account a super admin links by hand to a person's single sign-on subject,
  for the self-service page, docs/SELF_ENROLL.md). An account is the
  directory sync's only when it has the source `authentik` **and** the sync
  keeps a record of it: setting `authentik` by hand does not hand an account
  to the sync (use **Let the directory manage this account** on the Directory
  sync page for that), and the sync never changes an account linked by hand.

## Renaming a login (and moving it to another agency)

**Before v4.14** a rename or move deleted every device key of the account
(`user.Devices = nil` in `handleUpdateUser`) and ended its sessions. Every QR
enrolled phone then failed with "Invalid username or password" under the old
name and the new one, and needed a new QR code.

**From v4.14** a rename keeps the phones working without an app update or a
new QR code:

- The old `(agency, name)` becomes a **former login** of the account, listing
  the device keys enrolled under it (`former_logins` in `users.json`).
- A sign-in under a former login is
  accepted **only with one of those device keys**. Never with the password,
  never with a QR token, never for another account. (A stolen password plus
  an old name gets nothing; a device key is a 256-bit random secret only that
  phone holds.)
- No other account can take a former login name while it exists: not by
  creating an account (any letter case), not by renaming another account into
  it, not by an LMR bridge's gateway account or a guest invite, not as a JOIN
  callsign. The renamed account's own phones keep joining under it.
- A former login disappears on its own when no listed phone is left (Sign out
  phones, the device key removed). An admin sees them in the user's Edit
  dialog and can **Release** one: its phones are signed out and need a new QR
  code, and the name is free again.
- Renaming back to a former login makes it the current name again.
- At most 10 former logins per account.

What happens at the moment of the rename:

| | Same agency (rename) | Other agency (move, with or without rename) |
|---|---|---|
| Phone signed in with a device key | stays connected; its session now belongs to the new name | session ends ("Your account was moved to another agency — connect again"); it connects again with its key, no QR |
| Phone signed in with the password | session ends ("Your login name was changed to X — sign in with the new name") | session ends; the password works with the new name. A phone that still sends the old agency and the same name keeps working with the password (as before 4.14) |
| Unused QR codes for the old name | void | void |
| Dashboard login of the account | re-keyed, sessions end (sign in with the new name) | the same |
| Lockout counters | the old name's counters expire on their own (minutes); the new name starts clean | the same |
| LMR / Zello / shared-channel transmit grants | follow the rename | dropped (as before) |
| Guests the account invited from the app | follow the rename (still tied to it) | stay in the old agency, still tied to it (`invited_by_agency`) |
| Recordings, transcripts, activity log | unchanged (they are by callsign and by the name at that time); the log gets a `user_renamed` entry | the same |
| External ID, disabled state | stay with the account | the same |

A refused rename or move (409) changes nothing: every check runs before the
name or password in the same edit is applied.

**New and renamed login names** may not contain `|` or `=` (the reply format
below splits on them). Accounts that already have such a name (allowed
before v4.14) keep signing in and can be edited; the import still accepts
them; a sign-in reply simply carries no login hint for them.

### Custom callsign

An admin can give one account's phones a callsign that differs from every
automatic one (`custom_callsign.go`): **Edit** on the Users page, **Callsign:
Custom**, or **Change name** on the Handsets page. Agency admins for their own
agency, super admins for any; not for guests, guest event logins or radio
gateway logins. `POST /api/my-agency/callsign` with `{username, callsign,
preview}` (super admin: and `agency_id`), `callsign: ""` for Automatic.

- `A-Z`, `0-9` and `-`, 1 to 32 characters, not starting or ending with `-`;
  saved in capitals.
- **Order:** the custom callsign, then the name of the person assigned to a
  handset (`SD7U1-SMITH`, `HANDSETS.md`), then `AGENCY-NAME`
  (`DIRECTORY_SYNC.md`), then the phone's own.
- **Refused, with the reason,** by the rules of **Phone callsigns** in
  `DIRECTORY_SYNC.md`: another account's callsign or login name, or one that
  looks like it, in the agency or a mutual-aid partner; a reserved name; or a
  name another unit is online with now. Once set nobody else may take it.
- **It stays with the account** through a rename, a move, a restart, export
  and import, and directory passes. If it collides later (the account moved
  to an agency where the name is taken, say) it is kept but not offered, the
  page says why, and the account is offered its automatic callsign, or its
  login name in capitals: its phones would otherwise JOIN under a name the
  server refuses. Once the name is free it is offered again.
- **When it takes effect:** at the next sign-in. A signed-in **Android** phone
  (SD7 handsets included) is asked to sign in again, which takes 3 to 5
  seconds, never while it talks, is in a call or has an emergency
  (`HANDSETS.md`, "When it takes effect"). An **iPhone** or the ATAK plugin is
  not asked, because it would stay signed out: it takes the callsign the next
  time it signs in (reopen the app). Phones whose app does not know
  `callsign=`, or whose callsign is set by device management, keep theirs.
- **Automatic again:** the phone goes back to the automatic callsign; without
  one, to its login name in capitals, offered until a phone was back under it.
  A callsign somebody had typed on the phone does not come back by itself.
- In the activity log as `callsign_changed`, with who did it.

**One callsign per login, not per phone.** Two phones signed in with one login
get the same callsign, and one callsign is one unit: when the second phone
JOINs, the server ends the first one's sign-in; that phone notices, signs in
again and ends the second one's, and so on. Neither works properly. (This is so
for every callsign the server offers. Without one, two phones of a login work
side by side as long as each has its own callsign typed in.) Give such phones a
login each.

### A move with a rename: the callsign

The phones of a moved account still JOIN under their old callsign (usually
the old login name). A callsign that is the name of an account (or a former
login) in the agency belongs to that account, and a phone never takes
another account's identity: so when the old name is another account's in
the new agency (unit1 [A] moved to B as unit1-a because B has a unit1, or a
unit1 created in B later), the JOIN is refused there. The phone is told
which name is its own: "The callsign "unit1" belongs to another account
here. Your login is now "unit1-a": change your callsign to unit1-a
(Profile)." The Edit reply carries a `warning` in that case, and the
dashboard asks before such a move and shows the warning after it. The
server does not rewrite the callsign itself: the app keys every later
packet (audio, heartbeats, messages) by the callsign it joined with, so a
silent server-side substitution would break the session.

The server may **offer** a callsign instead. For an account the directory
sync manages, with the sync's **Phone callsigns** setting on AGENCY-NAME,
every successful sign-in reply carries `|callsign=<ABBR-NAME>`
(docs/DIRECTORY_SYNC.md, "Phone callsigns"); an app that knows the field
adopts it before it JOINs, so the session is keyed by it from the start. Apps
from before the version that understands `callsign=` ignore it and keep their
current callsign. That callsign belongs to its account at JOIN exactly as its
login name does (any letter case, look-alikes refused); the account's phones
may still JOIN with the login name.

Not renamable (HTTP 409): an **LMR bridge's gateway login** (the bridge names
its account and the gateway box or Pi bridge signs in with it; renaming it
would cut the radio off), **guests** invited from the app and a **guest
event's** login (they sign in with the password their QR carried). Dispatch
logins have no phone account and are not renamed here either. Dashboard
logins have no former names: after a rename the admin signs in to the
dashboard with the new name.

### Telling the phone its new name (server half only)

A successful sign-in through a former login (or with a stale agency after a
move) ends its reply message (not for a name that contains `|` or `=`), when
the server holds a verifier of that device key for the current name, with:

```
Authenticated[|domain=<d>]|login=<current name>|agency=<current agency id>
```

(with `|callsign=<ABBR-NAME>` after the login hint for an account that has
an assigned phone callsign, docs/DIRECTORY_SYNC.md "Phone callsigns").

Existing apps (Android, iOS, ATAK plugins, Gateway) read the reply's `|key=value`
parts by name and ignore unknown ones, so nothing changes for them. **Client
half (future work):** an app that reads `login=` / `agency=` may store them in
place of its old name and agency (the device key is unchanged, but the secure
protocol's cached verifier must be derived again for the new name). Once a
device key signs in with the current name and agency, the server drops it from
the former login by itself, and the old name is freed when no phone needs it.

The server stores verifiers, not the keys (docs/CREDENTIALS.md), and a
verifier is salted with the login name, so it can only make one for a name
while it still has the credential. It has verifiers for the names a key had
when the server first converted its credentials (the current name and every
former login listing the key), and for the name a QR enrolled it under. After
a later rename the key has none for the new name: it keeps signing in under
its old name, and the hint is not sent (an app that followed it would be
refused). A rename back to a former name works again with the old verifiers.

The **phone password** is salted with the name the same way. After a rename
it does not sign in under the new name: the Edit reply warns, the Users list
marks the account "Set a new password", and setting one (in the same edit or
later) makes it work. Phones enrolled by QR code are not affected. The
dashboard password (bcrypt) is not tied to the name.

## Disabled accounts

- A super admin or an agency admin (own agency only, never super admins,
  never itself) can **Disable** an account with an optional reason, and
  **Enable** it again. A super admin cannot disable itself or the last super
  admin who can sign in with a password (single sign-on super admins are not
  counted: they depend on the provider).
- Works on phone accounts (the state is stored on the phone account, so it
  covers its dashboard logins too, including single sign-on ones, see
  "Which phone account a dashboard login belongs to") and on dispatch-only
  logins. A disabled record found on the dashboard login of a phone account
  (an older import, a hand-edited file) is cleared by Enable.
- Stored as `disabled: {at, by, by_agency, reason}`. Phones, device keys,
  settings, grants and history are kept. Enabling needs no new QR code.
- Disabling ends at once: every phone session of the account, whatever
  callsign it joined under (the phone is told "Your account is disabled —
  contact your administrator" through the existing session-ended notice, so
  current apps show it and stop retrying); every dashboard and /command session;
  the account's unused QR codes. A new QR is refused while disabled.
- No sign-in path accepts a disabled account: the (secure) phone sign-in,
  device keys, QR tokens, former logins, guest event
  logins, dashboard password login, existing dashboard sessions, and single
  sign-on (a provider login is refused when the MeshRelay account with the same
  agency and name is disabled, or when ANY SSO login of that person, by the
  provider's subject, is disabled in effect: directly, or through the phone
  account it belongs to. This is checked before an old SSO login is dropped
  or re-keyed, and a refused sign-in keeps the old login, so a change of
  groups or username at the provider never lets a disabled person back in).
  The managed-TAK endpoint (infra-TAK) and the SIP gateway stub do not act as
  a user, so there is nothing to refuse there.
- What an unauthenticated caller sees: exactly the wrong-password answer
  ("Invalid username or password" on the phone protocols, HTTP 401 "invalid
  username or password" on the dashboard). The server log says it was a
  disabled account.
- Lockout: a sign-in of a disabled account with the **right** credential is not
  counted as a wrong password, and not as a success either. A disabled phone
  that keeps retrying therefore cannot lock out the other phones behind the
  same address (a fire station, a carrier NAT), and it cannot clear the
  failure counters of the address. Wrong passwords count as always.
- An **LMR bridge gateway** login that is disabled stops its bridge: the
  gateway is disconnected and cannot sign in. The bridge lists show
  `gateway_disabled`, and the activity log says the bridge stopped.
- Sign-ins already past the slow password check when an admin disables,
  renames or releases are checked again under the lock and refused.
- The activity log records `user_disabled` (with who and why) and
  `user_enabled`.

### Guests invited from the app follow their inviter

Disabling an account also disables the guests it invited from the app (the
QR a member makes on the phone, `guest_invites.go`). Only those guests: an
account with `guest_expires_at` and `invited_by`. A **guest event's** login
(made by an admin on the dashboard's guest events) has neither and is not
affected by anyone's disable; it can be disabled on its own.

**How it is stored: it is not.** The guest's state is derived when it is
checked: a guest may not sign in while it is disabled itself (`disabled` on
the guest, set only by an admin) **or** while the account that invited it is
disabled (`userDisabledLocked`, identity.go). Nothing is stamped on the
guest by the cascade, so:

- enabling the inviter lets its guests back in with nothing to undo;
- a guest an admin disabled directly stays disabled when the inviter is
  enabled (the two causes never share a field);
- nothing can drift: users.json, a restart and an export/import carry only
  the facts (who invited whom, who is disabled), and every sign-in path
  applies the same rule to them.

The link is `invited_by` (the inviter's login name) in the guest's agency,
or in `invited_by_agency` once the inviter has moved to another agency. A
rename updates `invited_by`; a move sets `invited_by_agency` (and clears it
when the inviter moves back). A new account that later takes the inviter's
old name is not the inviter.

While the inviter is disabled, its unexpired guests:

- cannot sign in by any path (the same paths as above); the caller gets the
  wrong-password answer and the server log says `account "a1:guest-x" is a
  guest invited by "a1:alice", which is disabled`;
- lose their live sessions at the moment of the disable, with the same
  "Your account is disabled" notice;
- fall under the same lockout rule: the right password of a cut-off guest is
  counted neither as a wrong password nor as a success;
- get no new enrollment QR from the dashboard (HTTP 409).

Invites **nobody has used yet** (the guest never signed in and has no phone
key) are cancelled by the disable: the account is deleted and its QR never
works again, even after the inviter is enabled. A disabled inviter cannot
invite: its sessions end, so a request queued behind the disable gets no
answer (as for any address that is not signed in), and one already past that
check is refused under the lock ("Your account is disabled").

**Deleting** the inviter deletes its unexpired guests and cancels its unused
invites (their sessions end; the reply has `guests_removed`, the activity
log names them, and the dashboard's Delete confirmation says how many go
with it). A guest with nobody responsible for it must not exist, and a new
account later given the inviter's name must not become its inviter. The
same for an LMR bridge's gateway login removed with its bridge. As defence
in depth, a guest whose inviter record is missing (left by an older
version, for example) is cut off like the guest of a disabled inviter
(shown as `inviter_missing`), and is deleted at start-up and by the
once-a-minute expiry sweep. An import skips a guest whose inviter is
neither on the server nor in the file, and an import that replaces an
inviter under another letter case re-keys its guests with it.

**Enable** on a guest that is cut off only through its inviter is refused
(HTTP 409, "...enable alice [a1], who invited this guest, to let it back
in"): it would change nothing. On a guest that is also disabled directly,
Enable clears the direct disable and the reply says it stays cut off
(`still_disabled_by_inviter`). A guest that expires while its inviter is
disabled is deleted as usual.

**Chains:** guests cannot invite guests (refused with "Guests can't invite
other guests"), so the chain is one step. The check still walks a longer
chain (as an imported file could hold) up to 8 steps and stops on a loop.

Dashboard: such a guest shows the Disabled badge with "Disabled: inviter
alice is disabled" (and is counted by the Disabled filter). Its Enable
button reads "Enable…" and explains that the inviter must be enabled, without
calling the server. The Disable dialog of an account with invited guests says
how many are cut off and how many unused invites are cancelled. The activity
log adds to `user_disabled` "N guest(s) it invited cut off too; M unused
guest invite(s) cancelled (names)" and to `user_enabled` "N guest(s) it
invited can sign in again".

## API

All routes need a dashboard session. An agency admin's `?agency=` is ignored:
it always means its own agency.

| Route | Who | Body | Result |
|---|---|---|---|
| `POST /api/users/{username}/disable?agency=ID` | super admin, agency admin | `{"reason": "optional text"}` | `{"status":"ok","disabled":true,"unchanged":false,"guests":1,"invites_cancelled":1}` |
| `POST /api/users/{username}/enable?agency=ID` | super admin, agency admin | none | `{"status":"ok","disabled":false,"unchanged":false,"guests":1}` (`still_disabled_by_inviter` when a guest stays cut off) |
| `POST /api/users/{username}/former-logins/release?agency=ID` | super admin, agency admin | `{"agency_id": "ID", "name": "oldname"}` | `{"status":"ok","phones_removed":1}` |
| `PUT /api/users/{username}/external-id?agency=ID` | super admin | `{"external_source": "directory", "external_id": "8c1f..."}` (both `""` clears) | `{"status":"ok",...}` |
| `PUT /api/agencies/{id}/external-id` | super admin | the same | the same |
| `PUT /api/users/{username}?agency=ID` (existing) | as before | `{"new_username": "...", "new_agency_id": "..."}` | rename/move now keeps phones (above); `warning` on a move whose old name is another account's there |
| `DELETE /api/users/{username}?agency=ID` (existing) | as before | none | `{"status":"ok","guests_removed":1}`; 409 for the last super admin who can sign in with a password |
| `PUT /api/users/{username}/sso-dispatch?agency=ID` | super admin, agency admin | `{"dispatcher": true}` | `{"status":"ok","dispatcher":true,"unchanged":false}`; 409 with the reason when the person cannot be one. `GET /api/users` has `sso_dispatch` (`by`, `at`, `inactive`: why it is not in effect) or `can_sso_dispatch` |
| `POST /api/session/agency` | an agency admin of several agencies through single sign-on | `{"agency": "ID"}` | `{"status":"ok","agency_id":"ID"}` and a new session cookie; 403 for an agency they do not administer now, 409 when a password login is in the way or the page is of another agency ("Admins of several agencies"). `GET /api/session` has `agencies` (`id`, `name`) when there are two or more |
| `POST /api/users/{username}/switch-to-sso?agency=ID` | super admin | none | `{"status":"ok","retired_role":"agency_admin","retired_agency":"fire"}` (see "Single sign-on and password logins") |
| `PUT /api/users/{username}/role?agency=ID` (existing) | as before | `{"role": "...", "password": "..."}` | adds `"sso": true` when linked to the person's single sign-on login; an admin role takes the place of a chosen dispatcher's mark (both or neither); 409 with the reason when the role comes from single sign-on |

Errors: 400 bad input, 403 not allowed (another agency's super admin, oneself),
404 no such account (also for another agency's account), 409 conflict (a name
or external ID in use, the last super admin, a gateway or guest rename, a QR
for a disabled account, Enable on a guest cut off through its inviter).

`GET /api/users` adds, per account: `self` (the caller's own account: the
phone account its dashboard login belongs to, or its own dispatch login),
`disabled` (always; true also for a
guest cut off through its inviter), `disabled_direct` (disabled itself),
`disabled_at`, `disabled_by`, `disabled_reason` (the direct disable);
`disabled_by_inviter` / `disabled_by_inviter_agency` (a guest cut off
through its inviter); `inviter_missing` (a guest whose inviter no longer
exists); `invited_guests` / `unused_guest_invites` (an
inviter's unexpired guests, used and not used yet); `former_logins` (`name`, `agency_id`,
`phones`, `changed_at`, `changed_by`); `external_id` / `external_source`;
`lmr_gateway` (the bridge name, for a gateway login); `sso_role` /
`sso_agency` (the role the person has through single sign-on) and
`can_switch_to_sso` (super admin callers: the account has a password
dashboard login that Switch to single sign-on would retire). `GET /api/agencies`
(super admin) adds `external_id` / `external_source`. The bridge lists add
`gateway_disabled`.

Example:

```sh
curl -b session=... -X POST 'https://meshrelay.example.org/api/users/unit12/disable?agency=county' \
     -H 'Content-Type: application/json' -d '{"reason":"left the agency"}'
curl -b session=... -X PUT 'https://meshrelay.example.org/api/users/unit12/external-id?agency=county' \
     -H 'Content-Type: application/json' -d '{"external_source":"directory","external_id":"4f2a9c"}'
```

## Data files and downgrade

New fields are written only when used: `external_id`, `external_source`
(users, agencies), `directory_managed` (users: the directory sync owns the
account, docs/DIRECTORY_SYNC.md; cleared with any change of the external
ID; never sent to phones; an import keeps it only with the source
`authentik`), `former_logins`, `disabled`, `invited_by_agency`, `sso_dispatch` (users; the last is not exported),
`disabled`, `phone_account`, `role_source`, `sso_agencies` (dashboard logins; the last is not exported). A file without them is byte-for-byte what v4.13 writes, and v4.13
reads a file with them (it ignores unknown fields). **A downgrade to v4.13
loses them on its next save, and before that ignores them:** disabled accounts
and the guests they invited can sign in again, phones of renamed accounts that still use a former login
stop signing in (they need a new QR code), and external IDs are gone. Enable
or release before downgrading if that matters.

The user export (Settings, Move users) carries external IDs, former logins,
the disabled state and the guest-to-inviter link (`invited_by`,
`invited_by_agency`; guests are imported only with "import guests" on).
After an import, a guest whose inviter is disabled there is cut off, and its
sessions end. On import, a former login whose name is in use on the
new server is not kept (the preview says so), and an account whose external ID
or name is held by another record there is skipped.

An import never locks its importer out: the phone account the importer's
dashboard login belongs to is skipped ("your own account is never changed by
an import"), and a plan after which the importer could no longer sign in, or
no super admin could sign in with a password (while one can now), is
refused with the reason (the rules of a Disable). An imported dashboard
login keeps a `disabled` record only when it is a dispatch-only login (the
one place it can be managed; it is validated like the account record), and
its `phone_account` link is mapped to the agency here.

## Security notes

- Former logins never accept a password or QR token, only device keys
  enrolled under them; they are scoped to the account and listed devices, and
  the name stays reserved while any listed phone may use it.
- Disabled checks are made after the credential is verified, so a stranger
  learns nothing about which accounts exist or are disabled; only the log says.
- Every new route is in the role table (`web_security.go`): disable, enable and
  release for admins (scoped to the agency in the handler), external IDs super
  admin only.
- Re-checks after the lock-free part of a secure sign-in cover deletion,
  rename, release, password reset, sign-out and disable (of the account or
  of the inviter of a guest).
- The stores are saved while `s.mu` is held (the savers iterate the server
  maps; saving after the unlock could stop the process on a concurrent
  agency create or delete). `TestAgencySavesHoldTheLock` checks it under
  `go test -race`.
- Derived state is never left pointing at a record that can go away: a
  guest's state comes from its inviter (deleting the inviter deletes the
  guest), a dashboard login's from its linked phone account (the link
  follows a rename or move and is dropped on delete).

## What a directory sync would call

The Authentik (TAK Portal) sync in docs/DIRECTORY_SYNC.md follows this. Per
directory object:

1. `LookupAgencyByExternalID` / `LookupUserByExternalID` to find the record;
   create it (`AddUser`, agency create) and link it (`SetUserExternalID`,
   `SetAgencyExternalID`) when missing.
2. Rename with the same code path as `PUT /api/users/{username}` (phones keep
   working through former logins); move between agencies the same way (the
   Authentik sync moves an account only after a super admin approved it).
3. `SetAccountDisabled` when the person is deactivated in the directory, and
   again to enable; never delete on the first missed run (history and phones
   are kept while disabled).
