# Console socket protocol (`/ws/dispatch`)

What a client of the dispatch console's WebSocket has to know, taken from the
server code and from the server's own console (`web/dispatch.js`). For a web app
at another address, read [CONSOLE_EMBED.md](CONSOLE_EMBED.md) first: listing the
address, signing in, `whoami`.

The protocol is internal to a server version: fields are added now and then.
**Ignore message types, fields and binary types you don't know.** `file:line`
references are to the version this file came with.

Text frames are JSON objects with a `type`. Binary frames start with one type
byte. All numbers in binary frames are big-endian. "string" in a binary frame
is `[u16 length in bytes][UTF-8]`.

## 1. Connecting

`wss://<server>/ws/dispatch`, `binaryType = 'arraybuffer'`, no subprotocol. The
browser sends the session cookie. (`web.go:3692`, `web/dispatch.js:228`)

| Role (`whoami.role`) | `agency` | Address |
|---|---|---|
| `dispatch` | its agency | no parameter needed |
| `agency_admin` | the agency the session is on now | add `?session_agency=<agency>`: if the person has switched to another agency, the socket is refused (409) instead of acting there |
| `super_admin` | `""` | no parameter; sees every agency |

Refusals come before the upgrade, so a browser only sees close code 1006:

- not signed in (redirect to the sign-in page)
- 403: the role may not use the console, a password change is due, or the origin is not listed
- 409: `session_agency` is not the session's agency
- 429: more than 16 sockets on one session or 100 on one account (`web_static.go:35`)

Ask `whoami` to find out which.

**One console per account in each of two places, the newest**: the server's own
Command page, and another web app (a socket whose `Origin` is on the
`console_origins` list, all listed apps together). A new one closes the older one
in the same place with `closed` / `superseded`. The two places don't close each
other (`console_slots.go`, [CONSOLE_EMBED.md](CONSOLE_EMBED.md) section 5).

The server speaks first: one `update`, one `messages`, one `emergency` for each
emergency that is on (`web.go:3809`). Then send your tuning, in this order, on
**every** connect; the server keeps nothing from the last connection
(`web/dispatch.js:295`):

1. `shared_keep` (only if you use shared channels)
2. `channel`
3. `direct` (only if a unit was selected)
4. `monitor`

### Before you have sent anything

- **Agency console** (`dispatch`, `agency_admin`): on **channel 0** of its agency.
  It hears channel 0 and the EMERGENCY channel, counts as a console there, and a
  `ptt` would talk there.
- **Super admin: on no channel** (`-1`). It hears only the EMERGENCY channel of
  every agency. A `ptt` is refused (`0x22`, "Choose a channel first") until a
  `channel` message was accepted. Direct talk works without one.

So wait for the `ok` answer to `channel` (section 4) before you let anyone talk.
Neither counts as a unit or as a listening phone. (`console_target.go`)

## 2. Keeping it open

- The server sends a WebSocket ping every 30 s and drops a socket it has heard
  no pong from for 60 s. Browsers answer by themselves; there is nothing to send
  (`web.go:3803`). JavaScript doesn't see pings.
- To notice a dead connection, watch the `update` that comes every 2 s: nothing
  for 10 s or so means close and connect again.
- An open console keeps the session alive. If the session ends, the socket
  closes, at the latest at the next ping, sometimes without a `closed` message.
- When a slow client can't keep up, the server drops frames and events (256 of
  each are queued). `update` is always the full state, so use it to correct
  yourself.
- Largest message to the server: 64 KiB. A bigger one closes the socket.

### Closing

`{"type":"closed","reason":R}` comes just before the server closes:

| `reason` | Meaning | Do |
|---|---|---|
| `superseded` | the account's console was opened again in the same place (for a web app: in a listed web app) | say so, **don't reconnect by yourself**; reconnect on a click |
| `session` | signed out, or the session was ended | sign in again |
| `switched` | the session is on another agency now | `whoami`, then connect with the new agency and empty lists |

Without a `closed` message (network, restart): `whoami` and connect again after
3 s, as `web/dispatch.js:243` does. A growing delay is kinder. On every close,
stop the microphone and drop the talkers.

