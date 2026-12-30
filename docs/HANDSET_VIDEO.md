# Body cam videos from a handset (HANDSET_VIDEO, 0x4F and 0x50)

An admin asks a handset for its body cam recordings from the dashboard. The
handset shows who asks; its user answers Yes or No. With a Yes the admin sees
the list of recordings for one hour, picks some, and the handset uploads them
to the server, from where the admin's browser downloads them.

Sections 1 and 2 are for admins and server operators. Sections 3 to 9 specify
the phone's side for client implementers; section 10 is the dashboard's API.

The server code is `handset_video.go`, `handset_video_web.go` and
`handset_video_wire.go`. The packets in `testdata/handset_video_vectors.json`
are made by the server's own code and checked by its tests.

## 1. For the admin

Dashboard, **Handsets**, the **Videos** button in a handset's Body cam column.

- **Who may**: a super admin for any handset, an agency admin for the handsets
  of their own agency. Dispatchers may not.
- **When**: the handset must be online and its app must support this. Otherwise
  the button is disabled and the reason is shown. Older apps are never asked.
- **The question** stands for 2 minutes. No answer by then counts as "no
  answer". While the user talks or something else is on the screen, the handset
  shows the question later, and the page says that it is not on the screen yet.
  A handset can be asked once every 30 seconds, one request at a time.
- **The access** lasts 60 minutes from the Yes. It belongs to the handset, not
  to the admin who asked: every admin who may ask it can use the access. It ends
  earlier when an admin presses End access, the user ends it on the handset, the
  handset is signed out for more than 5 minutes, its login is moved to another
  agency, disabled or deleted, another person is assigned to it (or the person
  is taken off), or the server restarts.
- **The list** shows time, length, name and size of each recording, the total of
  what is chosen, and whether the handset is on Wi-Fi or mobile data. A
  recording in progress is not listed.
- **Get from handset** brings the chosen recordings to the server, one at a
  time, with progress. An upload that fails is not continued: choose it again and
  it starts from the beginning. An upload pauses while there is radio traffic on
  the handset; an emergency there stops it, and the others wait until the
  emergency is over. When the access ends, waiting and running
  uploads stop, with one exception: at the end of the 60 minutes, an upload
  that is running may finish.
- **Download** saves a finished one on the admin's computer. The server deletes
  its copy 10 minutes after a complete download (so a failed save can be
  repeated), after 24 hours when nobody downloads it, at a restart, or at once
  with **Remove**. Copies already on the server stay available when the access
  ends.

Nothing is deleted from the handset, and there is no live view here (see
docs/HANDSETS.md for the console's).

Every request, answer, list, chosen recording, upload result and download is in
the activity log with the time, the admin, the handset, the file name and size.

## 2. For the server operator

**The handset must reach the dashboard's HTTPS address.** Radio traffic uses the
UDP port only; the upload is an HTTPS request to the dashboard. If the dashboard
is reachable only on a VPN or in the office network, a handset outside it can
sign in and talk, but its upload fails with "the handset could not reach the
server's dashboard address".

**Which address the handset gets.** The server does not know its public name.
It uses, in this order:

1. `handset_upload_url` in `config.json` (or `MESHRELAY_HANDSET_UPLOAD_URL`),
   `https://host` or `https://host:port`, without a path;
2. the address the admin's browser is using at that moment (the `Host` header,
   or `X-Forwarded-Host` from a trusted proxy).

Set the first when handsets reach the server by another name than the admins do.
A dashboard opened over plain HTTP or as `localhost` can't be used without it;
the page says so before the handset is asked.

**Certificates.** A publicly trusted certificate needs nothing. When this server
does HTTPS itself (self-signed certificate included), it sends the handset the
SHA-256 of its certificate's public key over the encrypted radio session, and
the handset accepts exactly that key. A private certificate on a proxy in front
is accepted only if the handset trusts its CA.

**Behind a reverse proxy**, for the path `/handset-upload`:

- let it through **without single sign-on** (forward auth): the handset has no
  dashboard session, only a one-time token. Exactly this path, no others;
- allow large request bodies (at least `handset_video_file_max_mb`) and long
  requests (an upload may take hours on a slow link);
- pass the body on **as it arrives**. A proxy that collects the whole body first
  makes every larger upload fail, because the token is only good for 2 minutes
  until the upload begins;
- pass `Authorization` and `Content-Length` through, and do not log
  `Authorization`.

