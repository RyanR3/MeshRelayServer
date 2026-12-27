# MeshRelay positions in TAK

With **Send MeshRelay positions to TAK** switched on, the MeshRelay server
passes the positions of an agency's MeshRelay units on to the agency's TAK
Server, so TAK users see units that are not TAK clients themselves: app users
who share their location with dispatch, and web guests of an incident event
who share their browser's GPS. The server code is `tak_positions.go`;
`tak_positions_test.go` compares the XML below with what the code builds.

## Switching it on

Settings > TAK Server, per agency, off by default. An agency admin changes
their own agency's setting; a super admin any agency's. The switch is in the
activity feed when it changes.

- **Include web guests** and **Include app users** (both on by default): which
  units are sent. "App users" also covers any other unit that reports a
  position to the server.
- **Team colour in TAK** (default Cyan): the ATAK team colour of the dots.
- **List these units in TAK contacts** (off by default): the units also appear
  in ATAK's contact list. They still cannot be messaged from TAK; see
  [Listed as TAK contacts](#listed-as-tak-contacts).
- **Name units with their directory callsign** (off by default): see
  [The directory's radio callsign](#the-directorys-radio-callsign).
- The status line shows the real counters: `Positions sent: N units, last at
  HH:MM`, and which connection carries them.

The dots go out through the agency's own TAK connection and, when the agency
shares with the master TAK server, through the master too, exactly as the
agency's 911 alerts and map markers do. When the agency's own connection goes
to the same TAK server as the master, they are sent once, on its own
connection. An agency with no TAK connection and no sharing sends nothing.

## What TAK users see

A friendly ground unit (type `a-f-G-U-C`) named with the unit's MeshRelay
callsign: `medic`, or `Sam (Guest)` for a web guest. On the master TAK server
the agency's name follows, as for the master's alerts: `medic (Alpha)`. By
default it is not a TAK contact: there is no endpoint, so ATAK neither lists it
nor offers chat to it. Its remarks say it is relayed by MeshRelay; reach the
unit on MeshRelay.

One example, an app user with speed and battery known (time 14:05:00):

```xml
<?xml version="1.0" encoding="UTF-8"?><event version="2.0" uid="MeshRelay-PLI-d83c5613f1d624ea639f954a" type="a-f-G-U-C" how="m-g" time="2026-12-01T14:05:00.000Z" start="2026-12-01T14:05:00.000Z" stale="2026-12-01T14:07:30.000Z"><point lat="41.5" lon="-74.5" hae="9999999.0" ce="8.0" le="9999999.0"/><detail><contact callsign="medic"/><__group name="Cyan" role="Team Member"/><precisionlocation geopointsrc="GPS" altsrc="???"/><track course="90.0" speed="2.5"/><status battery="77"/><__meshrelay kind="position"/><remarks>Position relayed by MeshRelay. Not a TAK user: reach this unit on MeshRelay.</remarks></detail></event>
```

- `uid`: `MeshRelay-PLI-` and 24 hex characters of a SHA-256 over the server's
  identity key, the agency and the callsign (any case): the same across
  reconnects and restarts, never the uid of the unit's own ATAK or phone.
- `ce`: the reported accuracy in metres (unknown: `9999999.0`); height is not
  known. `<track>` only when the unit is moving; `<status>` only when the
  battery level is known.
- `<__meshrelay kind="position"/>` marks it as MeshRelay's (docs/MAP_MARKERS.md
  lists the other kinds). Every MeshRelay connection ignores such events when
  they come back from TAK, so a relayed unit never shows on a console as a TAK
  user, whichever connection (own, another agency's, the master) receives it.
  Units relayed by another MeshRelay server on the same TAK server are
  ignored the same way.

- Body cam: while a Siyata handset's body cam is live, its dot also carries a `<__video>` link to the stream, **login included**:
  anyone who sees the dot can watch it. The link is always RTSP or RTSPS: a
  stream published over SRT or RTMP is linked at the RTSP address the media
  server serves it on (the profile's read port, 8554 by default).
  Details in docs/HANDSETS.md, "The body cam on TAK maps". The dot also shows
  a field-of-view cone (next section).

## The body cam's cone

While a unit's dot carries that video link it also carries a `<sensor>`
detail, which ATAK draws as a cone on the dot, showing where the camera
points. There is no separate camera marker:

```xml
<?xml version="1.0" encoding="UTF-8"?><event version="2.0" uid="MeshRelay-PLI-d83c5613f1d624ea639f954a" type="a-f-G-U-C" how="m-g" time="2026-12-01T14:05:00.000Z" start="2026-12-01T14:05:00.000Z" stale="2026-12-01T14:07:30.000Z"><point lat="41.5" lon="-74.5" hae="9999999.0" ce="8.0" le="9999999.0"/><detail><contact callsign="medic"/><__group name="Cyan" role="Team Member"/><precisionlocation geopointsrc="GPS" altsrc="???"/><status battery="77"/><sensor azimuth="90" fov="44" range="50" elevation="0" vfov="0" roll="0" displayMagneticReference="0" fovRed="0.1216" fovGreen="0.4353" fovBlue="0.9216" fovAlpha="0.3" strokeColor="-14716949" strokeWeight="0.55" rangeLines="25" rangeLineStrokeColor="-14716949" rangeLineStrokeWeight="1.0"/><__video uid="MR-medic" url="rtsp://cam:example%20pass@media.example.org:8554/medic" sensor="MeshRelay-PLI-d83c5613f1d624ea639f954a"><ConnectionEntry uid="MR-medic" alias="medic" address="cam:example%20pass@media.example.org" port="8554" roverPort="-1" path="/medic" protocol="rtsp" networkTimeout="5000" bufferTime="-1" rtspReliable="0" ignoreEmbeddedKLV="false"/></__video><__meshrelay kind="position"/><remarks>Position relayed by MeshRelay. Not a TAK user: reach this unit on MeshRelay.</remarks></detail></event>
```

- The cone is 44 degrees wide and 50 m long, in blue.
- `azimuth` (degrees true) is, in this order: where the app says the camera
  points (`facing` in its location report, below); the GPS course while the
  unit moves faster than 1 m/s; the last direction sent since the camera came
  on. While none is known the cone is collapsed (below).
- The dot is sent again at once when the camera comes on or goes off. While it
  is on, also when the unit moved or the camera turned by 5 degrees or more,
  at most every 2 s.
- **Camera off** (or failed, or the unit signed in
  anew): the dot is sent again without the link and with the cone collapsed,
  and so is every later copy of it:

```xml
<sensor azimuth="0" fov="0" range="0" elevation="0" vfov="0" roll="0" displayMagneticReference="0" fovRed="0.1216" fovGreen="0.4353" fovBlue="0.9216" fovAlpha="0.0" strokeColor="-14716949" strokeWeight="0.0" rangeLines="0" rangeLineStrokeColor="-14716949" rangeLineStrokeWeight="0.0"/>
```

  ATAK acts only on the details an event has, so a copy that merely leaves
  `<sensor>` out would leave the cone on the map.
- A dot that has carried a cone is deleted from TAK once it would be stale
  (a unit that stopped reporting), like one in contact form, so that no cone
  stays on the map. If the TAK connection is down then, that happens once it is
  back (for up to 24 hours).

The direction comes at the end of the app's location report (packet 0x2E,
big-endian): lat f64, lon f64, then, each optional and in this order, accuracy
f32 (m), speed f32 (m/s), heading f32 (degrees), battery i8 (percent, -1
unknown) and **facing f32**: where the body cam points, degrees true, 0 to 360.
Negative, not a number, above 360 or left out: not known. Older servers ignore
it.

## Listed as TAK contacts

With **List these units in TAK contacts** on, each unit is sent in contact
form: the same event with the endpoint `*:-1:stcp` ("reach me through the TAK
server", what ATAK itself announces over a streaming connection) and remarks
saying it cannot be messaged. ATAK lists an item as a contact only when its
`<contact>` has an endpoint, and every contact it lists gets a chat button:
there is no way to be listed without one. There is no `<takv>`: the unit is
not a TAK client and does not claim to be one.

**Messages sent to these contacts from TAK are not delivered.** The TAK server
routes a direct message only to the connection that announced that callsign,
and no connection announced a relayed unit (MeshRelay's connection announces
its own contact), so the server drops the message and sends the sender a
delivery failure. Nothing reaches MeshRelay. Reach the unit on MeshRelay.

The same example in contact form:

```xml
<?xml version="1.0" encoding="UTF-8"?><event version="2.0" uid="MeshRelay-PLI-d83c5613f1d624ea639f954a" type="a-f-G-U-C" how="m-g" time="2026-12-01T14:05:00.000Z" start="2026-12-01T14:05:00.000Z" stale="2026-12-01T14:07:30.000Z"><point lat="41.5" lon="-74.5" hae="9999999.0" ce="8.0" le="9999999.0"/><detail><contact callsign="medic" endpoint="*:-1:stcp"/><__group name="Cyan" role="Team Member"/><precisionlocation geopointsrc="GPS" altsrc="???"/><track course="90.0" speed="2.5"/><status battery="77"/><__meshrelay kind="position"/><remarks>Position relayed by MeshRelay. Listed as a contact but cannot be messaged from TAK: messages to it are not delivered. Reach this unit on MeshRelay.</remarks></detail></event>
```

Switching the option on sends every unit again at once in contact form.
Switching it off sends a delete (`t-x-d-d`) for each one and then the plain
dot, as ATAK removes a contact from its list only with its map item. A stale
contact stays in ATAK's list (greyed), so in contact form a unit whose fix
ages is withdrawn when its last copy goes stale, and one left behind while the
TAK connection was down is withdrawn when it is back (up to 24 hours later).

Our connections ignore contact-form events coming back from TAK just as the
plain ones (the `<__meshrelay>` detail and the uid prefix decide, not the
endpoint), and the duplicate rule below is unchanged.

## Timing

| | |
|---|---|
| A new fix is sent | at once, at most once every 5 s per unit |
| Unchanged fix, sent again | every 60 s while the fix is fresh |
| Body cam on or off | at once |
| Body cam on, the unit moved or the camera turned 5 degrees | at once, at most once every 2 s per unit |
| Stale time | 150 s after each send |
| A fix counts as fresh | up to 5 minutes old (the console marks a unit stale at the same age) |
| After a TAK reconnect | every fresh position is sent again at once |

A unit that stops reporting is not sent again once its fix is 5 minutes old,
so its dot goes stale on TAK maps 150 s after the last send (one that carried a
body cam cone or is in contact form is deleted then). A unit that
leaves MeshRelay, is disabled, is taken off, or a web guest whose event ends
(or the switch is turned off, or the agency leaves the master) is withdrawn at
once: a copy with stale = now, then the standard delete (`t-x-d-d`).

## Which TAK channels (groups) see the dots

A TAK streaming connection cannot pick a group per message. TAK Server tags
everything a connection sends with the groups its account is active in for
the **IN** direction, and delivers to it from the groups active for **OUT**
(`/Marti/api/groups/all` lists every group once per direction, each with an
`active` flag; `PUT /Marti/api/groups/active` sets them, kept per group name
and direction). The TAK settings therefore have two ticks per group:

- **Send to** (IN): where everything the connection sends goes: its own
  contact, GeoChat, emergency alerts, LMR and shared-channel markers, and
  these positions. These are the "designated channels" for positions.
- **Listen to** (OUT): which TAK users and alerts dispatch sees and can reach.

A connection saved before this choice existed keeps its one list for both.
The master TAK server's groups are set by a super admin on the master
settings, and apply to every agency sharing it.

TAK Server keeps the selection per TAK **username**, not per connection: two
connections enrolled with the same TAK account share one selection. It is
also used only when the TAK Server has its X.509 group cache on; otherwise
the account's group membership applies as it is.

## No duplicates

A unit whose own ATAK (or other TAK client) already reports into that TAK
server under the same callsign (any case), or under the account's radio
callsign in the directory (below), is not sent: dispatch's TAK
connection sees it there as a fresh TAK unit (the same rule that lists such a
person once on the console). If it appears there later, the relayed dot is
withdrawn. A TAK unit whose last report is stale does not count. The check only sees TAK users in the connection's **Listen to**
groups: a unit whose ATAK is in a group dispatch does not listen to can show
twice. A TAK user who happens to have the same callsign as a MeshRelay unit
also stops that unit being relayed.

## The directory's radio callsign

On a server with the directory sync (docs/DIRECTORY_SYNC.md), the login name
and the ATAK callsign of a person often differ on purpose (login `user1`,
ATAK callsign `Unit-1`). For an account the directory manages, the radio
callsign TAK Portal holds for the person (`radio_callsign`, the Users page's
**Directory callsign**) is a second name of that account's units:

- in the no-duplicates rule above: a fresh TAK unit called `Unit-1` (any
  case) stops `user1`'s dot being relayed, or withdraws it;
- on the console: that TAK unit is not listed a second time, the MeshRelay
  entry carries it, and a console message to an ATAK plugin user and an
  emergency position without a fix of its own find it.

Only the directory's value counts, for accounts the directory manages, within
the account's own agency. A callsign chosen in the app, a display name or an
external ID set by hand is never used this way. A directory callsign that
names someone else in the agency (another account's directory callsign or
login name, or the callsign another account's phone is using) is used for
nobody: those units are matched by their MeshRelay callsign only, as before,
so one TAK unit never stops two different people's dots. Accounts without a
directory callsign keep the old behaviour.

**Name units with their directory callsign** (off by default) names such a
unit's dot with its directory callsign instead of its MeshRelay callsign
(`Unit-1`; `Unit-1 (Alpha)` on the master TAK server), under the same rules;
other units keep their MeshRelay callsign. The uid stays the same (it comes
from the MeshRelay callsign), so switching the option renames the dots in
place, with nothing withdrawn or duplicated. Nothing is routed by a dot's
name: messages to relayed dots are not delivered either way (see above), and
our own dots coming back from TAK are ignored by their uid and
`<__meshrelay>` detail, never mistaken for the person's ATAK. API:
`"directory_callsign": true` in `PUT /api/my-agency/tak/positions`; the
change is in the activity feed.

## What is never sent

- Units of another agency, also when they are on a mutual-aid or shared
  channel with this agency.
- Anything the agency's console map does not show: consoles, units without a
  position, an invalid position.
- A unit whose status is Out of service, unless it is in an emergency of its
  own: its dot is withdrawn as soon as the status is set.
- Positions are never read from TAK into MeshRelay by this feature.

Emergencies are not changed by this setting: the server's 911 alert goes to
TAK as before (docs/EMERGENCY.md), whether positions are sent or not.

## Limits

- At most 100 position events per connection per second; more wait for the
  next second, oldest first.
- A unit is matched to its own TAK client by name only: its MeshRelay
  callsign, and its directory callsign when it has one (above).
- Turning off or removing an agency's own TAK connection leaves its dots to go
  stale (150 s); switching off or removing the master withdraws them at once.
  Contacts left that way stay listed (greyed) in ATAK until the connection is
  back and withdraws them, or a TAK user removes them.