## 3. Channels, agencies, units: `update`

`{"type":"update","data":{"clients":[],"agencies":[],"channels":[],"tak_units":[]}}`
every 2 s and at once when a body cam goes on or off (`web.go:4025`). Each is the
full list and replaces the last. Any list may be `null`.

A console of an agency gets that agency only; a super admin gets all.

### `agencies`

`{"id":"fire","name":"Fire"}`, sorted by name.

### `channels` (`dispatch_command.go:157`, `:191`; shared ones `dispatch_shared.go:315`)

A row is identified by **`agency` and `channel` together**. The key used below
is `agency + ":" + channel`, for example `fire:3`.

| Field | |
|---|---|
| `agency`, `agency_name` | id and name; both `""` for a super admin's shared channels |
| `channel` | number, from 0. Not the number people see: channel 0 is usually "Channel 1". Show `name` |
| `name` | what to show; set by the agency, never empty for talkgroups |
| `kind` | `talkgroup`, `mutual_aid`, `lmr` (radio), `zello`, `adhoc` (group made in the app), `shared`, `emergency` |
| `units` | units tuned to it now (consoles not counted) |
| `listening` | phones that would hear talk on it now; absent on `emergency` |
| `listen_radio` | `true`: a radio gateway or Zello is on it too; absent = false |
| `online` | `true`: a radio or Zello bridge on this row is connected; absent = false |
| `image` | 32 hex digits, or absent. The picture is at `/api/channel-image/<id>`, which another origin can't `fetch`; leave it out |
| `can_talk` | may this console talk here; `lmr`, `zello`, `mutual_aid`, `shared` only |
| `id`, `area`, `service`, `owner`, `radio`, `radio_tx` | `shared` only |

**What a console may hear and talk on**

- Hear: every row it is listed.
- Talk: every row except `emergency` (channel 99), which is listen-only.
- `can_talk` on `lmr`, `zello`, `mutual_aid` and `shared` rows says whether this
  console may talk there: `false` = show it as listen-only. It is absent on the
  other kinds, where you may (an `adhoc` group can still refuse). It can change
  with any `update`, and the answer to `ptt` is what counts.
- You are not stopped from sending `channel` for a number that is not listed;
  only the audio goes nowhere. Offer only listed rows.

**Colours** (`web/dispatch.js:67`), the phone app's: for a `talkgroup`,
`colours[channel % 10]` of

`#4CAF50 #2196F3 #FFC107 #FF5722 #9C27B0 #00BCD4 #E91E63 #8BC34A #FF9800 #3F51B5`

and the first one for every other kind. The server doesn't send colours.

**A name for a channel that is not listed** (`web/dispatch.js:79`): below 0 "TAK",
below 50 `Channel N+1`, else `Channel N`.

**Shared channels** (25000–29999) are listed only after the console asked to
keep them with `shared_keep`; the list to pick from is a dashboard request that
is not open to other origins. A first version can leave them out.

### `clients` (`server.go:3230`)

Everything that is signed in, consoles too.

| Field | |
|---|---|
| `agency_id`, `username` | together the unit's identity. `username` is its callsign |
| `console` | `true`: a dispatch console (yourself too). **Leave these out of the unit list** |
| `guest` | `true`: a browser guest of an incident event |
| `direct` | `true`: may be talked to directly (section 7) |
| `channel` | the channel number it is tuned to |
| `account` | sign-in name, if it differs from the callsign |
| `location` | `{lat, lon, at}` and, when known, `acc` (m), `speed` (m/s), `heading` (degrees), `battery` (%), `source:"tak"`. `at` is RFC 3339 |
| `status` | `{code, name, note, at, by}`: 1 Available, 2 Busy, 3 En route, 4 On scene, 5 Out of service |
| `tak` | `{uid, source, callsign}`: the same person's TAK unit. It is then not in `tak_units`. Use `uid` to match a map marker |
| `map_uid` | the UID (`MeshRelay-PLI-...`) of the dot that MeshRelay puts on TAK maps for this unit. Present when the agency sends positions to TAK; the dot itself is there only while the unit reports a position and its own TAK client doesn't |
| `assigned` | the person who has this handset |
| `bodycam` | `live` or `reconnecting` while its body cam can be watched (section 9); absent otherwise |
| `connected_at`, `last_heartbeat`, `secure` | |