Caddy's `reverse_proxy` needs no settings for this, apart from an exception
from a sign-on rule you added yourself. Two things to know:

- Caddy 2.11.6 and newer cut a request off after 60 seconds without a byte
  (`read_body_idle`). The app never pauses an upload for more than 55 seconds,
  so this fits, but only just. For more room, raise it in the global options at
  the top of the Caddyfile:

  ```caddyfile
  {
      servers {
          timeouts {
              read_body_idle 120s
          }
      }
  }
  ```

- Reloading Caddy ends an upload that is running once Caddy's grace period is
  over; that recording has to be sent again from the start.

nginx needs:

```nginx
location = /handset-upload {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Host $host;
    proxy_set_header X-Forwarded-For $remote_addr;
    proxy_set_header X-Forwarded-Proto $scheme;
    client_max_body_size 0;
    proxy_request_buffering off;
    client_body_timeout 120s;
    proxy_read_timeout 120s;
}
```

Downloads (`/api/my-agency/handsets/video/file/...`) are ordinary dashboard
requests that may be large and slow; keep the proxy's response time-outs long.
A CDN in front may cap the body (often at 100 MB).

| Setting (`config.json`) | Default | Meaning |
|---|---|---|
| `handset_upload_url` | none | The dashboard's address for handsets, see above. `MESHRELAY_HANDSET_UPLOAD_URL` overrides it. File or environment only. |
| `handset_video_dir` | `handset_video` | Where uploads wait for their download. Created with mode 0700; the files are 0600 with random names and are never served as files. |
| `handset_video_file_max_mb` | 2048 | The largest recording taken, in MB. Also over `POST /api/config`. |
| `handset_video_spool_max_mb` | 8192 | The most all recordings waiting on the server may take, in MB. With more than one agency on the server, one agency gets at most half of it. Also over `POST /api/config`. |

Whatever the settings, the server starts no upload that would leave less than
1 GB of its disk free.

## 3. The phone: overview

```
phone                                   server
  | --- HANDSET_REPORT "video":1 ---------> |   the app supports this
  |                                         |   an admin asks
  | <-- ASK ------------------------------- |   repeated every 5 s
  | --- ANSWER shown ---------------------> |   ... until this
  | --- ANSWER yes -----------------------> |   repeated until STATE
  | <-- STATE open ------------------------ |
  | <-- LIST ------------------------------ |   repeated every 3 s
  | --- FILES page 0..n ------------------> |   ... until every page is here
  |                                         |   an admin picks recordings
  | <-- FETCH ----------------------------- |   repeated every 3 s
  | --- UPLOAD starts --------------------> |   ... until this
  | === HTTPS PUT /handset-upload =======>  |   201
  | <-- FETCH ----------------------------- |   the next one
  | <-- STATE over ------------------------ |
```

Every integer is big-endian. A string is a u16 length in bytes followed by that
many bytes of UTF-8. Both packets are accepted and sent only inside the secure
session (docs/SECURE_PROTOCOL.md); the layouts below are the inner bytes. Ignore
a packet with another version or an unknown op, or one that is cut short; ignore
bytes after the last field.

**Capability.** The phone adds `"video":1` to its HANDSET_REPORT (0x49,
docs/HANDSETS.md). The server asks only a handset whose last report of the
current sign-in has it. The number is the highest version of these packets the
app knows. Leave it out if the device can't upload recordings. Older servers
ignore the field and never send 0x4F.

**access** is a random number (never 0) the server gives each request. It names
the question, then the access, and is in every packet. Keep it, with its state
and end time, for as long as the question or the access stands, over a
reconnect too; it need not survive a restart of the app (section 8).

## 4. HANDSET_VIDEO (0x4F), server to phone

| Offset | Field | Type | Notes |
|---|---|---|---|
| 0 | type | u8 | 0x4F |
| 1 | version | u8 | 1 |
| 2 | op | u8 | below |
| 3 | access | u32 | |
| 7 | body | | by op |

### ASK (op 1)

| Offset | Field | Type | Notes |
|---|---|---|---|
| 7 | answerSeconds | u16 | seconds left to answer, at most 121 |
| 9 | accessMinutes | u16 | how long a Yes lasts (60) |
| 11 | who | string | who asks: the admin's display name, or login name |
| | agency | string | the admin's agency, or `Server administrator` |

