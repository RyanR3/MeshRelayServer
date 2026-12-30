# Directory sync from Authentik (TAK Portal)

MeshRelay Server can keep its phone accounts in step with the users that
TAK Portal keeps in Authentik. The sync is **read-only** toward Authentik: it
reads users with a view-only API token and never writes anything back. It is
**off by default**.

Code: `directory_sync.go` (reader, plan, apply, loop),
`directory_sync_api.go` (dashboard API, Users page guards),
`web/directory_sync.js` (the **Directory sync** page). Tests:
`directory_sync_test.go` and `directory_sync_recheck_test.go` (a fake
Authentik on 127.0.0.1). The optional role for TAK Portal's agency admins:
`tak_portal_admins.go`, `tak_portal_admins_test.go`.

## What it does

Every `interval_s` seconds (60 by default), and on **Sync now**, the server
reads every user from Authentik's `GET /api/v3/core/users/` (all pages) and
then, for the users in scope:

| In Authentik | In MeshRelay |
|---|---|
| a new user in a linked agency | a phone account (role `user`, no password) is created, linked to the Authentik user |
| username changed | the account is renamed; enrolled phones keep signing in through the former login name (docs/IDENTITY.md) |
| `agency_id` changed to another linked agency | the move waits for a super admin (**Moves to another agency** on the Directory sync page); approved, the next pass moves it |
| `agency_id` changed to an agency that waits for a decision | the account stays where it is, as it is, and super admins see a notice with the count; still waiting after 7 days, it is disabled until the agency is approved, linked or ignored |
| `agency_id` changed to an ignored agency | out of scope: the account is disabled at once ("moved to an agency this server ignores") and deleted after `delete_after_days` |
| `name` changed | the display name is updated (the directory is its only source: an admin cannot change it here) |
| `is_active` false | the account is disabled (no sign-in, live sessions end, phones and history kept), whatever else the record says |
| `is_active` true again | the account is enabled, **only** if the sync disabled it |
| the user is gone, or out of scope now (below) | the account is disabled at once, and deleted after `delete_after_days` (7 by default; 0 = never) |
| the user comes back (in scope) before then | the account is enabled again |

A new account has no password: give it a QR code on the Users page (or let the
person enrol through the enrolment page if it is set up) to put it on a phone.

**Users are keyed on Authentik's `uuid`**, the user's permanent identifier,
never on the username, so a rename in TAK Portal is a rename here and not a
delete plus a create. The sync also records the user's `uid` and `pk` next
to it. A single sign-on finds a synced account by the OpenID `sub` only when
it is the user's `uid` (Authentik's default subject mode, "hashed user ID") or
its `uuid` ("user UUID" mode); a `sub` that is the `pk`, the username or an
e-mail address finds nothing.

**Agencies are keyed on TAK Portal's `agency_id`** user attribute (TAK Portal's
permanent agency ID, a UUID; the agency's name and abbreviation can change).
The agency's name, abbreviation and colour are copied from the user
attributes only when **every** user of that `agency_id` in the read carries
the same value; when they differ the stored value is kept, so one user's
attributes cannot rename an agency. At most 200 agencies are kept waiting;
further new ones are not recorded (their users are listed as waiting, one log
line per pass) until some are decided. A waiting agency not seen for 30 days
is dropped. An
`agency_id` the sync has not seen before is listed on the Directory sync page as
**Waiting for you**, and nothing is created for it until a super admin:

- **Approve**: creates a new MeshRelay agency for it (the ID is proposed from
  the abbreviation or name, or typed in; the user limit is room for its users
  plus 20 %, at least 100). Its name then follows the directory (the **Follow
  the directory's name** box, which can be cleared); such a rename counts
  in the mass-change guard;
- **Link**: attaches it to an existing MeshRelay agency (the name is kept as
  it is). Accounts already in that agency are not touched; the directory's
  users are created next to them;
- **Ignore**: its users are never synced (remembered; **Stop ignoring** puts it
  back to waiting).

When two or more agencies wait, **Approve all** opens one window listing each
of them with its user count and the Agency ID it will get (proposed as for
**Approve**, never the same for two agencies in the list, and editable). Untick
an agency to leave it waiting. The whole list is checked first with the rules
of a single approval, and each agency must still be waiting and have an ID no
other row has (letter case does not matter); if any row is refused nothing is
created and each refusal is shown on its row. Otherwise every agency is
created and linked, each with its own activity entry plus one summary entry,
and one pass is asked for. At most 200 agencies at once (no more can wait).
API: `POST /api/directory-sync/agencies/approve-all` with
`{"agencies": [{"directory_id", "id", "name", "max_users"}]}`; an empty
`id`, `name` or `max_users` takes the single approval's default.

### Which accounts are the sync's

An account is the sync's when it carries the external ID source `authentik`
**and** the mark `"directory_managed": true` on the account itself in
`users.json`, written in the same save that creates it or hands it over
(below), and kept through a rename, a move and a relink. The source alone is
not enough. Only those accounts are renamed, moved, disabled or deleted by
the sync, carry the **Directory** badge and are locked on the Users page. The
mark is removed in the same save when a super admin clears or changes the
account's external ID (it is then managed here), and it goes with the
account when it is deleted. It is never sent to phones; an export carries it
and an import (a super admin's) keeps it only with the source `authentik`.

The sync's own file `directory_sync.json` is bookkeeping (when it disabled an
account, since when one is missing or waits for an agency, the directory
username seen): it does not decide which accounts are the sync's, so a lost
or moved-away file never hands the accounts to the admins here. An account
it has no record of gets one again from the next directory read. (Servers
upgraded from a version without the mark: at the first start, every account
with the source `authentik` that the file has a record of gets the mark,
once, and `users.json` is saved; one with the source but no record stays a
hand link.)

An account a super admin linked by hand to a person's single sign-on
identity, for the self-service page (docs/SELF_ENROLL.md), uses the source
`sso`. Older hand links with the source `authentik` but without the mark are
treated the same way. The sync never disables, deletes, renames or locks
such an account, whether or not it runs.

When a directory user's `uuid` or `uid` is the external ID of such a hand
link, the sync does **not** adopt the account and creates nothing for that
user: it is listed as skipped ("already linked by hand") and super admins see
a notice. If it is the same person and the directory should manage the
account from now on, a super admin clicks **Let the directory manage this
account** on the Directory sync page (`POST
/api/directory-sync/hand-links/handover`). The account then gets the source
`authentik`, the directory user's `uuid` and the mark in one save (an older
hand link with the source `authentik` and the user's `uid` or `uuid` can be
handed over the same way); from the next pass on it is
renamed to the directory username, a move to another agency waits for
approval, and it is disabled and deleted like the accounts the sync created.

