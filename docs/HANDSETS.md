# Handset management (Siyata SD7)

An agency admin sets up the agency's Siyata SD7 handsets from the dashboard,
and sees each handset's last status. It does six things:

1. **Settings profile**: the admin chooses SD7 settings (top display, key
   actions, channel knob, SOS key); every handset of the agency picks them up.
2. **Locks**: any setting in the profile can be locked, so the user cannot
   change it on the handset.
3. **Body cam setup**: the server gives each handset its body camera stream
   address, login and quality. Nobody scans a QR code or types anything on
   the handset.
4. **Device list**: the dashboard lists each handset with its model, app
   version, battery, network, body cam state and the profile it has applied.

5. **Assigned person**: the admin picks which person, of any agency, has a
   handset, and the handset is shown with that person's name
   (`SD7U1-SMITH`). See **Assigning a person** below.

6. **Body cam videos**: the admin asks the handset for its recordings, its user
   answers yes or no on the handset, and the admin downloads the chosen ones.
   See docs/HANDSET_VIDEO.md.

There are no remote commands: the server cannot start or stop a body cam,
change a channel or locate a handset.

While a handset's body cam is on, a dispatcher can watch it in the Command
console, and the unit's TAK position carries a video link (see **Viewing a
body cam in the console** and **The body cam on TAK maps** below).

The server code is `handsets.go`, `handset_assign.go`, `handset_rename.go`
and `handset_viewer.go`; the tests are `handsets_test.go`,
`handset_assign_test.go`, `handset_people_test.go`,
`handset_rename_test.go`, `handset_viewer_test.go` and `tak_video_test.go`.

## For the admin

Dashboard, **Handsets** (agency admins and super admins; a super admin picks
the agency at the top of the page).

