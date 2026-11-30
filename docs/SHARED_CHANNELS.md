# Shared channels and the channel catalog

This document specifies, for client implementers, the server side of shared
channels: the channel model, the number block, the capability flag, the three
catalog packets byte by byte, the removal notice, and what older apps see. The
server code that implements it is `dir_channels.go`, `catalog.go`,
`monitor_index.go` and `tx_rule.go` (consoles: `dispatch_shared.go`, section 10). `catalog_test.go` decodes the example
bytes in this file, so the file and the code cannot drift apart.

Document version 3 (v4.13.0): a shared channel's entry carries its map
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
| flags | u8 | 0x01 can talk (for THIS client: its agency, its login account and the guest rule), 0x02 online (LMR gateway connected, Zello session up; always set for shared channels and mutual aid), 0x04 location follows, 0x08 image id follows (only for a client that sent heartbeat flag 0x08) |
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
* On a link **without** a secure session the response is never larger than the
  request (the source address of a plain packet can be forged, and the server
  never amplifies one). A client gets bigger pages there by padding its request
  with trailing bytes (any value) after the last id, up to 1200 bytes.
* Over a secure session the 1200-byte limit is the only one.
* The largest possible entry is **376 bytes** (1 + 66 id + 4 + 130 name + 66
  owner + 66 area + 26 service + 1 flags + 16 location) and the response header
  is **19 bytes**, so a request of at least **395 bytes** always gets at least
  one entry when one is left. For a client that sent heartbeat flag 0x08 an
  entry can carry a 16-byte image id: the largest entry is then 392 bytes and
  a request of at least 411 bytes always progresses (pad to 420). If the allowed reply is too small for the next
  entry, the response has count 0 and the real `total`: `offset + count <
  total` with count 0 means "pad the request and ask again", not "the list is
  done". A client without heartbeat flag 0x08 that pads plain requests to 400
  bytes always progresses; with the flag, pad to 420.

## 8. The version and CATALOG_CHANGED (0x3A), server to client

| Field | Type | Notes |
|---|---|---|
| type | u8 | 0x3A |
| version | u32 | The new catalog version of the phone's agency. |

The version is a counter per agency. It moves only when that agency's catalog
changes: an entry it can see appears, goes or changes (name, number, owner name,
area, service, who can talk, guests, an LMR gateway or Zello session going
online or offline, a map location (an LMR bridge's or a shared channel's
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
2 seconds.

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
listed or played. The phone's channel History is unchanged: it shows the
phone's own agency's recordings only.

## 11. What older apps see

Nothing new. They do not send the 0x04 flag or a CATALOG_REQUEST, so the
server never sends them a catalog packet, a CATALOG_CHANGED or a shared-channel
removal, and their
sign-in announcements (talkgroups, EMERGENCY, mutual aid, LMR, Zello) are
unchanged. The test `TestOldClientTranscriptUnchanged` compares everything an
older app is sent through sign-in, JOINs, a monitor list and heartbeats with a
transcript taken on v4.11.0.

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