All but the names, `channel`, the times and `secure` are absent when they don't apply.

### `tak_units` (`tak.go`)

TAK users that are **not** signed in to MeshRelay: `uid`, `callsign`, `agency`,
`lat`, `lon`, `at`, `stale`, `battery`, `speed`, `course`, `group`, `role`,
`device`. They can be sent text, never voice.

## 4. Selecting and monitoring

**Transmit channel** (it is heard too):

```json
{"type":"channel","agency":"fire","channel":3}
```

It ends a transmission in progress **and direct talk** (`web.go:3876`). Release PTT
yourself first. The answer:

```json
{"type":"channel","ok":true,"agency":"fire","channel":3,"allcall":false,"why":""}
```

`ok:false`: refused, with a reason in `why` ("no such agency", "no such channel",
"not a channel of your agency"). **The console is then on no channel**, not on the
one before: it hears only what it monitors, and `ptt` is refused until a `channel`
is accepted. `agency`, `channel` and `allcall` repeat your message (an agency
console may leave `agency` out and gets its own back), so you can tell which
message it answers. An `ok` says that the agency is right, not that the channel is
listed or that you may talk there. (`console_target.go`)

`agency` is `""` only for a super admin's `shared` row. For anything else a super
admin has to name an agency.

`"allcall":true` (with `"channel":0`) makes the next transmissions go to every
talkgroup of the agency at once, without floor control. Any later `channel`
without it turns that off.

**Also listen to:**

```json
{"type":"monitor","keys":["fire:0","fire:7"]}
```

The whole list every time; it replaces the last one. At most 64. Keys of another
agency are ignored for a console of an agency. (`web.go:3931`) The answer is the
list as the server has it now, without what it left out:

```json
{"type":"monitor","keys":["fire:0","fire:7"],"max":64}
```

It doesn't check that the channels exist. `shared` keys count only for channels
you keep (`shared_keep`).

A console hears its transmit channel, its monitored keys and the EMERGENCY
channel of its agency (super admin: of every agency). (`dispatch_command.go:322`)

Audio reaches a console under the agency that the talker belongs to, and a
console of an agency gets its own agency's only. On a `mutual_aid` row it
therefore does not hear the partner agencies' units, nor on an `lmr` row a radio
whose bridge belongs to another agency; on a `shared` row it hears everyone. This is how the server's own console behaves too.

**Who is talking**, heard or not:

```json
{"type":"talk","agency":"fire","channel":3,"user":"Engine 1"}
```

About twice a second while someone talks, for **every** channel of the agency,
monitored or not (`dispatch_command.go:360`). There is no end message: the talk
is over when neither `talk` nor audio for that agency, channel and user has come
for 1.5 s. Your own transmission comes back as `talk` with your username.
`"shared":true` on a shared channel.

## 5. Push to talk

```json
{"type":"ptt","down":true}
{"type":"ptt","down":false}
```

`ptt` is never held back by the rate limit.

**Say where you mean to talk.** `down:true` may name the target that the person
sees:

```json
{"type":"ptt","down":true,"target":"channel","agency":"fire","channel":3}
{"type":"ptt","down":true,"target":"direct","unit":{"agency":"fire","user":"Engine 1"}}
```

If the console is on anything else by then (a direct call ended, a `channel`
message was held back by the rate limit), nothing is sent and you get `0x22`,
reason 1, "Not sent: the channel or unit you talk to has changed. Check it and
press again". For all-call add `"allcall":true` (then `channel` isn't compared).
`agency` is the one in the row, `""` for a super admin's shared channel. Leave all
of it out and nothing is checked; without `target` the other fields are ignored.
(`console_target.go`) Use it on every press.

After `down:true` the server always
answers with a binary control packet, granted or denied (`dispatch_audio.go:163`).