**Devices** lists every handset of the agency that has reported in the last
30 days: user (login, and callsign when it differs), model, app version,
battery (and charging), network and signal (0-4), body cam state, the
profile version the handset has applied ("not current" when it differs from
the agency's), when it last reported, and whether it is online now. The list
refreshes every 15 seconds while the page is open.

**Siyata SD7 profile** shows a line drawing of the handset's keys, labelled
with the same names as the rows below; pointing at a row (or moving to it
with the keyboard) lights the key it sets. It has one row per setting, each
with three states:

- **Not managed**: the handset keeps whatever its user has set.
- **Set**: the handset is set to this value; its user may change it.
- **Set and locked**: the handset is set to this value and its user cannot
  change it.

| Setting | Values |
|---|---|
| Top display | On / Off |
| Top display night mode | On / Off |
| Side button shortcuts (master switch) | On / Off |
| Button 1, press / hold | key action |
| Button 2, press / hold | key action |
| Front button, press / hold | key action |
| Channel knob, tap | key action |
| Channel knob changes channel | On / Off |
| SOS key raises an emergency | On / Off |

Key actions: None, Night mode, Speak channel, Repeat last transmission, Out
of service, Always listen, Next channel, Previous channel, Flashlight, Body
cam, Contacts (direct talk), Dual PTT (channel B).

**Contacts (direct talk)** opens a list of contacts on the top display; the
channel knob scrolls it and a tap on the knob starts direct talk. Because the
tap picks the contact, this action can be set on Button 1, Button 2 and the
front button (press or hold), not on **Channel knob, tap**. It needs app
V4.4.67 or later; an older app ignores it and keeps its own setting. Its id in
the profile is `contacts`.

**Dual PTT (channel B)**: a short click on the key opens a channel list on the
top display to choose channel B. With dual on, holding the key talks on channel
B while the PTT key talks on the selected channel (the key's own hold action is
not used then); a short click reopens the list, to change B or turn dual off.
It can be set on the **press** of Button 1, Button 2 and the front button only,
not on a hold or on **Channel knob, tap**. Tip: set the key's hold action to
None, so a hold with dual off does nothing. It needs app V4.4.67 or later; an
older app ignores it and keeps its own setting. Its id in the profile is `dual`. A stored or imported
profile that has `dual` on a hold is read as None there.

Not every action is offered on every key of the handset; a handset
ignores an action its key does not offer and keeps its own.

**Body cam**: tick **Set up the body cam from the server**, then:

| Field | Notes |
|---|---|
| Protocol | RTSP, RTSPS, RTMP or SRT |
| Server address | host name or IP address only (no `rtsp://`, port or path) |
| Port | 1-65535; empty = the protocol's default (RTSP and RTSPS 8554, RTMP 1935, SRT 8890) |
| Stream path | default `{callsign}`. `{callsign}` becomes each handset's callsign with every character other than letters, digits, `_` and `-` removed, so every handset streams to its own path. Letters, digits, `_ . ~ - /` only. |
| Username | letters, digits, `_ . ~ -` only, at most 64 |
| Password | at most 64 characters, no spaces. Shown as XX once set. |
| SRT passphrase | SRT only, 10-79 characters, no spaces. Shown as XX once set. |
| Quality | Low (480p), Medium (720p), High (720p, 30 fps) |
| Keep a copy on the handset | the handset also records locally |
| Watermark | callsign, date/time and GPS position burned into the video: Handset decides (left out of the profile; the handset's own setting, on by default), On or Off |
| Audio | the handset microphone in the stream: Handset decides (left out of the profile; the handset's own setting), On or Off. Check your agency's recording policy. |
| Start on emergency | the body cam starts when the user raises an emergency and keeps running until they stop it: Handset decides (left out of the profile; the handset's own setting, on by default), On or Off |
| Lock | the user cannot change the body cam setup (the watermark, audio and start on emergency included) |
| Read security | how a stream published over **SRT or RTMP** is read back from the media server: RTSP (not encrypted, the default) or RTSPS (TLS; the media server needs a valid certificate). Stays on the server. |
| Read port (RTSP) | the media server's RTSP port for that: 8554 by default, 8322 for RTSPS. Stays on the server. |
| Viewer address | optional: play by WebRTC from this address instead of through this server; see **Viewing a body cam in the console**. Stays on the server: never sent to handsets. |

**Save** stores the profile and sends it at once to the agency's handsets
that are online. **Remove profile** (after a confirmation) tells every
handset that the agency has no profile: the handset unlocks every setting
and stops using the server's body cam setup. Its current settings stay as
they are.

The whole profile must fit one network packet: at most 1100 bytes of JSON.
A save that is larger is refused, naming the longest body cam fields to
shorten. The viewer address and the read settings are not part of the packet
and do not count.

A save that changes nothing a handset gets (for example only the viewer
address or the read port) keeps the profile version and sends nothing.

## Assigning a person

A handset signs in with a login of its own (`SD7U1`). In **Devices**, the
**Assign** button in the **Assigned to** column picks the person who has it,
or **Nobody**. The list has the people of **every agency on the server**
(accounts from the directory included), each with their agency, the handset's
own agency first; the search takes a name, a login or an agency, or several
words of them. So the handsets may all belong to one agency and the people
who carry them to others. Handsets, guests and radio gateway logins are not
listed. The dialog shows the name the handset gets before anything is
saved. Nothing is done on the handset, and it keeps signing in with `SD7U1`.

**It is a label.** The handset stays in its own agency, with that agency's
channels, profile and callsign rules. The assignment gives neither the
handset nor the person, nor the admins of either agency, any access in the
other one.

**The name** is the handset's login, `-`, and the person's last name, in
capitals:

| Handset login | Person | Shown as |
|---|---|---|
| `SD7U1` | Jane Smith | `SD7U1-SMITH` |
| `sd7u1` | Smith, Jane | `SD7U1-SMITH` |
| `SD7U1` | Jane Smith Jr. | `SD7U1-SMITH` |
| `SD7U1` | no display name, login `jsmith` | `SD7U1-JSMITH` |

The apps take `A-Z`, `0-9` and `-`, 32 characters at most: accents are
dropped (`Núñez` is `NUNEZ`), other characters are left out, and a long name
is cut at the end. Without a last name that can be written this way the
person's login name is used (without the directory abbreviation of the
person's agency).

**It is refused, with the reason**, when that name is, or looks like, another
account's login name or callsign in the agency or a mutual-aid partner, is a
reserved name, or is in use by another unit right now. Once assigned, the name
belongs to the handset's account: nobody else may take it. The rules are those
of **Phone callsigns** in `DIRECTORY_SYNC.md`; an assignment is used before
that setting's `AGENCY-NAME` callsign, and works with the setting off.

One person may have several handsets (`SD7U1-SMITH`, `SD7U2-SMITH`); a handset
has one person. The person's own phone is not affected.

**Change name** gives a handset a custom name (`ENGINE-7`) instead of the
automatic one, which the page shows next to it. It wins over the person's
name; the person is still shown under **Assigned to** and the name follows
them again once the handset is set back to **Automatic**. The rules, and what
happens with two phones on one login, are in `IDENTITY.md`, "Custom callsign".

**When it takes effect.** A handset that is signed in is asked to sign in
again at once: it plays its connection-lost tone, shows that it is
reconnecting, and is back on its channel about 3 to 5 seconds later with the
new name. Nothing said during those seconds is heard on it. The server waits
while the handset transmits, is in a call or has an emergency, and up to a
minute while others talk on its channel. A handset that is off takes the name
at its next sign-in. A callsign fixed by the handset's own device management
(MDM) wins: the handset keeps that one.

**Clearing** (Nobody) returns the handset to its login name in the same way,
in capitals (`sd7u1` becomes `SD7U1`), or to its `AGENCY-NAME` callsign when
it has one. The server offers it until the handset has reported under it;
from then on the callsign can be changed on the handset again. Until the
handset has signed in again the page shows `becomes SD7U1`. A handset that
later comes back under the name of a person it no longer has (an app that
kept it) is offered its own name again. A callsign of
its own that a user had typed before the assignment does not come back. A
login name with no letter A-Z or digit can't be sent: that handset keeps the
name it has until it is changed in its Profile.

**Changes to the accounts:**

| Change | The assignment |
|---|---|
| The person's display name changes | stays; the handset gets the new name |
| The person or the handset is renamed | stays; the name follows |
| The person is disabled | stays (the handset has its own login); the page shows "disabled" |
| The person or the handset moves to another agency | stays; it follows the move |
| The person is deleted | cleared |
| The person's agency is deleted | cleared (it can be deleted only after its people) |
| The handset has a custom name | stays; the custom name is shown |
| A new name turns out to be taken | stays, but the handset shows its login name; the page says why |

Assigning and clearing are in the activity log with who did it, and why when
the server did it: in the log of the **handset's** agency only (super admins
see all). The person's agency gets no entry: nothing changes there. When the
person's account is deleted in another agency, the entry does not say by
whom. The assignment is stored with the handset's account and
goes with it in **Settings, Move users**; one whose person is not in the file
or on the new server (an export of only the handset's agency, say) is
cleared, with an entry in the activity log. A person of another agency is
looked for on the new server by agency ID and login name.

**What a new name changes.** The handset is a new unit to everything kept by
callsign:

- the roster, console, map, channel members, recordings and transcripts show
  the new name from then on; older recordings, transcripts and messages keep
  the old one;
- its unit status on the console starts empty, and an open body cam panel for
  the old name closes;
- a text sent to the old name while the handset was offline waits for a unit
  of that name;
- its unit under the old name goes when it signs in under the new one, even
  if it could not sign off, and what it sends under the old name counts as
  from the new one;
- in TAK its dot has a new uid: the old dot goes and a new one appears;
- **the body cam's stream path**, when it holds `{callsign}`: from the next
  start of the camera the handset streams to `SD7U1-SMITH` instead of
  `SD7U1`. The console and TAK follow by themselves; a player or a recording
  rule set up on the media server for the old path does not. A stream that is
  running keeps its path, and the name in its watermark, until it is stopped.

LMR transmit lists, the profile and everything else kept by login are
unchanged. The console shows the person with the unit ("Assigned to Jane Smith
(jsmith)", with the person's agency when it is not the handset's: "Assigned to
Jane Smith (jsmith), Example Fire"), and its unit search finds the handset by
the person's name.

## Who may do what

| | Agency admin | Super admin |
|---|---|---|
| Read the profile | its own agency | any agency |
| Save or remove the profile | its own agency | any agency |
| See the device list | its own agency | any agency |
| Assign a person to a handset | its own agency's handsets | any handset |
| Ask for body cam videos and download them | its own agency's handsets | any handset |
| See the list of people to pick from | every agency's people | every agency's people |

**What agency admins see of other agencies.** The list of people to pick from
shows **every agency admin on the server** the **display name, login name and
agency (name and ID) of every person on it**, whichever agency they are in,
also when the agencies share nothing and are not in the agency directory.
Nowhere else does an agency admin see another agency's people. The list holds
nothing more: no role, e-mail, external ID, callsign, whether the account is
disabled or online. Super admins' accounts are left out for agency admins.
Dispatchers can't read the list, but the console shows them, with a handset of
their agency, the name, login and agency of the person assigned to it, and so
do the Handsets page and the name the handset has on phones and in TAK. There
is no setting to limit the list to the admin's own agency.

Dispatch accounts have no access. A super admin's account can be assigned by
a super admin only (agency admins do not see it). An agency admin's `agency_id` (in a save)
and `?agency=` (in a read) are ignored: it always gets its own agency.

The body cam password and SRT passphrase are **write-only**. A read says
only whether one is set (`pass_set`, `passphrase_set`); the page shows XX. A
save that leaves the field out keeps the stored value; an empty string
clears it. Neither is ever written to the log.

## Where it is kept

- The profile is stored with the agency in the agencies file, like channel
  names, so it survives a restart. The password and passphrase are kept
  there the way the server keeps the other third-party passwords it needs to
  send on (the Zello bridge passwords): in the data file, written owner-only
  (mode 0600), never logged, never sent to the dashboard.
- The profile goes with the agency in **Settings, Move users** (export and
  import; the export file is encrypted with the passphrase the admin types).
  An imported profile is checked like a save.
- The device list is memory only. It starts empty at every start and fills
  as handsets report. At most 500 handsets per agency are kept (the one heard
  from longest ago goes first); a handset not heard from for 30 days leaves
  the list.

## The two packets

Both travel only inside a phone's secure session (docs/SECURE_PROTOCOL.md),
like every other packet of a signed-in phone. The server ignores either
packet sent outside one and never sends a profile in plaintext. The layouts
below are the inner bytes.

### HANDSET_REPORT (0x49), phone to server

| Field | Type | Notes |
|---|---|---|
| type | u8 | 0x49 |
| report | UTF-8 JSON | at most 1024 bytes |

```json
{"v":1,"make":"Siyata","model":"SD7","android":34,"app":"4.4.44","vc":139,
 "batt":87,"chg":false,"net":"wifi","sig":3,"cam":"live","profile":12,
 "url":"rtsp://cam:example%20pass@media.example.org:8554/unit12"}
```

`v` and `make` are required; every other field is optional, and unknown
fields are ignored. `net` is one of wifi, lte, 5g, cell, none; `sig` is the
level (0-4) of that network; `cam` is one of off, starting, live,
reconnecting, failed; `profile` is the version of the profile the handset has
applied (0 = none).

`video` (added 2026-12-29) is 1 when the app can be asked for its body cam
recordings (docs/HANDSET_VIDEO.md); a handset that does not send it is never
asked.

`url` (added 2026-12-24) is sent while the body cam is on: the address the
handset publishes to, login included, in the body cam QR code's format. At
most 400 bytes, printable ASCII only, one of:

- `rtsp://[user:pass@]host[:port]/path[?query]` (also `rtsps://`)
- `rtmp://host[:port]/path?user=<user>&pass=<pass>`
- `srt://host[:port]?streamid=publish:<path>[:<user>:<pass>]&passphrase=<passphrase>`

The user, password and passphrase are percent-encoded (a space as `%20`,
never `+`; `@ : / & = +` encoded too); path segments may be encoded. An
address that does not match is dropped and the rest of the report is kept.
The server keeps it only on the session's record, in memory: never in the
device list, on disk or in a log (logs and the console show it with the
password and passphrase as XX). It is forgotten when a report says the
camera is off or failed, when the session ends, and while the unit is Out of
service (no position, no video); a report sent while Out of service is not
kept either.

The handset sends a report once right after it signs in, whenever `cam`,
`chg`, `net` or `profile` changes, when `batt` has moved 5 points, and at
least every 5 minutes; never more often than once every 30 seconds. Only
handsets send it.

The server checks the size and the JSON, cuts every string to 32 characters
and clamps every number to its range, and keeps the last report of each
login of the agency. Reports closer together than 10 seconds from one
session are dropped, except one whose `cam` or `url` changed: up to 6 of
those per 10 seconds are taken at once, so the console sees a body cam
start or stop without waiting. When `profile` differs from the agency's current
profile version, the server answers with HANDSET_PROFILE. That is also how a
lost profile is repaired: the handset's next report still has the old
version.

### HANDSET_PROFILE (0x4A), server to phone

| Field | Type | Notes |
|---|---|---|
| type | u8 | 0x4A |
| version | u32, big-endian | the profile's version; 0 = the agency has no profile |
| length | u16, big-endian | bytes of JSON that follow; 0 with version 0 |
| profile | UTF-8 JSON | at most 1100 bytes |

```json
{"v":1,
 "sd7":{"values":{"key_button1_press":"body_cam","top_display":true},
        "locked":["channel_knob","top_display"]},
 "bodycam":{"enabled":true,"protocol":"rtsp","host":"media.example.org","port":8554,
            "path":"{callsign}","user":"cam","pass":"example-password","passphrase":"",
            "quality":"low","keep_copy":true,"watermark":true,"audio":false,
            "on_emergency":true,"locked":true}}
```

- `sd7` and `bodycam` are each optional. A setting absent from `values` is
  left alone on the handset; a setting in `locked` but not in `values` is
  locked at whatever the handset has.
- `bodycam` is sent only when the server manages the body cam (`enabled`
  true). `passphrase` is sent only for SRT.
- `watermark` (added 2026-12-25) is optional: true or false sets the
  handset's watermark (callsign, date/time and GPS position in the video);
  absent, the handset keeps its own setting. `bodycam.locked` covers it.
- `audio` (added 2026-12-25) is optional in the same way: true or false
  turns the handset microphone in the stream on or off; absent, the handset
  keeps its own setting. `bodycam.locked` covers it.
- `on_emergency` (added 2026-12-26) is optional in the same way: true or
  false sets whether the handset starts its body cam when the user raises
  an emergency (it keeps running until they stop it); absent, the handset
  keeps its own setting (on by default). `bodycam.locked` covers it. The
  server never starts a camera itself.
- Version 0 with length 0: the handset removes every lock and stops using
  the server's body cam settings; its own values stay as they are.

It is sent in answer to a report whose `profile` differs, and at once to
every online session of the agency that has sent a report when an admin
saves or removes the profile. A session that has never sent a report is
never sent one (a new sign-in starts without a report).

The version is a per-agency counter that rises by one on every save and
every removal. A removal is sent as version 0, but the counter still rises,
so the next save gets a new number.

## Viewing a body cam in the console

In the Command console (`/command`), a unit whose body cam is live (or
reconnecting) has a **Body cam** button (with a camera icon) in the unit
list and on its map popup, and a blue camera badge on its map marker
(dimmed while reconnecting; a click opens the viewer). A unit whose
camera is only `starting` shows nothing yet: there is no stream to play.
The console learns of a change at once: a report that turns the camera on
or off, and the unit's session ending (Log Out, which leaves the camera
on, or a closed app timing out), going Out of service or signing in again,
make the server send every console that sees the unit its unit list
straight away instead of at the next 2-second update; a relay of the unit
ends at the same moment.

When a unit raises an emergency (a MeshRelay emergency of a unit the
console sees) and its body cam is on, or comes on while the emergency is
active (the handset starts it when **Start on emergency** is on), the
console opens the viewer by itself, muted (or as the dispatcher last left
the sound in this page). Once per emergency: closed by the dispatcher, it
stays closed until that unit raises a new one. It does not take the viewer
from another unit in an emergency, but does from a unit without one. The
emergency's card in the middle of the screen and its row in the emergency
list carry a **Body cam** button while the camera is on. When the
emergency clears, the viewer stays open; when the camera stops, it ends as
usual. A console opened while such an emergency is active opens it too.

The body cam's sound includes the user's own radio transmissions. While
the console is playing that unit's radio audio (any channel it hears, the
EMERGENCY channel and direct replies included), the viewer's sound pauses
("Sound paused while this unit is on the radio") and comes back 1 second
after the unit's radio audio stops, so the dispatcher does not hear the
same words twice. When the console does not play that audio (not heard
here, sound off or at zero volume), the viewer's sound is left alone. It opens a small panel in the lower right corner: the callsign, the
state (Connecting, Live, Stream ended, Could not connect and why),
"Publishing over RTSP, shown here through this server" (or "Publishing over
SRT, read over RTSP and shown here through this server", or "..., shown here
over WebRTC"; see below), the address the handset publishes to
with the password as XX and a **Copy address** button (which copies it with
its login), **Pop out** (relayed streams, below) or **Open in new tab**
(WebRTC only: the media server's own page for
the stream, no login in the link) and **Close**. Sound starts muted; **Unmute** appears
when the stream has audio (relayed or WebRTC), and the choice lasts until the page is
reloaded. One unit at a time in the panel.

**Pop out** opens a relayed stream (published over RTSP, SRT or RTMP) in a
browser window of its own, one per unit, that can be moved to another
monitor, resized and maximized: the video fills the window, with the
callsign, the state and Mute/Unmute under it, and **Try again** when it has
stopped. The panel closes, so the stream and its sound play once. While that
window plays, the unit's **Body cam** buttons bring it to the front, and an
emergency of that unit does not open the panel; once it has stopped or is
closed they use the panel again. The sound pause during the unit's radio
audio works there too while a console is open in the same browser. The
panel's sound choice comes along, but some browsers start the window muted
until **Unmute** is pressed in it. The window
(`/bodycam?agency=<id>&unit=<callsign>`) is only the viewer: no radio audio,
no map, no second console. It uses the same session, checks and limits as the
panel (it counts as one console watching the unit) and stays open when the
console is closed, until the session ends. If the browser blocks it, the
panel says so: allow pop-ups for this site.

How it plays: browsers cannot play RTSP, RTMP or SRT, so the console uses
one of two ways, chosen by the server (`mode` in the API below):

1. **Relayed by this server** (`relay`): every stream, when the agency sets
   no **Viewer address** (one published over SRT or RTMP is read back over
   RTSP, below). Nothing to set up and nothing to change
   on the media server: this server reads the stream like any RTSP player
   (over TCP, with the login the handset reported, which must be allowed to
   read as well as publish; RTSPS certificates are
   checked as usual), repackages its H.264 video (and AAC sound, when the
   stream has it) into fragmented MP4 without re-encoding it, and sends it to the console over a WebSocket on this
   server's own address, where the browser plays it (Media Source
   Extensions; ManagedMediaSource on iPhone). The stream login never reaches
   the browser.
2. **WebRTC from the media server** (`whep`): when the agency sets a
   **Viewer address**. Details below.

**Streams published over SRT or RTMP**: MediaMTX serves every stream on all
its protocols, whichever it was published with. So this server reads such a
stream over RTSP from the same media server: the same host and path, the same
login (from the SRT stream id, or RTMP's `user` and `pass`), on the profile's
**Read port**, with or without TLS (**Read security**). For example
`srt://media.example.org:8890?streamid=publish:unit12:cam:...&passphrase=...`
is read from `rtsp://cam:...@media.example.org:8554/unit12`. The SRT
passphrase is never part of it. TAK clients get the same address (**The body
cam on TAK maps**). An RTSP or RTSPS stream is read from the address the
handset reports, whatever these settings say.

The SRT passphrase encrypts only the link from the handset to the media
server. With Read security at RTSP, the video and login travel unencrypted
from the media server to this server and to TAK clients, as they do for an
RTSP stream; use RTSPS or a private network or VPN where that matters.

The relay:

- **The MeshRelay server needs to reach the media server's RTSP port**
  (the one in an RTSP address, the profile's **Read port** for SRT and RTMP;
  8554 by default), the same as any RTSP
  player. The video then passes through the MeshRelay server: one stream in
  from the media server per unit being watched, one stream out per console
  watching it (about the body cam's bitrate each, 1-2 Mbit/s at 720p).
- One session to the media server per unit, shared by every console watching
  it, closed when the last one stops. A console that joins starts at the next
  keyframe. A console that cannot keep up skips ahead to the next keyframe,
  and is closed ("This connection is too slow for the video") if it keeps
  falling behind. The console keeps itself within about 2 seconds of live.
- Limits: 8 units relayed at once per agency, 16 consoles per unit.
- Only H.264 video is shown; any other format ends with "This stream's video
  format cannot be shown in the console".
- Sound: an AAC-LC track (RTSP `mpeg4-generic`, or `MP4A-LATM` with its
  configuration in the description) is relayed as a second track, starting
  with the console's first keyframe. Sound and video are lined up by when
  each track's first packet arrived (the RTSP sender reports are not used),
  so they can be off by the difference in network delay between them,
  usually a few tens of milliseconds. Sound never holds the video back, and
  a console that falls behind drops both until the next keyframe. Any other
  sound (HE-AAC, Opus, G.711, ...) is left out and the video plays as
  without sound. A browser that cannot play the sound asks for video only
  (`audio=0` below) and gets the stream exactly as if it had no sound. If the stream's video settings change mid-stream (another
  resolution), the console reconnects.
- The only address the server ever reads is the one the unit's handset
  reported, or its RTSP form on the same host. It refuses addresses on its own host (loopback, link-local,
  unspecified, multicast), checked on the address actually connected to;
  private network addresses are allowed (media servers often sit on one).
- `GET /api/dispatch/bodycam/stream?agency=<id>&unit=<callsign>[&audio=0]` (a
  WebSocket; same sessions, roles and visibility as
  `/api/dispatch/bodycam`, checked when it opens and every 10 seconds after:
  it closes when the camera stops, the unit goes Out of service, the console
  may no longer see the unit, or the session ends). Messages: text
  `{"codec":"avc1.42c028","width":1280,"height":720}` (with sound, and
  without `audio=0`, also `"audio":"mp4a.40.2"` and a two-track init
  segment: video is track 1, sound track 2 at the sample rate), then binary:
  the init segment, then one fragment per frame, and one per sound packet as
  it arrives. Before a close for a reason, text
  `{"error":"..."}`. A refused login, an unsupported format, lost access or a
  limit are shown without a retry; anything else is retried as below.
- The server logs each opening ("Body cam of ... watched through this server
  by ..."), each relay start and stop, and the number of consoles on it; the
  address is logged with the password as XX.

WebRTC from the media server:

- MediaMTX re-serves every stream over WebRTC; the media server must offer
  WebRTC over **https** and accept requests from the console's address
  (MediaMTX: its WebRTC allow-origin setting).
- Used when a **Viewer address** is set. (Without one a stream is relayed;
  only when its RTSP form would be longer than 400 characters does the
  console try, in order, the two addresses below.)
  1. `https://<host of the reported address>/<path>/whep` (443: a web server
     in front of the media server publishing its WebRTC, as infra-TAK does);
  2. `https://<host of the reported address>:8889/<path>/whep` (MediaMTX's
     own WebRTC port).

  The reported (publish) port is never used. It moves to the next address
  when one cannot be reached, gives no answer within 4 seconds (a firewalled
  port often hangs rather than refusing), or answers 404, 405, 502 or 503;
  the last address gets 15 seconds. A refused login (401, 403) stops there:
  the next address is not tried. The address that worked is tried first for
  that media server until the console is reloaded. **Open in new tab** and
  the session's DELETE follow the address actually used; a relative
  `Location` from the media server (such as `/<path>/whep/<id>` behind a
  proxy) is resolved against it.
- Set **Viewer address** to play every stream of the agency by WebRTC from
  that address (for example `https://webrtc.example.org/live`), RTSP
  included (no relay then), with or without the rest of the profile.
- The login is the one in the reported address, sent only in the
  Authorization header (Basic), never in a link. The video goes straight from
  the media server to the browser, never through this server.
- If no address works (not found on each, say), or the connection drops,
  the console tries the whole list again (2, 4, 8 and 16 seconds) while the unit still reports its
  camera on. A refused login (401, 403) is not retried. The viewer closes
  when the camera goes off, the panel is closed or the page is left.

**Who may watch**: exactly whoever may see the unit's position on the
console: dispatchers and admins of its own agency, and super admins. The
console's unit list and the viewer use the same rule (`consoleSeesUnit`),
and a unit whose position is withheld (Out of service) has no video.

**The page's security policy**: the console may connect only to the media
servers its Content-Security-Policy names (`connect-src`). They are worked
out when the page loads: the viewer address of every agency the session
sees, and both derived addresses (443 and 8889) of every unit it sees
streaming by WebRTC at that moment (a relayed stream needs none: it comes
from the console's own server). Each is an exact `https://host[:port]` from a checked value, never a
wildcard. A unit that starts streaming later to a media server not in that
list shows "Reload the console to view this stream"; reloading the console
fixes it. Setting a **Viewer address** avoids this, as its address is always
in the list.

`GET /api/dispatch/bodycam?agency=<id>&unit=<callsign>` (any console
session; `agency` defaults to the caller's own), never cached:

An RTSP stream relayed by this server:

```json
{"agency_id":"fire","callsign":"unit12","cam":"live","protocol":"RTSP","mode":"relay",
 "stream_url":"rtsp://cam:example%20pass@media.example.org:8554/unit12",
 "display_url":"rtsp://cam:XX@media.example.org:8554/unit12",
 "read_protocol":"RTSP","read_url":"rtsp://cam:XX@media.example.org:8554/unit12"}
```

An SRT stream relayed by this server:

```json
{"agency_id":"fire","callsign":"unit12","cam":"live","protocol":"SRT","mode":"relay",
 "stream_url":"srt://media.example.org:8890?streamid=publish:unit12:cam:example%20pass&passphrase=example-phrase",
 "display_url":"srt://media.example.org:8890?streamid=publish:unit12:cam:XX&passphrase=XX",
 "read_protocol":"RTSP","read_url":"rtsp://cam:XX@media.example.org:8554/unit12"}
```

`protocol` is what the handset publishes over. In relay mode `read_protocol`
and `read_url` (password as XX) say how this server reads the stream.

A stream played by WebRTC (the agency's viewer address is
`https://webrtc.example.org`):

```json
{"agency_id":"fire","callsign":"unit12","cam":"live","protocol":"SRT","mode":"whep",
 "stream_url":"srt://media.example.org:8890?streamid=publish:unit12:cam:example%20pass",
 "display_url":"srt://media.example.org:8890?streamid=publish:unit12:cam:XX",
 "whep_url":"https://webrtc.example.org/unit12/whep",
 "page_url":"https://webrtc.example.org/unit12/",
 "candidates":[{"whep_url":"https://webrtc.example.org/unit12/whep",
                "page_url":"https://webrtc.example.org/unit12/"}],
 "user":"cam","pass":"example pass"}
```

`candidates` is the list to try, in order (one entry when the agency sets a
viewer address); `whep_url` and `page_url` repeat its first entry. In relay
mode the WebRTC fields and the login are left out.

A console in another web app ([CONSOLE_EMBED.md](CONSOLE_EMBED.md)) always gets
`relay`, a viewer address set or not, and no `stream_url`; 409 for a stream
that can only be played by WebRTC.

`user` and `pass` are decoded (for the Authorization header); `pass` is left
out when there is none. 404 when the caller may not see the unit, or its
body cam is not on. Each opening is logged with the callsign and who opened
it, never the address.

The console's unit list (`update` over the console socket) carries
`"bodycam":"live"` or `"reconnecting"` on a unit while all of this holds:
its session is still signed in, its last report says live or reconnecting
with a valid `url`, and its position is not withheld.

## The body cam on TAK maps

When the agency sends MeshRelay positions to TAK (docs/TAK_POSITIONS.md), a
unit whose body cam is live (or reconnecting) gets a
video link on its TAK dot, the form ATAK plays from a marker:

```xml
<__video uid="MR-unit12" url="rtsp://cam:example%20pass@media.example.org:8554/unit12"
  sensor="<uid of the position event>"><ConnectionEntry uid="MR-unit12" alias="unit12"
  address="cam:example%20pass@media.example.org" port="8554" roverPort="-1" path="/unit12"
  protocol="rtsp" networkTimeout="5000" bufferTime="-1" rtspReliable="0"
  ignoreEmbeddedKLV="false"/></__video>
```

- `url` is always RTSP or RTSPS: the address exactly as reported, or, for a
  stream published over SRT or RTMP, the address it is read back from
  (**Viewing a body cam in the console**), without the SRT passphrase. The
  TAK clients must be able to reach that port.
- `address` keeps the login
  still percent-encoded. `port` is 8554 when the address has none;
  `rtspReliable` is 1 when the address's query is exactly `tcp`. Every value
  is XML-escaped.
- **This hands the stream login to every TAK client that sees the dot.**
  Anyone who sees the position can watch the video, the same rule as the
  console.
- A **Viewer address** changes nothing here: it is for the console only.
- It goes only where the position already goes, under the same rules: not
  when positions are off for the agency or for app users, not while Out of
  service, not when the unit's own TAK client already shows it. The dot is
  sent again at once when the camera starts or stops. The address is never
  logged.

The dot also shows a **cone**, 44 degrees wide and 50 m long, where the camera
points (a `<sensor>` detail on the same position event; there is no separate
camera marker). The handset gives the direction as `facing`, the last field of
its location report (packet 0x2E, f32, degrees true, negative when not known);
without it the server uses the GPS course while the unit moves, then the last
known direction. When the camera stops, the dot stays and its cone goes. The
event and its timing are in docs/TAK_POSITIONS.md, "The body cam's cone".

## API

All routes need an agency admin or super admin dashboard session (and the
usual cross-site checks for changes).

`GET /api/my-agency/handset-profile` (super admin: every agency, or
`?agency=<id>`)

```json
[{"agency_id":"fire","agency_name":"Example Fire","version":3,"has_profile":true,
  "sd7":{"values":{"top_display":true},"locked":["top_display"]},
  "bodycam":{"enabled":true,"protocol":"srt","host":"media.example.org","port":8890,
             "path":"{callsign}","user":"cam","pass_set":true,"passphrase_set":true,
             "quality":"medium","keep_copy":true,"watermark":null,"audio":null,"on_emergency":null,"locked":true},
  "viewer":{"url":"","read_protocol":"rtsps","read_port":8322},
  "size":412,"max_size":1100}]
```

`version` is what handsets should have applied (0 when there is no profile).
`viewer` is null when all its settings are at their defaults (no address,
`rtsp`, 8554); left out of a save, or a field left out of it, means the
default. It is stored with the profile and never sent to handsets.

`PUT /api/my-agency/handset-profile` with `{"agency_id": (super admin only),
"sd7": {"values": {...}, "locked": [...]}, "bodycam": {... "pass": ...,
"passphrase": ..., "watermark": true|false, "audio": true|false, "on_emergency": true|false (each left out = the handset decides)},
"viewer": {"url": ..., "read_protocol": "rtsp"|"rtsps", "read_port": ...}}`
saves and sends the profile; the answer is the agency's
entry as above. Refused (400) with a message: an unknown setting id, a value
of the wrong type (a `watermark`, `audio` or `on_emergency` that is not true or false included), a key action that is not in the list above (the handset's
hidden `handset_*` actions included), `contacts` on `key_knob_tap`, `dual` on anything but a `_press`, an unknown protocol, read protocol or quality, a port
or read port outside 1-65535, a server address that is not a host name or IP address, a
stream path or username with other characters, a password or passphrase that
breaks its rules, and a profile over 1100 bytes.

`POST /api/my-agency/handset-profile/clear` with `{"agency_id": (super admin
only)}` removes the profile and tells the handsets.

`GET /api/my-agency/handsets` (super admin: every agency, or `?agency=<id>`)

```json
[{"agency_id":"fire","agency_name":"Example Fire","version":3,
  "handsets":[{"login":"unit12","callsign":"unit12","make":"Siyata","model":"SD7",
               "android":34,"app":"4.4.44","vc":139,"batt":87,"chg":false,"net":"wifi",
               "sig":3,"cam":"off","profile":3,"last_seen":"2026-12-24T15:04:05Z",
               "online":true,"assigned":{"username":"jsmith","name":"Jane Smith"},
               "callsign_offered":"UNIT12-SMITH","assigned_why":""}]}]
```

`assigned` is null when nobody is; it has `"disabled":true` for a disabled
person. `callsign_offered` is what the handset gets at its next sign-in (""
nothing: it keeps its own); `assigned_why` says why the person's name is not in
it. A handset with a person that has not reported since the server started is
listed with `"no_report":true` and no status.

`GET /api/my-agency/handsets/people` lists who may be picked (admins only):
`[{"agency_id":"fire","agency":"Example Fire","username":"jsmith","name":"Jane Smith"}]`.

`POST /api/my-agency/handsets/assign` with `{"agency_id": (super admin only),
"login": "unit12", "user": "jsmith", "user_agency": "fire", "preview": true|false}`
assigns the person (`"user":""` clears; without `user_agency` the person is of
the handset's agency); with `preview` it only answers what it would be:

```json
{"agency_id":"fire","login":"unit12","user":"jsmith","name":"Jane Smith",
 "callsign":"UNIT12-SMITH","why":""}
```

A preview of a name that can't be used has the reason in `why`; without
`preview` that is refused (409) and nothing changes. 404: no such handset in
the agency (it must have reported, or have a person) or no such user. 400: a
guest, a radio gateway login, or the handset itself as the person.

The console's unit list (`GET /api/dispatch/clients` and its live updates)
carries `"assigned"` in the same form on a handset's unit. For a person of
another agency than the handset's, `assigned` also has `"agency_id"` and
`"agency"` (its name), and the answer above `"user_agency"`.
