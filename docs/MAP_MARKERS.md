# Map markers for shared channels and areas

This document specifies, for ATAK plugin implementers, the CoT markers a
MeshRelay server publishes for shared channels (docs/SHARED_CHANNELS.md) and
for areas, and the rules a plugin must apply before it acts on one. The server
code is `dir_markers.go` (markers, API) and the generic publisher in
`lmr_atak.go`, which also publishes the older LMR bridge markers.
`dir_markers_test.go` compares the two XML blocks below with what the code
builds, so the file and the code cannot drift apart.

Document version 1 (server v4.13.0).

## 1. Three kinds of marker

Every MeshRelay marker carries a `<__meshrelay>` element in its `<detail>`;
its `kind` attribute says which:

| kind | What it marks | uid |
|---|---|---|
| `lmr` | An LMR radio bridge. Unchanged by this document. | `MeshRelay-LMR-<bridge id>` |
| `shared` | One shared channel (numbers 25000-29999). | `MeshRelay-SC-<srv>-<channel id>` |
| `area` | An area (a county, say): every shared channel with that area. | `MeshRelay-Area-<srv>-<area hash>` |

A fourth `kind`, `position`, is no marker: it is a MeshRelay unit's position
relayed into TAK (docs/TAK_POSITIONS.md), type `a-f-G-U-C`, uid
`MeshRelay-PLI-<hash>`. A plugin leaves it alone.

`<srv>` is the first 16 hex characters of the server's identity key (the
`server` attribute below), or `local` when the server has none. Putting the
server in the uid means two MeshRelay servers on one TAK server never collide.
`<area hash>` is the first 16 hex characters of the SHA-256 of the area key:
the area name in lower case with outer spaces removed.

All three use type `a-n-G` (a neutral ground point with ATAK's normal radial
menu) and, for now, the same stock icon, the radio tower of ATAK's "Responder
Icons" iconset. Recognise a marker by its `<__meshrelay>` element, never by
type or icon.

## 2. Shared channel marker

Exactly as published (one line; broken here at tag boundaries only):

```xml shared
<?xml version="1.0" encoding="UTF-8"?>
<event version="2.0" uid="MeshRelay-SC-00ff11ee22dd33cc-a1b2c3d4e5f60718" type="a-n-G" how="h-g-i-g-o" time="2026-11-21T15:04:05.123Z" start="2026-11-21T15:04:05.123Z" stale="2026-11-21T15:19:05.123Z">
<point lat="39.8283" lon="-98.5795" hae="9999999.0" ce="9999999.0" le="9999999.0"/>
<detail>
<contact callsign="County 1 (Example County)"/>
<usericon iconsetpath="de450cbf-2ffc-47fb-bd2b-ba2db89b035e/Incident/Communication-Ops-Generic.png"/>
<__meshrelay kind="shared" v="1" id="a1b2c3d4e5f60718" channel="25000" name="County 1" area="Example County" server="00ff11ee22dd33cc44bb55aa66997788"/>
<remarks>Shared talk channel on MeshRelay (channel 25000). Listen or talk with the MeshRelay ATAK plugin if your agency has access.</remarks>
</detail>
</event>
```

| `<__meshrelay>` attribute | Meaning |
|---|---|
| `kind` | `shared` |
| `v` | `1`, the version of this marker. Ignore a marker with a version you do not know. |
| `id` | The channel's random catalog id (16 hex characters today; accept 1-64 printable characters). |
| `channel` | Wire channel number, exactly 5 digits, 25000-29999. |
| `name` | Channel name (at most 32 characters through the dashboard). |
| `area` | Area, possibly empty (at most 64 characters). Always present. |
| `server` | The server's identity public key in hex: the key phones pin from the enrollment QR or their first secure sign-in. Left out when the server has none. |

The callsign is the name, followed by ` (<area>)` when the area is not empty and
the name does not already contain it (any letter case). The marker never
carries the owning agency, the agencies the channel is shared with, who may
talk, users, the channel's service, or any audio address.

## 3. Area marker

