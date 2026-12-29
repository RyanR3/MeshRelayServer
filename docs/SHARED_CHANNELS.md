# Shared channels and the channel catalog

This document specifies, for client implementers, the server side of shared
channels: the channel model, the number block, the capability flag, the three
catalog packets byte by byte, the removal notice, and what older apps see. The
server code that implements it is `dir_channels.go`, `catalog.go`,
`monitor_index.go` and `tx_rule.go` (consoles: `dispatch_shared.go`, section 10). `catalog_test.go` decodes the example
bytes in this file, so the file and the code cannot drift apart.

Document version 4 (v4.14.0): a shared channel can have an LMR radio linked
into it (section 13). Its catalog entry says so with two new flag bits, 0x10
and 0x20 (section 6), that carry no bytes: a client that does not know them
parses every entry exactly as before. Console rows and picker entries gain
`radio` and `radio_tx` (section 10).

Version 3 (v4.13.0): a shared channel's entry carries its map
position (location flag 0x04) while its ATAK map marker is switched on
(sections 6 and 8; the markers themselves: docs/MAP_MARKERS.md). The wire
format is unchanged: the flag already meant "location follows" for any entry.

Version 2 (v4.12.0): catalog entries can carry the channel image id for
clients that declare it (sections 3, 6, 7 and 8; docs/CHANNEL_IMAGES.md).
Nothing changes for other clients.

## 1. The model

A **shared channel** belongs to the server's directory, not to a list of
agencies. Example: one mutual-aid talk channel per county, open to every
agency on the server.

Each shared channel has:

| Field | Meaning |
|---|---|
| id | Stable random hex string. Never reused. |
| number | Wire channel number, 25000-29999. After a delete the number is retired: it is given to another shared channel only when the block has no never-used number left, and then only numbers retired at least 30 days ago, oldest first. |
| name | Up to 32 characters, the same rules as an agency's channel names. |
| owner | The agency that created it and manages it. |
| area | Optional free text, for example a county or region name. |
| service | Optional: `law`, `fire`, `ems`, `emergency-management`, `public-works`, `other`, or empty. |
| who can listen | The owner, the agencies it is shared with, and, when the server admin shares it with every agency, every agency on the server except guest-event agencies. |
| who can talk | `everyone` (everyone who can listen), `owner` (only the owner's users), `selected` (chosen agencies and chosen user accounts) or `none` (listen only). A channel with nothing set is listen only. Guests talk only if the channel allows guests. |

A phone tuned to a shared channel, or always-listening to it, hears it the same
way it hears any other channel: plain audio (0x10/0x13) when tuned, the
channel-tagged form (0x14) when always-listening. Only one phone or console at a
time can talk on a shared channel, across all agencies; a second talker gets
FLOOR_DENIED (0x22) with reason 0 (busy) and the holder's name.

A phone whose agency the channel does not reach gets nothing for that number: no
audio, and PTT is refused with FLOOR_DENIED reason 1 (no permission) and the
text `This channel is not available`. A listen-only phone gets reason 1 with
`Listen only` (talk set to `none`) or `You can't transmit on this channel`.

An agency admin's agency may own at most 100 shared channels (server setting
`dir_channels_per_agency`) and may create at most 100 in one bulk create; the
server admin is limited only by the block.

Channel text (0x01 with no recipient) on a shared channel follows the talk
rules: a phone that may not talk there (or a guest where guests may not talk)
is not relayed, and is told once a minute with a text from `Server`.
Presence does not cross agencies on a shared channel: a phone's heartbeat is
never relayed to another agency's phones there.

Listener counts (docs/CHANNEL_COUNTS.md) do cross agencies on a shared channel, as
numbers only: a phone that asked for them is told how many phones of every agency the
channel reaches are tuned to it or always-listening to it, never who they are or which
agency they belong to. A phone whose user asks who is on one channel
(docs/CHANNEL_MEMBERS.md) is told by name, with the agency, and only for a channel that
reaches its agency.

Shared channels are **never announced** at sign-in. A phone finds them in the
catalog and decides which to keep. Sharing a channel never puts another
agency's users in a phone's contact list (roster).

## 2. Channel numbers