Show the question (section 7), and send ANSWER shown once it is really on a
screen. The server repeats ASK every 5 seconds until then, for the whole 2
minutes, so the phone may wait silently while the question can't be shown (see
ANSWER). When answerSeconds are over, drop a question that was never shown. An ASK for an
access the phone already shows only updates the time left and is answered with
shown again; one it has already answered gets that answer again. An ASK with a
new number replaces an older question or access: only one exists at a time.

Example, 120 seconds, "Jane Doe", "Example Fire":

```
4f 01 01 1a2b3c4d 0078 003c 0008 4a616e6520446f65 000c 4578616d706c652046697265
```

### STATE (op 2)

| Offset | Field | Type | Notes |
|---|---|---|---|
| 7 | state | u8 | 0 over; 1 open |
| 8 | reason | u8 | when over: 0 not known to the server (it restarted, or this one is long over); 1 an admin ended or withdrew it; 2 the time is up; 3 the user said no or ended it; 4 the handset was busy, away too long, moved, or changed hands. Treat others as 0 |
| 9 | secondsLeft | u32 | when open: how long still |

The server also sends it with every LIST. Open: the access is open; the phone shows that (section 7). Over: take the
question or the sign away and forget the access. Break a running upload off,
**except with reason 2**: then it may finish. The server sends an "over" that
is no answer up to three times; ignore one for a number the phone does not have.
Never answer a STATE.

Example, open for 3,600 seconds:

```
4f 01 02 1a2b3c4d 01 00 00000e10
```

### LIST (op 3)

| Offset | Field | Type | Notes |
|---|---|---|---|
| 7 | list | u32 | the number of this list; FILES carries it back |
| 11 | want | u32 | the pages wanted: bit n (value 1 << n) = page n; 0xFFFFFFFF = all |

Answer with the FILES pages asked for. Look the recordings up and build the
pages **once per list number**; a LIST with the same number asks for lost pages
of that same list, so keep the pages until another list number or the end of the
access. Ignore bits for pages that do not exist.

Example, everything of list 7:

```
4f 01 03 1a2b3c4d 00000007 ffffffff
```

### FETCH (op 4)

| Offset | Field | Type | Notes |
|---|---|---|---|
| 7 | order | u32 | the number of this upload |
| 11 | id | string | the recording's id, as the phone listed it |
| | size | u64 | its size, as the phone listed it |
| | startSeconds | u16 | begin the upload within this many seconds (60) |
| | pinLen | u8 | 0 or 32 |
| | pin | pinLen bytes | SHA-256 of the public key (SubjectPublicKeyInfo, DER) of the server's certificate (section 6) |
| | url | string | the full address to PUT to |
| | token | string | the one-time token, 43 characters |

Upload that recording (section 6). Only one is ordered at a time. A FETCH with
the same order is a repeat: answer it again with the current status, do not
upload twice. Never write the token to a log.

Example, recording `r12` (912,345,678 bytes):

```
4f 01 04 1a2b3c4d 01020304 0003 723132 0000000036614a4e 003c
20 f571aa6a2e69072f2de07b0723172eebc5f8fdee1f3a0ecc63229830773b58f0
002c 68747470733a2f2f64617368626f6172642e6578616d706c652e6f72672f68616e647365742d75706c6f6164
002b 41414543417751464267634943516f4c4441304f4478415245684d554652595847426b6147787764486838
```

### CANCEL (op 5)

| Offset | Field | Type | Notes |
|---|---|---|---|
| 7 | order | u32 | the upload to break off |

No answer. It is sent once; if it is lost, the server closes the connection of
the upload, or its token is no longer valid.

```
4f 01 05 1a2b3c4d 01020304
```

## 5. HANDSET_VIDEO_REPLY (0x50), phone to server

The first 7 bytes are as above, with type 0x50. The server ignores (no answer) a
packet it can't read, and one that is not from the handset the access belongs to.

### ANSWER (op 1)

| Offset | Field | Type | Notes |
|---|---|---|---|
| 7 | answer | u8 | 0 shown: the question is on the screen; 1 yes; 2 no; 3 busy |

**0** says that the user can see the question: it stops the repeats, and the
dashboard says so. Send it only then. A notification alone (the app is not in
front and there is no other screen for it) is not "shown"; without a 0 the
server just goes on repeating ASK. It answers a 0 for a question that is over
with STATE over: take the question away.