```xml area
<?xml version="1.0" encoding="UTF-8"?>
<event version="2.0" uid="MeshRelay-Area-00ff11ee22dd33cc-93a71cb1957d9478" type="a-n-G" how="h-g-i-g-o" time="2026-11-21T15:04:05.123Z" start="2026-11-21T15:04:05.123Z" stale="2026-11-21T15:19:05.123Z">
<point lat="39.83" lon="-98.58" hae="9999999.0" ce="9999999.0" le="9999999.0"/>
<detail>
<contact callsign="Example County channels"/>
<usericon iconsetpath="de450cbf-2ffc-47fb-bd2b-ba2db89b035e/Incident/Communication-Ops-Generic.png"/>
<__meshrelay kind="area" v="1" area="Example County" server="00ff11ee22dd33cc44bb55aa66997788"/>
<remarks>MeshRelay talk channels for Example County. Open the list with the MeshRelay ATAK plugin.</remarks>
</detail>
</event>
```

`area` is the area as the server admin wrote it. There is no channel count: it
differs per agency. A plugin lists the area's channels from the catalog
(search for the area, then keep only entries whose area equals it, ignoring
letter case: catalog search matches substrings, so "Kings" also finds
"Kingston").

All text is XML-escaped (`&`, `<`, `>`, `"`, and control characters, which XML
cannot carry, become U+FFFD). Names and areas are cut at 256 bytes, though the
dashboard never allows that much.

## 4. Lifecycle

- **Sent** at once when switched on, moved or renamed, and when a TAK
  connection comes up; then again every 5 minutes, with `stale` 15 minutes
  ahead. (LMR markers: every 60 s, stale 180 s, as before.)
- **Withdrawn** when no longer wanted on a connection (switched off, position
  cleared, channel disabled or deleted, owner agency deleted, the agency no
  longer reached, the area left without an enabled channel, or the marker mode
  changed): the marker once more with `stale` = now, then the standard
  `t-x-d-d` delete with `<link uid="..." relation="none" type="none"/>` and
  `<__forcedelete/>`. A withdrawal that cannot be delivered is retried for an
  hour.
- **Same TAK server.** When two connections go to the same TAK server and one
  of them stops carrying a marker the other still carries, the server sends no
  delete on the first: it would take the marker off that server's maps for
  everyone. Where two connections reach the same TAK server with the same
  explicitly chosen TAK groups, only one of them carries the marker.
- **Pacing.** Each TAK connection gets at most 20 marker events a second
  (bursts of 100); new, changed and withdrawn markers go before re-sends. A
  bulk change of 1000 positions takes about 50 seconds to reach the map.

## 5. Where markers go

- A shared channel's marker goes on the TAK connection of every agency the
  channel reaches (the owner, agencies it is shared with, or every agency when
  shared with all), and on the master TAK connection for those agencies that
  share with the master and are not already on the master's TAK server.
- An area marker goes to every agency that can see at least one enabled
  channel in the area, on the same rule.
- What is published depends on the marker mode the server admin picks:
  `channels` (the default: channel markers only), `areas` (area markers only),
  `both`, or `off`. Above `dir_map_markers_max` (config.json, default 2000)
  channel markers switched on, no channel marker is published; area markers
  still are.

The TAK server does not know MeshRelay agencies: anyone in the connection's
TAK groups sees the marker, including people whose agency cannot use the
channel. The dashboard warns the owner of this under the switch.

## 6. Trust rules for plugins

CoT is not authenticated, and the server's identity key cannot sign. A plugin
must therefore treat a marker as a hint and act on a **shared** marker only
when all of the following hold:

1. `kind` is `shared`, `v` is `1`, `id` is 1-64 printable characters, and
   `channel` is all digits, exactly 5 of them, in 25000-29999.
2. `server` is **not empty** and equals the key of the server the phone is
   signed in to, ignoring letter case. (Stricter than LMR markers, where an
   empty key matches an empty key.) A marker from another MeshRelay server, or
   with no key, gets no buttons at all.
3. A catalog id lookup (docs/SHARED_CHANNELS.md section 5) on that server
   returns the id, and that entry's `number` equals the marker's `channel`. A
   missing id means "not available to your agency on this MeshRelay server":
   offer nothing more. Never act on the number alone.

After that, use only the catalog's number and name (in toasts too), never the
marker's. The catalog entry of a channel with a marker carries the same
position (location flag 0x04); when the marker is more than 1 km from it, or
the catalog has no position, warn that the marker's position does not match
the server before acting. Nothing happens without a press: a marker arriving
only fills the plugin's cache.

For an **area** marker, rule 2 applies (`server` not empty and equal); the
plugin then opens its channel list filtered to the area, from the catalog.

These rules hold even against a forged marker that copies the real key and a
real id: pressing it can only do what the user's own login already allows,
because the server checks see, listen and talk on every request.

## 7. Dashboard API