| Block | Use |
|---|---|
| 0-49 | Agency talkgroups |
| 50-98 | Mutual aid and ad-hoc groups |
| 99 | EMERGENCY |
| 100-149 | LMR bridges |
| 150-199 | Zello channels |
| 10000-14999, 15000-19999, 20000-24999 | Extensions of the three blocks above (server switch `extended_channels`) |
| **25000-29999** | **Shared channels** |

All numbers stay below 32768 because the phone's local mesh packets carry the
channel as a signed 16-bit value. The server's own packets carry it as a signed
32-bit big-endian value (`i32`).

## 3. The capability flag

The client declares the capability in its HEARTBEAT (0x02), in the optional
flags byte after the username, the same way it declares the EMERGENCY channel:

| Bit | Value | Name |
|---|---|---|
| 0 | 0x01 | low-power stream |
| 1 | 0x02 | knows the EMERGENCY channel |
| 2 | **0x04** | **catalog: may be sent catalog packets and shared-channel removals** |
| 3 | 0x08 | images: catalog entries carry the channel image id (docs/CHANNEL_IMAGES.md) |
| 4 | 0x10 | counts: listener counts per channel (docs/CHANNEL_COUNTS.md) |

The server reads the flag from every heartbeat; the latest one counts. It does
not echo the bit back. A client learns that the server supports the catalog
when its first CATALOG_REQUEST is answered. An older server ignores 0x38 and
never answers.

Without the flag, the server never sends that client an unsolicited catalog
packet (CATALOG_CHANGED) or a shared-channel removal, and everything it sends
is exactly what it sent before shared channels existed. A CATALOG_REQUEST is
answered whether or not the flag was set: the request itself is the consent. An app that does not know the catalog also never learns
a shared-channel number, so it never joins or monitors one.

## 4. Encoding

* Every integer is **big-endian**.
* `u8`, `u16`, `u32`: unsigned; `i32`: signed 32-bit; `f64`: IEEE 754 double.
* `str`: `u16` byte length followed by that many bytes of UTF-8. No terminator.
  An empty string is `00 00`.
* The first byte of every packet is its type.
* Over a secure session (docs/SECURE_PROTOCOL.md) these packets travel inside
  the secure wrapper like every other packet; the layouts below are the inner
  bytes.

## 5. CATALOG_REQUEST (0x38), client to server

| Field | Type | Notes |
|---|---|---|
| type | u8 | 0x38 |
| request_id | u32 | Chosen by the client; returned unchanged. |
| callsign | str | The callsign this connection JOINed with (as in FLOOR_REQUEST). |
| offset | u32 | Index of the first entry wanted, in the sort order below. |
| limit | u16 | Entries wanted. 0 = server default (50). The server never returns more than 50. |
| kinds | u8 | Filter bits: 0x01 shared, 0x02 LMR, 0x04 Zello, 0x08 mutual aid. 0 = all kinds. |
| search | str | Case-insensitive text matched against name, area, owner name and service. Empty = no filter. At most 64 bytes. |
| id_count | u16 | Number of ids that follow. At most 32. |
| id | str, repeated | Ids to look up directly. When id_count > 0, `kinds` and `search` are ignored and only the listed ids that this client can still see are returned: use it to revalidate a saved list. Ids it cannot see are simply missing. |
| padding | bytes | Optional. Anything after the last id is ignored (see 7). |

The server answers only a request from an address that is signed in and whose
callsign belongs to that sign-in. A malformed request, an unknown sender, or a
request over the rate limit (5 a second, bursts of 20, per login account, or
per address for a sign-in without one) gets no answer at all.

## 6. CATALOG_RESPONSE (0x39), server to client

| Field | Type | Notes |
|---|---|---|
| type | u8 | 0x39 |
| request_id | u32 | From the request. |
| version | u32 | Catalog version of the requester's agency: changes whenever that agency's catalog changes (see 8). |
| total | u32 | Entries matching the request in all. |
| offset | u32 | From the request. |
| count | u16 | Entries in this packet. |
| entries | count times | See below. |

Entry:

| Field | Type | Notes |
|---|---|---|
| kind | u8 | 1 shared channel, 2 LMR bridge, 3 Zello channel, 4 mutual aid |
| id | str | Stable id: shared channel id, LMR bridge id, Zello `bridge-id/8-hex-digits`, mutual-aid link id. At most 64 bytes. |
| number | i32 | Wire channel number to JOIN or monitor. |
| name | str | At most 128 bytes. |
| owner | str | Owning agency's display name (empty for mutual aid). At most 64 bytes. |
| area | str | Shared channels only, else empty. At most 64 bytes. |
| service | str | Shared channels only, else empty. At most 24 bytes. |
| flags | u8 | 0x01 can talk (for THIS client: its agency, its login account and the guest rule), 0x02 online (LMR gateway connected, Zello session up; always set for shared channels and mutual aid), 0x04 location follows, 0x08 image id follows (only for a client that sent heartbeat flag 0x08), 0x10 radio: an LMR radio is linked into this shared channel and its traffic is heard on it (section 13), 0x20 talk reaches the radio: THIS client's talk on the channel also goes out over that radio: it may talk here (0x01) and the owner turned transmitting over the radio on; the shared channel's own rules decide, not the bridge's (set only with 0x01 and 0x10). 0x10 and 0x20 add no bytes; ignore bits you do not know. |
| lat | f64 | Only when flags & 0x04: an LMR bridge that publishes a map marker, or a shared channel with a map position whose marker is switched on (docs/MAP_MARKERS.md). Parse it by the flag, whatever the kind. |
| lon | f64 | Only when flags & 0x04. |
| image | 16 bytes | Only when flags & 0x08: the channel's effective image id (docs/CHANNEL_IMAGES.md section 9). |

Strings longer than their limit are cut at a UTF-8 character boundary.

**Order:** entries are sorted by area, then name (both compared in lower
case), then id. Agency talkgroups are never in the catalog.

**Paging:** a response holds as many entries as fit (up to `limit`). The next
page starts at `offset + count`. When `offset + count == total` the list is
complete. If `version` changes between pages, start again from offset 0. An
offset at or past `total` gets an empty page (count 0) with the real `total`.

## 7. Size limits

* A response is one UDP datagram and is never larger than **1200 bytes**. The
  server returns fewer entries rather than fragmenting.
* These packets travel only inside a secure session (servers from v4.15.0
  accept nothing else), so the 1200-byte limit is the only one and padding is
  not needed. (Servers up to v4.14.0 also served old-protocol phones over
  plain links, where a response was never larger than the request and
  clients padded their requests; such servers still do.)
* The largest possible entry is **376 bytes** (1 + 66 id + 4 + 130 name + 66
  owner + 66 area + 26 service + 1 flags + 16 location) and the response header
  is **19 bytes**. For a client that sent heartbeat flag 0x08 an entry can
  carry a 16-byte image id: the largest entry is then 392 bytes.

## 8. The version and CATALOG_CHANGED (0x3A), server to client

| Field | Type | Notes |
|---|---|---|
| type | u8 | 0x3A |
| version | u32 | The new catalog version of the phone's agency. |