**3** is sent without showing the question when the handset's own emergency is
on, or a call. For anything short, **wait and say nothing**: the user is
transmitting, the SOS countdown runs, another unit's emergency, a direct talk
prompt, a group invite or another question is on the screen. Show the question
when that is gone and send 0 then.

Send 1, 2 and 3 up to 5 times in all, 2 seconds apart, until a STATE for this
access arrives. A Yes without a STATE has opened nothing yet. The phone may
remember it (6 minutes is enough: the server ends an access after 5 minutes
away) and answer an ASK for the same access with it after a reconnect. The
server takes a Yes only while the question stands. After the 2 minutes, after an
admin withdrew it, or after a newer question, the answer is STATE over and
nothing opens, however often it is sent. A Yes sent again while the access is
open changes nothing and is answered with STATE open.

Send nothing when the time runs out: just take the question away.

Example, yes:

```
50 01 01 1a2b3c4d 01
```

### FILES (op 2)

| Offset | Field | Type | Notes |
|---|---|---|---|
| 7 | list | u32 | from the LIST |
| 11 | page | u8 | from 0 |
| 12 | pages | u8 | 1 to 32; the same on every page of a list |
| 13 | total | u16 | recordings listed, over all pages of this list. Ones left out (flag 0x01) are not counted |
| 15 | flags | u8 | bit 0 (0x01): older recordings were left out of this list. The same on every page. Others 0 |
| 16 | nFiles | u8 | recordings on this page |
| 17 | files | | one after the other: |

| Field | Type | Notes |
|---|---|---|
| id | string | 1 to 32 characters of `A-Z a-z 0-9 _ -`. Chosen by the phone; never a path or anything that shows one |
| name | string | at most 120 bytes; the file's name without folders |
| start | u64 | start of the recording, UTC, milliseconds since 1970; 0 = unknown |
| duration | u32 | seconds, about (a few off does not matter); 0 = unknown, shown as nothing |
| size | u64 | bytes, exactly |

- An id stands for the same file for the whole access, over any number of
  lists. A counter or a random id the phone maps to its file will do.
- Newest first. Leave out the recording in progress and files of 0 bytes. When
  the pages do not hold all, list the newest and set bit 0.
- Keep a page at or under 1,100 bytes. No recordings: one page with nFiles 0.
- Send the pages about 20 ms apart. The server asks again for what is missing,
  8 times in all.
- List both places recordings are kept in (the shared Download folder and older
  ones in the app's own folder), each recording once.

Example, two recordings on one page, the second without time and length:

```
50 01 02 1a2b3c4d 00000007 00 01 0002 00 02
0003 723132 0019 53443755315f32303236313232395f3130313530302e6d7034 000001a2c25e7520 00000726 0000000036614a4e
0003 723131 000d c389717569706520372e6d7034 0000000000000000 00000000 000000012a05f200
```

### UPLOAD (op 3)

| Offset | Field | Type | Notes |
|---|---|---|---|
| 7 | order | u32 | from the FETCH |
| 11 | status | u8 | 1 starts; 2 failed |
| 12 | reason | u8 | when failed (0 with status 1): 0 other; 1 the recording is gone; 2 could not connect; 3 the certificate was not accepted; 4 the server answered with an error; 5 the connection broke off, or an emergency of the handset's user stopped it; 6 the user stopped it; 7 the file could not be read |

Send status 1 at once on a FETCH, before connecting. Send status 2 when the
upload will not happen or has failed, 3 times in all, 2 seconds apart (the
server takes the first and ignores the others).

A FETCH that arrives during the handset's own emergency is answered with status 2,
reason 5, without a status 1. The page then says that an emergency stopped it.
The server sends no further FETCH while it knows of the emergency; the
recordings still waiting follow when it is over.
 There is no packet for success: the
201 is the end of it.

```
50 01 03 1a2b3c4d 01020304 01 00
```

### END (op 4)

No body. The user ended the access on the handset. Break a running upload off,
and send it up to 5 times in all, 2 seconds apart, until STATE over arrives. An
END without an answer may be remembered and sent again after a reconnect (6
minutes is enough). END for an access that is over is answered with STATE over
and touches no other access.

```
50 01 04 1a2b3c4d
```

### CHECK (op 5)

No body. Is this access still open? Send it after every new sign-in while the
phone has a question or an access. The server answers STATE, or ASK again when it
still waits for an answer. Send it up to 5 times in all, 2 seconds apart; without
an answer keep the access until its time is up.

```
50 01 05 1a2b3c4d
```

## 6. The upload

```
PUT /handset-upload HTTP/1.1
Host: dashboard.example.org
Authorization: Bearer AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8
Content-Type: application/octet-stream
Content-Length: 912345678

<the bytes of the file>
```

- PUT to `url` exactly as given. Refuse a url that is not `https://`. Do not
  follow redirects, and send no cookies.
- The token goes in the `Authorization` header only, never in the address.
- `Content-Length` is required and must be the size in the FETCH; no chunked
  body. In Java: `setFixedLengthStreamingMode(long)`, which also keeps the file
  out of memory. The body is the bare file, no form (`multipart`).
- Check first that the file still has the listed size; if not, send UPLOAD
  failed, reason 1.
- HTTP/1.1 and HTTP/2 both work.

**The certificate.** Accept the connection when **either** holds:

1. the certificate passes the platform's ordinary checks, host name included; or
2. pinLen is 32 and the SHA-256 of the leaf certificate's public key (in Java:
   `cert.getPublicKey().getEncoded()`) equals `pin`. Then ignore the host name,
   the issuer and the dates: the pin came over the authenticated radio session.