### Who is synced

Only ordinary TAK Portal agency users. These are left out, counted on the page
and in the skipped list with the reason:

- service accounts and external users (`type` is not `internal`);
- TAK Portal integration accounts (an `integration_type` attribute, or a
  username starting with `nodered-`);
- mutual-aid users (`mutual_aid` attribute true);
- users without an `agency_id` attribute, or whose `agency_id` is not a UUID;
- users outside `user_path`, when one is set;
- records without a username or an `is_active` value;
- records with a field longer than the sync accepts (username 150
  characters, name 256, agency name 128, abbreviation 32, colour 32, ...).

A user who **was** synced and is out of scope now (for example marked
mutual aid, or its `agency_id` removed) is treated as missing: its account is
disabled and deleted after `delete_after_days`, under the mass-change guard.

Only the attributes the sync uses are read from each record; others are
skipped while the page is parsed. One read may total at most 256 MiB, and no
more pages than the user count needs.

## The view-only token

The sync needs an Authentik API token that may **only view users**. It reads
no groups (`include_groups=false`) and no roles, unless **TAK Portal agency
admins** (below) is on: then each user's groups come with the user
(`include_groups=true`), which needs no further permission. Do not use an
admin's token.

In Authentik's admin interface:

1. **Directory > Users > New Service Account**. Username for example
   `meshrelay-directory`; leave "Create group" off. The token Authentik shows
   here is an app password and does **not** work for the sync: ignore it.
2. **Directory > Tokens and App passwords > Create** the token the sync uses:
   identifier of your choice, user = the service account, intent **API
   Token**. Copy its key from the token list (the identifier is not the key).
   To replace a token later, create a new one and delete the old one; do not
   edit an existing token.
3. **Directory > Roles > Create** a role, for example `meshrelay-directory-read`,
   and give it the one **global** permission **Can view User**
   (`authentik_core.view_user`). Nothing else, and not as a permission on a
   single object.
4. Give the service account that role: either assign the role to the account
   directly (its **Roles** tab, where your Authentik version offers it), or
   assign the role to a group and add the service account to that group.
   With a group, check afterwards that the account is listed among the
   group's users: the user picker hides service accounts unless you ask for
   them, and a group with the role but without the account gives a 403.
5. Check it: on the MeshRelay **Directory sync** page, **Test connection** reads
   the first page and reports how many users the directory holds. It changes
   nothing. Authentik answers 403 in both failure cases, and its own text
   tells them apart:
   - `Token invalid/expired`: the token is not accepted. It is not an API
     token (step 2), it expired, or it was not pasted whole.
   - `You do not have permission to perform this action`: the token is
     accepted but the role does not reach the account (steps 3 and 4).

If the token expires, the sync fails safe (nothing changes) and super admins
see a notice after 30 minutes of failures. Set a long expiry or none, and
renew it before it runs out.

Where the token is kept (the first that is set wins):