| Byte 0 | Packet | Rest |
|---|---|---|
| `0x21` | granted | `[i32 channel][string user][u16 seconds, 0 = no limit given][u8 queue position]` |
| `0x22` | denied | `[i32 channel, -1 = none][u8 reason][u8 queue position][string holder or text]` |
| `0x23` | preempted | `[i32 channel][string by][u8 priority]` |
| `0x24` | idle | `[i32 channel]` |
| `0x25` | taken | `[i32 channel][string holder][u8 priority]` |
| `0x26` | emergency | `[i32 channel][string user][u8 active]`, then maybe `[f64 lat][f64 lon]` |

(`floor.go:125`; read by `web/dispatch.js` `onControlPacket`.) Consoles need only
the first three. `0x24` to `0x26` normally don't reach a console; ignore them and
use the JSON `emergency` message.

What to do, while PTT is held:

| Answer | Meaning | Do |
|---|---|---|
| `0x21`, position 0 | you are on the air | go on sending |
| `0x21`, position > 0 | the channel is busy; the server **records you now and plays it when the channel is free** | go on sending, show "Queued #N" |
| `0x22`, position > 0 | busy, you are in line and **not** heard | keep PTT held and show "Queued #N, *holder* is talking"; a `0x21` with position 0 follows if it becomes your turn. Audio until then is dropped |
| `0x22`, position 0 | refused | show why, stop the microphone, send `down:false` |
| `0x23` | cut off by someone with priority, by the time limit, or (`your other console`) by the same account's press on its other console | show by whom, stop, send `down:false` |

Ignore these when PTT is not held; they can cross with your release.

Reasons in `0x22`: `0` busy, `1` not allowed, `2` the queue is full
(`packet.go:133`). The string is the holder's callsign for 0 and 2. For 1 it is
usually a sentence for the person ("Listen only", "You can't transmit on this
radio channel"), sometimes a callsign, and may be empty: then show "Not allowed
to talk on this channel".

A denial can also come later, in the middle of a transmission: a radio channel
someone else took, or a permission that was withdrawn.

Notes:

- With floor control off for the agency, everyone may talk at once and the answer
  is always granted.
- A dispatcher has command priority: it **preempts** ordinary units, not another
  dispatcher or an emergency.
- The server's console starts sending audio at once, without waiting for the
  answer: frames sent before a grant are dropped or do no harm. That saves the
  first syllable. Only `down:true` must come before the first frame.
- **Time limit**: 60 s. For a console in another web app on every channel, all-call
  and direct talk; for the server's own Command page on channels that key a radio
  and direct talk only. You get `0x23` by `Transmit limit`. Release, wait 2 s, key
  again; as long as frames keep coming the pause starts over (`bridge_tx.go:52`).
  A gap of more than a second without frames starts a new minute.
- With floor control on, 3 s without audio frames gives the floor away
  (`floor.go:212`). The server sends no notice of that.
- **Always send `down:false`**: button up, pointer cancel or leaving the button,
  the window losing focus, encoder or microphone errors, tearing down. If the
  socket is gone the server releases by itself.

## 6. Audio

### Format

Opus, 16 kHz, mono, **one 20 ms frame (320 samples) per message**, raw packets (no
Ogg, no RTP, no sequence number, no timestamp). The server doesn't transcode.
Encoder settings of the server's console (`web/dispatch.js` `makeEncoder`):

```js
encoder.configure({ codec: 'opus', sampleRate: 16000, numberOfChannels: 1, bitrate: 24000,
                    opus: { frameDuration: 20000, complexity: 5 } });
```

Don't change the 20 ms: phones and radio gateways pace by it. A frame may have
at most 1500 bytes; longer ones are dropped.

### Sending

`[0xB0][Opus packet]` (`dispatch_audio.go:283`). It goes to the selected channel
or unit, and only between `ptt` down and up. It carries no channel or name.

- The microphone sets the pace: send each frame as soon as it is encoded. Don't
  send in bursts and don't send silence before the press.
- Convert the microphone to 16 kHz yourself (the console uses a capture worklet
  and a linear resampler) and cut it into 320 samples.
- Timestamps for the encoder count up by 20000 µs per frame.
- There is **no unkey hold** in the server's console: on release it sends
  `down:false` at once, and what the encoder still held is dropped by the server.
  To keep the last syllable, stop taking microphone samples, `await
  encoder.flush()`, then send `down:false`; messages are handled in order. Keep
  it well under 100 ms, and skip it when you were denied or preempted.
- A new encoder for each press; release the microphone track or keep it as you
  like (the console keeps it).

### Receiving

`0xA0`, channel audio (`dispatch_audio.go:75`):

```
[0xA0][u32 channel][u16 len][sender UTF-8][u16 len][agency UTF-8][Opus packet to the end]
```

`agency` and `channel` are the row it is heard on, `sender` the callsign (on a
shared channel "callsign (Agency)" for other agencies).

- **You never hear yourself.** The server leaves out audio from your own username,
  so also what the same person says on the Command page. `talk` does come for it.
- Several people can talk at once, on different channels or (without floor
  control) on one. Keep one decoder and one queue **per talker** and mix them. The
  key is agency and sender, as the server's console has it (`web/dispatch.js`
  `playOpus`).
