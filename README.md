# MeshRelay Server

A high-performance Push-to-Talk relay server written in Go, designed to work with the MeshRelay Android app. Routes voice and text messages between clients over the internet.

## Quick Install (Ubuntu/Debian)

```bash
git clone https://github.com/RyanR3/MeshRelayServer.git
cd MeshRelayServer
sudo ./install.sh
```

`install.sh` builds the server from source. It uses the Go already on the machine when it is
at least the version on the `toolchain` line of `go.mod`; otherwise it downloads that Go
release from go.dev for this machine (checked against go.dev's published SHA-256) into
`/usr/local/lib/meshrelay-server/`, without touching any Go the system already has. The
machine needs internet access for that and for the Go modules.

Clone as your normal user, somewhere the service user `ptt` can reach. A home folder works:
where `ptt` cannot pass through a parent folder (Ubuntu's home folders are `750`),
`install.sh` grants `ptt` alone the right to pass through it with an ACL (installing the
`acl` package if needed) instead of opening the folder to everyone. `/opt/MeshRelayServer`
owned by your user works as well.

Dashboard: `https://your-server-ip:8080` (a new install serves it over HTTPS with the server's
own certificate; `install.sh` prints its fingerprint to compare with your browser's). Reach it
from your own network or a VPN, never through a port forward: see
[docs/HARDENING.md](docs/HARDENING.md) for the firewall, sandbox and backup checklist.
Login: `admin`, with the one-time password the server writes on first start to
`initial_admin_password.txt` in its data folder, readable by the service user only
(`sudo cat /opt/MeshRelayServer/initial_admin_password.txt`, or wherever you installed it;
`install.sh` prints the exact command). You set a new one at first sign-in, and the file is
deleted once you have. The password is never written to the log.

### Update

As the user who cloned the repository:

```bash
cd MeshRelayServer
git pull
sudo ./install.sh
```

Your config, users, and agencies are preserved on update. The checkout stays yours; the
server's own files (`config.json`, `users.json`, `web_admins.json`, recordings, ...) and the
binary belong to `ptt`, and `install.sh` leaves them as they are.

**Installed with `install.sh` from v4.10.1 or earlier?** That version gave the whole folder
to `ptt`, so `git pull` as yourself fails ("dubious ownership"). Update once with:

```bash
cd MeshRelayServer
sudo -u ptt git pull
sudo ./install.sh
```

`install.sh` hands the checkout back to you (the server's files stay with `ptt`); after
that, the normal `git pull && sudo ./install.sh` works.

The dashboard's own updater (Settings) replaces the binary and `web/`. After using it,
`git status` shows the changed `web/` files; run `git checkout -- web` before the next
`git pull` (`install.sh` rebuilds the binary from the checkout anyway).

## Ways to run it

The same source runs three ways:

- **Standalone (above):** a systemd service, updated from the dashboard. The update check
  and the speech-to-text helper download use the public GitHub releases, no token needed.
  GitHub allows 60 unauthenticated API calls an hour per address, so the server asks at most
  once every 10 minutes and shares the answer between dashboards; a `github_token` left in an
  older `config.json` is ignored and removed at start-up.
- **Docker:** `docker compose up -d --build` with the included `Dockerfile` and
  `docker-compose.yml`. Non-root, read-only, data in the `meshrelay-data` volume.
  The dashboard listens on 127.0.0.1:8770 for a reverse proxy in front.
- **[infra-TAK](https://github.com/takwerx/infra-TAK):** installed and updated by infra-TAK's
  MeshRelay module. It runs the Docker image in managed mode (`MESHRELAY_MANAGED=infratak`):
  the dashboard's self-update is off, Caddy fronts the dashboard, sign-in can use Authentik
  (OpenID Connect), and the module links MeshRelay to the TAK Server on the same box.

Every setting can come from `MESHRELAY_*` environment variables (see `infratak.go`).

## Features

- **Real-time Audio Relay**: Low-latency audio packet forwarding
- **Multi-Channel Support**: 20 independent channels (matching Android app)
- **Text Messaging**: Relay text messages between clients
- **Web Dashboard**: Real-time monitoring and management
- **Client Management**: Automatic timeout and cleanup
- **Statistics Tracking**: Monitor packets, bandwidth, and connections
- **WebSocket Updates**: Live dashboard updates
- **TAK Server links**: each agency can connect its dispatch console to its own TAK Server
  (TAK users on the map, GeoChat both ways, emergencies both ways, LMR and shared-channel markers).
  A super admin can also set up one **master TAK server** for the whole server; agencies
  that switch on "Share with the master TAK server" (off by default) send their alerts,
  radio-channel markers and console messages to it and see its TAK users and alerts on
  their consoles. In TAK the master is one contact: a console's message goes out from it with
  the agency's name in front (`[Alpha] ...`), and MeshRelay remembers (in memory) which agencies
  wrote to which TAK user. The contact's name and team colour in TAK (Cyan unless changed;
  `color` in `PUT /api/tak-master`) are set on the master settings; agency links always show
  as Cyan. A TAK user's message to that contact goes to every agency that wrote
  to that user in the last 12 hours and still shares; when none did, it goes to the **home
  agency** the super admin picks on the master settings (if none is picked, the agency
  `default`, otherwise the first agency). The home agency always takes part. When an agency's
  own link and the master go to the same TAK server, items are sent once and each TAK user is
  shown once. A console message to one TAK user is addressed to that user's UID, so the TAK
  Server delivers it to that user only.
- **How the TAK server is recognised**: on every connection (streaming and API ports, agency
  links and the master) the TAK server's certificate must chain to the CA stored at enrollment.
  A certificate whose key usage excludes server authentication (an ATAK user's client
  certificate) is refused outright, also at a link's first connection and with no CA stored
  (a link that already had exactly that key pinned keeps it, with a warning in the log). A
  CA-signed server certificate is accepted (renewals included) and its key is recorded; one
  with no key usage at all, or whose names do not include the configured address, is
  accepted too but logged once as a warning (certificates without names are not compared:
  TAK servers are often reached by an address their certificate does not name). With
  `"tak_strict_server_cert": true` in `config.json`, only a server certificate that names
  the configured address is accepted on the CA; anything else must be the recorded key, and
  a link with no recorded key does not trust anything else on first use either (it waits for
  an admin's "Trust new certificate", below). Without strict mode, any certificate when
  enrollment returned no CA is accepted only with the recorded key: the first one seen is
  pinned (trust on first use; for links set up with an earlier version that is the first
  connect after the upgrade, and the log says so with the fingerprint). A different key is
  refused: the link stays down, the log and activity feed say so, and Settings > TAK Server
  shows the new fingerprint with a "Trust new certificate" button. Every time the recorded
  key is created or moves (a first connection, a renewed or new certificate accepted on the
  CA) and when a client-certificate key recorded before these checks is still in use, super
  admins see a dashboard notice with the certificate's subject and key fingerprint (also in
  the log and activity feed): "This is expected" dismisses it, "This was not me" clears the
  recorded key and turns the link off. Enrolling again clears the record. The streaming and API connections, like
  enrollment, refuse addresses on this machine and link-local ones unless a server admin
  set the link up (links already pointing at this machine keep working), and changing any
  port needs the TAK password again.
- **Emergency alerts on TAK**: the server's 911 alert is placed at the unit's own position
  (from the alert, the phone's location reports, or the unit's TAK position), draws no line
  to the dispatch contact, names the unit, and is sent again every 4 minutes while the
  emergency lasts. When the unit's ATAK raises its own alert, the server does not add a
  second one. (The TAK Server itself repeats a 911 alert to its clients every 3 seconds;
  that is expected.)
- **Emergencies across agencies (docs/EMERGENCY.md)**: an emergency reaches the whole
  agency of the unit and, as if they were in that agency, the phones and consoles of other
  agencies that have a mutual-aid or shared channel on in common with the unit (the unit
  selected or always-listening to it, they tuned or always-listening to it). They get the
  alert, named `callsign [Agency]`, and the unit's emergency audio on their own EMERGENCY
  channel; TAK alerts, LMR bridges and clearing stay with the unit's agency. Server setting
  `cross_agency_emergency` (default on) turns it off. The `[Agency]` name is fixed for the
  life of the emergency (renaming the agency does not ring every phone again).
- **Emergency delivery (docs/EMERGENCY.md section 6)**: every clear a phone gets is sent
  three times (now, after 1 s and after 3 s; the repeats name the EMERGENCY channel, where
  nothing is ever raised, so they are harmless and never ring). A phone that signs in during
  an emergency of its agency is sent it once (at most once per 5 minutes per emergency); a
  phone of another agency on the common channel likewise. Moving, deleting or disabling the
  account that raised an emergency ends it (it used to stay up for 30 minutes).
- **Web browser guests (docs/WEB_GUESTS.md)**: a guest event can give out a web link and QR
  code next to, or instead of, the app QR. A guest opens it in a phone browser, types a name
  and can listen, push to talk and share a position on the event's channels (the event's own
  channel and the agency's channels the admin ticked), and nothing else: no texts, emergencies,
  direct talk or other channels. Up to 50 guests and 20 channels per event; deleting or
  expiring the event ends app and web guests together. Needs HTTPS; works in a current Chrome on
  Android; an iPhone needs iOS 26 or later (not yet confirmed on an iPhone).
- **MeshRelay positions in TAK (docs/TAK_POSITIONS.md)** (off by default, per agency, in
  Settings > TAK Server): the positions of the agency's MeshRelay units (app users sharing
  their location, web guests) go into TAK as friendly ground-unit dots named with their
  MeshRelay callsign, through the agency's TAK connection and, for an agency sharing it, the
  master TAK server. By default they are not TAK contacts; with **List these units in TAK
  contacts** ATAK lists them, but messages sent to them from TAK are not delivered: the TAK
  server routes a direct message only to the connection that announced that callsign, which no
  relayed unit has, so it drops the message and reports a delivery failure. A new fix goes out
  at most every 5 s, an unchanged one every 60 s while it is under 5 minutes old, stale after
  150 s; a unit that leaves, is disabled, or a web guest whose event ends is withdrawn at once.
  Only the agency's own units, never one whose own ATAK already reports to that TAK server
  under the same callsign, or, for an account the directory sync manages, under its radio
  callsign in the directory (unless that callsign names someone else in the agency); **Name
  units with their directory callsign** names those dots with it. TAK groups are chosen per direction: **Send to** (TAK's IN
  direction) is where everything the connection sends goes, these dots included (TAK has no
  choice per message); **Listen to** (OUT) is what dispatch sees. A connection saved with one
  list keeps it for both.
- **One console entry per person**: a user signed in to MeshRelay whose ATAK also reports
  to TAK (under the same callsign, or under the directory's radio callsign as above) is
  listed once. Texts to them go to the MeshRelay app, or as ATAK chat for users of
  the MeshRelay ATAK plugin.
- **Self-service phone setup (docs/SELF_ENROLL.md)**: with single sign-on configured and
  `self_enroll` on, a person with a phone account opens `https://<host>/enroll`, signs in
  with their organisation account and gets their own one-time QR code (the dashboard's
  kind, unchanged for the apps). Nothing else: no dashboard access, no role. People are
  matched only by the provider's subject: accounts must be linked by the directory sync or
  by a super admin setting the external ID (source `sso`); never by name or e-mail.
  Never for disabled, guest, gateway or server admin accounts; each agency can switch it
  off, or allow only a first phone. At most 3 codes per person per hour and 10 per day; each
  code is in the agency's activity log with the address it was asked from. When a code sets
  up another phone for an account, its phones online get a text and admins a dashboard
  notice. Suits a TAK Portal "Setup My Device" card of type web (without the ATAK
  enrollment QR or `{token}`).
- **Setup invites (docs/SETUP_INVITES.md)**: for a person who is not there to scan a QR code,
  the Users page's **Invite** makes a one-time code (`xxxxx-xxxxx`, typed with or without the
  dash) and a link to the public `/setup` page, which opens the app or shows what to type. It
  works once, like a QR code (the phone gets its own key), for 1 to 72 hours
  (`setup_invite_max_hours`). The server keeps only verifiers of the code; the link's details
  ride after `#` and never reach the server. It ends when cancelled or replaced, when the account
  is disabled, deleted, renamed, moved, has its password reset or its phones signed out, and
  after 20 failed sign-ins for the login name.

- **Handset management (docs/HANDSETS.md)**: the dashboard's **Handsets** page sets a profile
  for an agency's Siyata SD7 handsets (top display, key actions including Contacts and Dual PTT,
  channel knob, SOS key, each not managed, set, or set and locked) and their body cam stream setup, sent to every handset
  of the agency inside its secure session. The body cam password is write-only (shown as XX).
  The page also lists each handset's last report: model, app version, battery, network, body
  cam state, applied profile version and whether it is online. A person of any agency on the
  server can be assigned to a handset there (a label, it gives no access): it is then shown
  as `SD7U1-SMITH` (handset login and last name) on phones, the console and TAK, with no change
  on the handset, which reconnects by itself.
- **Body cam videos from a handset (docs/HANDSET_VIDEO.md)**: an admin asks a handset for its
  recordings on the Handsets page (**Videos**); its user answers yes or no on the handset. A yes
  lets the agency's admins list the recordings for an hour and pick some, which the handset
  uploads to the server over HTTPS, to be downloaded in the browser. Every step is in the
  activity log.
- **Custom callsign (docs/IDENTITY.md)**: an admin can give one account's phones a callsign of
  its own (**Edit** on the Users page, **Change name** on the Handsets page), also on an account
  the directory manages. It wins over the directory's `AGENCY-NAME` and a handset's
  `SD7U1-SMITH`; back on **Automatic** those apply again. It is per login: use it for logins
  with one phone.
- **Body cam viewer (docs/HANDSETS.md)**: while a handset's body cam is on, the Command console can
  watch it (same access as the unit's position): the stream is relayed by the server itself
  (no media server setting, the stream login never reaches the browser; AAC sound too, muted
  until the dispatcher unmutes it; the profile can turn the handset microphone on or off); one
  published over SRT or RTMP is read back over RTSP from the same media server (read port and TLS set in the
  profile), in a panel or popped out into a window of its own. A set viewer address plays over WebRTC from the media server instead. The unit's TAK position carries
  the RTSP video link and a cone showing where the camera points.
- **Groups made on the phones (Ad-hoc groups, below)**: a user makes a group in the app from units
  of the agency and its mutual-aid partners. It has no time limit and is kept across a restart; a
  member leaves only by choosing "Remove group" in the app. Admins see their agency's groups on the
  **Mutual Aid** page, where they can add members, take one out or remove the group.
- **Recordings on the Command console**: the radio log and the History tab replay a transmission
  and download recordings as WAV files, with the pauses where they were.
- **The dispatch console inside another web app (docs/CONSOLE_EMBED.md, docs/CONSOLE_PROTOCOL.md)**,
  off by default: a web app at an address you list (`console_origins`), a map for example, can offer
  the console of the person who is signed in to the dashboard: talk and listen, units, messages,
  emergencies, body cams and the recordings that person can play. It works beside the Command page;
  each account can have one of each open.

- **Accounts (docs/IDENTITY.md)**: renaming a login (or moving it to another agency) keeps the
  phones enrolled by QR code signing in with their old name, with their device key only; the old
  name stays reserved until no phone uses it (shown and releasable in the user's Edit dialog).
  Accounts can be **disabled** and enabled again (by a super admin, or an agency admin for its own
  agency): no sign-in by any path, live sessions end with a notice, phones and history are kept
  and no new QR is needed afterwards. Guests an account invited from the app are cut off while it
  is disabled (and let back in when it is enabled). Accounts and agencies can carry an **external ID** (super
  admin) linking them to an outside directory, for a later sync.
- **Directory sync from Authentik (TAK Portal)** (off by default): a read-only copy of the
  users TAK Portal keeps in Authentik, read every minute with a view-only API token. New
  users get phone accounts (no password, no dashboard role), renames keep enrolled phones
  working, an agency change waits for a super admin's approval before the account is
  moved, users disabled, removed or out of scope in Authentik are disabled here (removed
  ones are deleted after 7 days); accounts with a dashboard role are never disabled or
  deleted by it (a notice asks an admin). Users are keyed on Authentik's
  permanent `uuid`, agencies on TAK Portal's `agency_id`; nothing is created for an agency
  until a super admin approves or links it. A failed or partial read changes nothing, and a
  pass that would take the disables, moves and renames of the last 24 hours (or the
  deletes of the delete period) past the guard pauses for a super admin.
  Accounts not created by the sync are never touched, including accounts a super admin
  linked by hand (source `sso`) unless a super admin hands one over on the Directory sync
  page. Optionally (**Phone callsigns**, off by default) the server offers the phones of
  synced accounts a callsign made of the agency abbreviation and the login name
  (`jsmithacfd` in ACFD: `ACFD-JSMITH`) in the sign-in reply (`|callsign=`); apps that
  do not know the field keep their callsign. Super admin page **Directory sync**;
  details in `docs/DIRECTORY_SYNC.md`.
- **Admins managing admins**: an agency admin may disable, delete or rename another admin of its
  agency (not set its password, role or QR code). The activity log says who created, renamed,
  disabled, enabled or deleted an account, and who set a password or changed a role; when one
  admin disables, deletes or renames another, a marked "Admin action" entry is added. After an
  agency admin deletes or renames an admin account, that login name (in any letter case) cannot
  be created or taken by a rename by anyone but a super admin in that agency for 30 days
  (`held_login_names.json` next to `web_admins.json`). The same goes for an LMR bridge's gateway
  login and for promoting an account to admin under that name, and for names that only look like
  it (other scripts' look-alike letters, full-width forms, combining marks, odd or doubled spaces,
  trailing dots or a trailing " (label)"); an in-app guest invite gets the next free name. A
  refusal says why and is logged.

## Radio (LMR) bridges: who can transmit

An LMR bridge puts a radio channel on the phones of every agency it is shared with.
Everyone it reaches can always **listen**. Who may **key the radio** is set per bridge on
the LMR Bridges page ("Who can transmit"):

- **Everyone it is shared with**: the default, and how bridges worked before this setting.
- **Only my agency**: only users of the agency that owns the bridge.
- **Only the agencies and users I choose**: whole agencies, and/or single user accounts.
  The owning agency is not included unless it is chosen. A grant to a user does not let
  that agency's dispatch console transmit; a grant to the agency does.
- **Nobody (listen only)**: no phone, console or emergency keys the radio.

When a phone that may not transmit presses PTT, the server refuses it with the reason
("Listen only" or "You can't transmit on this radio channel"; how it is shown is up to the
app) and its audio does not reach the radio. The guest setting
and the 60-second transmit limit still apply to everyone who may transmit. The gateway's own
audio (what the radio receives) is never held back, but only on its own bridge's channel:
tuned to any other bridged channel, the gateway account follows that channel's rules like any
phone. An agency's emergency audio goes to its
emergency LMR bridge only if that bridge lets the agency, or the unit's account, transmit.

Channel text on a bridge channel follows the same choice: a phone that may not transmit
there cannot send channel text there either (it is told "Your message was not sent", at
most once a minute). A unit in emergency, and private messages, are not affected.

**Share with every agency** (server admin only) gives a bridge to every agency on the
server, including agencies added later, without listing them. Guest-event agencies still
need a direct share. It can only be turned on once a transmit choice other than "Everyone"
is set, so a radio shared with everyone is never open to everyone by accident. The owning
agency sees the switch and can turn it off. Sharing a bridge does not put other agencies'
users in an agency's contact list; only mutual aid does that.

**Recordings and transcripts of a bridge's channel** belong to the agency of whoever was
heard: what the radio received to the owning agency (the gateway signs in there), a phone's
transmission to that phone's agency. Every agency the bridge serves sees all of them on the
bridge's channel: the phones' channel History (with live transcripts and replay) and the
Command console's Recordings, where another agency's talker shows as "callsign (Agency)".
An agency sees what was recorded from the moment the bridge was shared with it (or shared
with every agency, or the agency was created, whichever is later), never older traffic, and
nothing recorded before the bridge itself was created, so a channel number reused by a new
bridge never shows an earlier bridge's traffic. Taking an agency off the bridge hides the
other agencies' recordings from it at once; sharing it again starts again from then. A
bridge saved by an earlier version counts its existing shares from the first start of this
version. Recordings in an ad-hoc group stay for the group's members only. The radio's
traffic is recorded and transcribed as the owning agency's Radio Recording settings say.

**One talker per radio:** whatever floor control says (it works per agency), only one phone
or console at a time keys a bridge's radio. While someone is talking, a second talker, from
the same or another agency, is held off and sent "busy" with the talker's name; the radio is free again
half a second after they stop. Emergency audio takes the radio over from a normal talker.

### A radio behind a shared channel

The owner of a shared channel can link **one of its own** LMR bridges to it (Shared Channels
page: open the channel, **Radio** tab). Everyone who can listen to the shared channel then hears the radio's
traffic there: found in the catalog, statewide if the channel is shared with every agency,
without the bridge being pushed to every phone and without merging contact lists. The
bridge keeps its own LMR channel (100-149) and works there exactly as before, for older
apps, the ATAK plugins and the console; to have the radio only on the shared channel, stop
sharing the bridge with other agencies. A bridge feeds at most one shared channel, and only
an admin of the agency that owns **both** (or the server admin, still only within one
agency) can link them: a bridge an agency merely has shared with it is never linked.

**Transmitting over the radio from the shared channel is off** until the owner switches on
"Everyone who can talk on this channel can transmit over the radio". With it on, the
**shared channel's own settings** decide who keys the radio: everyone who may talk there
(its listen list or every agency, its "Who can talk", its guest setting), whether or not
the bridge itself is shared with their agency. The bridge's own sharing and "Who can
transmit" govern only the bridge's own channel. The Radio tab always shows "Can key the
radio now: ...", turning transmit on says who that will be and asks first, and any later
change of the shared channel that lets more people key the radio asks again (see below).
One person at a time across the shared channel and the bridge's own channel: two people on
the two channels are never put on the radio together. Pausing the bridge, disabling either
side, or the gateway being offline stops it at once. Text messages and emergencies never
cross the link. Every keyed transmission from the shared channel is logged with the talker
and agency (server log per transmission, activity log per talker every ten minutes). Details
for client implementers: `docs/SHARED_CHANNELS.md` section 13.

### Who can key the radio (for the licensee)

A MeshRelay LMR bridge is controlled by the agency that owns it, the licensee of the radio:

- **Only the owning agency** creates the bridge, holds the gateway login, decides who it is
  shared with and who may transmit ("Who can transmit": everyone it is shared with, only the
  owning agency, chosen agencies and users, or nobody), and can **pause** it from the
  dashboard at any time. Paused, the server sends the gateway nothing and the gateway
  inhibits its transmitter.
- **Through its own channel**, the radio is keyed only by phones and consoles of agencies it
  is shared with that its transmit rule allows; guests only where allowed; one transmission
  at most 60 seconds (counted per login and per phone, so a new callsign does not start
  the count again, and per login on each radio, so switching to a shared channel linked
  to the same radio does not either); per phone (not per login, so a shared crew
  login's phones never spend each other's), `radio_airtime_per_phone_s` seconds of
  keying on one radio (default 180, refilled one second every two: several minutes of
  full-length overs with short pauses fit, then about 20 s of rest); whoever talks, a radio
  keyed without a break (no gap over a second) for `radio_max_continuous_s` (default
  120) is held off for 2 seconds so it unkeys; one talker at a time. A cut talker gets
  the usual "Transmit limit" notice and a text saying why. A person-to-person packet addressed to the
  gateway's login is refused: the radio is reached only through its channel.
- **There are two separate ways to give another agency the radio, each with its own
  control.** (A) *Share the bridge*: its channel (100-149) is pushed to every device of
  that agency, and the bridge's sharing list, "Who can transmit" and guest setting decide
  who keys it there. (B) *Link the bridge into a shared channel* that people find and add
  if they want (a mutual-aid channel, say): the shared channel's own settings decide. Use A
  when an agency should always have the radio; use B for an opt-in channel.
- **Through a linked shared channel** (B), the radio is keyed only if the owning agency
  linked it **and** switched transmitting on; then **everyone who may talk on the shared
  channel** keys it: its listen list (or every agency), its "Who can talk" (everyone who can
  listen, only the owner, chosen agencies and users, or nobody) and its guest setting. The
  bridge does **not** have to be shared with those agencies, and the bridge's own "Who can
  transmit" and guest setting are **not** consulted for them. What the licensee still
  controls: only the agency that owns **both** the bridge and the shared channel (or the
  server admin) can link them and turn transmitting on, and only that agency sets the shared
  channel's listen and talk settings; it can turn transmitting off, unlink, or pause the
  bridge at any time. The 60-second limit (consoles included) and one talker at a time
  apply as on the bridge's own channel. Linking a different bridge in place of one always
  starts listen only.
- **Confirmations.** Turning transmitting on says who will be able to key the radio and asks
  first. With transmitting on, any change of the shared channel that lets more people key
  the radio (adding an agency, a wider "Who can talk", more chosen agencies or users,
  letting guests talk) asks again ("this also lets them key the radio ..."); when the result
  would be every agency on the server it is the stronger "every agency" question. Scripted
  clients get HTTP 409 with `confirm` naming the field to set (`confirm_radio` or
  `confirm_every_agency`). The bridge's card on the LMR Bridges page shows "Also keyed from
  shared channel ...: <who>", and the activity log records turning transmitting on or off
  and every change that widens or narrows who can key it. A gateway login never listens to a shared
  channel (always-listen or tuned), so a shared channel cannot reach a radio any other way.
  A gateway someone pointed at a shared channel by hand (allowed up to v4.13) goes silent
  there: the bridge's card on the dashboard says so, with a link to the channel's Radio tab
  (link the bridge to the shared channel instead), and the activity log notes it once a day
  (`gateway_on_shared`).
- **The 60-second limit and the gateway's own time-out** are set separately. A dispatch
  console that reaches the limit is told "Transmit limit: 60 seconds on a radio channel.
  Release, wait 2 seconds and key again." (phones keep their own wording). The Pi bridge's
  `radio_tx_timeout_s` (default 60) counts from its own key-up, so with both at 60 a
  transmission cut by the server, or a 60-second emergency segment, may also count as a
  "tripped" time-out on the Pi. Set the Pi's time-out a few seconds above 60 (for example
  65) if its counter should show only runaway keying.
- **Emergencies** reach a radio only through the emergency bridge an agency admin picked
  for that agency, and only within that bridge's transmit rule (`docs/EMERGENCY.md`).
- Every change to these settings is in the activity log, with who made it.

## Shared channels (statewide directory)

A **shared channel** belongs to the server's directory instead of to a list of agencies:
for example one talk channel per county, open to every agency. Create them on the Shared
Channels page, one at a time or many at once (one name per line, optionally followed by a
comma and an area). Each has a name, an optional area and service, an owning agency, who
can listen (the owner, agencies it is shared with, or, set by the server admin, every agency
except guest events) and who can talk (everyone who can listen, only the owner, chosen
agencies and users, or nobody). Unlike a bridge, a shared channel may be open to every agency
**and** let everyone talk: there is no radio behind it unless its owner links one (see "A
radio behind a shared channel" above). Guests talk only where allowed.

The page lists one row per channel (number, area, owner and a few state badges), with a
search box and filters (all, owned by us, shared with us, on map, radio, disabled) and an
optional grouping by area. **New channel** creates one, or many with **Create many at
once**. Opening a row shows that channel's details beside the list, in tabs: **General**
(name, area, service, owner, picture, enabled, delete), **Access** (who can listen and who
can talk, guests), **Map** and **Radio**. A channel another agency owns shows a read-only
summary and **Stop using**. Rarely used tools are under **More**.

Shared channels use numbers 25000-29999. A deleted channel's number is given out again only
when no never-used number is left, and only 30 days or more after the delete, so a phone's
saved channel does not land on a different one soon after. An agency admin's agency may own
at most 100 shared channels (`dir_channels_per_agency` in `config.json`) and create at most
100 at a time; the server admin is limited only by the block.
They are not pushed to phones at sign-in: apps that support it find them in a searchable
channel catalog and pick the ones they want (protocol: `docs/SHARED_CHANNELS.md`). Older apps
see nothing new. Sharing a channel never puts another agency's users in an agency's contact
list. Only one phone or console at a time can talk on a shared channel.

On the dispatch console, **Find** (Channels, Shared channels) searches the shared channels
the console's agency can see and adds up to 50 of them to the console. A kept shared channel
is heard from every agency's talkers (shown as "callsign (Agency)"), shows "Shared · area",
and "Listen only" where the console's agency may not talk. Its recordings and transcripts,
from every agency's talkers, are in Recordings while the channel is shared with the agency.
A channel that is disabled, deleted or no longer shared drops off open consoles at once.

### Shared channels on the ATAK map

A shared channel can appear on the ATAK map as a marker, like an LMR bridge. On the Shared
Channels page, the owning agency (or the server admin) opens the channel, enters a position
on its **Map** tab and switches on **Show on map**. **Place on map** opens a map of the
agency's channels: pick a channel, click the map, and it is saved. **More > Paste
coordinates** takes one `channel number, latitude, longitude` per line. The marker goes to the TAK connection of every agency the channel
reaches, and through the master TAK server for agencies that share with it. Anyone on those
TAK servers sees the channel's name, area and number, even people whose agency cannot use
it; listening or talking still needs a MeshRelay login whose agency the channel reaches, and
the ATAK plugins check every marker against the server's catalog before they act on it.

The server admin's **More > Map marker settings** on the same page picks what is published: channel
markers (the default), area markers (one marker per area, for every channel in it, where the
area has a position; for statewide servers with many channels), both, or none. Above 2000
channel markers (`dir_map_markers_max` in `config.json`) no channel marker is published and
the page says so; above 200 it suggests area markers. Markers are sent again every 5 minutes
(stale after 15), at most 20 a second per TAK connection. CoT format and the rules plugins
apply: `docs/MAP_MARKERS.md`. Positions live in `dir_channels.json`; a server downgraded to
v4.12 drops them the next time it saves that file.

## Channel images

Each channel can have a small image, a shield or an agency logo, shown in the apps and
on the dispatch console (not in the ATAK plugins). Set them on the dashboard: on the
Channels page next to each talkgroup, and the agency's **default logo** in each agency's
header; on the Shared Channels page, the LMR bridge cards and the Zello channel sections.
A channel without its own image shows the logo of the agency that owns it, so every agency
that uses a county's shared channel sees the county's shield. Who may set an image is
whoever may edit that channel.

Upload a PNG or JPEG of up to 2 MB (at most 2048 pixels a side, 4 megapixels). The server never keeps
the upload: it makes a 96 x 96 picture of it and stores only that, with nothing of the
original file's metadata. Phones and consoles fetch an image only while their agency can
see a channel that uses it. Images are kept in `channel_image_dir` (default
`channel_images`, next to the other data files); a file nothing uses is removed. Protocol
for app developers: `docs/CHANNEL_IMAGES.md`.

## Listener counts

Apps that support it show, on each channel, how many other people would hear them if
they talked there now (phones tuned to the channel or always-listening to it, across
every agency the channel reaches), and whether a radio or Zello channel or a dispatch
console would hear it too. Numbers only: no names. Counts follow the same rules as the
audio, are sent at most every 3 seconds, and never wake a phone in low-power mode (they
ride along with its next keepalive). Transmitting is not changed: an empty channel can
still be talked on. The dispatch console shows "N listening" on its channel rows. Older
apps see nothing new. Protocol for app developers: `docs/CHANNEL_COUNTS.md`.

An app can also ask **who** is on one channel, when its user opens that channel's menu: the
server answers with the units tuned to it and the units that always listen to it, by name
(other agencies' as "callsign (Agency)"), and only those who would hear the asker there.
It is refused for a channel the phone's agency does not have, and an ad-hoc group is
answered to its members only. Protocol for app developers: `docs/CHANNEL_MEMBERS.md`.

## Who is online (roster)

Every phone is told who is online in its agency (and in agencies linked to it by mutual
aid, labelled "callsign (Agency)"). Radio gateways (the logins of LMR bridges) are not
listed: a radio is reached on its channel, not called or texted. Apps with roster v2 get the list in pages of at most
1,100 bytes when they sign in, then only the changes, at most once a second, and a short
check once a minute; they ask again if they ever miss something. That works for agencies of
any size and never fragments on a mobile network. They are also no longer sent a copy of
every other unit's heartbeat on their channel, which used to be the largest part of the
server's work. Older apps keep the old roster (the whole list in one packet, on every join
and leave and every 10 seconds); in an agency too big for one packet they see the first
part of the list (own agency first, alphabetical), and the log says so once every 10
minutes. Protocol for app developers: `docs/ROSTER.md`.

## Dispatch console: the channel it talks on

The Command page opens on the channel that browser used last. A super admin's console that has none
yet is on **no channel**: it hears only the EMERGENCY channels and what it monitors, and a press of
the talk button is refused with "Choose a channel first". An agency's console starts on channel 0 of
its agency.

## Dispatch console: talk to one unit

On the dispatch console (`/command`), a unit's map popup has **Talk on channel**, **Talk to
unit**, **Monitor** and **Message**; the units list and the emergency list have **Talk to
unit** too. **Talk to unit** sends the dispatcher's voice to that one unit only, not its
channel. The transmit area then reads "Direct: UNIT" (blue, "HOLD TO TALK TO UNIT"), and the
mouse and the Space key talk to that unit until **Back to (channel)** is clicked. If the unit
goes offline, the console goes back to the channel it had and says so.

- The unit hears it as person-to-person ("direct") audio from "Dispatch (operator)", the
  name a dispatch message from that console carries. Current apps play it with no update
  (an Android phone whose MeshRelay screen is closed shows a notification instead, as it
  does for direct talk from another phone).
- Only phones and ATAK plugins of the console's own agency (a super admin: any agency) can be
  talked to this way, never a radio gateway, Pi bridge, Zello or SIP link, a TAK-only user,
  a disabled account or a guest whose inviter is disabled. A radio is reached on its channel.
- No floor control (as between phones), the console's 60-second transmit limit, one unit at
  a time. Not recorded, not transcribed and not heard by other consoles, like direct audio
  between phones.
- A unit can answer: on Android, the "Dispatch (operator) is calling you" banner opens a direct
  talk screen to the console. The answer plays on that console only, shows "Direct from
  UNIT" with a **Reply** button. A unit whose selected channel is encrypted cannot hear the
  console's direct talk and its answer cannot be played on the console (the console has no
  channel keys); the console says so for the answer. Answers must be Opus (the apps' default).

## Per-agency limits

An agency admin's agency may have at most:

- `max_users` accounts (set per agency by the server admin; 0 = no limit). Phone accounts
  and dispatch (console-only) logins both count.
- 100 guest events at once (`guest_events_per_agency` in `config.json`); expired events do
  not count. The same number may be created per hour (deleted and expired ones count for
  that hour). An event lasts at least 15 minutes and at most 366 days, or never expires
  (for everyone, the server admin too).
- 10 LMR bridges (`lmr_bridges_per_agency`); all agencies share the LMR block 100-149.
- 100 shared channels (`dir_channels_per_agency`, see Shared channels).

The server admin is not held to the last three. A refused create says which limit was
reached (HTTP 409). The limits only stop new items: existing ones keep working.

## Dispatch console: status, messages and limits

A console sets a unit's status and leaves messages only for units that exist: an account of
the agency, or a unit connected now. A message to a unit that is offline waits up to 24 hours
(20 per unit) and goes out when the unit joins; a 21st is refused (the waiting ones are
never pushed out). At most 2,000 units of one agency and 2,000 messages from one console
account wait at a time (10,000 units and 20,000 messages server-wide, of which 2,500 units
and 5,000 messages are kept for agencies with fewer than 50 units or 250 messages waiting,
so one large agency cannot crowd the others out); a message that cannot wait, or is for a
unit that does not exist, is shown on the console as "not delivered" with the reason. A console's commands (status, messages,
channel changes, ...) are held to 10 a second after a burst of 60 per account; audio is not
counted, push-to-talk (press and release) always goes through, and a command over the rate
is shown on the console as not done (a text message with its first words, so it can be sent
again).

While a unit's status is **Out of service** (set by the unit or by a console), the server
keeps no position for it: the last one is dropped from the console map and withdrawn from
TAK at once, and its location reports are ignored until the status changes. A unit in an
emergency of its own is still placed as normal.

One dashboard login (a shared console login included) can be signed in on at most 50
browsers at once; signing in on one more signs out the one used least recently, and its
sign-in page says why. A browser holds at most 16 dashboard and console tabs open, and one
login at most 100 over all its browsers.

## Zello channels: listen only until you allow transmit

A Zello bridge maps Zello Work channels onto MeshRelay channels (150-199). Every agency a
mapping is shared with can always **listen**. Transmitting **into Zello** is set per Zello
channel on the Zello Bridges page ("Who can transmit into ..."), with the same choices as an
LMR bridge: everyone it is shared with, only the owning agency, only the agencies and users
you choose, or nobody.

The difference from LMR bridges: **a Zello channel is listen only until someone chooses
otherwise.** A mapping with no choice saved (every mapping that existed before this
setting, and every new one) is "Nobody (listen only)". An LMR bridge with no choice saved
still means "everyone it is shared with", as it always did.

When a phone that may not transmit presses PTT on a Zello channel, the server refuses it
("Listen only" or "You can't transmit on this channel") and its audio goes nowhere, not
even to other phones on that channel; the same goes for channel text. The guest setting and the 60-second limit apply on
top, and only one phone or console at a time can transmit into one Zello channel, across
agencies. "Share with every agency" works as for LMR bridges (server admin only, never
together with "everyone").

**Upgrading:** phones tuned to a Zello channel now hear it without turning on always-listen
(the channel was missing on the server before). Transmitting into Zello is off until you
allow it per channel: nothing a phone, console or emergency sends reaches Zello after the
upgrade until an admin picks who can transmit. A mapping left on an old channel number
outside 150-199 (from before Zello had its own block) is never used to send audio to Zello;
re-apply the bridge's channels to move it.

## Architecture

- **UDP Server** (Port 5000): Handles PTT client communication
- **Web Server** (Port 8080): Serves dashboard and REST API
- **WebSocket**: Real-time updates to web clients

## Manual Setup

If you prefer to set up manually instead of using `install.sh`:

```bash
# Install Go: at least the version on the `toolchain` line of go.mod, from
# https://go.dev/dl/ (distribution packages such as Ubuntu 22.04's golang-go
# are too old).

# Build
cd MeshRelayServer
go mod download
go build -ldflags "-X main.Version=$(git describe --tags --always)" -o ptt-server

# Run
./ptt-server
```

**Custom ports**: `./ptt-server -ptt-port=6000 -web-port=9090`

**Dashboard**: `http://localhost:8080`

## Configuration

Edit `config.json`:

```json
{
  "ptt_port": 5000,        // UDP port for PTT communication
  "web_port": 8080,        // HTTP port for web dashboard
  "max_clients": 1000,     // Maximum units online at once (0 = no limit; see Server capacity)
  "max_channels": 100,     // Maximum number of channels
  "log_level": "INFO"      // Logging level (DEBUG, INFO, WARN, ERROR)
}
```

### Behind a reverse proxy

To put the dashboard behind your own reverse proxy (Caddy, nginx) that terminates HTTPS,
add to `config.json`:

```json
{
  "web_bind": "127.0.0.1",
  "web_port": 8080,
  "trust_proxy": true
}
```

- `web_bind`: the address the dashboard listens on. Empty (the default) means every
  interface; `127.0.0.1` lets only the proxy on the same machine reach it. The PTT port
  (UDP) is not affected.
- `trust_proxy`: use the proxy's `X-Forwarded-For` (the last entry) as the browser's
  address, for the log and the sign-in limits, and its `X-Forwarded-Proto: https` to mark
  the session cookie `Secure`. The headers are used only on connections that come from a
  trusted proxy address; from anyone else they are ignored.
- `trusted_proxies`: the addresses or CIDRs the proxy connects from, for example
  `["10.0.0.5", "192.168.10.0/24"]`. Default: loopback only (`127.0.0.0/8`, `::1`).

Leave `tls_cert_file` / `tls_key_file` unset; the proxy does HTTPS. The proxy must pass
the `Host` header through unchanged and allow WebSocket upgrades (the dashboard checks that
a WebSocket's `Origin` matches its `Host`). Caddy does both by default:

```
meshrelay.example.org {
    reverse_proxy 127.0.0.1:8080
}
```

nginx:

```nginx
server {
    listen 443 ssl;
    server_name meshrelay.example.org;
    # ssl_certificate / ssl_certificate_key ...
    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_set_header X-Forwarded-For $remote_addr;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_read_timeout 1h;
    }
}
```

(nginx's `$proxy_add_x_forwarded_for` works too: the server reads the last entry, the one
the proxy added.) Restart the server after changing `config.json`.

Handsets upload body cam videos to `/handset-upload` through the same proxy. nginx needs a
`location` of its own for it, and a proxy with single sign-on in front must let it through
without one: see docs/HANDSET_VIDEO.md, section 2.

### Where the server keeps its files

Relative paths in `config.json` (`users_file`, `web_admins_file`, `agencies_file`, ...),
`tls/`, `server_identity.key` and the activity log are all in the server's working directory
(`WorkingDirectory` of the service; the install folder with `install.sh`). These settings
move the rest:

- `recording_dir`: radio recordings (and their transcripts). Default `recordings` in the
  working directory. `recording_retention_days`: days to keep them (default 30).
- `transcribe_dir`: the speech-to-text helper, model and its settings. When unset:
  `transcribe/` next to the binary if that folder exists or the binary's folder is
  writable (the `install.sh` layout), otherwise `transcribe/` in the working directory.
  The folder in use is logged at start-up ("Transcription folder: ..."). Set it when the
  binary sits in a folder the service cannot write.
- `transcribe_helper_dir`: a folder of speech-to-text helper builds shipped with the server
  (named like the release assets, e.g. `mrtranscribe-linux-amd64`), used instead of
  downloading the helper from the GitHub release. The Docker image sets it.
- `handset_video_dir`: body cam recordings an admin got from a handset, until they are
  downloaded (at most 24 hours). Default `handset_video` in the working directory. See
  docs/HANDSET_VIDEO.md.
- `web_dir`: the dashboard files. Default `web` in the working directory.
- `managed`: the name of a platform that installs and updates this server (for example
  `infratak`). The dashboard then does not offer its own update and says who updates the
  server instead.

Each can also come from a `MESHRELAY_*` environment variable (see `infratak.go`).

`server_identity.key` is the server's identity: every stored phone credential and every
QR-enrolled phone depends on it. The server always starts (the dashboard, TAK links and
recording keep working), and:

- key missing (or damaged) while `users.json` holds accounts: no new key is made and phone
  sign-in stays off (phones get no answer) until the key is restored and the server
  restarted, or a super admin accepts a new identity. Except a folder that never had a key
  (from a server older than v4.7.0: no `server_identity.fingerprint`, and `users.json` holds
  only old-format passwords, no phone key and no converted credential): the key is created
  at start, with a log warning, and phones sign in as before;
- key present but none of the stored phone credentials was made for it (a `users.json`
  restored or imported without its key): the key is used as it is; phones whose credentials
  were made for another key cannot sign in until their passwords are set again;
- either way the log says so at start and every hour, with absolute paths, and super admins
  see a standing dashboard notice. The check runs again after a user import.

Its fingerprint (and any identity an operator accepted) is kept in
`server_identity.fingerprint`; a damaged or stale fingerprint file only gives a warning and is
rewritten. To give the server a new identity on purpose (every phone password must then be set
again and every phone enrolled again), use "Accept a new identity" in the dashboard notice
(type `NEW IDENTITY` to confirm; the log names who did it), or create an empty file
`accept-new-identity-key` next to the key and start the server once; it deletes the file first and uses it only if
that worked (one start only; if it cannot, the file is ignored and the log and dashboard say so).

A damaged `users.json`, `web_admins.json` or `agencies.json` is kept as
`<file>.damaged-<time>` and never written over: the server starts with what it could read,
says so in the log (every hour) and in a dashboard notice, and saves nothing over that file
until you restore it and restart, or a super admin allows it in the notice (type `REPLACE`).
With a damaged `web_admins.json` nobody can sign in to the dashboard: restore it, or move it
away and restart to start over with a new `admin` account.

`old_credential_files_delete_days` (default 14; 0 = never): the upgrade to sign-in
verifiers (v4.15) kept the old values in `users.json.before-verifiers-*` and
`web_admins.json.before-verifiers-*`, and each of them still signs in. While such a file
exists, every start logs a warning and super admins see a dashboard notice with a button
that deletes it. The server deletes it by itself this many days after the upgrade, once a
phone has signed in since (or, for the dashboard file, every dashboard login has signed in
once). That notice ("Old sign-in values left by the upgrade") also lists user-import
backups (`*.before-import-*`) that still hold old values (the button deletes them too; they
are never deleted automatically), and disappears once its files are gone. Any other file in
the data folder that holds old values (`users.json.bak`, a renamed copy, a `backup-*/`
folder) gets a second notice, "Copies of old sign-in values in your own files", which lists
the paths one per line and has no delete button: the server did not make those files and
never deletes them. Delete them, or move the backups off the server, then press "Check
again" (the folder is otherwise checked at start and every hour; a check you ask for runs
at most once every 10 seconds).

`directory_sync` (off unless `enabled`): the Authentik directory sync (`docs/DIRECTORY_SYNC.md`).

| Key | Default | Environment | Meaning |
|---|---|---|---|
| `enabled` | `false` | `MESHRELAY_DIRECTORY_SYNC` (1/0) | read the directory and apply it |
| `authentik_url` | | `MESHRELAY_DIRECTORY_URL` | Authentik's base address (`https://`) |
| `token_file` | | `MESHRELAY_DIRECTORY_TOKEN_FILE` | file with the view-only API token, mode `600` (a file others can read is not used); or `MESHRELAY_DIRECTORY_TOKEN`, or enter it on the dashboard page; never stored in `config.json` |
| `ca_file` | | `MESHRELAY_DIRECTORY_CA_FILE` | PEM certificate(s) of a private CA for that address |
| `interval_s` | `60` | | seconds between passes (30 to 86400) |
| `mass_change_percent`, `mass_change_min` | `10`, `5` | | when the disables, moves and renames of the last 24 hours (deletes: of the delete period) would pass the larger of these, the pass pauses |
| `delete_after_days` | `7` | | days a removed user stays disabled before the account is deleted (0 = never) |
| `user_path` | | | read only users in this Authentik path |
| `phone_callsigns` | `login` | | `agency_name`: offer the phones of synced accounts the callsign `ABBR-NAME` (`ACFD-JSMITH`) at sign-in (`docs/DIRECTORY_SYNC.md`, "Phone callsigns"); `login`: none |
| `takportal_agency_admins` | `false` | | TAK Portal's agency admins sign in to the dashboard (single sign-on) as agency admins of the same approved agency (`docs/DIRECTORY_SYNC.md`, "TAK Portal agency admins") |

An installer can set `MESHRELAY_DIRECTORY_URL` and `MESHRELAY_DIRECTORY_TOKEN_FILE` without `MESHRELAY_DIRECTORY_SYNC`: the sync stays off until a super admin ticks Enabled on the Directory sync page (`docs/DIRECTORY_SYNC.md`, "Set up by an installer"). These variables are never written into `config.json`.

`tak_strict_server_cert` (default `false`): see "How the TAK server is recognised".

`adhoc_group_audio_tag`: retired. It is still accepted and has no effect: an ad-hoc group's audio goes only to members who are on the group's channel or have it on always-listen (see "Ad-hoc groups").

`extended_channels` (default `false`): let the server hand out channel numbers from the
extension blocks once a block is full: mutual aid and ad-hoc groups 10000-14999 (after
50-98), LMR bridges 15000-19999 (after 100-149), Zello 20000-24999 (after 150-199). The
original blocks are always used first and nothing in them moves. Leave it off until every
phone app, ATAK plugin and gateway app in use is a version that knows the extension blocks;
released versions recognise bridge channels by the original ranges only. A bridge, patch or
mapping already stored on an extension number keeps working when the switch is turned off.

## MCX SIP Gateway (optional, off by default)

The server can bridge to an external MCX / MCPTT platform (e.g. FirstNet PTT) via
a SIP gateway. It is **disabled by default and has zero impact when off** — enable
it only when you have a concrete interop requirement. When enabled it:

- listens for SIP (RFC 3261) on the configured port and REGISTERs toward the MCX platform,
- translates SIP call setup / floor control to/from MeshRelay floor packets, and
- passes RTP audio through (Step 1 already aligns MeshRelay audio to RTP, so only the 1-byte type prefix is stripped/added).

Add a `sip_gateway` block to `config.json`:

```json
{
  "sip_gateway": {
    "enabled": false,
    "sip_port": 5060,
    "mcx_platform_host": "mcx.example.com:5060",
    "allowed_peers": ["203.0.113.10"],
    "mcx_domain": "example.com",
    "gateway_mcx_id": "gateway@example.com",
    "rtp_port_range": "20000-20100",
    "tls_enabled": true,
    "bridge_agency": "default",
    "bridge_channel": 10
  }
}
```

`bridge_agency` + `bridge_channel` select which MeshRelay channel is bridged to
the external MCX group. The gateway takes SIP only from `mcx_platform_host` and the
addresses or CIDR ranges in `allowed_peers` (optional; empty means the MCX
platform only): anyone else gets no answer, no audio and no floor, because this
stub has no SIP authentication. At most 16 peers are kept, and a peer that has
not sent REGISTER or INVITE for 10 minutes gets no more audio. Keep the
gateway off unless you need it. To test with a SIP softphone (Linphone/Zoiper), point it
at the gateway's `sip_port` from an address in `allowed_peers` and send an INVITE — it is accepted and translated to
a floor grant on the bridged channel.

> This is a **stub** (Step 5 of the MCX roadmap): it proves the translation layer
> and establishes the architecture. Full SIP dialog state, re-INVITE, RTCP, IMS
> registration, SIPS, and full 3GPP TS 24.380 compliance are deferred.

## Service Management

The install script sets up a systemd service automatically. Useful commands:

```bash
sudo systemctl status ptt-server    # Check status
sudo systemctl restart ptt-server   # Restart
sudo systemctl stop ptt-server      # Stop
journalctl -u ptt-server -f         # View logs
```

If the server ever locks up inside (it runs, but serves nobody), it notices
after about 90 seconds, writes `FATAL: the server has been locked up` with
technical details to the log and ends with exit code 3, so that systemd (or
Docker, with the compose file's `restart:` line) starts it again. Please report
it with that part of the log.

Names that come from phones or from the dashboard (usernames, callsigns,
bridge and channel names) are written to the log in double quotes, Go
style: `Auth failed: unknown user "Engine 7" from 203.0.113.5:41000`. A
quote or line break inside a name shows as `\"` or `\n`, so every log entry
stays on one line and the name cannot pose as the address. An exact fail2ban
pattern: `Auth failed: (unknown user|wrong password for user) "(?:[^"\\]|\\.)*" from <HOST>`.

### Callsigns

- A phone (one signed-in address) holds at most 3 callsigns at once; a new
  one past that replaces the one quiet longest. The server as a whole holds
  at most `max_clients` units (1000 unless set; 0 = no limit): a JOIN of a
  new callsign past it is refused and the phone is told to contact the
  server administrator. See "Server capacity" below.
- One login account holds at most `max_sessions_per_account` sessions that
  have joined (default 50) and `max_units_per_account` callsigns online
  (default 75), however many phones, plugins or addresses it signs in from;
  a guest event's shared QR login holds up to `max_sessions_per_guest_event`
  of each (default 500). Guests behind one venue Wi-Fi address can fill
  most of an event; once it is 90% full, an address (IPv4, or IPv6 /64)
  holding half of it gets no more, so the last tenth stays open for guests
  on other networks (`max_guest_event_sessions_per_address` sets a hard cap
  per address instead; default 0, none). At a ceiling nobody live is signed out: a new session
  takes the place only of one that has missed three heartbeats (35 s; 65 s
  for a low-power phone) or of the same device coming back with the same
  device key (at once), and a new callsign only of one that has missed two.
  A phone without a device key back after a network change is refused a
  new place until then, but its next heartbeat (at most 10 s) moves its unit
  to the new sign-in. Otherwise the newcomer is refused,
  its phone is told why, its next heartbeat tries again, and the log says so
  once a minute per account. Sign-ins that never join are ended after 20 s
  when the account has more sessions than its ceiling. Raise the ceilings
  for a login a large crew shares. A ceiling never holds an emergency back:
  a phone refused a place still raises its emergency, under a unit record
  made for it (docs/EMERGENCY.md, section 6). A login has at most 3 such
  records at a time (a guest invited from the app 1); a further phone is
  attached to one of them and its emergency goes out under that name. They
  sit outside `max_clients` and the ceilings above, so one login can take
  the server past those limits by at most 3 units.
- A session that moved to a new address without a new sign-in (a NAT
  rebinding) is not yet proven to receive there, so what is sent to such
  addresses is limited (docs/SECURE_PROTOCOL.md, "Session moves"). Each
  moved session has its own allowance (16 KB a second of audio and other
  small packets, enough for two busy channels, plus a credit for rosters
  and recordings), so phones of a shared login never take from each other
  and any number of them behind one NAT keep their audio. Only what goes
  beyond a session's own allowance is counted per login account and
  destination address, `away_bytes_per_destination` bytes a second (0 =
  default 262144, about 2 Mbit/s; twice that at once), and per login over
  all such addresses, `away_bytes_per_account` (0 = default 4194304).
  Values below 16384 (a busy channel) are raised to it, and the log says
  so at start-up.
  An account holder who forges source addresses can therefore send one
  third-party address about 32 KB a second per session it parks there plus
  256 KB a second per login (about 15 Mbit/s for a login at the default 50
  sessions; measured about 1.2 MB a second for 49 sessions); the
  sessions-per-account ceilings bound it. A session's own allowance starts
  empty at sign-in, so signing sessions out and in again does not raise
  this (measured about 1.0 to 1.1 MB a second). Settings file only.
- A callsign the server has not seen before may not start or end with a
  space, contain invisible or direction-changing characters, mix Latin with
  Cyrillic or Greek letters, or end in ` (Agency)` / ` [Agency]` naming an
  agency on the server (rosters show other agencies' units that way).
  Nor may it look like a protected name in the agency or its mutual-aid
  partners: an account's login name, or a callsign online under another
  account (names of units that are offline are not protected). Names are
  compared after folding letter case, full-width, mathematical, circled,
  super- and subscript forms, small capitals, Roman numerals, ligatures and
  dash and space variants, composing an accent written as a separate mark,
  dropping invisible, unassigned and other combining characters, and
  mapping letters of other scripts that look the same as Latin ones in that
  letter case (Cyrillic, Greek, Cherokee, Armenian, Lisu). Plain ASCII
  letters and digits are never taken for each other ("L1" and "11",
  "Tanker 1" and "Tanker l" are different names), and a word in another
  script is usable unless an identical-looking Latin name is protected.
  Against an account's login name only, a trailing ` (label)` and trailing
  dots are also ignored. Callsigns JOINed before keep working unless they
  look like another account's login name.
- A phone may not call itself by a name the server itself uses as a
  sender: `Server` (server notices), `Dispatch` and `Dispatch (<operator>)`
  (dispatch texts and direct talk), nor `System`, `MeshRelay` or
  `MeshRelay Server`, in any letter case, with a trailing ` (label)`,
  wrapped in punctuation or brackets (`Server:`, `[Server]`), in a
  look-alike spelling, or followed by a notice word (`Server Notice`,
  `SERVER ALERT`, `System Message`, `Dispatch Center`; the words are notice,
  alert, message, msg, center, centre, console). This holds for callsigns
  used before too. Ordinary names stay allowed: `Dispatch 1`, `Server 12`,
  `System 7`, `Admin`, `Admin Chief`, `Dispatcher`. An account whose own
  login name is one of these (an account called `dispatch` made before this
  rule, or by a super admin) keeps using it. An agency admin cannot create
  a login with such a name or rename one to it (on the Users page, in a
  CSV upload, or as a radio gateway login) and is told why; only a super
  admin can. `Command` is
  not reserved: units are often called that. **Upgrading:** a unit whose
  callsign is reserved is refused at JOIN with a text saying why, and must
  pick another callsign.
- The channel each callsign last joined is remembered (`last_channels.json`)
  for every account's own login name, and for at most 100 other callsigns
  per account and 20,000 on the server, each dropped after 30 days unused;
  past 20,000 the agency holding the most loses its oldest, so one agency
  cannot push the others' names out. A larger file from an older version is
  cut down at start-up, keeping the account names and cutting the agency
  with the most names first. Each phone (sign-in) may join 10 new callsigns at once,
  then one a second, whatever other phones of the same login do.
- An old-style voice group (GROUP_CREATE 0x05, made from Contacts in the
  Android app) is sent to its members and its maker only, not the whole
  agency. Its id, name and member list have size limits, only the account
  that made a group may update it, an account keeps at most 20 (its oldest
  goes), the server 2,000, each for 24 hours after its last update, and an
  account may send 10 at once then one every 6 seconds.
- A message or call to `unit1 (Fire Dept)` reaches Fire Dept's `unit1`
  only, never a unit whose own callsign looks like that.

### Dashboard single sign-on

Off unless the issuer, client id, client secret and redirect address are all
set (environment only, never config.json; details in `oidc.go`). Who may sign
in, and as what, comes from the provider's groups: `meshrelay-super-admins`,
`meshrelay-<agency>-admins`, `meshrelay-<agency>-dispatch`.

With the directory sync on, a super admin can also tick **TAK Portal agency
admins are MeshRelay agency admins** on the Directory sync page (off by
default): agency admins in TAK Portal are then agency admins of the same
approved agency here, with no group to make. TAK Portal then decides who
administers each synced agency. The groups above win at the same rank. See
docs/DIRECTORY_SYNC.md, "TAK Portal agency admins".

A person the directory sync manages is a plain user (no dashboard, no
console) until an agency admin or super admin sets their **Role** on the Users
page to **Dispatch (console access only)**; they then sign in to the Command console through single
sign-on, with no group to make (docs/DIRECTORY_SYNC.md, "Dispatchers chosen
here").

An agency admin of several agencies (either way) works in one at a time and
changes with **Working in** at the top of the dashboard's menu; the Command
console follows (docs/IDENTITY.md, "Admins of several agencies").

On infra-TAK, Authentik also guards the dashboard: the application in
front of it must admit these people. Bind this expression policy to it next
to the existing binding, policy engine mode "any"; leave an application that
has no bindings (it admits everyone) alone (steps in docs/DIRECTORY_SYNC.md,
"Letting them through Authentik"):

```python
return (
    ak_is_group_member(request.user, name__endswith="-AgencyAdmin")
    or ak_is_group_member(request.user, name__startswith="meshrelay-")
)
```

This rule keeps ordinary directory users out, and so dispatchers chosen on
the Users page. To let those in, admit every signed-in user instead; MeshRelay
alone then decides who gets a role (the same section has that rule and what it
changes).

| Setting | Default | Meaning |
|---|---|---|
| `MESHRELAY_OIDC_ISSUER` | | e.g. `https://auth.example.org/application/o/meshrelay/` (`https://` only) |
| `MESHRELAY_OIDC_CLIENT_ID` | | the client id at the provider |
| `MESHRELAY_OIDC_CLIENT_SECRET` | | the client secret |
| `MESHRELAY_OIDC_CLIENT_SECRET_FILE` | | file holding the client secret instead, so it need not sit in the service unit. A regular file (not a symbolic link) readable by the service only (mode `0600`). If it cannot be read or others can read it, single sign-on stays off and the log says why. If `MESHRELAY_OIDC_CLIENT_SECRET` is set too, that one is used and the log says so |
| `MESHRELAY_OIDC_REDIRECT_URL` | | e.g. `https://meshrelay.example.org/api/oidc/callback` |
| `MESHRELAY_OIDC_GROUP_PREFIX` | `meshrelay` | the group name prefix |
| `MESHRELAY_OIDC_SUPER_ADMIN_GROUPS` | | comma-separated group names whose members are super admins too, e.g. `authentik Admins`. Whole names only, case and surrounding spaces ignored: `authentik Admins Readonly` does not match `authentik Admins` |
| `MESHRELAY_OIDC_LABEL` | `Sign in with SSO` | the sign-in button's text |

List the provider's own admin group in `MESHRELAY_OIDC_SUPER_ADMIN_GROUPS`
only when its members could already put themselves in any group, so it gives
them nothing they could not take anyway. That holds for Authentik's
`authentik Admins` (they can add themselves to `meshrelay-super-admins`). Do
not list a group whose members cannot change group membership at the
provider.

The provider's address must have a certificate this server trusts (a public
CA, or a private CA added to the system trust store; there is no setting to
skip the check). When the server cannot use it (untrusted, wrong name,
expired, unreachable), people see only that sign-in is not available right
now; the log (`SSO:`) and a banner for super admins on the dashboard say the
cause and the fix (docs/SELF_ENROLL.md, "When the sign-in address cannot be
used").

Single sign-on and password logins (docs/IDENTITY.md has the details):

- A single sign-on never takes over a password dashboard login of the same
  agency and name: the provider's username alone does not prove that its
  person holds that password. The person is told to sign in with the
  password or ask a super admin to use **Switch to single sign-on**.
- **Switch to single sign-on** (Users page, super admin only) retires a
  person's password dashboard login and ends its sessions, so their next
  single sign-on is let in with the role their groups give. It is refused
  while single sign-on is not configured, for your own login, for a disabled
  account and for the last super admin who can sign in with a password. It
  is in the activity log. Their phone account is not changed.
- A super admin through single sign-on and the one phone account of the
  same name (any agency) are one person: linked at their sign-in and at
  start-up (with two or more such accounts a super admin links one by hand).
  That account is then managed by super admins only, agency admins do not
  see it, the directory sync leaves it alone, and the phone gains nothing
  (its own role is not changed). Leaving the super-admin group ends it at
  the next sign-in.
- The Users page shows the role a person has through single sign-on, e.g.
  "Super admin (single sign-on)". Raising an account to the role its groups
  give links it without asking for a password; asking for another role is
  refused with the group to use at the provider.

### Self-service phone setup

Off by default; see docs/SELF_ENROLL.md for the steps and the security notes.

| Setting | Default | Meaning |
|---|---|---|
| `self_enroll` (`config.json`, Settings) | `false` | The `/enroll` page is available (needs single sign-on). Super admin. |
| `no_self_enroll` (per agency, Settings) | `false` | The agency's members cannot use the page. Agency admin or super admin. |
| `self_enroll_first_phone_only` (per agency, Settings) | `false` | The page sets up an account's first phone only; someone with a phone is told to ask an administrator. Agency admin or super admin. |

### Setup invites

See docs/SETUP_INVITES.md.

| Setting | Default | Meaning |
|---|---|---|
| `setup_invite_max_hours` (`config.json`, Settings API) | `72` | The longest a setup invite may last, in hours (1-720). `MESHRELAY_SETUP_INVITE_MAX_HOURS` overrides it. |

### The dispatch console inside another web app

Off by default. Read docs/CONSOLE_EMBED.md before turning it on: a listed app can act as the
dispatcher who is signed in. It must be at a sibling name under the same registered domain, on
HTTPS. A reverse proxy in front of MeshRelay has to let its requests through as it does the
dashboard's own, the WebSockets and the `Origin` header included; a proxy with single sign-on
needs the person's own sign-on there too. What an app does on the socket is in
docs/CONSOLE_PROTOCOL.md. A transmission from such a console ends after 60 seconds.

| Setting | Default | Meaning |
|---|---|---|
| `console_origins` (`config.json`) | none | Exact origins, `["https://map.example.org"]`, at most 8. `MESHRELAY_CONSOLE_ORIGINS` (comma-separated) is used instead when it is set. File or environment only; restart after a change. |

### Body cam videos from handsets

See docs/HANDSET_VIDEO.md. Handsets upload over HTTPS to the dashboard's address, so they
must be able to reach it; a proxy with single sign-on in front must let `/handset-upload`
through. The recordings wait in `handset_video_dir`.

| Setting | Default | Meaning |
|---|---|---|
| `handset_upload_url` (`config.json`) | the address the admin's browser uses | The dashboard's address for handsets, `https://host[:port]`. `MESHRELAY_HANDSET_UPLOAD_URL` overrides it. |
| `handset_video_file_max_mb` (`config.json`, Settings API) | `2048` | The largest recording taken, in MB. |
| `handset_video_spool_max_mb` (`config.json`, Settings API) | `8192` | The most all recordings waiting on the server may take, in MB. |

### Server capacity (`max_clients`)

`max_clients` caps the unit records the server holds at once. What counts:

- each callsign a phone has joined under: normally 1 per phone, at most 3
  (a phone that joins under extra callsigns or "(label)" variants);
- each radio gateway (LMR bridge app) login, which signs in like a phone;
- each open dispatch console (`/command`). Consoles count toward the total
  but are never refused: dispatch always connects.

Zello bridges, TAK units shown on the map and ad-hoc groups do not count.

Share per agency: on a server with more than one agency, once 90% of
`max_clients` are online, an agency that already holds
`agency_share_percent` of `max_clients` (default 50; 100 = no share) gets
no new units until the server has room again; its phones are told why and
the log says so once a minute per agency. Give a large agency its own
number of units with `agency_max_clients` (an object of agency id to units,
super admin, `POST /api/config` or config.json), e.g.
`"agency_max_clients": {"fire": 3000}`. A single-agency server keeps every
slot: an agency with no login account and no unit online (such as an empty
built-in default agency) does not count, so one real agency gets every
place. A guest invited from the app is one person: it holds at most
`max_sessions_per_guest` sessions and as many units (default 3, never more
than the account ceilings), counted per guest. Guests never count against
their inviter, so a guest can neither lock its inviter out of the
inviter's own places nor take one of them.

The super admin sees "N of MAX units" on the dashboard's Connected Clients
card and under Settings > Server Capacity, with a warning colour from 80%
and an error colour at the limit, and can change the limit there (applied at
once, saved to the config file; blank or 0 = no limit). The log gets one line
when usage first crosses 80% (again only after it has dropped below 70%) and
one line for the first refused JOIN in each 10-minute window.

Sizing: set it to about 1.5 times the most units you expect online at once
(people x callsigns each, plus gateways and consoles), so a busy incident
does not hit it. Recommended limits (load tests on a 10-core laptop; the
Raspberry Pi 5 figures are scaled from an earlier Pi test, not re-measured):

| | Apps with roster v2 | Older apps |
|---|---|---|
| `max_clients`, Raspberry Pi 5 | 5,000 | 3,000 |
| `max_clients`, 4-8 core server | 10,000 | 8,000 |
| Units in one agency (with its mutual-aid partners) | no fixed limit (tested to 5,000 under 1%/s churn) | about 900: past what one packet carries (about 900 units on macOS, 6,500 on Linux) their roster is cut, and every join or leave sends the whole list to every older app of the agency (at most once a second) |
| Normal-mode units on one channel | about 1,000 | about 500 (every heartbeat is copied to every older app on the channel) |

Memory is about 15-25 KB per unit online plus about 40 MB. Each talker on a
channel is sent to every listener on it, roughly 20-40 kbit/s per listener
with packet overhead: the uplink is usually the limit before the server is.

On Linux, let the server have the UDP buffers it asks for (it logs what it
got at start-up; the default 208 KB overflows during a sign-in storm):

```bash
echo 'net.core.rmem_max=8388608
net.core.wmem_max=4194304' | sudo tee /etc/sysctl.d/90-meshrelay.conf
sudo sysctl --system
```

Optionally, Settings > Server Capacity (super admin) also sets a minimum
Android / iOS app version: older apps are refused at sign-in and told to
update (`min_client_versions`, `refuse_unversioned_clients` in config.json;
off by default).

### Ad-hoc groups

Ad-hoc groups made from the phones share channels 50-98 with mutual-aid
links. A group is never given a number that the creator's agency or an
agency linked to it by mutual aid (the only ones a group can include, and so
the only ones it can cut off) uses at the time: one of their units is tuned
to it, a radio bridge they share is on it, or they have named it. Units,
names and bridges of unrelated agencies do not count (agencies are
isolated, they may use the same number), and neither does listening or
monitoring alone. If no number is free, the creator is told why in a text
and the server logs it. When some of the units the creator invited are not
signed in to this server (or belong to an agency with no mutual-aid link,
which is told the same way), the group is still made and the creator gets a
text naming up to 5 of them. One login account may have 3 live groups and one agency 10; a phone that asks for
more is told which groups to remove, or to ask an admin. Only
someone who was invited can join a group (the unit that made it or an admin can invite more, below), matched by exact agency and
callsign (a partner unit using the creator's callsign, or another letter case
of an invited name, is not a member). A group is private: on its channel a
unit that is not a member hears nothing when tuned to or always-listening to
it, its audio and channel text are not relayed, and the phones' history and
recording download of the channel are for members only and list only that
group's recordings (a dissolved group's recordings stay on the dashboard).
Dispatch consoles of the agency hear and record its groups as before.

A member hears its group like any other channel: when its phone is on the
group's channel, or has it on always-listen. A member on another channel
without always-listen hears nothing from the group. (Before, every member
heard the group wherever it was tuned, as if it were on the member's own
channel, and turning always-listen off did not stop it.) The listener counts
and the "who's on this channel" list follow the same rule.

**A member leaves a group only by choosing "Remove group" in the app**, on its own
phone. On the phone of the unit that made the group it ends the group for
everyone; on another member's phone it takes that unit out, and it comes back only
with a new invite. The phone must be connected when it does this, since the server
has to be told.

Nothing else is leaving: not signing out, a lost connection, a phone that is off
or without the app, another channel, a server restart, or an admin signing the
phone out or disabling the account. The unit stays a member, and every JOIN's reply
names its live groups, so the group is back in its channel list at the next
sign-in, on another phone too, without a new invite. A member that is offline is
in the group's member count and not in the listener counts.

Membership goes with the login and the callsign. A renamed login or a handset with
a new callsign stays in its groups, and so does a user who changes the callsign in
the app when it is the only phone enrolled for that login. Phones that share a login under
different callsigns are separate members.

**A group has no time limit.** It ends when:

- the unit that made it removes it, or an admin does on the dashboard;
- its last member has left;
- the accounts of all its members, or its agency, are deleted. A deleted account
  (an expired guest's too), or one moved to another agency, is taken out of its groups.

So a group whose members have all stopped using it stays, and counts against the
limits above, until its maker or an admin removes it.

The groups are kept in `adhoc_groups.json`, next to `users.json`, written within a
second of a change. After a restart they are there before the first phone signs in,
with the same members and open invites, so phones keep their rows. If a
mutual-aid link or Zello channel has taken a group's number in the meantime (a
file restored from a backup, say), the group gets another one. A file that cannot
be read is copied to `adhoc_groups.json.damaged-<time>` and the server starts
without groups. The user export does not include groups: they are channel numbers
and sign-ins of this server.

The dashboard's **Mutual Aid** page lists the live groups with their units
(an agency admin: those its agency's units made; a super admin: all).
**Add members** invites more units to a group that is on: phones signed in
now, of the group's agency and its mutual-aid partners. It is the invite the
phones send when a group is made (0x28), so every app that knows groups shows
it, and the unit is in once its user accepts. The others notice nothing. **Remove** next to a unit takes it out: the
channel goes from its phone, and it can come back only with a new invite. The
unit that made the group stays: **Remove group** ends the whole group (an agency
admin: its own agency's groups). All are in the agency's activity log. Browser guests, dispatch consoles and
radio gateways can't be invited here. The routes: `GET /api/adhoc-groups`,
`GET .../{agency}/{channel}/people`, `POST .../{agency}/{channel}/members`
(`{id, members: [{agency_id, username}]}`), `POST .../members/remove`
(`{id, agency_id, username}`) and
`DELETE /api/adhoc-groups/{agency}/{channel}`.

The phone that made a group can do the same from the app (Android V4.4.67 or
later): list who is in the group and who has not answered, invite more units and
take units out (`docs/GROUP_MEMBERS.md`). Only the maker's phone can change the
group; the other members can only see who is in it. An invite that was declined
is no longer waiting, and the unit can be invited again.

### Recordings and history on the phones

A phone's channel History lists its own agency's recordings of that channel and, on an LMR
bridge's channel, those of the other agencies the bridge serves (see "Radio (LMR) bridges"
above).

A phone's requests for channel history and recordings are rate-limited per
signed-in address: 20 at once, then one every 2 seconds, and one recording
playing at a time (a newer request waits for it). Each phone (signed-in
session) may pull 8 MiB (8.4 MB) at once and then 20 KiB (20.5 KB) a
second, whatever other phones of the same login do; a 10-minute recording
is about 2 MB. A login account as a whole has a higher ceiling that only
protects the server: 64 MiB (67 MB) at once, then 160 KiB (164 KB) a second.
These count recording audio; what goes over the network is a few percent
more (packet headers and encryption): fifty phones of one login pulling
without pause for a minute receive about 79 MB, nearly all of it in the
first seconds. A request over a budget is not served and the phone is told
in a text (at most once a minute) to try again shortly.

Rosters a phone asks for (roster v2 request 0x48, sent when its roster is out
of step) have a budget per phone: 512 KB at once, then 8 KB a second, under a
login-account ceiling of 8 MB at once, then 128 KB a second. A full roster of
a 5,000-unit agency is about 100 KB. Over a budget the roster is sent when it
has refilled, not dropped. The roster a phone gets when it signs in is not
counted.

### Wrong passwords and the log

- 10 wrong passwords from one address (an IPv4 address or an IPv6 /64) in
  5 minutes make that address wait 5 minutes: no password is checked from
  it meanwhile (the right one gets "Too many attempts" too). Phones behind
  that address that sign in with a device key or a QR (enrolled by QR code)
  are still let in, since those cannot be guessed; a wrong device key or QR
  from a locked address keeps that address locked and is not counted
  against the account. 50 against one account, from several addresses that
  are not locked (five at least), put the account "under guard" for 5
  minutes: a password is then accepted only from addresses that signed in
  to it before, while a phone with its device key (or a QR) gets in from
  anywhere, a new network included.
- Only failures of the encrypted phone sign-in count: one needs the
  server's hello reply, which goes to the real address, so nobody can make
  failures for someone else's address by forging packets. The old
  (challenge-response) sign-in is gone; its packets are not counted at all
  (`docs/UPGRADING-old-sign-in-removal.md`).
- Packets from addresses that are not signed in do not get a log line each:
  unparseable packets, plaintext packets (everything outside a secure
  session), JOINs before sign-in and refusals while locked are counted, and one summary line a minute says how many
  (`Unauthenticated UDP traffic in the last minute ...`). `Auth failed`
  lines are still written, up to 10 at once and then 10 per 5 minutes per
  address, and 120 at once then 2 a second for the whole server; past that
  they are counted in the summary. The fail2ban pattern above still matches
  every `Auth failed` line that is written (encrypted sign-ins add
  ` (secure)` after the address). The web server's own error lines
  (`http: TLS handshake error ...`) share the same budget.
- Successful phone sign-ins (`Auth (secure) success`, device-key and
  guest lines) are written at most once every 10 seconds per account and
  address; the next line says how many were left out. QR enrolments are
  always written.
- Lines a signed-in phone can cause with every packet (refused JOINs,
  including callsigns with characters that are not allowed, heartbeats for
  a callsign of another session, unit status changes, texts and audio to
  names not online, and the like) are written at most once every 10
  seconds per kind and phone (or unit); the next line says how many were
  left out and lists some of the callsigns.
- Dashboard sign-in: the same rule with 15-minute windows and locks, and
  IPv6 is also counted per /48 (50 wrong passwords). A browser is "known"
  for an account, and only for that account, when it signed in to it
  before: by its address (the account's last 8 sign-in addresses; one
  account signing in from many places pushes out only its own), or by its
  `known_device` cookie. Known for the account it signs in to, a browser
  gets past that account's guard and a /48 lock and has a password-check
  slot of that account's own (each account its own small share, so a
  flood of sign-ins, even with another account's cookie, cannot keep it
  out). With the cookie it also gets past the lock of its address, so
  someone guessing at a shared office address does not lock the others
  out. A known cookie or address whose password is wrong counts as
  unknown for 15 minutes, so neither ever adds guesses.
  The cookie lasts 90 days and is renewed at every sign-in; it stops
  working when the account's password is changed or reset, when the
  account is disabled, deleted, re-created, renamed or changes role, and
  when that browser signs out. After an update from version 4.15 or
  earlier every browser is unknown once, until its next sign-in.
  The addresses, the cookie key and the signed-out cookies are kept in
  `web_login_known.json` next to `web_admins.json` (0600, created on the
  first sign-in); deleting it only means every browser counts as new once.
  A brand-new device of the owner (new address, no cookie) is refused while
  the account is under guard: wait the 15 minutes, sign in from a browser
  or address used before, or have a super admin press "Clear sign-in lock"
  on the account in Users (shown only while it is locked).
- Locks and guards (dashboard and phone) are kept in memory only:
  restarting the server (`sudo systemctl restart ptt-server`) clears all
  of them at once. Known addresses and `known_device` cookies are kept.
- The built-in `admin` account is not listed in Users, so its lock has no
  "Clear sign-in lock" button. To get it back in: wait the 15 minutes,
  sign in from a browser that signed in to `admin` before, have another
  super admin send the request by hand from a signed-in dashboard tab
  (browser console: `fetch('/api/users/admin/clear-signin-lock', {method: 'POST'})`),
  or restart the server. To avoid needing this, give at least two people
  their own super admin login.

## Moving users to another server

Settings -> Move Users to Another Server (super admin only):

1. On the old server, choose all agencies or one, type a passphrase and
   download the export. The file is encrypted (scrypt + AES-256-GCM) and
   holds the agencies, the phone accounts with the verifiers of their
   passwords and phone keys, and the dashboard accounts.
2. On the new server, upload the file with the passphrase and press
   **Preview**. Nothing changes until you press **Import**. Existing accounts
   are kept unless you choose to replace them. Guests and dashboard accounts
   are only imported when you tick them. Copies of `agencies.json`,
   `users.json` and `web_admins.json` are saved next to them first
   (`*.before-import-<time>`).

Passwords and phone keys are stored as sign-in verifiers tied to the
server's identity key (docs/CREDENTIALS.md). They work on the new server
only when it gets the same key: tick *Include this server's identity key*
when exporting and *Use the server identity key from the file* when
importing. Without it the imported accounts need a new password or QR code
(the preview says how many), and replacing a server's key makes its own
accounts' credentials useless the same way (the preview counts those too).
Files exported by servers up to v4.14.0 hold the old password hashes; they
are converted on import and work either way.

Phones also remember the server's identity key for the address they connect to:
- **Same address (for example a DNS name moved to the new machine):** tick
  *Include this server's identity key* when exporting and *Use the server
  identity key from the file* when importing. The phones then connect without
  noticing. Otherwise they need a new QR code.
- **New address:** the phones need it anyway (QR code or settings), and they
  trust the new server on first contact.

Not moved, to set up again by hand:
- recordings and transcripts
- message history
- mutual-aid patches and requests
- guest events
- LMR and Zello bridges
- shared channels (with their radio links)
- TAK connections, the master TAK server, and each agency's "Share with the master TAK
  server" switch (imported agencies start with it off)
- map layers
- `config.json` (TLS, single sign-on, ports)

## Server Requirements

| | Minimum | Recommended |
|---|---|---|
| **OS** | Ubuntu 22.04 / Debian 12 / Raspberry Pi OS 64-bit (Debian 12 based), x86-64 or ARM64 | Ubuntu 24.04 |
| **CPU** | 1 vCPU | 2 vCPU |
| **RAM** | 512 MB | 1 GB |
| **Disk** | 1 GB | 5 GB |
| **Network** | 1 Mbps up | 10 Mbps up |
| **Ports** | UDP 5000, TCP 8080 | |

`install.sh` needs a Debian-family system with systemd. Those are the systems it is tested
on; older releases may work but are not tested.

The server is lightweight — a $4-6/mo VPS (DigitalOcean, Vultr, Linode) handles 100+ concurrent PTT users comfortably. Each connected client uses ~15-25 KB of memory (see Server capacity). CPU usage stays under 5% at idle and scales with active audio traffic.

## Firewall Configuration

Phones need UDP 5000 from anywhere; the dashboard only from your own networks.
`install.sh` sets UFW up that way. By hand:

```bash
# UFW (Ubuntu)
sudo ufw allow 5000/udp                                         # PTT communication
sudo ufw allow from 192.168.0.0/16 to any port 8080 proto tcp   # dashboard: your LAN / admin networks only
```

Do not port-forward the dashboard to the internet: reach it over a VPN or from
allowed addresses. `docs/HARDENING.md` has nftables and UFW rules with a
per-source UDP rate limit, a systemd sandbox drop-in, and the rest of the
operator checklist (service user, file permissions, backups, logs, updates).

## Android App Integration

### Connection Flow

1. **Client signs in** with the encrypted sign-in (password, QR device key or QR token;
   `docs/SECURE_PROTOCOL.md`). Every later packet travels inside that secure session; the
   server drops plaintext packets from the network.
2. **Client joins** → sends a JOIN packet with its callsign and channel
3. **Server registers** the unit and adds it to the channel
4. **Client sends heartbeat** every 10 seconds
5. **Audio/text** relayed to all clients in same channel
6. **Client disconnects** or times out → Removed from channel

## API Endpoints

### REST API

A POST, PUT, PATCH or DELETE to `/api/` that carries a JSON body must send
`Content-Type: application/json`. A body labelled `text/plain`,
`application/x-www-form-urlencoded` or (outside the file uploads)
`multipart/form-data` is refused with 403, and so is a request whose `Origin`
or `Sec-Fetch-Site` header shows it came from another site. Note that
`curl -d` labels its body as a form unless you add
`-H 'Content-Type: application/json'`. Scripts that send no `Origin` are
otherwise unaffected.

- `GET /api/stats` - Server statistics
- `GET /api/clients` - List of connected clients
- `GET /api/channels` - Channel information
- `GET /api/config` - Current configuration (super admin)
- `POST /api/config` - Change the settings that may be changed at run time (super admin):
  `max_clients`, `max_channels`, `recording_retention_days`, `dir_channels_per_agency`,
  `dir_map_markers_max`, `guest_events_per_agency`, `lmr_bridges_per_agency`, `adhoc_group_audio_tag`, `min_client_versions`,
  `refuse_unversioned_clients`, `extended_channels`, `cross_agency_emergency`,
  `mcptt_domain`, `log_level`, `max_sessions_per_account`, `max_units_per_account`,
  `max_sessions_per_guest_event`, `max_guest_event_sessions_per_address`, `max_sessions_per_guest`,
  `max_orphan_emergencies_per_account`,
  `agency_share_percent`, `agency_max_clients`, `radio_airtime_per_phone_s`,
  `radio_max_continuous_s`, `setup_invite_max_hours`, `handset_video_file_max_mb`,
  `handset_video_spool_max_mb`. Applied at once and saved to the
  file given with `-config`. Paths, ports, bind addresses, TLS files, proxy trust, the SIP
  gateway and debug switches are file-only: a request that changes one is refused (400)
  and changes nothing; sending one back with its current value is accepted.
- `POST /api/admin/change-password` - Change your own dashboard password:
  `{"current_password": "...", "new_password": "..."}`. `current_password` may be left
  out only during the forced change at first sign-in. Ends the account's other sessions.

- `POST /api/users/{username}/invite?agency=ID` (`{"hours": N}`, default 24) - a one-time setup
  invite: returns `{code, expires_at, username, agency_id}`, the code only in this reply.
  `DELETE /api/users/{username}/invite?agency=ID` cancels it. Same rules as the QR code (admins).
  Details: `docs/SETUP_INVITES.md`.
- `POST /api/users/{username}/disable?agency=ID` (`{"reason": "..."}`) and
  `POST /api/users/{username}/enable?agency=ID` - disable or enable an account (admins).
- `POST /api/users/{username}/former-logins/release?agency=ID` (`{"agency_id": "...", "name": "..."}`) -
  release a former login name kept for enrolled phones (admins).
- `PUT /api/users/{username}/external-id?agency=ID` and `PUT /api/agencies/{id}/external-id`
  (`{"external_source": "...", "external_id": "..."}`) - link to an outside directory (super admin).
  Details and examples: `docs/IDENTITY.md`.
- `GET /api/adhoc-groups` and, below it, the people of a group, adding and taking out members;
  `DELETE /api/adhoc-groups/{agency}/{channel}` removes a group (admins, for their agency's groups).
  Details: Ad-hoc groups, above.
- `GET /api/recordings?date=YYYY-MM-DD` (also `agency`, `channel`, `user`, `text`, `limit`) and
  `GET /api/recordings/{id}/audio` - list and fetch recordings (dispatchers and admins, what their
  agency may hear). Shapes and the audio format: `docs/CONSOLE_PROTOCOL.md`, section 10.
- `GET /api/console/whoami` - who is signed in in this browser, and may they use the console: 200, or
  401 with `"signed_in": false`. This, the two recordings requests and `GET /api/dispatch/bodycam`
  are the only ones a web app on `console_origins` can read. Details: `docs/CONSOLE_EMBED.md`.
- `GET /api/directory-sync`, `PUT /api/directory-sync/settings`, `POST /api/directory-sync/test`,
  `POST /api/directory-sync/run`, `GET /api/directory-sync/skipped`,
  `POST /api/directory-sync/agencies/{id}/approve|link|ignore|restore`,
  `POST /api/directory-sync/agencies/approve-all` (several waiting agencies, all or none),
  `PUT /api/directory-sync/agencies/{id}/follow-name`, `POST /api/directory-sync/paused/apply|keep`,
  `POST /api/directory-sync/moves/{ext}/approve|refuse` -
  the Authentik directory sync (super admin). Details: `docs/DIRECTORY_SYNC.md`.

### WebSocket

- `WS /ws` - Real-time updates (sends stats, clients, channels every 2 seconds)
- `WS /ws/dispatch` - the dispatch console: `docs/CONSOLE_PROTOCOL.md`

## Packet Protocol

All packets start with a type byte, followed by payload. They travel only inside an
encrypted session (packet `0x44`, docs/SECURE_PROTOCOL.md); the basic ones:

### Audio Packet (0x00)
```
[0x00] [username_len:int16] [username:bytes] [audio_len:int32] [audio_data:bytes]
```

### Text Message (0x01)
```
[0x01] [0x01] [sender_len:int16] [sender:bytes] [recipient_len:int16] [recipient:bytes]
[content_len:int16] [content:bytes] [timestamp:int64]
```

### Heartbeat (0x02)
```
[0x02] [username_len:int16] [username:bytes]
```

### Join Channel (0x03)
```
[0x03] [username_len:int16] [username:bytes] [channel:int32]
```

### Leave Channel (0x04)
```
[0x04]
```

## Performance

- **Latency**: <10ms relay time (local network)
- **Throughput**: 10,000 units with 5-10% of channels talking on a 4-8 core server (apps with roster v2); see "Server capacity"
- **Memory**: ~40 MB base + ~15-25 KB per unit online
- **CPU**: 10,000 idle units with roster v2 use about 15% of one core

## Troubleshooting

### Server won't start

**Port already in use**:
```bash
# Check what's using the port
sudo lsof -i :5000
sudo lsof -i :8080

# Use different ports
./ptt-server -ptt-port=5001 -web-port=8081
```

### Clients can't connect

**Firewall blocking**:
```bash
# Check firewall status
sudo ufw status

# Open ports
sudo ufw allow 5000/udp
```

**Wrong server address**: Ensure clients point to correct server IP

### Dashboard shows no clients

1. Verify clients are sending JOIN packets
2. Check server logs for errors
3. Ensure UDP port 5000 is reachable

### High CPU usage

- Check number of connected clients
- Monitor packet rate in dashboard
- Consider increasing server resources

## Development

### Building from Source

```bash
go build -ldflags "-X main.Version=$(git describe --tags --always)" -o ptt-server
```

The version comes from the git tag only; a build without `-X main.Version` reports `dev`.

### Running in Development

```bash
go run .
```

### Cross-Compilation

```bash
# For Linux
GOOS=linux GOARCH=amd64 go build -o ptt-server-linux

# For macOS
GOOS=darwin GOARCH=amd64 go build -o ptt-server-mac

# For Windows
GOOS=windows GOARCH=amd64 go build -o ptt-server.exe
```

## License

Copyright (C) 2026 R3 Systems.

MeshRelay Server is free software: you can redistribute it and/or modify it under the
terms of the GNU Affero General Public License as published by the Free Software
Foundation, either version 3 of the License, or (at your option) any later version.
See [LICENSE](LICENSE). If you run a modified version for others over a network, the
AGPL requires you to offer them its source.

Third-party components and their licences are listed in
[THIRD_PARTY_LICENSES.txt](THIRD_PARTY_LICENSES.txt). The MeshRelay phone apps are
separate programs and are not covered by this licence.

## Support

For issues or questions, check the server logs:
```bash
journalctl -u ptt-server -f
```

Or run the server manually to see output:
```bash
./ptt-server
```