1. `MESHRELAY_DIRECTORY_TOKEN` (removed from the server's environment once read);
2. the file named by `token_file` (or `MESHRELAY_DIRECTORY_TOKEN_FILE`),
   readable by the service user only (`chmod 600`). A file the group or
   others can read is **not used**: the pass fails with that reason on the
   page and in the log until the mode is fixed;
3. typed on the Directory sync page: written to `directory_sync_token`
   (mode `0600`) in the data folder.

The token is never written to `config.json`, never logged and never returned
by any API: the page shows only whether one is set and where it comes from.

## Turning it on

Either in the dashboard (super admin, **Directory sync** page): Authentik address,
token, **Save settings**, **Test connection**, then tick **Enabled** and save.
Or on the server:

```json
"directory_sync": {
  "enabled": true,
  "authentik_url": "https://auth.example.org",
  "token_file": "/etc/meshrelay/directory_token",
  "interval_s": 60,
  "mass_change_percent": 10,
  "mass_change_min": 5,
  "delete_after_days": 7,
  "user_path": "",
  "ca_file": "",
  "phone_callsigns": "login",
  "takportal_agency_admins": false
}
```

or with `MESHRELAY_DIRECTORY_SYNC=1`, `MESHRELAY_DIRECTORY_URL`,
`MESHRELAY_DIRECTORY_TOKEN_FILE` (or `MESHRELAY_DIRECTORY_TOKEN`) and
`MESHRELAY_DIRECTORY_CA_FILE`. A setting given in the environment is shown
greyed out on the page and cannot be changed there.

These values apply while the variable is set; unlike other `MESHRELAY_*`
settings they are never written into `config.json` (a save from the dashboard
keeps the file's own values for them). A variable that is not set leaves the
setting to `config.json` and the page: an **Enabled** ticked on the page stays
on across restarts when `MESHRELAY_DIRECTORY_SYNC` is not set.
`MESHRELAY_DIRECTORY_SYNC=0` keeps the sync off (the page says so and the tick
is greyed out); once the variable is removed, the setting saved on the page
or in `config.json` applies again. To turn the sync off, untick **Enabled**
(or set `MESHRELAY_DIRECTORY_SYNC=0`, or `"enabled": false`).

### Set up by an installer

An installer (such as an infra-TAK module) can set up the connection and
leave the switch to a super admin. It starts the server with:

- `MESHRELAY_DIRECTORY_URL`: Authentik's base address
  (`https://auth.example.org`);
- `MESHRELAY_DIRECTORY_TOKEN_FILE`: the file holding a view-only token (see
  above). It must be owned by the user the service runs as and readable by
  it only (mode `0600`): a file the group or others can read is not used;
- `MESHRELAY_DIRECTORY_CA_FILE` only if Authentik's certificate comes from
  a private CA;

and does **not** set `MESHRELAY_DIRECTORY_SYNC`. The sync then stays off and
nothing is read. The start log says
`Directory sync: connection set up, not switched on (Directory sync page)`,
and the Directory sync page shows the address, that a token is present, that
the connection was set up by the installer, and a **Test connection** button
(it works while the sync is off). Ticking **Enabled** there (after a
confirmation) switches it on; the token is not entered again. The tick is
remembered across restarts. If the token file cannot be read or others can
read it, the page shows why and the tick is refused until it is fixed.

### The address from single sign-on

When no address is set and the dashboard's single sign-on is configured
(`MESHRELAY_OIDC_ISSUER`, e.g. `https://auth.example.org/application/o/meshrelay/`),
the page suggests the issuer's scheme and host (`https://auth.example.org`)
next to the address field. It is used only when you press **Use this
address** (or type an address) and save it with the token: saving other
settings never sends it.

### The token and the address

A token entered on the page is kept (file `directory_sync_token`, mode 0600,
in the data folder) with the address in effect when it was entered, the
environment's if `MESHRELAY_DIRECTORY_URL` set it, and it is never sent to
another address: if the address changes later (the environment's removed and
config.json holds another one, say), the page shows "enter the token again
for this address" and nothing is read until you do. (A token file written by
an older version, without the address, is used as before.)

The sync also keeps the address it last read (`last_url` in
`directory_sync.json`). When the address in effect is another one (changed
outside the page: the environment, config.json edited by hand), the sync
reads nothing (the pass shows **held**) and super admins see **The
directory address changed** until one of them confirms it on the Directory
sync page (**Read the new address**, `POST /api/directory-sync/address/confirm`
with `{"address": "<the address shown>"}`). A new address entered on the
page with its token needs no confirmation.

| Setting | Default | Meaning |
|---|---|---|
| `enabled` | false | off: nothing is read and nothing is changed |
| `authentik_url` | | Authentik's base address. `https://`; `http://` only for an address on this machine |
| `token_file` | | file holding the token (config.json or environment only) |
| `ca_file` | | PEM certificate(s) of a private CA for that address (config.json or environment only). TLS verification cannot be turned off |
| `interval_s` | 60 | seconds between passes (30 to 86400) |
| `mass_change_percent`, `mass_change_min` | 10, 5 | the mass-change guard, below |
| `delete_after_days` | 7 | days a user may be missing before the account is deleted; 0 = never |
| `user_path` | | read only users in this Authentik path and below it (e.g. `users/takportal`) |
| `phone_callsigns` | `login` | the callsign offered to the phones of the accounts the sync manages: `login` (none, the phone keeps its login name) or `agency_name` (`ACFD-JSMITH`); see "Phone callsigns" below |
| `takportal_agency_admins` | false | TAK Portal's agency admins are agency admins of the same agency here, through single sign-on; see "TAK Portal agency admins" below |

The first pass runs 15 seconds after the start, then every interval. A pass
in progress is shown on the page; **Sync now** starts one at once (refused
while the sync is off, or while one is running).

What to expect on the first pass: every agency is **Waiting for you** and no
account is created. Approve or link the agencies; their users are created on
the next pass.

## Safeguards

| Safeguard | Test |
|---|---|
| A failed read (network, TLS, HTTP error, bad JSON) changes nothing | `TestDirSyncPartialReadChangesNothing` |
| A partial or inconsistent read changes nothing: every page must report the same count and page total, the right page number and next page; no user may appear twice; the users returned must equal the count | `TestDirSyncPartialReadChangesNothing` |
| No user in scope while accounts are synced is a failed read, not "delete everyone" | `TestDirSyncZeroUsersIsAFailedRead` |
| Mass-change guard: the limit is the larger of `mass_change_min` and `mass_change_percent` % of the synced accounts (counted before the pass's own creations, or the most in the last 24 hours if that is more). Disables, moves, renames and agency renames are counted over a rolling 24 hours; deletes over the larger of 24 hours and `delete_after_days`. A pass that would take either total past the limit makes **none** of its guarded changes and pauses (creations and display names still go ahead), so the same change made in slices pauses too. A super admin sees the list and either **Apply this once** (type `APPLY`; applied only if the directory still plans exactly that list; those changes are then not counted against the next passes) or **Keep paused**. The window is kept in `directory_sync.json` | `TestDirSyncMassChangeGuard`, `TestDirSyncGuardWindow` |
| A move to another agency is never automatic: it waits for a super admin's approval (a notice while any wait); refused, it stays refused until the directory changes the agency again. An approval is for the directory username shown: if that changes before the move is made, the move waits for approval again | `TestDirSyncAgencyMove`, `TestDirSyncMoveRefused`, `TestDirSyncAgencyClaimByOneUser`, `TestRecheckApprovedMoveUsernameChanged` |
| New accounts per agency per pass: at most the larger of 50 and 20 % of that agency's synced accounts, except in the first 24 hours after the agency was approved or linked (the first load goes in one pass); the rest wait for the next pass | `TestDirSyncCreationCap` |
| A synced user out of scope now is disabled like a missing one; `is_active` false always disables | `TestDirSyncOutOfScopeSyncedDisabled` |
| Every change is checked again under the server lock when it is made (still the same linked account, no dashboard role) | `TestDirSyncApplyRechecks` |
| Accounts the sync did not create and was not handed (no `directory_managed` mark, whatever their external source) are never touched; a directory user whose name is taken by one is skipped and listed | `TestDirSyncNeverTouchesLocalAccounts`, `TestRecheckManualAuthentikLinkNotLocked`, `TestRecheckManualLinkNotDisabledBySync` |
| A directory user linked by hand to an account here is never adopted on its own: it is listed, with a notice, until a super admin hands the account over | `TestRecheckHandLinkNotAdoptedUntilHandedOver` |
| An account the sync creates or is handed carries the `directory_managed` mark from that same save; a relink keeps it and moves the record so that it is on disk under one identifier or the other at every point; the sync's own disable record is saved as soon as the disable is made: a server stopped mid-pass leaves no account the sync cannot recognise | `TestRecheckCreateRecordSavedFirst`, `TestDirSyncCreateOwnedWithoutRecord`, `TestDirSyncRelinkRecordOnDisk`, `TestRecheckDisabledAtSavedAtOnce` |
| A lost or moved-away `directory_sync.json` changes no account's owner; agency links are found again from the agencies' external IDs; the first pass holds all its changes for a super admin, with a notice; a missing agency link disables nobody at once | `TestDirSyncStateMovedAwayKeepsOwnership`, `TestDirSyncStateMovedAwayUnlinkedAgency`, `TestDirSyncNoStateNoAccountsNotHeld` |
| The mark is given once to accounts an older state file names, never by the external ID route; changing or clearing the external ID removes it; an import keeps it only with the source `authentik` | `TestDirSyncOwnershipMarkMigrationAndEnd` |
| A first pass after the state file was lost with nothing to change and no managed account in an unlinked agency holds nothing and ends the restart; with a change it holds | `TestDirSyncRestartedWithNothingToHoldClears` |
| The display name of a managed account is the directory's: an admin's change is refused (409), the pass sets it | `TestDirSyncDisplayNameFollowsTheDirectoryOnly`, `TestDirSyncOwnedFieldsRefusedOnUsersPage` |
| Directory users left out because a local account has their login name are counted in a notice until none remain | `TestDirSyncLocalNameNotice` |
| A change of the directory's radio callsign is in the activity log; the Users page shows it | `TestDirSyncDirectoryCallsignChangeLogged` |
| The status page's `next_run` is the loop's real next pass | `TestDirSyncNextRunIsTheRealNextPass` |
| A token entered on the page is used only for the address it was entered for; a pass against another address than the one last read waits for a super admin | `TestDirSyncDashboardTokenBoundToAddress`, `TestDirSyncAddressChangeHeld` |
| An older hand link (source `authentik`, the user's uid) can be handed over; a refused hand-over leaves no record | `TestDirSyncHandOverOlderUIDLink` |
| A synced user moved to an ignored agency is out of scope (disabled, deleted later); one moved to a waiting agency stays as it is for 7 days, with a notice, then is disabled | `TestRecheckIgnoredAgencyDisables`, `TestRecheckPendingAgencyNoticeThenDisable` |
| The sync never creates a dashboard login and never grants or changes a role; an account with a dashboard role (agency admin, dispatcher, super admin, or a linked dashboard login) is never renamed, moved, disabled or deleted by the sync: it is listed as skipped and super admins see a notice | `TestDirSyncNeverGrantsRoles` |
| TAK Portal agency admins: off unless switched on, and then nothing is read or changed that was not before | `TestPortalAdminSwitchOffIsAsBefore` |
| TAK Portal agency admins: a group name alone, an agency not approved, ignored or not from the directory, a person the sync did not read as a member, one group with two agency ids, and an old reading give no role | `TestPortalAdminRefusals` |
| TAK Portal agency admins: leaving the group, or being deactivated, ends the open dashboard sessions at the next pass; a failed read, or one without groups, ends none | `TestPortalAdminLostEndsSessions` |
| TAK Portal agency admins: the explicit groups win at the same rank; the first of several agencies is resolved the same way each time; password logins, disabled accounts and the sync's own work on the phone account are as before | `TestPortalAdminWithExplicitGroups`, `TestPortalAdminOfTwoAgencies`, `TestPortalAdminExistingGuards` |
| Agency switcher: only to an agency the person administers now (the last read recent, the agency still linked), never while disabled; a lost agency leaves the list; the old session and its sockets end at the switch; a page of the old agency cannot act on the new one | `TestAgencySwitch`, `TestAgencySwitchRefusals`, `TestAgencySwitchRoleLoss`, `TestAgencySwitchDisabled`, `TestAgencySwitchClosesSockets`, `TestAgencyPageGuard` |
| Dispatchers chosen here: admins of the agency only; bound to the permanent identifier; never more than dispatch, never over another role or a password login; ends with the mark, the account, the directory's membership or the sync; a rename keeps it, a move does not | `TestSSODispatchSignIn`, `TestSSODispatchWhoMayMark`, `TestSSODispatchSignInRefusals`, `TestSSODispatchOtherRolesWin`, `TestSSODispatchEnds`, `TestSSODispatchRaise`, `TestSSODispatchRenameAndMove` |
| A person without a role gets the same answer whether or not they are known, no session, and no route answers with data | `TestSSONoRoleSeesNothing` |
| Nothing is created for an agency until a super admin approves or links it | `TestDirSyncFirstSyncWaitsForApprovalThenCreates` |
| Approve all checks the whole list first (single-approval rules, still waiting, each agency and each ID once); one refused row changes nothing; super admins only; at most 200 rows; one pass is asked for | `TestDirSyncApproveAllAppliesAllAndOnePass`, `TestDirSyncApproveAllOneInvalidChangesNothing`, `TestDirSyncApproveAllDuplicatesInList`, `TestDirSyncApproveAllNoLongerWaiting`, `TestDirSyncApproveAllSuperAdminOnly`, `TestDirSyncApproveAllLimits` |
| Agency user limits and the server's account cap are respected (the rest is skipped and listed) | `TestDirSyncRespectsAgencyLimit` |
| Service, integration, mutual-aid and agency-less users are not synced | `TestDirSyncOutOfScopeUsersSkipped` |
| The sync re-enables only accounts it disabled itself; an admin's own disable is kept; an admin cannot enable an account the sync disabled | `TestDirSyncDisableEnableAndLocalDisableKept`, `TestDirSyncAgencyAdminCannotEnableSyncDisable` |
| The login name "directory sync" (any letter case or spacing) is reserved for every user and dashboard login | `TestDirSyncActorNameReserved` |
| A damaged state file (one that does not parse, or holds a null record) is never used or written over | `TestDirSyncStateNullRecords` |
| A rename keeps an enrolled phone signing in | `TestDirSyncRenameKeepsEnrolledPhone` |
| The token never appears in an API answer, the config file or the log | `TestDirSyncTokenNeverExposed` |
| TLS is always verified (a private CA only through `ca_file`); redirects are refused | `TestDirSyncTLSVerification` |
| Every route is super admin only | `TestDirSyncRoutesSuperAdminOnly` |
| Passes never overlap, and a pass stops at shutdown | `TestDirSyncPassesNeverOverlap`, `TestDirSyncStopsAtShutdown` |
| Off means off: nothing is read or changed | `TestDirSyncOffChangesNothing` |
| A change that cannot be saved stops the pass (nothing further is changed) | `TestDirSyncFailedSaveStopsThePass` |
| Settings are checked (address form, ranges, a new address needs the token again), all before the token file is written | `TestDirSyncSettingsRules`, `TestDirSyncTokenFilePermissionsAndSettingsOrder` |
| Phone callsigns: the derivation (suffix, prefix, punctuation, no abbreviation, the 32-character cut, an abbreviation equal to the login) | `TestDerivePhoneCallsign` |
| Phone callsigns: none for two accounts that would share one, one that is or looks like another account's login (also in a mutual-aid partner), another account's former login, a reserved name, an agency without an abbreviation; never for a gateway, a guest or an account the sync does not manage | `TestPhoneCallsignAssignments` |
| Phone callsigns: every sign-in path (password, device key, one-time QR, setup invite) carries `callsign=`; nothing with the setting off or for an account without one; the field is left out rather than pass 512 bytes, and only `ABBR-NAME` is ever sent | `TestPhoneCallsignSignInPaths`, `TestPhoneCallsignFieldLimits` |
| Phone callsigns: the account may JOIN with it and with its login (also on reconnect, and past the limit on new callsigns); another account is refused in any letter case and for a look-alike; with the setting off the name is free; a unit already online under it is not cut off | `TestPhoneCallsignJoinReservation`, `TestPhoneCallsignNotHeldBackAsNew` |
| Phone callsigns: a new abbreviation in the directory changes the callsign and frees the old one; a login made later with the same name ends the assignment; a real pass assigns them | `TestPhoneCallsignFollowsTheAbbreviation`, `TestPhoneCallsignFromASyncPass` |
| Phone callsigns: the setting is super admin only, checked, saved in `config.json` (the default is not written) and read back; the Users page shows the callsign or why there is none | `TestPhoneCallsignSettingAndUsersPage` |
| A custom callsign on a synced account wins, settles a collision and survives a pass; the login name stays the directory's | `TestCustomCallsignOnADirectoryAccount`, `TestCustomCallsignSurvivesASyncPass` |

Every change goes through the server's own code paths (the same as the Users
page), so it is in the activity log under "directory sync", with the same
checks and saves. Each pass logs one line with its counts; the page shows the
last pass and the users that were skipped and why.

## On the Users page

Accounts the sync owns carry a **Directory** badge. Their login name, display
name, agency and password belong to the directory: renaming, changing the
display name, moving, deleting or setting a password is refused (409), here
and through the API (checked in the handlers on the request as decoded, under
the server lock). Do those in TAK Portal; each pass sets the display name
from the directory's `name`. The QR code and disable still work. An admin's disable is
never undone by the sync. **Enable** is refused (409) for an account the sync
disabled: enable the person in TAK Portal, or clear the account's external ID
first to manage it here.

The radio callsign TAK Portal holds for the person (`radio_callsign`) is
shown in its own read-only **Directory callsign** column (and in Edit); a
change of it is written to the activity log. The callsign a phone joins with
is not set or checked from it. In TAK it is a second name of the account's
units: a person whose ATAK reports under it is not shown twice, and an agency
can name the relayed dots with it (docs/TAK_POSITIONS.md, "The directory's
radio callsign").

With **Phone callsigns** set to AGENCY-NAME (below), the same column (and
Edit) also shows the callsign the server offers the account's phones, or why
it offers none.

Only a super admin can change the role of such an account (an agency admin
gets 403): an account with a dashboard role is out of the sync's reach (it
is never disabled or deleted by it). When such an account has a dashboard
login and changes its own password, only the dashboard password changes: an
account the directory manages never gets a phone password.

Whether the sync disabled an account is read from the account's own disabled
record (disabled by "directory sync", a name no admin can have), so these
refusals hold whatever happens to `directory_sync.json`. While that file
cannot be read (the **cannot read its own state** notice), the sync cannot
check whether the directory still has the person deactivated: an agency admin
still cannot enable such an account, but a **super admin can**: that is the
way to let a person back in before the file is fixed. Then fix the file, or
move it away (see "The sync's own file" below).

## TAK Portal agency admins

Off by default. With **TAK Portal agency admins are MeshRelay agency admins**
ticked on the Directory sync page (super admin; `takportal_agency_admins`), a
person who is an agency admin in TAK Portal signs in to the dashboard through
single sign-on as **agency admin of the same agency**, with no
`meshrelay-<agency>-admins` group to make. It applies to every agency you
have approved or linked, and to nobody else.

**Turning it on lets TAK Portal decide who administers each synced agency
here**: whoever can make someone an agency admin there gives them the role
here too. It never gives super admin or dispatch (for dispatchers see
"Dispatchers chosen here" below).

What it needs: the sync on, single sign-on set up on the dashboard
(README, "Dashboard single sign-on") with the **same Authentik** the sync
reads, that provider in the subject mode "hashed user ID" (Authentik's
default) or "user UUID", and Authentik letting these people through to
MeshRelay (below). TAK Portal 2.1.5 or later is needed too: it stamps its
admin groups with the agency's permanent ID (the group attribute `agency_id`).

How a role is decided. TAK Portal keeps one Authentik group per agency for
its admins, `authentik-<COUNTY>-<ABBR>-AgencyAdmin`, with the agency's
permanent `agency_id` as a group attribute. Names change with the agency's
abbreviation, so a name alone gives nothing. Each pass keeps, per
`agency_id`, which groups of that form carry it and who their active direct
members are. At a sign-in **all** of these must hold:

1. the ID token's groups name such a group;
2. the token's `sub` is the `uid` or `uuid` of one of the members the sync read;
3. that `agency_id` is approved or linked here (not waiting, not ignored);
4. the read is recent: at most 15 minutes old, or three intervals if that is
   longer. While the directory cannot be read for longer than that, these
   people cannot sign in this way.

So a new agency admin gets in after the next pass (one interval). Someone who
tries earlier is asked to try again in a minute, and that try starts a pass.

| Case | Result |
|---|---|
| also in a `meshrelay-...` or super admin group | the highest role wins; at the same rank (agency admin) the explicit group wins, so `meshrelay-<agency>-admins` also picks an agency by hand |
| agency admin of several agencies in TAK Portal | all of them, one at a time: the sign-in starts in the agency of the person's own synced account when it is one of them, else in the first by MeshRelay agency ID (byte order), and **Working in** at the top of the dashboard's menu changes to another (docs/IDENTITY.md, "Admins of several agencies"). An agency gained later is there after the next sign-in |
| an agency admin of several agencies loses one of them | the agency they are working in: the session ends at the next successful pass, as below. Another one: it leaves the switcher, and the session goes on |
| removed from the group, deactivated or deleted in TAK Portal | the next successful pass removes the dashboard login and ends its open sessions; the phone account follows the usual rules |
| the switch or the sync is turned off on the page | the same, at once |
| a pass fails, or Authentik sends no groups | nothing ends; sessions run to their usual end |
| a password dashboard login with the same agency and name | refused as before: **Switch to single sign-on** |
| the account is disabled here | refused; also when it is the person's own synced account in another agency |

The person's **phone account** is not changed: its role stays `user`, and the
sync goes on renaming, moving, disabling and deleting it as the directory
says (like the account of any agency admin through single sign-on; only a
password dashboard login, a role set on the account, or a single sign-on
super admin takes an account out of the sync's hands). A person who
administers another agency than their own is linked to their own account.

The Users page shows "Agency admin of fire (TAK Portal)" on the account (super
admins see every agency the person administers, an agency admin only that
the person administers the agency they themselves are in); the
activity log has "from TAK Portal" on the sign-in, and an entry when the role
ends. A person with no phone account here is only in the activity log.

Not covered: extra admin groups typed into an agency's settings in TAK Portal
(they carry no `agency_id`), and members through a nested group. With
`user_path` set, admins outside that path are not read. Reading the groups
makes the answers larger; past 256 MiB in total the pass fails and says so.

### Letting them through Authentik

If Authentik itself guards the dashboard (infra-TAK does: an application in
front of the dashboard, and the application `meshrelay-oidc` behind the
sign-in button), people have to pass Authentik before MeshRelay sees them.
Which rule belongs on the application in front depends on who should get in:

| | A. Admins only | B. Everyone in the directory |
|---|---|---|
| Authentik lets through | TAK Portal agency admins and members of `meshrelay-...` groups | every signed-in user of the directory |
| who decides who gets a role | Authentik and TAK Portal; MeshRelay decides again | **MeshRelay alone** |
| dispatchers chosen on the Users page (below) | **cannot get in** | get in |
| what everybody else sees | Authentik's refusal | MeshRelay's sign-in page, and after single sign-on "No dashboard access" |

**B is needed for dispatchers chosen in MeshRelay.** What it changes: people
without a role reach MeshRelay's sign-in page, and so its password form.
MeshRelay is then the only thing between them and the dashboard; Authentik is
no longer a second barrier in front of it. A person without a role gets no
session and no data: only a page saying that their agency's administrator
gives access, with a link to the phone setup page when that is on. The answer
is the same whether or not MeshRelay knows them. The password form keeps its
own limits on wrong passwords. Take A when nobody is chosen as a dispatcher
here.

**A**: in Authentik, **Customization > Policies > Create > Expression
Policy**, then bind it to the application in front (**Applications >** the
application **> Policy / Group / User Bindings**) next to the binding that is
already there, with the application's policy engine mode **any** so the
existing binding for the administrators goes on working:

```python
return (
    ak_is_group_member(request.user, name__endswith="-AgencyAdmin")
    or ak_is_group_member(request.user, name__startswith="meshrelay-")
)
```

**B**: the same way, with a policy that admits every signed-in user, or an
application with no bindings (it admits everyone who can sign in). Service
accounts and users from outside need no way in, so this is the better rule:

```python
return request.user.is_active and request.user.type == "internal"
```

Either way, touch `meshrelay-oidc` only if it has a binding already: an
application with no bindings admits everyone (and MeshRelay refuses anyone
without a role), and a first binding would narrow it to the people the rule
names. If it has one, it needs the same rule as the application in front.

The rules only open the door; which role a person gets, if any, is decided by
MeshRelay. Rule A was checked on Authentik 2026.8 with the application's own
policy check: agency admins and Authentik's administrators pass, other people
do not. Rule B has not been checked on a live Authentik yet. Test yours with
the application's **Check access** for one agency admin and one ordinary
user. An infra-TAK update may set its own bindings again; check them after
one.

## Dispatchers chosen here

Everyone the sync manages is a **plain user**: a phone account, no dashboard
and no Command console. There is nothing to set for that. An agency admin (for
their own agency) or a super admin makes a person a **dispatcher** by setting
their **Role** on the Users page to **Dispatch (console access only)**. The
person then signs in with their TAK Portal account through single sign-on and
gets the Command console of that agency. No group is needed in Authentik;
MeshRelay only reads the directory, as before. Setting the role back to
**User** makes them a plain user again and closes their console at once.

Dispatch is in that list only for people the directory manages, and greyed out
while the person cannot be one. For anybody else, a dispatcher is a login with
a password of its own: **Create New User**, role Dispatch. Agency admins can
choose between User and Dispatch on a directory account; Admin stays with
super admins.

Authentik has to let these people through: rule B above. Single sign-on and
the subject mode are as for TAK Portal agency admins ("What it needs" above);
the `takportal_agency_admins` setting is not needed.

At a sign-in **all** of these must hold:

1. the token's `sub` is the `uid` or `uuid` of an active, ordinary user the
   sync read at most 15 minutes ago (or three intervals, if that is longer);
2. the directory puts that user in an agency linked here;
3. the person's own account here, managed by the sync, is marked in that
   agency.

| Case | Result |
|---|---|
| also an agency admin in TAK Portal, or in a `meshrelay-...` or super admin group | that role: the mark counts only for a person with no other role |
| dispatcher in two agencies | not possible this way: a person has one account here, in one agency, and is marked on it. `meshrelay-<agency>-dispatch` groups work as before |
| made Admin or Super Admin on the Users page (super admins) | one change: the dashboard password is asked for, the mark goes, the console closes, and they sign in with that password. Without a valid password, or for a disabled account, nothing changes |
| set back to User; account disabled, deleted or given another external ID here; sync turned off | the login and its sessions end at once |
| deactivated, removed, or put in another agency in the directory | they end at the next successful pass. A person moved to another agency is not a dispatcher there until marked again |
| renamed in the directory | nothing ends |
| a pass fails | nothing ends; a new sign-in is refused once the last good read is too old |
| the server was restarted | sign-in works after the first pass (15 seconds after the start) |
| a password dashboard login of the same agency and name | the mark, or the sign-in, is refused: single sign-on never takes it over |

The mark is on the account (`sso_dispatch` in `users.json`), bound to the
person's permanent identifier. It is not exported or imported. The Users page
shows Dispatch as the person's role and a marker with who chose them and, when
the mark is not in effect, why; **Group: Role** lists them together. Making and
removing one is in the agency's activity log.

## Phone callsigns

An account the sync creates has the directory username as its login name
(`jsmithacfd`), and a phone uses its login name as its callsign unless the
person changes it in the app. With **Phone callsigns** on the Directory sync
page (super admin; `phone_callsigns` in `directory_sync`) set to
**AGENCY-NAME (for example ACFD-JSMITH)**, the server offers each account the
sync manages a callsign made of its agency's abbreviation and its login name,
in capitals. The login name does not change, and phones keep signing in with
it. The default, **Login name**, offers nothing: phones behave as before.

How the callsign is made:

- the abbreviation is the one the directory holds for the TAK Portal agency
  the account's MeshRelay agency is linked to (TAK Portal's
  `agency_abbreviation`), in capitals, with only `A-Z` and `0-9` kept;
- the name is the login name in capitals, with only `A-Z` and `0-9` kept. When
  it ends with the abbreviation (and is longer), that end is removed;
  otherwise, when it starts with it (and is longer), that start is removed;
  otherwise it is used whole;
- the callsign is `ABBR-NAME`, cut at the end of the name to 32 characters
  (the phones' callsign field).

| Login | Abbreviation | Phone callsign |
|---|---|---|
| `jsmithacfd` | `ACFD` | `ACFD-JSMITH` |
| `acfd.jsmith` | `acfd` | `ACFD-JSMITH` |
| `jsmith` | `ACFD` | `ACFD-JSMITH` |
| `acfd` | `ACFD` | `ACFD-ACFD` |

An account gets no callsign, and its phones keep their own, when its agency
has no abbreviation (or none with a letter or digit), when nothing of the
login is left, or when the callsign would be:

- the same, in any letter case, as another account's callsign in the agency
  or a mutual-aid partner (then none of those accounts gets it: nobody wins by
  the order they were made in);
- the same as, or look like, another account's login name in the agency or a
  mutual-aid partner, or another account's former login name in the agency;
- a reserved name (`SERVER-NOTICE`, `DISPATCH-CENTER`, ...), or refused by the
  rules for new callsigns.

A handset with a person assigned to it (`HANDSETS.md`, "Assigning a person") is
offered that name instead, `SD7U1-SMITH`, whatever this setting is; the rules
above apply to it too.

An admin can set a **custom callsign** for one account (Users page, **Edit**;
`IDENTITY.md`, "Custom callsign"), a synced one included. It is offered instead
of the callsign made here, whatever this setting is. A pass never changes or
clears it, and it is one of the few things of a synced account that can be set
here. While it is in use the account's `AGENCY-NAME` callsign does not count in
the collisions above, so it also settles one: of two accounts that would both
be `ACFD-JSMITH`, give one a custom callsign and the other gets that name.

Otherwise only accounts the sync manages get one: never an LMR bridge's gateway login,
a guest, a guest event's login or an account made by hand. The Users page
shows the callsign under the directory callsign, or "login name" and the
reason. A rename in the directory changes the callsign with the login name; a
new abbreviation in the directory changes it at the next pass that reads it.

**At sign-in.** Every successful phone sign-in of such an account (password,
device key, one-time QR code, setup invite) ends its reply with
`|callsign=ACFD-JSMITH`, for example
`Authenticated|domain=a1|devkey=<64 hex>|callsign=ACFD-JSMITH` after a QR
code. The value only ever holds `A-Z`, `0-9` and one `-`; the field is left
out rather than make the reply longer than 512 bytes. An app that knows the
field takes the callsign before it JOINs. **Apps from before the version that
understands `callsign=` ignore it and keep their current callsign**; they
keep working unchanged.

**At JOIN.** The callsign belongs to its account the way its login name does:
another account that JOINs with it, in any letter case, is refused ("belongs
to another account"), and so is a look-alike of it. The account's own phones
may JOIN with it, with the login name, or with anything they could before;
the switch from the login name to the callsign is not held back by the limit
on new callsigns. A unit of another account that is online under the name
when it becomes someone's callsign is not cut off: while it stays, the
account's phone is refused ("in use by another account"), and its own next
JOIN under the name is refused. With the setting back on **Login name**, or
once an account has no callsign, the name is free again.

**What starts again under the new name.** Things kept by callsign start fresh
when a phone moves from its login name to its callsign: its unit status on
the dispatch console, its message threads on other phones, and its dot in
TAK (the uid is made from the callsign: the old dot is withdrawn once the old
callsign's unit times out, about 30 seconds after the phone stopped using
it, 75 in low-power mode). Its account, device keys, LMR transmit lists (kept by account) and
everything else kept by account are unchanged; recordings and transcripts
made before keep the name they were made under.

## Rename, disable and delete in detail

- **Rename** (username changed in TAK Portal): the account keeps its phones,
  history and QR keys; the old name is kept as a former login name so enrolled
  phones sign in as before. If the new name is taken by another account, or
  held after a recent delete, the user is skipped and listed; nothing changes
  until it is free.
- **Moved to another agency**: if that agency is linked, the move is listed
  under **Moves to another agency** on the Directory sync page and super admins
  see a notice. Until a super admin approves it the account stays where it is,
  enabled (a username change is still followed there). Approved, the next pass
  moves it (a guarded change) under the directory username shown when it was
  approved; if the directory changed the username meanwhile, the move waits
  for approval again. Refused, it stays where it is until the directory
  changes its agency again. If the new agency still waits for a decision, the
  account stays where it is, as it is (not renamed, and not enabled if it is
  disabled), with a notice; after 7 days it is disabled until the agency is
  decided. If the new agency is ignored, the account is out of scope:
  disabled at once and deleted after `delete_after_days`.
- **Disabled in Authentik**: the account is disabled with the reason
  "disabled in the directory"; enabling it in Authentik enables it here.
- **Deleted in Authentik**: disabled at once ("missing from the directory"),
  deleted after `delete_after_days`. Until then nothing is lost; a user who
  comes back is enabled again. An account with a dashboard role is never
  disabled or deleted by the sync: it is listed for an admin, with a notice.

## Turning it off

Untick **Enabled** (or `MESHRELAY_DIRECTORY_SYNC=0`, or `"enabled": false`).
Nothing is read any more, and **every account stays as it is**: synced accounts
keep working, keep their link and their badge, and nothing is disabled or
deleted. Turned on again later, the sync carries on from where it was.

To take accounts out of the directory's control for good, remove their link
(`PUT /api/users/{username}/external-id` with `external_source` and
`external_id` both `""`, docs/IDENTITY.md); the sync then never touches them
again, and drops its record of them on the next pass.

## The sync's own file

The sync's own records are in `directory_sync.json` in the data folder (next to
`users.json`): agency decisions, user records, pending moves, the
mass-change guard's window (`guard`) and the address it last read
(`last_url`). A damaged one (it does not parse, or holds a null record) is
never written over: the sync stops and super admins see a notice. Fix it, or
move it away.

Moving it away (or losing it) is safe for the accounts: the ones the
directory manages stay its own (the `directory_managed` mark in `users.json`),
admins still cannot rename, delete, give a password to or enable what the
directory disabled, and no account is created twice or listed as "linked by
hand". What is lost, and what a super admin must redo:

- agency approvals: an agency linked here is found again from its MeshRelay
  agency's external ID (`takportal/<agency_id>`); every other agency waits
  for a decision again, and **ignored agencies must be ignored again**;
- **pending moves** must be approved or refused again;
- "Follow the directory's name" is off for every agency until it is ticked
  again;
- the mass-change guard's rolling window starts empty.

So that nothing is applied on a guess, the server then raises the notice
**The directory sync started again** and every pass holds **all** of its
changes (new accounts included), listed on the Directory sync page, until a
super admin chooses **Apply this once** (or **Keep paused**). Managed accounts
whose directory agency is not linked here are counted there: link those
agencies first; until they are linked those accounts stay as they are (for
7 days, then they are disabled until the agency is decided). The records are
rebuilt from the accounts and the directory read: an account the sync had
disabled is recognised from its disabled record and is enabled again when
the person is reactivated; a managed account missing from the directory has
its delete period start on that pass. On a new server (no account managed
yet) nothing is held, and neither is a first pass with nothing to change and
no managed account in an agency not linked here: the notice then ends by
itself (the activity log says so), and only the decisions listed above are
left to redo.

## Troubleshooting

| Symptom | Cause and fix |
|---|---|
| "no API token is set" | enter one on the page, or set `token_file` / `MESHRELAY_DIRECTORY_TOKEN` |
| `HTTP 401` | the token is wrong, revoked or expired: make a new one |
| `HTTP 403` | the service account lacks **Can view User** |
| "is not the JSON Authentik sends", "has no pagination or results" | `authentik_url` is not Authentik's base address (it must not end in `/api/v3`, and no proxy login page may sit in front of the API) |
| "answered with a redirect" | set the address it redirects to (often `http://` to `https://`, or a missing path) |
| certificate errors | the address's certificate is not trusted: fix its chain, or set `ca_file` for a private CA |
| "the directory changed during the read" | someone edited users while the pages were read; the next pass reads again |
| "more than the 200000 the sync reads" | set `user_path` to the folder TAK Portal's users are in |
| "returned no user in scope while N accounts are synced" | the token lost its rights, `user_path` is wrong, or TAK Portal's users lost their `agency_id`; nothing was changed |
| **Paused** banner | the mass-change guard: check the list. If it is right (a real re-organisation), **Apply this once**; if not, fix the directory and keep it paused |
| A user does not appear | see **Users not synced in the last pass**: agency waiting or ignored, a name taken, an agency full, or out of scope |
| **Directory users not managed: a local account has their login name** banner | a local account (one whose external ID was cleared, for instance) has the login name of that many directory users, so the sync does not create them; **Show the list** opens them. If intended, nothing is needed; otherwise rename or delete the local account and the next pass creates the directory's. The banner ends when none remain |
| "the token file ... can be read by other users" | the file is not used until it is `chmod 600`, owned by the service user |
| **Accounts wait to be moved** banner | the directory put synced accounts in another agency: approve or refuse each move on the Directory sync page |
| **Synced accounts wait for an agency decision** banner | the directory put synced accounts in an agency that waits for you: approve, link or ignore it within 7 days, or they are disabled |
| **The directory sync started again** banner | `directory_sync.json` was missing: the managed accounts stay the directory's; decide the waiting agencies (ignore again the ones you ignored), the pending moves and "Follow the directory's name" again, review the held pass and **Apply this once** |
| **The directory address changed** banner, a pass **held** | the address in effect is not the one the sync last read: if it is right, **Read the new address**; if not, fix the server settings |
| "enter the token again for this address" | the token on the page was entered for another address: enter it again (or a new one) with this address |
| **Directory users already linked by hand** banner | a super admin linked accounts by hand to these people's single sign-on identity: if the directory should manage them, **Let the directory manage this account**; otherwise nothing is needed |