Otherwise do not send anything, and report reason 3. Do this for this
connection only; never switch certificate checks off for the whole app.

**Answers** are JSON; the phone needs only the status code.

| Code | Meaning | The phone |
|---|---|---|
| 201 | stored: `{"status":"ok","size":912345678}` | done |
| 400 | not the announced size, or the body broke off | failed, reason 4 |
| 401 | the token is unknown, used, or too old | failed, reason 4 |
| 405, 411 | not PUT; no Content-Length | failed, reason 4 |
| 408 | the upload took more than 4 hours | failed, reason 4 |
| 410 | cancelled, or the access ended | stop, nothing to report |
| 500, 507 | the server can't store it | failed, reason 4 |
| other | from a proxy (a redirect to a sign-in page, 413, 502) | failed, reason 4 |

The server may answer and close before it has read the whole body. Writing then
fails with an I/O error; try to read the answer, and report reason 5 when there
is none.

**Time.** The token is good for 2 minutes from the first FETCH and for **one**
attempt: once the server has accepted the request the token is used up, whatever
happens next. The server gives up when it has got no request 60 seconds after
UPLOAD starts, or when no byte arrives for 90 seconds during the upload.

**When it fails** the phone reports it and does **not** try again by itself: the
token is used up, and the server goes on to the next recording. The admin sees
the reason and can choose the recording again, which starts from the first byte
with a new FETCH. Nothing is resumed in this version.

**Radio traffic comes first.** The upload is an ordinary TCP connection of its
own and uses neither the UDP socket nor the voice packets, so the server's audio
path is not involved. It does share the handset's network link, though, and on a
weak mobile connection it can take capacity from voice or a live body cam.
Therefore:

- run it on a background thread at background priority, reading at most 64 KB
  at a time;
- stop writing while the user transmits or hears radio traffic, and go on 1
  second after. Never pause for more than 55 seconds at a stretch: then write for
  at least 2 seconds before the next pause (the server and the proxy settings in
  section 2 break an upload off after 90 seconds or more without a byte). After 5
  seconds without a byte the page says that the upload is paused;
- when the user raises an emergency, break the upload off (reason 5);
- keep the device awake (and Wi-Fi, where that applies) during the upload, and
  let it go afterwards.

## 7. What the phone shows

- **The question**, over whatever is on the screen and with the same sound and
  vibration as a group invite: `<who> (<agency>) is requesting access to
  download the body cam videos on this handset.` with **Yes** and **No**, and
  `Access lasts <accessMinutes> minutes.` Show both names as plain text. Neither
  Yes nor No may be the action of a key the user could press by accident (PTT
  above all). Closing the question any other way counts as No.
- When answerSeconds are over, take it away.
- **While the access is open**, a sign the user can always find, for example a
  notification: `Video access is open until <time>`, with **End access**. While
  uploading: `Sending a video to the server`.
- **When it ends**: a short notice, `Video access has ended`.
- The phone never opens access without a Yes on its own screen, and no setting
  or handset profile answers for the user.

## 8. Timers and special cases

