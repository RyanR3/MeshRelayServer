# Channel images

This document specifies, for client implementers, how a channel's small image
(a shield, an agency logo) reaches a phone or a dispatch console: the model,
the capability flag, the five packets byte by byte, the catalog extension, the
HTTP API, the limits, and how a client should behave. The server code is
`channel_images.go`; `channel_images_test.go` decodes the example bytes in
this file, so the file and the code cannot drift apart.

Version 2 of this document (server v4.12.0). Changes from version 1: who may
fetch (section 1), the Zello fallback (section 1), lower upload limits and new
error codes (sections 10 and 11), status 2 carries the real type and length,
clients should verify the id (section 6), versions are compared for
inequality only and are not reset by a restart (section 7), a catalog image
change no longer moves the version of clients without the flag (section 9),
and the reference client behaviour (section 8). No byte layout changed.

## 1. The model

These can have an image of their own, set on the dashboard:

| What | Set by |
|---|---|
| An agency's talkgroups (wire channels 0-49, the Channels page) | that agency's admins, the server admin |
| The agency's default logo (one per agency) | that agency's admins, the server admin |
| A shared ("directory") channel (25000-29999) | its owner agency's admins, the server admin |
| An LMR bridge channel | its owner agency's admins, the server admin |
| A Zello channel mapping | the bridge's owner agency's admins, the server admin |

Mutual-aid, ad-hoc, direct and EMERGENCY channels have none.

The **effective image** of a channel is resolved by the server, never by a
client:

* a talkgroup: its own image, else its agency's logo, else none;
* a shared channel, an LMR bridge, a Zello mapping: its own image, else the
  logo of the agency that **owns** it, else none. Every agency that sees a
  county's channel sees the county's shield. A Zello bridge with no owner
  agency (the server admin's) falls back to the logo of the mapping's
  primary agency, else none.

Every image the server holds is a 96 x 96 PNG with a transparent background,
or (for a photo that does not fit 24 KB as PNG) a 96 x 96 JPEG on a neutral
grey background. At most 24,576 bytes.

**Image id:** the first 16 bytes of the SHA-256 of the stored image bytes. An
image never changes under its id: a new picture is a new id. 16 zero bytes
means "no image". In text (HTTP, the dashboard) the id is 32 lower-case hex
digits.

**Who may fetch an image:** a phone or console whose agency can currently see
something that has that image as its effective image: its own talkgroups, the
**enabled** LMR bridges and Zello mappings that reach it, and the **enabled**
shared channels that reach it (whether kept or not). A disabled channel's
image is not fetchable by phones or consoles. In addition, on the dashboard
only (agency admin sessions), an agency's admins may fetch the images of every
target they may edit, enabled or not, to preview them; phones never get this.
The server admin's dashboard and console may fetch any image that something
refers to. Ids are not secret; this check is made on every request.

## 2. The capability flag

The client declares it in its HEARTBEAT (0x02) flags byte, like the catalog
flag (docs/SHARED_CHANNELS.md section 3):

| Bit | Value | Name |
|---|---|---|
| 3 | **0x08** | **images: may be sent image ids in catalog entries and IMAGES_CHANGED** |

The latest heartbeat counts. Without the flag the server sends nothing new: a
catalog entry has the old layout byte for byte, and no IMAGES_CHANGED is ever
sent. The two requests below are answered whether or not the flag was set (a
request is consent), but an app should set the flag when it shows images.

## 3. Packet types

| Type | Name | Direction |
|---|---|---|
| 0x3B | IMAGE_TABLE_REQUEST | phone to server |
| 0x3C | IMAGE_TABLE | server to phone |
| 0x3D | IMAGE_REQUEST | phone to server |
| 0x3E | IMAGE_RESPONSE | server to phone |
| 0x3F | IMAGES_CHANGED | server to phone |

Encoding as in docs/SHARED_CHANNELS.md section 4: big-endian; `str` is a
`u16` byte length and UTF-8 bytes; `id` is 16 raw bytes. Over a secure
session these travel inside the secure wrapper; the layouts are the inner
bytes. Every server packet is at most 1200 bytes; over a secure session that
limit is on the inner packet (the wrapper adds its own bytes on top).

The server answers only a request from an address that is signed in, whose
callsign belongs to that sign-in (as for FLOOR_REQUEST and the catalog), and
that is not a radio gateway's login. A malformed request, an unknown sender,
or a request over the rate limit gets no answer at all.

**Rate limit:** IMAGE_TABLE_REQUEST and IMAGE_REQUEST together, 50 a second
with bursts of 100, per login account (or per address for a sign-in without
one). Every chunk request counts, so a client should bound its concurrent
fetches (the Android app: 3 images at a time, 3 chunk requests in flight for
each). A request over the limit is not answered; ask again later.

**No amplification on a plain link:** on a link without a secure session an
answer is never larger than the request. The client pads its request with
trailing bytes (any value) to get a bigger answer: pad IMAGE_REQUEST to 1200
bytes for full 1100-byte chunks, IMAGE_TABLE_REQUEST to 1200 bytes for 59
entries a page. A request too small for even the answer's header gets no
answer. Over a secure session padding is not needed.

## 4. IMAGE_TABLE_REQUEST (0x3B), phone to server

| Field | Type | Notes |
|---|---|---|
| type | u8 | 0x3B |
| request_id | u32 | Chosen by the client; returned unchanged. |
| callsign | str | The callsign this connection JOINed with. |
| offset | u16 | Index of the first entry wanted. (u16 here; the catalog's offset is u32.) |
| padding | bytes | Optional, ignored (section 3). |

```hex table-request
3b 00000009 0007 456e67696e6531 0000
```

## 5. IMAGE_TABLE (0x3C), server to phone

The effective images of the phone's agency's channels **other than shared
channels** (their ids come in catalog entries, section 9): its talkgroups,
the LMR bridges and the Zello mappings that reach it. Only channels that have
an image are listed; a channel not listed has none. Sorted by channel number.

| Field | Type | Notes |
|---|---|---|
| type | u8 | 0x3C |
| request_id | u32 | From the request. |
| version | u32 | The agency's table version (section 7). |
| total | u16 | Entries in the whole table. |
| offset | u16 | From the request. |
| count | u16 | Entries in this packet. |
| entries | count times | `i32 channel`, `id image` (20 bytes each). |

Header 15 bytes. The next page starts at `offset + count`; the table is
complete when `offset + count == total`. If `version` changes between pages,
start again from 0. An offset at or past `total` gets count 0 and the real
`total`. On a plain link `count` may be smaller than asked for, even 0 with
entries left: pad the request (section 3).

Example: version 2, two entries: talkgroup 0 and the LMR bridge on 100.

```hex table
3c 00000009 00000002 0002 0000 0002
00000000 00112233445566778899aabbccddeeff
00000064 ffeeddccbbaa99887766554433221100
```

## 6. IMAGE_REQUEST (0x3D) and IMAGE_RESPONSE (0x3E)

Request:

| Field | Type | Notes |
|---|---|---|
| type | u8 | 0x3D |
| request_id | u32 | Returned unchanged. |
| callsign | str | As above. |
| image | id | The image wanted. |
| offset | u32 | First byte wanted. |
| padding | bytes | Pad to 1200 bytes on a plain link (section 3). |

```hex image-request
3d 00000007 0007 456e67696e6531 00112233445566778899aabbccddeeff 00000000
```

Response:

| Field | Type | Notes |
|---|---|---|
| type | u8 | 0x3E |
| request_id | u32 | From the request. |
| image | id | From the request. |
| status | u8 | 0 ok; 1 not available (unknown, or not an image this phone may see: show nothing, do not retry until the table or catalog changes); 2 offset at or past the end. |
| image_type | u8 | 1 PNG, 2 JPEG. 0 only with status 1; status 2 carries the real type. |
| total_len | u32 | Length of the whole image. 0 only with status 1; status 2 carries the real length. |
| offset | u32 | From the request. |
| length | u16 | Bytes in this packet: at most 1100, fewer at the end or on a plain link. |
| bytes | length | `image[offset : offset + length]`. |

Header 33 bytes. The client asks again from `offset + length` until it has
`total_len` bytes (at most 23 requests for the largest image). Requests may be
sent several at a time; answers can arrive out of order or be lost: match by
`image` and `offset`, ask again for what is missing.

```hex image-response
3e 00000007 00112233445566778899aabbccddeeff 00 01 000005dc 00000000 0004 89504e47
```

(A 1500-byte PNG, its first four bytes.)

The bytes served are exactly the stored bytes, so `SHA-256(bytes)[0:16]`
equals the id. A client SHOULD check this once it has the whole image and
treat a mismatch as "no image" (the Android app does; the iOS app should).

## 7. IMAGES_CHANGED (0x3F), server to phone, and the version

| Field | Type |
|---|---|
| type | u8, 0x3F |
| version | u32, the agency's new table version |

```hex changed
3f 00000003
```

The table version is a number per agency that changes when that agency's
table (section 5) changes. **Compare versions for inequality only**: the
server starts each run from a clock-based value, so a version a client saw
before a server restart does not come back, but versions are not ordered
across restarts and may jump. The server checks every few seconds and sends
IMAGES_CHANGED to the agency's image-capable phones, at most once every 5
seconds. The phone fetches the table again (from offset 0). The notice is a
hint: a phone that missed it sees the new version in its next table.

Shared-channel images change the catalog version instead: an image-capable
phone gets CATALOG_CHANGED (docs/SHARED_CHANNELS.md section 8) and
re-fetches or revalidates its catalog entries. LMR and Zello images are in
both the table and the catalog, so both versions move. A phone without the
0x08 flag sees a different catalog version that does not move for image
changes, and is sent nothing for them.

## 8. When a phone fetches

The Android app is the reference behaviour:

* one IMAGE_TABLE_REQUEST per connection, with a 3-second timeout; a server
  that does not answer (an older server) is left alone until the next
  connection;
* a status 1 answer is remembered for the session and forgotten on the next
  table or catalog change;
* versions are compared for inequality only;
* images are fetched only while a screen that shows them is open.

In general:

* After sign-in (its first heartbeat with the 0x08 flag), fetch the table.
* On IMAGES_CHANGED, fetch the table again.
* On CATALOG_CHANGED, refresh catalog entries as usual; their image ids
  come with them.
* For every image id it does not have, fetch the image, lazily (for the
  channels on screen first). Never block the channel list on images: show the
  channel without one until the image is there, and show nothing for an id
  that answered status 1.
* Cache images **by id, forever** (an id never changes content); drop cached
  images no channel uses any more when convenient.
* Decode only PNG and JPEG; anything else (a failed decode) is "no image".

## 9. The catalog entry extension

For a phone that sent the 0x08 flag, a catalog entry
(docs/SHARED_CHANNELS.md section 6) of a channel that has an effective image
has flag bit **0x08** set and **16 more bytes, the image id, at the very end
of the entry** (after `lat`/`lon` when flag 0x04 is set). Without an image,
or for a phone without the flag, the entry is exactly the old layout. Shared
channels, LMR bridges and Zello mappings carry their image this way; mutual
aid never.

The largest entry is then 392 bytes, so with the flag a plain-link request of
at least **411 bytes** always gets at least one entry when one is left (pad
to 420).

The catalog version a client gets (in CATALOG_RESPONSE and CATALOG_CHANGED)
depends on the flag: with it, the version also moves when an entry's image
changes; without it, it does not, and such a client is sent nothing for an
image change. Compare versions for inequality only.

## 10. HTTP API (dashboard and dispatch console)

| Method and path | Who | What |
|---|---|---|
| `POST /api/channel-images` | agency admin, server admin | Set an image. `multipart/form-data`: `kind` (`talkgroup`, `logo`, `shared`, `lmr`, `zello`), `agency_id` (server admin, for `talkgroup`/`logo`; an agency admin always gets their own agency), `channel` (`talkgroup`: 0-based wire number, below the agency's channel count), `id` (`shared`: channel id; `lmr`/`zello`: bridge id), `zello_channel` (`zello`: the Zello channel name of the mapping), and the file `image`. Answer `{"image":"<32 hex>","type":1|2,"bytes":n}`. |
| `POST /api/channel-images/remove` | agency admin, server admin | Remove an image. JSON body with the same target fields. |
| `GET /api/channel-image/<32 hex>` | every signed-in dashboard or console account | The image, if the account's agency may see it (section 1; server admin: any referenced image), else 404. Headers: `Content-Type: image/png` or `image/jpeg` (from the stored bytes), `X-Content-Type-Options: nosniff`, `Cache-Control: private, max-age=31536000, immutable`, `Content-Disposition: inline`. Anything but exactly 32 lower-case hex digits is 404. |

Who may set or remove follows who may edit that channel today: an agency's
talkgroups and logo by its admins; a shared channel, LMR bridge or Zello
mapping by its owner agency's admins; the server admin anything. Errors are
JSON `{"error": "..."}`:

| Code | When |
|---|---|
| 400 | the body is not a multipart form or is malformed; no `image` file; not PNG/JPEG; unreadable; too large in pixels; a 16-bit PNG; a JPEG with too many scans; no such channel number |
| 401 | not signed in (from the session check, before the handler; also for `GET /api/channel-image/...`) |
| 403 | not your target, or a role that may not set images |
| 404 | no such target (shared channel, bridge, Zello channel) |
| 413 | the body is over 2 MB |
| 429 | more than 10 uploads a minute per account; refused uploads count too |
| 503 | the server is busy decoding other uploads; try again in a moment |

Every set and removal is in the activity log.

The dashboard's Channels page (each talkgroup and the agency logo), the
Shared Channels page, LMR bridge cards and Zello channel sections have the
controls. The dispatch console shows the effective image on its channel rows
(`image` in the `update` directory rows and in the shared-channel picker
items) as a fixed-size `<img>`.

## 11. Limits and the upload pipeline

Uploads are treated as hostile:

* the request body is capped at 2 MB;
* only PNG and JPEG are accepted, recognised from the bytes (not the file
  name or Content-Type): GIF, WebP, SVG, HTML and anything else are refused;
* the dimensions are read first and an image wider or taller than 2048
  pixels, or over 4 megapixels, is refused before it is decoded; a 16-bit
  PNG is refused; a JPEG is refused if it has more than 20 scans (a
  progressive JPEG usually has about 10, a baseline one 1), counted from its
  markers before decoding;
* one image is decoded at a time; at most 4 more wait, and a waiting upload
  whose request is cancelled leaves the queue;
* it is decoded with the Go standard library only, scaled (area averaging)
  to fit 96 x 96 with its aspect ratio kept, centred on a transparent
  canvas, and **always re-encoded**: the uploaded bytes are never stored or
  served, and no metadata (EXIF, text chunks, ICC profiles) survives. JPEG
  EXIF orientation is not applied;
* the result must be at most 24 KB: a PNG, or a JPEG (quality 80, grey
  background) when the PNG is larger.

Stored images live in their own directory (`channel_image_dir` in
`config.json`, default `channel_images`), created 0700, files 0600, each named
by the 64 hex digits of its SHA-256 and nothing else, written with an fsync
before and after it is renamed into place. A file whose contents do not match
its name is not served, and the next upload of that picture rewrites it. A
file nothing refers to any more is removed at once: when an image is replaced
or removed, and when a shared channel, LMR bridge, Zello bridge or Zello
mapping is deleted. At start the clean-up runs after every store has loaded,
and not at all if any store failed to load or if image files exist while
nothing refers to any. Deleting an agency removes its logo and talkgroup
images and the images of the channels it owned.