- Volume or mute per channel is up to you; to stop hearing a channel, take it off
  `monitor`.

What the server's console does with it (`web/dispatch.js` `WORKLET_SRC`,
`playOpus`), and a client should too:

1. `AudioDecoder` with `{codec:'opus', sampleRate:16000, numberOfChannels:1}`; each
   packet is an `EncodedAudioChunk` of type `key`, timestamps up by 20000.
   Read the sample rate from the decoded `AudioData` (browsers may give 48 kHz) and
   resample to the `AudioContext`'s.
2. An AudioWorklet holds a queue per talker. It starts playing a talker when
   **80 ms** are queued; when the queue runs empty it stops and fills to 80 ms
   again. Over **600 ms** the oldest is dropped, so a stall doesn't become a lasting delay.
3. Talkers are added up and limited to -1..1.
4. Frames are played in the order they come (the socket keeps the order). Frames
   the network lost on the phone's side are not marked. Playback speed is set by
   the queue, not by arrival: never schedule each frame at "now".
5. A decoder that has not been used for 10 s is closed; after a decoder error,
   make a new one at the next packet.
6. The `AudioContext` needs a click or key press first. Until it runs, throw audio
   away; don't queue it.

Phones with compression off send PCM. Consoles get `talk` for them, but no audio.

## 7. Direct talk to one unit

Who can be called: a `clients` entry with **`"direct":true`**. That is a phone or
ATAK plugin that is signed in; not consoles, radio gateways, bridges, web guests
or `tak_units`. A console of an agency reaches its own agency's units, a super
admin any. (`dispatch_direct.go:83`)

To call someone from a map marker, find the client whose `tak.uid` or `map_uid` is
the marker's UID.

**Start:**

```json
{"type":"direct","agency":"fire","user":"Engine 1"}
```

Answer: `{"type":"direct","ok":true,"agency":"fire","user":"Engine 1","why":""}`,
or `"ok":false` with the reason in `why`, and then you are on the channel again
(`dispatch_direct.go:150`). Compare `agency` and `user` with your current choice:
an answer can be to an older one.

From then on `ptt` and `0xB0` go **to that unit only**, not to the channel.
Everything of section 5 applies, but there is no floor: the answer is granted, or
denied with reason 1 and "*user*: *why*". The channel number in these packets is
the selected channel's. The limit is 60 s per press. You go on hearing your
channel and monitored channels.

**End:**

```json
{"type":"direct","user":""}
```

Answer: `{"type":"direct","ok":true,"agency":"","user":""}`. Selecting a channel
ends it too, without this answer.

**Ended by the server**: `{"type":"direct_end","agency","user","why"}`. `why` is
`offline`, or a reason. You are on the channel again and PTT is off: stop the
microphone, so that the person doesn't go on talking to the channel by mistake.
It comes when you key up or while you talk; watch `clients` as well and end it
when the unit is gone or has lost `direct`.