| What | Time |
|---|---|
| ASK repeated until "shown" | every 5 s |
| The question stands | 2 min |
| Between two questions to one handset | 30 s |
| ANSWER 1 to 3, END, CHECK sent by the phone until STATE (or ASK) | 5 times in all, 2 s apart |
| UPLOAD failed sent by the phone | 3 times in all, 2 s apart |
| The access | 60 min from the Yes |
| The handset signed out: the access ends after | 5 min |
| LIST sent until every page is here | 8 times in all, 3 s apart |
| FETCH sent until UPLOAD | 10 times in all, 3 s apart |
| From UPLOAD starts to the request | 60 s |
| The token | 2 min from the first FETCH, one request |
| No byte for | 90 s: broken off |
| One upload at most | 4 h |

- **A reconnect** (a new network, a new sign-in with the same phone key): keep
  everything and send CHECK. A running upload goes on or fails by itself.
- **The app restarted**: it has forgotten the access. The server does not know,
  and still sends LIST and FETCH. Answer a packet with an unknown access number
  (LIST, FETCH) with **END** for that number: the access is over, and an admin has
  to ask again. Nothing is opened without the user knowing.
- **Log Out, or MeshRelay stopped on the phone**: send END first. It is sent once
  and may be lost; the server then ends the access after 5 minutes.
- **STATE open was lost**: a LIST for an access the user said Yes to means that it
  is open too. Count accessMinutes until a STATE gives the exact time.
- **The server restarted**: it knows no access. CHECK is answered with STATE
  over, reason 0.
- **The time**: the phone counts secondsLeft itself, on a clock that does not
  jump, and closes the access then, also when no STATE arrives.
- **Two handsets on one login**: an access is bound to the phone key it was
  answered with. Two handsets signed in with the same login and the same
  password (no QR code or setup invite) can't be told apart; give each its own
  login.

## 9. Security

- The server only ever names ids the phone listed in this access. The phone must
  still refuse (reason 1) an id it did not list, and never use an id as a path.
- The access number, list numbers and order numbers are random, and the packets
  come over the authenticated session; the upload is let in by the token alone:
  32 random bytes, kept on the server only until used, never logged.
- The server treats names from the phone as text: escaped on the page, and
  reduced to `A-Z a-z 0-9 . _ -` for the download's file name. Files are served
  as a download (`attachment`, `application/octet-stream`, `nosniff`), never
  shown in the browser, and never looked into.
- Another agency's admin gets "no such handset" and "not here any more", the
  same as for something that does not exist.

## 10. The dashboard's API

All under `/api/my-agency/handsets/video`, for super admins and agency admins,
with the dashboard's usual session and cross-site rules. An agency admin's
`agency_id` and `agency` are ignored: it is always their own agency.

| Request | Body | |
|---|---|---|
| `GET ?login=&agency=` | | the state, below |
| `POST /request` | `{agency_id, login}` | ask the handset |
| `POST /end` | `{agency_id, login}` | end the access, or withdraw the question |
| `POST /list` | `{agency_id, login}` | read the list again |
| `POST /fetch` | `{agency_id, login, files: [id]}` | get these recordings |
| `POST /remove` | `{agency_id, login, item}` | cancel an upload, or delete the server's copy |
| `GET /file/{item}` | | download a finished one |

Each POST answers with the state too. Errors are `{"error": "..."}`: 404 no such
handset; 409 not now, with the reason; 429 asked less than 30 seconds ago.

```json
{"agency_id":"fire","login":"unit12","callsign":"UNIT12","online":true,"net":"wifi",
 "state":"open","shown":true,"by":"jdoe","seconds":3421,"list":"ready",
 "files":[{"id":"r12","name":"UNIT12_20261229_101500.mp4","start":"2026-12-29T15:15:00Z","duration":1830,"size":912345678}],
 "items":[{"item":"0f3c...","file":"r12","name":"UNIT12_20261229_101500.mp4","size":912345678,
           "state":"uploading","got":104857600,"by":"jdoe"}],
 "file_max":2147483648}
```

`state` is empty, `asking` or `open`; `last` says how the last one ended; `why`
says why the handset can't be asked now; `list` is empty, `loading`, `ready` or
`failed`; an item's `state` is `queued`, `asked`, `uploading`, `ready` or
`failed` (with `why`). `why` on a `queued` or `uploading` one says what it waits for. `GET /api/my-agency/handsets` carries a short `"video"`
(`state`, `items`, `why`) for each handset.
