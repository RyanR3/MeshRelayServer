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
deleted then. The password is never written to the log.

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
  wrote to which TAK user. A TAK user's message to that contact goes to every agency that wrote
  to that user in the last 12 hours and still shares; when none did, it goes to the **home
  agency** the super admin picks on the master settings (if none is picked, the agency
  `default`, otherwise the first agency). The home agency always takes part. When an agency's
  own link and the master go to the same TAK server, items are sent once and each TAK user is
  shown once. A console message to one TAK user is addressed to that user's UID, so the TAK
  Server delivers it to that user only.
- **How the TAK server is recognised**: on every connection (streaming and API ports, agency
  links and the master) the TAK server's certificate must chain to the CA stored at enrollment.
  A CA-signed server certificate is accepted (renewals included) and its key is recorded. A
  certificate that is not a server certificate (another TAK user's client certificate, for
  example), or any certificate when enrollment returned no CA, is accepted only with the
  recorded key: the first one seen is pinned (trust on first use; for links set up with an
  earlier version that is the first connect after the upgrade, and the log says so with the
  fingerprint). A different key is refused: the link stays down, the log and activity feed
  say so, and Settings > TAK Server shows the new fingerprint with a "Trust new certificate"
  button. Enrolling again clears the record. The streaming and API connections, like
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
- **One console entry per person**: a user signed in to MeshRelay whose ATAK also reports
  to TAK is listed once. Texts to them go to the MeshRelay app, or as ATAK chat for users of
  the MeshRelay ATAK plugin.

- **Accounts (docs/IDENTITY.md)**: renaming a login (or moving it to another agency) keeps the
  phones enrolled by QR code signing in with their old name, with their device key only; the old
  name stays reserved until no phone uses it (shown and releasable in the user's Edit dialog).
  Accounts can be **disabled** and enabled again (by a super admin, or an agency admin for its own
  agency): no sign-in by any path, live sessions end with a notice, phones and history are kept
  and no new QR is needed afterwards. Guests an account invited from the app are cut off while it
  is disabled (and let back in when it is enabled). Accounts and agencies can carry an **external ID** (super
  admin) linking them to an outside directory, for a later sync.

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
  the count again); one talker at a time. A person-to-person packet addressed to the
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

## Who is online (roster)

Every phone is told who is online in its agency (and in agencies linked to it by mutual
aid, labelled "callsign (Agency)"). Apps with roster v2 get the list in pages of at most
1,100 bytes when they sign in, then only the changes, at most once a second, and a short
check once a minute; they ask again if they ever miss something. That works for agencies of
any size and never fragments on a mobile network. They are also no longer sent a copy of
every other unit's heartbeat on their channel, which used to be the largest part of the
server's work. Older apps keep the old roster (the whole list in one packet, on every join
and leave and every 10 seconds); in an agency too big for one packet they see the first
part of the list (own agency first, alphabetical), and the log says so once every 10
minutes. Protocol for app developers: `docs/ROSTER.md`.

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
- `web_dir`: the dashboard files. Default `web` in the working directory.
- `managed`: the name of a platform that installs and updates this server (for example
  `infratak`). The dashboard then does not offer its own update and says who updates the
  server instead.

Each can also come from a `MESHRELAY_*` environment variable (see `infratak.go`).

`adhoc_group_audio_tag` (default `false`): send ad-hoc group audio channel-tagged to members who are on another channel; leave it off until the phone apps play tagged audio for groups they have not selected.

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
- A callsign the server has not seen before may not start or end with a
  space, contain invisible or direction-changing characters, mix Latin with
  Cyrillic or Greek letters, or end in ` (Agency)` / ` [Agency]` naming an
  agency on the server (rosters show other agencies' units that way).
  Callsigns JOINed before keep working.
- A message or call to `unit1 (Fire Dept)` reaches Fire Dept's `unit1`
  only, never a unit whose own callsign looks like that.

### Server capacity (`max_clients`)

`max_clients` caps the unit records the server holds at once. What counts:

- each callsign a phone has joined under: normally 1 per phone, at most 3
  (a phone that joins under extra callsigns or "(label)" variants);
- each radio gateway (LMR bridge app) login, which signs in like a phone;
- each open dispatch console (`/command`). Consoles count toward the total
  but are never refused: dispatch always connects.

Zello bridges, TAK units shown on the map and ad-hoc groups do not count.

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
links. One login account may have 3 live groups and one agency 10; a group
that nobody but its creator has joined within 15 minutes is dissolved. Only
someone who was invited can join a group. The super admin can list them with
`GET /api/adhoc-groups` and dissolve one with
`DELETE /api/adhoc-groups/{agency}/{channel}` (not yet on the dashboard).

### Recordings and history on the phones

A phone's requests for channel history and recordings are rate-limited per
signed-in address: 20 at once, then one every 2 seconds, and one recording
playing at a time (a newer request waits for it). Each login account may pull
30 MB at once and then 50 KB a second; a 10-minute recording is about 2 MB. A
request over the budget is dropped and the app asks again later.

### Wrong passwords and the log

- 10 wrong passwords from one address (an IPv4 address or an IPv6 /64) in
  5 minutes make that address wait 5 minutes. 50 against one account, from
  many addresses, put the account "under guard" for 5 minutes: only
  addresses that signed in to it before are accepted.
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
  `dir_map_markers_max`, `adhoc_group_audio_tag`, `min_client_versions`,
  `refuse_unversioned_clients`, `extended_channels`, `cross_agency_emergency`,
  `mcptt_domain`, `log_level`. Applied at once and saved to the
  file given with `-config`. Paths, ports, bind addresses, TLS files, proxy trust, the SIP
  gateway and debug switches are file-only: a request that changes one is refused (400)
  and changes nothing; sending one back with its current value is accepted.
- `POST /api/admin/change-password` - Change your own dashboard password:
  `{"current_password": "...", "new_password": "..."}`. `current_password` may be left
  out only during the forced change at first sign-in. Ends the account's other sessions.

- `POST /api/users/{username}/disable?agency=ID` (`{"reason": "..."}`) and
  `POST /api/users/{username}/enable?agency=ID` - disable or enable an account (admins).
- `POST /api/users/{username}/former-logins/release?agency=ID` (`{"agency_id": "...", "name": "..."}`) -
  release a former login name kept for enrolled phones (admins).
- `PUT /api/users/{username}/external-id?agency=ID` and `PUT /api/agencies/{id}/external-id`
  (`{"external_source": "...", "external_id": "..."}`) - link to an outside directory (super admin).
  Details and examples: `docs/IDENTITY.md`.

### WebSocket

- `WS /ws` - Real-time updates (sends stats, clients, channels every 2 seconds)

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