The version is a counter per agency. It moves only when that agency's catalog
changes: an entry it can see appears, goes or changes (name, number, owner name,
area, service, who can talk, guests, an LMR gateway or Zello session going
online or offline, a radio linked or unlinked, transmitting over it switched
on or off, or the linked bridge paused or resumed (the bridge's own transmit
rule is not part of a shared channel's entry: editing it moves only the
catalogs that see the bridge's own channel),
a map location (an LMR bridge's or a shared channel's
marker switched on or off, or moved), and, for a phone that sent heartbeat
flag 0x08 only, the channel's effective image). It does not move for unrelated
changes, including any change to a catalog of another agency only, users, or
talkgroup names; for a phone without flag 0x08 it does not move for image
changes either (that phone sees a separate version and is sent nothing for
them). Versions of different agencies are unrelated numbers. Compare versions
for inequality only.

When an agency's version moves, the server sends CATALOG_CHANGED to that
agency's catalog-capable phones only, at most once every 5 seconds. The phone
re-fetches what it shows, or revalidates its saved ids with an id lookup. The
notice is a hint: a phone that missed it sees the new version in its next
response.

## 9. Removal notice

When a shared channel a catalog-capable phone is tuned to, or always-listening
to, goes away for it (disabled, deleted, its agency's access removed, or no
longer shared with every agency), the server sends the existing CHANNEL_SWITCH
(0x0A) packet with active = 0:

| Field | Type |
|---|---|
| type | u8, 0x0A |
| active | u8, 0 |
| channel | i32, the shared-channel number |
| name length | i16 |
| name | UTF-8 |

The phone drops the channel from its list. Older phones are never sent this for
a shared channel.

## 10. Dispatch consoles

The dispatch console (`/command`, `web/dispatch.js`) uses shared channels
through its own HTTP and WebSocket messages, not the catalog packets. The
server code is `dispatch_shared.go`.

**Who sees what.** A console of agency A sees exactly what a phone of A
sees in the catalog: every enabled shared channel that reaches A. A super
admin console (no agency) sees every enabled shared channel. This is checked
on the server at every use (search, keep, audio, talk, history), never taken
from the browser.

**Finding and keeping.** `GET /api/dispatch/shared-channels?q=&offset=&limit=`
(dispatch, agency admin and super admin accounts) returns
`{"total","offset","items":[{"id","number","name","area","service","owner","can_talk"}],"max_kept":50}`,
at most 50 items per page, in the catalog's order (area, name, id); `q`
matches name, area, owner and service like the catalog search. It is rate
limited per account (5 a second, bursts of 20; over the limit: HTTP 429). The
dispatcher adds the channels they want; the console keeps at most 50. The kept
list is saved in the browser with the rest of the console layout; on every
connect the console sends it and the server keeps only the ids it may see:

| Direction | Message |
|---|---|
| console to server | `{"type":"shared_keep","ids":["<id>", ...]}` |
| server to console | `{"type":"shared_kept","ids":[accepted ids],"max":50}` |
| server to console | `{"type":"shared_removed","id","channel","name"}`: a kept channel was disabled, deleted, or is no longer shared with the console's agency (the phone's CHANNEL_SWITCH active=0). Its audio has already stopped. |

Kept channels appear in the console's 2-second `update` as directory rows of
kind `shared`, with `id`, `area`, `service`, `owner` and `can_talk`, on the
console's own agency (empty for a super admin console). A rename shows within
2 seconds. A row (and a picker entry) of a channel with a linked radio also
has `"radio": true`, and `"radio_tx": true` when this console's talk there
would go out over the radio (section 13); both are left out otherwise.

**Listening.** A kept channel the console is tuned to, or monitors, delivers
audio from talkers of every agency on it. A talker of another agency is named
`callsign (Agency name)`, as on the phone. Radio log entries, finished
recordings and transcripts arrive the same way.

**Talking.** A console talks on a shared channel as a phone of its agency
does, through the channel's talk rule (only agency-level grants count for a
console; a grant to one user account does not). A refused console gets the
phone's FLOOR_DENIED text: `Listen only`, `You can't transmit on this
channel`, or `This channel is not available` (not kept, not visible, or
withdrawn). The one-talker rule covers consoles and phones of every agency in
both directions. A super admin console talks once, as one agency (the owner
first when it may talk), never once per agency.

**Recordings.** A recording made on a shared channel stores the channel's id.
`GET /api/recordings` and `/api/recordings/{id}/audio` give a console its own
agency's recordings and, on a shared channel it sees now, those of every
agency's talkers there, marked `shared` with `channel_name` and the talker's
`agency_name`. When the channel stops reaching the agency, or the number is
later given to another channel, the other agencies' recordings are no longer
listed or played. The phone's channel History of a shared channel is
unchanged: it shows the phone's own agency's recordings only. (An LMR
bridge's own channel is different: there every agency the bridge serves sees
every agency's recordings, from when the bridge reached it; README, "Radio
(LMR) bridges".)

## 11. What older apps see

Nothing new. They do not send the 0x04 flag or a CATALOG_REQUEST, so the
server never sends them a catalog packet, a CATALOG_CHANGED or a shared-channel
removal, and their
sign-in announcements (talkgroups, EMERGENCY, mutual aid, LMR, Zello) are
unchanged. The test `TestOldClientTranscriptUnchanged` compares everything an
older app is sent through sign-in, JOINs, a monitor list and heartbeats with a
transcript taken on v4.11.0.

A shared channel with a linked radio (section 13) is, to an app that does not
know flags 0x10 and 0x20, simply a shared channel on which a talker named like
the radio's gateway login sometimes talks.

## 12. Worked example

Request: request id 7, callsign `Engine1`, offset 0, limit 20, kinds shared and
LMR (0x03), search `north`, no ids.

```hex request
38 00000007 0007 456e67696e6531 00000000 0014 03 0005 6e6f727468 0000
```

```
38                        type CATALOG_REQUEST
00000007                  request_id 7
0007 456e67696e6531       callsign "Engine1"
00000000                  offset 0
0014                      limit 20
03                        kinds: shared (0x01) + LMR (0x02)
0005 6e6f727468           search "north"
0000                      no ids
```

Response: version 3, total 2, offset 0, two entries: shared channel
`County 1` (25000, area `North`, service `fire`, can talk, online) and LMR
bridge `North VHF` (100, online, at 41.5, -74.25).

```hex response
39 00000007 00000003 00000002 00000000 0002
01 0010 61316232633364346535663630373138 000061a8 0008 436f756e74792031 000c 4578616d706c652046697265 0005 4e6f727468 0004 66697265 03
02 0010 30663165326433633462356136393738 00000064 0009 4e6f72746820564846 000c 4578616d706c652046697265 0000 0000 06 4044c00000000000 c052900000000000
```

```
39                                   type CATALOG_RESPONSE
00000007                             request_id 7
00000003                             version 3
00000002                             total 2
00000000                             offset 0
0002                                 count 2
-- entry 1
01                                   kind shared channel
0010 61316232633364346535663630373138  id "a1b2c3d4e5f60718"
000061a8                             number 25000
0008 436f756e74792031                name "County 1"
000c 4578616d706c652046697265        owner "Example Fire"
0005 4e6f727468                      area "North"
0004 66697265                        service "fire"
03                                   flags: can talk + online
-- entry 2
02                                   kind LMR bridge
0010 30663165326433633462356136393738  id "0f1e2d3c4b5a6978"
00000064                             number 100
0009 4e6f72746820564846              name "North VHF"
000c 4578616d706c652046697265        owner "Example Fire"
0000                                 area ""
0000                                 service ""
06                                   flags: online + location
4044c00000000000                     lat 41.5
c052900000000000                     lon -74.25
```

The response is 149 bytes.

CATALOG_CHANGED with version 4:

```hex changed
3a 00000004
```

## 13. A radio behind a shared channel

The owner of a shared channel can link one of its own LMR bridges to it. The
server code is `lmr_shared_link.go` and `radio_keyers.go`; tests:
`lmr_shared_link_test.go`, `radio_link_review_test.go`, `radio_keyers_test.go`.

**Two ways to give an agency a radio.** They are independent, each with its
own control:

* **A. Share the bridge.** The bridge's own channel (100-149 or 15000-19999)
  is pushed to every device of every agency the bridge is shared with. The
  bridge's sharing list, "Who can transmit" and guest setting decide who keys
  the radio there. Use it when an agency should always have the radio.
* **B. Link the bridge into a shared channel.** People find the shared channel
  in the catalog and add it if they want (an opt-in mutual-aid channel). The
  SHARED CHANNEL's own settings decide: who can listen (the owner, chosen
  agencies, or every agency), who can talk (everyone who can listen, only the
  owner, chosen agencies and accounts, or nobody) and its guest rule. With
  "transmit over the radio" on, everyone who may talk on the shared channel
  keys the radio. The bridge does not have to be shared with them, and its own
  transmit policy, agency list and guest setting are not consulted for them.

The licensee's consent for B is the link: only the agency that owns both the
bridge and the shared channel (or the server admin) can link them and turn
transmit on, and only it sets the shared channel's settings. Every change that
lets more people key the radio is confirmed first (below).

**The link.** A shared channel has at most one linked bridge, and a bridge
feeds at most one shared channel. Both must belong to the same agency; only
an admin of that agency, or the server admin, links them. A bridge an agency
merely has shared with it can never be linked. The bridge keeps its own LMR
channel (100-149 or 15000-19999) and everything about it: phones that use it
the existing way, the ATAK plugins, Lite markers and the console are
unchanged. The link is stored on the shared channel (`radio_bridge`,
`radio_tx`, `radio_keep_marker` in `dir_channels.json`) and is checked on
every load and save: a bridge that is gone, a bridge and channel that no
longer have the same owner (a reassigned channel, a deleted agency), or a
bridge linked twice (the lower channel number keeps it) drops the link, with
an activity log entry.

**Receive (radio to shared channel).** What the bridge's gateway sends on its
own channel (what the radio received) is relayed on that channel as before
and also on the shared channel, to everyone the shared channel reaches, under
its listen rules (tuned: 0x10/0x13; always-listening: 0x14 tagged with the
shared channel). The talker name is the gateway login's, as on the bridge's
channel. A phone or console that would get the frame on both channels gets
it **once**: on the shared channel when it is tuned to the shared channel,
otherwise on the bridge's channel. The radio holds the shared channel's
one-talker slot while it carries traffic (a radio cannot wait): a phone or
console that talks there meanwhile gets FLOOR_DENIED reason 0 (busy) with the
bridge's name. Recording, transcription and history follow the shared
channel's existing rules (the recording belongs to the owning agency, as for
any talker of that agency).

**Transmit (shared channel to radio).** Off unless the owner switches it on
(`radio_tx`). With it on, a frame from a talker on the shared channel also
goes to the bridge's gateway only when all of these hold:

* the talker may talk on the shared channel: it reaches the talker's agency,
  its talk rule allows the talker's agency or login account (a console:
  agency level only, as for talking there at all) and its guest rule allows a
  guest. The bridge's sharing list, transmit policy and guest setting are not
  consulted;
* the bridge and the shared channel are enabled, and the gateway is signed in
  on its own channel, not paused and its login not disabled;
* the talker holds the radio: one talker at a time across the bridge's own
  channel and the shared channel. A talker whose audio would go to the radio
  while someone else holds it is refused entirely, on the shared channel too,
  with FLOOR_DENIED reason 0 and the holder's name; a talker whose audio would
  not go to the radio is not held off by it.

Everyone who may talk on the shared channel therefore keys the radio while
transmit is on; with transmit off nobody does. A talker never gets its own audio back, and the radio's traffic never goes back
to the radio. The 60-second transmit limit applies as on any bridged channel
(a phone: on any shared channel; a dispatch console: whenever its talk keys a
radio, here or on the bridge's own channel; past it the talker's audio is
dropped until it has been silent for 2 seconds, and it is told once with
FLOOR_PREEMPTED "Transmit limit"; the dispatch console shows "Transmit limit:
60 seconds on a radio channel. Release, wait 2 seconds and key again.", the
apps show their own wording for the same packet). The gateway app's own transmit timeout and
unkey hold apply to whatever it is sent, so they hold through the link too.

On top of it, per radio (radio_duty.go): each phone has 180 seconds of
keying on one radio, refilled one second every two (`radio_airtime_per_phone_s`;
per phone, so the phones of a shared crew login never spend each other's),
so short pauses do not give it a fresh minute for ever; and a radio keyed
without a break of more than a second for 120 seconds, whoever talks
(`radio_max_continuous_s`), is held off for 2 seconds so it unkeys. Units
answering each other leave the radio unkeyed between overs and never meet
either rule.

The server's limit and the gateway's own time-out are set separately and do
not know of each other: the server's is fixed (60 s per talker, from its first
frame after a second of silence), the Pi bridge's is `radio_tx_timeout_s` on
the Pi (default 60, 5 to 180), counted from its own key-up and across talkers
who follow each other within its 0.9 s unkey hold. With both at 60 a
transmission the server cuts, or a 60-second emergency segment, may also
count as a "tripped" time-out on the Pi (it then drops the last frames and
unkeys, which the server's cut does anyway). Set the Pi's time-out a few
seconds higher (for example 65) if its counter should show only runaway
keying; a lower one simply cuts first.

**Gateways never listen to a shared channel.** The link is the only way a
shared channel reaches a radio. A gateway (LMR bridge) login's always-listen
entries for shared channels are dropped, a gateway login that JOINs a shared
channel is not put on its listeners (its own audio there follows the
channel's rules like any sender's), and a shared channel's audio is never sent
to any gateway login except as the linked radio above. The published gateway
apps (Android gateway, Pi bridge) send no always-listen list and JOIN only
their bridge's channel, configured or assigned by the server (the Android
gateway app, not set up as a bridge, the operator's chosen channel).
A gateway login that someone tuned to a shared channel by hand (it worked up
to v4.13) therefore goes silent there. The bridge's card on the dashboard
(server admin and the owning agency) says so, names the channel and links to
its Radio tab (`gateway_on_shared` in the bridge's view: `number`, `name`, and
`id` when the bridge's agency owns the channel), and the activity log notes it
once a day per gateway (type `gateway_on_shared`). The fix is to set the
gateway back to its bridge channel and link the bridge to the shared channel.
Channel text and presence never go to the radio. Every transmission keyed
from the shared channel is logged once per burst (server log) and once per
talker every ten minutes (activity log, type `lmr_shared_tx`), with the
talker and its agency.

**Confirmations.** A request that lets people key the radio who could not
before is refused with HTTP 409 unless it carries a confirmation. "Who can key"
is worked out from the shared channel's settings (the talkers above) and
compared before and after:

* `confirm_every_agency`: the result is every agency on the server (shared
  with every agency and "Who can talk" everyone), and it was not before:
  turning transmit on, linking a bridge with transmit on, sharing with every
  agency, or switching such a channel to "everyone";
* `confirm_radio`: any other widening: turning transmit on (or linking another
  bridge with transmit on) while someone may talk, adding an agency to a
  channel whose talk is "everyone", a wider "Who can talk", more chosen
  agencies or accounts, letting guests talk.

`confirm_every_agency` also counts as `confirm_radio`. The 409 body is
`{"error": "<why, naming the radio>", "confirm": "confirm_radio" |
"confirm_every_agency", "radio_keyers": "<who could then key it>"}`; send the
same request again with that field `true`. The fields are accepted on
`PUT .../dir-channels/{id}/radio`, `PUT .../dir-channels/{id}/transmit`,
`POST .../dir-channels/{id}/share` and `PUT .../dir-channels/{id}` (guests).
Narrowing (removing an agency, a narrower talk rule, guests off, transmit off)
never asks. With transmit off nothing asks: no radio is keyed. The dashboard
asks with the server's words and resends confirmed. The activity log
(`dir_channel_radio`) records turning transmit on (with who can key it) or off,
and every change that widens or narrows who can key a linked radio, old and new.

**Emergencies.** Emergency audio is routed to the agency's EMERGENCY channel
before any of the above, so it never reaches a radio through a link, listen
only or not. A radio gets emergency audio only as the emergency bridge an
agency admin picked, within that bridge's transmit policy (docs/EMERGENCY.md
section 12). A shared channel with a linked radio is a shared channel, so it
counts as a common channel for cross-agency emergencies; the gateway login is
never an emergency recipient.

**Map markers.** While a bridge is linked, its own ATAK marker is left out for
every agency the shared channel reaches (and for the master TAK server when
the shared channel's marker goes there), when the shared channel's marker is
switched on, actually published (marker mode, cap) and within 100 m of the
bridge's. Agencies the shared channel does not reach keep the bridge's marker.
The owner can keep both (`radio_keep_marker`). Markers in different places
are both published: that is taken as meant.

**Dashboard API.** `PUT /api/my-agency/dir-channels/{id}/radio` (owner agency
admin) and `PUT /api/dir-channels/{id}/radio` (server admin), body
`{"bridge_id": "<id>" | "", "transmit": bool, "keep_bridge_marker": bool,
"confirm_radio": bool, "confirm_every_agency": bool}`, every field optional (left out = kept;
`bridge_id` "" unlinks and clears the others; a `bridge_id` other than the
linked one starts with `transmit` and `keep_bridge_marker` off unless the
request sets them, and `"transmit": true` with a new bridge needs every check
turning transmit on needs, the every-agency confirmation included). Errors: 404 unknown bridge or
one not owned by the caller's agency, 403 not the channel's owner or the bridge
of another agency, 409 the bridge already feeds another channel or a
confirmation is missing (above). The channel's view gains `radio`
(owner and server admin: bridge, transmit, marker choice, `state` one of
`online`, `offline`, `paused`, `gateway_disabled`, `channel_disabled`;
`can_key`: who can key the radio now, in words, "nobody" while transmit is
off; `can_key_if_on`: who could with transmit on; `key_every_agency`: that
would be every agency; `bridge_tx`, `bridge_shared`: the bridge's own rules,
which apply only to its own channel), `radio_choices` (the owning agency's
bridges, with the channel each already feeds), and for everyone `radio_linked`
and `radio_tx`. A bridge's view gains `feeds_shared` (with `keyed_by`, who
keys it from that channel, while transmit is on).

**Not moved by the user export.** Settings -> Move users carries agencies and
accounts only; shared channels and LMR bridges (and so the link) are set up
again by hand on the new server.