**From a unit to you**, `0xA1` (`dispatch_direct.go:420`):

```
[0xA1][u16 len][sender UTF-8][u16 len][agency UTF-8][Opus packet to the end]
```

- It is played like channel audio, with a decoder of its own per unit. It has no
  channel, it is not recorded, and no other account's console hears it. There is
  no `talk` for it.
- It comes without anything being asked and whatever you have selected. It is no
  "incoming call": there is no ringing and no answering. Show "Direct from
  *unit*" and a Reply button that sends `direct` for that unit; the server's
  console keeps the button for 30 s.
- The unit sees you as `Dispatch (<username>)` and answers to that name. It
  is reached only if that console is connected. With the account's Command page
  open too, the reply goes to the one that picked or talked to the unit last.
- `{"type":"direct_unplayable","agency","user","why"}`: a unit talked to you, but it
  can't be played (encrypted, or not Opus). Show `why`.

A unit whose own channel is encrypted doesn't play a console's direct talk, and
the server can't tell you.

## 8. Rate limits

Text messages other than `ptt`: 10 a second for the account, with a burst of 60
(`dispatch_limits.go:31`). Reconnecting doesn't reset it. One over the limit is
not done, and you get (at most once a second)

```json
{"type":"refused","command":"monitor","reason":"monitored channels not changed: too many actions in a short time (more than 10 a second); wait a moment and try again"}
```

(with the start of the `text` when the command was a `message`). Send the tuning
again a second later. Send changes on a click, never on a timer.

Direct talk: more than 100 frames a second are dropped. Real time is 50.

## 9. Body cam viewer

A handset's body cam is played **through the MeshRelay server**, on its own
address: one `GET`, then a WebSocket of its own that carries fragmented MP4 for
Media Source Extensions. A web app at another address needs nothing from the
media server and never learns the stream's login. (`handset_viewer.go:562`,
`bodycam_relay.go:884`, `web/bodycam-player.js:122`)

### When there is something to watch

`clients[].bodycam` is `live` or `reconnecting` (show the button dimmed).
An `update` comes at once when it changes. The flag is there exactly when you may
watch: a console sees its own agency's units, a super admin's all, and a unit that
is Out of service (whose position is withheld) has no video. When the flag goes,
end the viewer with "Stream ended".

### 1. Ask

```
GET /api/dispatch/bodycam?agency=<agency_id>&unit=<username>
```

with `credentials: 'include'`, `cache: 'no-store'` and no headers of your own. For
an `agency_admin` add `&session_agency=<agency>` here and in step 2, as for the
console's socket.

```json
{"agency_id":"fire","callsign":"unit12","cam":"live","protocol":"SRT","mode":"relay",
 "display_url":"srt://media.example.org:8890?streamid=publish:unit12:cam:XX&passphrase=XX",
 "read_protocol":"RTSP","read_url":"rtsp://cam:XX@media.example.org:8554/unit12"}
```

`mode` is always `relay` for another web app. `display_url` may be shown: its
password and passphrase are XX. There is no address with the login to copy.

| Answer | Say | Try again |
|---|---|---|
| 401 | signed out: sign in again | no |
| 403 | the role may not use the console, or a password change is due | no |
| 404 | "Not streaming" and `error` | no, wait for the flag |
| 409 | `error`: another agency (`code` is `agency_changed`), or a stream that can only be played on the Command page | no |
| none | the server did not answer | yes, below |

### 2. Play

```
wss://<server>/api/dispatch/bodycam/stream?agency=<agency_id>&unit=<username>[&audio=0]
```

`binaryType = 'arraybuffer'`. Send nothing. A refusal gives only close code 1006.
You get, in this order:

1. text `{"codec":"avc1.42c028","width":1280,"height":720}`, with sound also
   `"audio":"mp4a.40.2"`;
2. binary: the init segment;
3. binary: fragments, the first one at a keyframe. One per video frame, one per
   sound packet. Append each as it is, in order.

The text can take some seconds, as the server first connects to the media server
and waits for a keyframe (20 s at most).