| Route | Who | Body |
|---|---|---|
| `PUT /api/my-agency/dir-channels/{id}/map` | owning agency's admin | `{"show_on_map": true, "lat": 39.83, "lon": -98.58}`; `lat` and `lon` both or neither (`null` clears); showing needs a position |
| `PUT /api/dir-channels/{id}/map` | server admin | the same |
| `POST /api/my-agency/dir-channels/map-bulk` | owning agency's admin | `{"lines": "25000, 39.83, -98.58\n...", "show_on_map": true}`: one `<number or id>, lat, lon` per line, at most 100; all or nothing; every line owner-checked |
| `POST /api/dir-channels/map-bulk` | server admin | the same, at most 1000 lines |
| `GET /api/dir-areas` | server admin | `{"plan": {...}, "areas": [...]}`: the areas found in the channels (`name`, `channels`, `enabled`, `lat`, `lon`, `show_on_map`, `record`, `orphaned`, `published`) and the marker plan (`marker_mode`, `channel_markers`, `channel_marker_cap`, `capped`, `many_hint`) |
| `POST /api/dir-areas` | server admin | `{"name": "Example County", "lat": 39.83, "lon": -98.58, "show_on_map": true}` (create or replace) |
| `POST /api/dir-areas/bulk` | server admin | `{"lines": "Example County, 39.83, -98.58\n..."}`: at most 1000; the name may hold commas (lat and lon are taken from the right) |
| `POST /api/dir-areas/remove` | server admin | `{"name": "Example County"}` |
| `PUT /api/dir-channels/map-settings` | server admin | `{"marker_mode": "channels"}`: `channels`, `areas`, `both` or `off` |

Bodies are capped at 4 KB (128 KB for the bulk calls). The channel list
(`GET .../dir-channels`) gives owners `show_on_map`, `lat`, `lon`, `map_by`,
`map_state` (`off`, `disabled`, `mode`, `capped` or `on`) and where the marker
goes: an agency admin its own TAK link (`map_marker`), the server admin counts
of agencies by where their copy goes (`map_counts`: `own`, `master`, `both`,
`none`). An agency the channel is merely shared with sees none of these.

### Placing markers from the map

The Shared Channels page has a **Place on map** button (and a channel's Map
tab has **Pick the position on a map**, which opens it on that channel): a split view with the
list on the left (unplaced first, a search box and "N of M placed") and the
console's map on the right (same base maps, plus the agency's custom maps from
the Maps page). It uses only the routes above; nothing new on the server.

- Select a channel (the first unplaced one is selected on opening), then click
  the map: the marker is saved at once (`PUT .../map` with `show_on_map: true`
  and the point, longitude wrapped to -180..180 and rounded to 6 decimals)
  and the next unplaced channel, in number order, is selected.
- Drag a pin to move it (saved on drop; the selection stays). Click a pin to
  select it; **Take off map** sends `show_on_map: false` and keeps the
  position.
- **Undo** (or Ctrl/Cmd+Z) restores the previous switch and position of the
  last 20 actions, one at a time, with the same route. Undoing the first
  placement of a channel clears its position (`lat`/`lon` `null`).
- A failed save shows the server's message, puts the pin back and does not
  move the selection.
- **Go to** takes `lat, lon` and recentres the map. There is no address
  search: the dashboard calls no geocoder.
- The server admin also gets an **Areas** tab: the same, with
  `POST /api/dir-areas`; undoing the first placement of an area that had no
  marker record removes it (`/api/dir-areas/remove`). An agency admin sees
  only the channels its agency owns and no Areas tab.
- When the marker mode does not publish what is being placed (channel markers
  under `areas` or `off`, area markers under `channels` or `off`, or the
  channel cap reached), the view says so; positions are still saved.

Typing coordinates in each channel card, and the bulk boxes, work as before.

## 8. Compatibility

- No new UDP packet or field. Shared catalog entries now set the existing
  location flag 0x04 with lat/lon when their marker is on.
- Older plugins ignore the new markers: their parsers accept `kind="lmr"` only
  and 3-digit channels, so a shared or area marker is an ordinary ATAK point
  with its remarks. LMR markers are byte for byte unchanged.
- The new fields in `dir_channels.json` (`map_on`, `lat`, `lon`, `map_by` per
  channel; `areas`, `marker_mode`) are left out until used and ignored by
  older servers. **Downgrading to v4.12.x and then changing any shared channel
  saves the file without them: positions, area markers and the mode are lost.**