- Make a `MediaSource` (`ManagedMediaSource` on iPhone, with
  `video.disableRemotePlayback = true`), `addSourceBuffer('video/mp4; codecs="<codec>, <audio>"')`
  without the comma part when there is no `audio`, `mode = 'segments'`. Queue the
  fragments; append the next on `updateend`.
- If the browser can't play the type with sound (`isTypeSupported`) but can
  without, close and connect again with `audio=0`: you get video only.
- Stay live: when the end of `video.buffered` is more than 2 s ahead of
  `currentTime`, or `currentTime` is before its start, jump to 0.3 s before the end.
  Remove what is more than 10 s behind.
- Start **muted** with an Unmute button when there is `audio`; browsers refuse
  sound without a click.

Before the server closes for a reason it sends text `{"error":"..."}`. Show it, and
**don't try again** after these:

- `This stream's video format cannot be shown in the console`
- `The media server refused the stream login`
- `You can no longer see this unit`
- `Too many body cams are being watched for this agency` (8 units at once)
- `Too many consoles are watching this body cam` (16 for one unit)

After anything else, while the flag is still there, start again at step 1 after 2,
4, 8 and 16 s, then stop. Count from the beginning once video has played.

Close the socket when the viewer is closed or the page is left: the server reads the
stream as long as someone watches. It checks every 10 s that you may still watch.

### As on the Command page

- One unit at a time, in a panel with the callsign, the state, Mute and Close.
- **Emergency**: when a unit's emergency (section 11) is on and its flag is there,
  or comes later, the viewer opens by itself, once per emergency. Closed by the
  dispatcher, it stays closed for that one. It doesn't take the place of the video
  of another unit whose emergency is still on. (`web/dispatch.js:1252`)
- **No double voice**: the camera's microphone also hears the user's radio
  transmissions. While you play radio audio of the unit being watched, mute the
  video, until 1 s after its last frame. (`web/bodycam-player.js:41`)
- **A window of its own**: from a click, open
  `https://<server>/bodycam?agency=<agency_id>&unit=<username>` in a window, not in a
  frame. It is the server's own page. It plays only if the agency has set no
  viewer address, and it can't know when your app plays the unit's radio audio.

## 10. Recordings (radio log replay)

Two plain `GET`s, open to a listed web app. Send them with
`credentials: 'include'` and no headers of your own; for an `agency_admin` add
`session_agency=<agency>` to both. Recording can be off for an agency, or for the
server: then there is nothing to list. (`recorder.go:512`, `web/dispatch.js:2260`)

### The list

```
GET /api/recordings?date=2026-01-31&limit=500[&agency=fire&channel=3][&user=unit][&text=words]
```

| Parameter | |
|---|---|
| `date` | the day, `YYYY-MM-DD`, **in the server's time zone**. Missing or wrong: today |
| `limit` | 1 to 1000; missing or anything else: 300 |
| `channel` | the channel number. Send `agency` with it: channel 3 of two agencies are two channels |
| `agency` | narrows the list, never widens it. Not used on a shared channel, where every agency's talkers belong to the one row |
| `user` | part of the callsign, upper and lower case alike |
| `text` | part of the transcript, the same |

`200`, an array, newest first, `[]` when there is nothing:

```json
[{"id":"20260131-1769871600000-a1b2c3","agency":"fire","channel":3,"user":"unit12",
  "start":1769871600000,"duration_ms":4200,"frames":210,"file":"2026-01-31/fire/20260131-1769871600000-a1b2c3.mrr",
  "text":"on scene","transcribed":true}]
```

- `start` is in ms. `file` is a name on the server: not an address, don't use it.
- `text` and `transcribed` come once there is a transcript; `transcribed` without
  `text` means that no words were heard. There is no other request for transcripts.
- On a shared channel: `shared` true, `dir` (the channel's id), `channel_name` (use it
  instead of the row's name), and `agency_name` when the talker is of another agency:
  show "unit12 (Fire)". An LMR bridge's channel may have the last two as well.
  `group` is the id of the group it was sent in.
- **There are no pages.** As many rows as `limit` may mean that older ones were left
  out: narrow it by channel, unit or words.

### The audio

```
GET /api/recordings/<id>/audio
```

`200`, `application/octet-stream`: not a sound file but the frames as they came,
one after another until the end:

```
[u32 ms since the start][u16 n][n bytes: one Opus packet]
```

big-endian, 16 kHz mono, the format of the live audio. **An `<audio>` element can't
play it.** Fetch it whole and decode it with `AudioDecoder` (`codec: 'opus'`,
`sampleRate: 16000`, `numberOfChannels: 1`, each packet a `key` chunk). Stop at a
packet that is cut short. One packet gives one output, in order.

**Place the sound by the times in the file, not by the decoder's**: browsers number
what comes out as if there were no pauses. The time in the file is when the packet
reached the server. So it wobbles by some ms, and after a stall in the network late
packets come all at once. As the Command page does (`placeSound`, `web/dispatch.js:2312`):

- only a hole of more than 100 ms that the packets after it don't catch up is a
  pause; otherwise a packet follows the one before without a break;
- a time over 11 minutes, or one that goes back, is damaged: the packet follows the
  one before. A hole of more than 10 s is damage too, and is left out.

Play the result as one `AudioBuffer`. A recording is 10 minutes at most, and ends
after 1.5 s of silence, so no pause in it is longer than that.

`Range` works (`206`, `Content-Range`), but there is no use for it: a part starts in
the middle of a packet. The browser may keep the audio for 10 minutes.

### Refusals

| Answer | |
|---|---|
| 401 | JSON: signed out |
| 403 | JSON: the role may not use the console, or a password change is due (`must_change_password`) |
| 404 | text, audio only: no such recording, deleted by its age, or not one this person may play. The answer doesn't say which |
| 409 | JSON, `code` `agency_changed`: the session is on another agency now |

### With the live log

The socket sends `recording` when a transmission has been saved, about 2 s after its
end, and `transcript` when there is a text (section 11). The Command page gives its
live log entry the `id` when `agency`, `user` and `channel` are the same and `start`
is less than 3 s off, and shows Play then (`web/dispatch.js:2209`). Its history tab
is the list above with `limit=500`.

## 11. The rest

Can be ignored by a client that only does voice.

| From the server | |
|---|---|
| `emergency` | `{agency, channel, user, active, at}`, maybe `lat`, `lon`; `at` in ms. From another agency: `foreign`, `from_agency`, `from_agency_name`. From TAK: `tak`, `alert`, `channel` -1. **Sent again for one that is on already**: the key is agency and user; keep the first `at`. `active:false` ends it. Acknowledging is local to a console; the server isn't told (`dispatch_command.go:395`, `emergency_cross.go:492`) |
| `messages` | `{list}`: the last text messages, oldest first, or `null` |
| `message` | one new text message: `{id, at, agency, dir, from, to, text, ...}`; `dir` `in` = from a unit, `out` = from a console, yours included (`dispatch_ops.go:123`) |
| `message_read` | `{id, by}` |
| `status` | `{agency, user, code, name, note, by, at}`: a unit's status changed |
| `recording` | `{id, agency, channel, user, start, duration_ms, transcribing}`: a transmission was recorded (`recorder.go:241`). List and sound: section 10 |
| `transcript` | `{id, agency, channel, user, start, text}` (`transcriber.go:517`) |
| `shared_kept`, `shared_removed` | `{ids, max}` answers `shared_keep`; `{id, channel, name}`: a kept channel was withdrawn |

| To the server | |
|---|---|
| `status` | `{agency, user, code}`: set a unit's status |
| `message` | `{text}` with one of `unit:{agency,user}`, `to_channel:"fire:3"`, `to_agency:"fire"`, `tak:{agency,uid,source,callsign}`; at most 2000 bytes |
| `read` | `{ids:[...]}`, at most 300: these messages were seen. The sender is told, so send it only when a person saw them |
| `shared_keep` | `{ids:[...]}`, at most 50 |

Callsigns, names, messages and reasons are written by other people. Put them on
the page as text, never as HTML.
