# The dispatch console inside another web app

A web app of your own, for example a map with a MeshRelay panel, can use the
dispatch console of the person who is signed in to the MeshRelay dashboard in
the same browser. This is **off** until the app's address is listed, and is
experimental.

In this document the dashboard is `https://meshrelay.example.org` and the other
app is `https://map.example.org`.

## 1. What listing an address means

**The listed app, and every script and plugin that runs in it, can act as the
signed-in dispatcher.** It can talk and listen on every channel that person can,
send messages, set unit statuses, watch body cams, list and play the recordings
that person can play on the Command page, and read the live radio log, positions
and messages that the console gets. It needs no click in MeshRelay for that, only
that the person opens the app while signed in to the dashboard.

So list only an address that **you** control, and only if you trust everything
that is installed in that app. A security hole in that app is then a hole in
your dispatch console. Whoever controls the host name (its DNS, its server)
controls the console too.

The app does not get the session cookie itself, and can't use the dashboard:
users, settings and bridges stay closed to it, and it can't delete a recording
or change how long they are kept.

## 2. Setting

In `config.json`:

```json
"console_origins": ["https://map.example.org"]
```

or in the environment, which is used instead of the file when it is set:

```
MESHRELAY_CONSOLE_ORIGINS=https://map.example.org,https://map2.example.org
```

- Exact addresses: scheme, host and port. No path, no `/` at the end, no `*`.
- `https` only. `http` is taken for `localhost`, `127.0.0.1` and `[::1]`.
- At most 8. An entry that is not right is ignored, with a warning in the log.
- Restart the server after a change. The list is logged at the start.
- It can't be changed from the dashboard, and the environment's list is never
  written to `config.json`.

The app must be on the **same site** as the dashboard: a sibling name under the
same registered domain (`map.example.org` and `meshrelay.example.org`), both on
HTTPS. The session cookie is `SameSite=Strict`, so from any other site the
browser does not send it and the person is never signed in there.

If the other app sends a `Content-Security-Policy`, its `connect-src` must allow
`https://meshrelay.example.org` and `wss://meshrelay.example.org`. The
microphone is asked for, and allowed, for the app's own address.

A **reverse proxy in front of MeshRelay** must let the app's requests through as it
does the dashboard's own: the paths of the next section, WebSockets included, with
the `Origin` header unchanged. It must not add CORS headers of its own. If it asks for
single sign-on, the person signs in there too, in the window of section 4.

## 3. What is opened, and what is not

For a listed origin only:

| What | Opened |
|---|---|
| `GET /api/console/whoami` | The app may read the answer (CORS with credentials), the 401 too |
| `OPTIONS /api/console/whoami` | Preflight: `GET`, no request headers |
| `/ws/dispatch` | The WebSocket is accepted from this origin |
| `GET /api/dispatch/bodycam` | The app may read the answer, refusals too; `OPTIONS` as above |
| `/api/dispatch/bodycam/stream` | The WebSocket with a body cam's video is accepted from this origin |
| `GET /api/recordings` | The app may read the answer, refusals too; `OPTIONS` as above |
| `GET /api/recordings/{id}/audio` | The same, with `Accept-Ranges`, `Content-Length` and `Content-Range`; `OPTIONS` also allows the header `Range` |

- Every check stays: a valid session, a role that may use the console, a forced
  password change, the number of sockets, the pace of commands.
- **No request that changes something is opened.** `POST`, `PUT`, `PATCH` and
  `DELETE` from another origin are refused as before, listed or not. The console
  does everything over its socket, and watching a body cam only reads.
- **Recordings: what the person gets on the Command page, no more.** The same rule
  decides for both which are listed and played. Another agency's recording is
  answered like one that doesn't exist (404).
- **A stream's login stays here.** The Command page can copy a stream's address
  with its login, and gets the login to play by WebRTC when the agency has set a
  viewer address. Another web app gets neither: MeshRelay always relays the video
  to it, and the addresses it is given have XX for the password.
- The dashboard's own socket (`/ws`) and the guest socket stay closed.
- For an origin that is not listed nothing changes: no CORS headers, and the
  socket is refused with 403.

**Why this is no cross-site request forgery hole.** Such an attack needs a page
the operator did not choose to act with the person's cookie. The browser itself
writes the `Origin` header, and scripts can't change it; it is compared with the
list as a whole, never by a part of the name. `whoami` changes nothing, except
that it counts as activity of the session. The body cam's address and stream change
nothing either: the address is answered in full only to a page that may read it, and
the stream, which makes the server read from the media server while someone watches,
is refused to an origin that is not listed. The recordings' list and audio are
only read as well. The console's socket is the one thing
that can act, and only listed origins get it. A client that is not a browser can send any
`Origin`, but it has no session cookie of a dispatcher.

## 4. For the app's developer

### Who is signed in

```js
const r = await fetch('https://meshrelay.example.org/api/console/whoami',
                      { credentials: 'include', cache: 'no-store' });
```

Send no headers of your own: that would cause a preflight, which carries no
cookies, so a sign-on proxy in front refuses it.

`200`:

```json
{"signed_in":true,"username":"desk1","agency":"fire","role":"dispatch","console_allowed":true,"version":"vX.Y.Z"}
```

`role` is `dispatch`, `agency_admin` or `super_admin`; `agency` is `""` for a
super admin. When `console_allowed` is false, `why` says why.

`401`:

```json
{"error":"not signed in","signed_in":false}
```

If `fetch` throws instead, the answer could not be read: the origin is not
listed, or a sign-on proxy in front of MeshRelay sent the request to its own
sign-in page. The browser does not say which. In both cases offer the sign-in of
the next section first.

### Signing in

MeshRelay's session starts only with a visit to MeshRelay itself. From a click,
open a window (not a frame, frames are refused):

```js
window.open('https://meshrelay.example.org/api/oidc/login?next=/console-signed-in', 'meshrelay-signin', 'width=520,height=700');
```

- `/api/oidc/login` starts single sign-on. If the person is signed in to the
  identity provider already, it goes through without a question.
- Without single sign-on, open `/login.html?next=/console-signed-in`.
- `/console-signed-in` is a page that says "You are signed in to MeshRelay. You
  can close this window." and tries to close it. It opens no console. If a
  password change is due, it says that and stays open. Someone who is signed in
  already gets it at once.
- `next` can only be that page, `/command` or `/` (the dashboard); anything else
  counts as `/`. It can't lead back to your app, and the window does not report
  back. A browser may refuse to close it, for example after a sign-on page
  that cuts the tie to its opener.
- So ask `whoami` every 2 seconds or so until it answers 200, then connect. Try
  `close()` on the window yourself too.

### The socket

`wss://meshrelay.example.org/ws/dispatch`, with
`?session_agency=<agency of whoami>` for an `agency_admin` (it is refused if the
person has switched agency since). Set `binaryType = 'arraybuffer'`.

The server speaks first; nothing has to be sent to get this, in this order:

1. `{"type":"update","data":{"clients":[...],"agencies":[...],"channels":[...],"tak_units":[...]}}`,
   repeated every 2 seconds. Lists may be `null`.
2. `{"type":"messages","list":[...]}`: the message history, or `null`.
3. One `{"type":"emergency",...}` for each emergency that is on.

A client that sends nothing is on channel 0 of its agency: it hears that channel
and is counted as a console there. A super admin's is on no channel, hears only
the EMERGENCY channels, and can't talk until it has picked a channel of an agency.

`{"type":"closed","reason":...}` comes before the server closes the socket:
`superseded` (your app was opened a second time with this
account: do **not** reconnect by yourself, or the two throw each other out for
ever), `session` (sign in again) or `switched`
(another agency: ask `whoami` again). A socket that is refused gives a browser
only a close event with code 1006, so ask `whoami` before connecting.

Everything on the socket: [CONSOLE_PROTOCOL.md](CONSOLE_PROTOCOL.md).

### Body cams

The requests are in [CONSOLE_PROTOCOL.md](CONSOLE_PROTOCOL.md), section 9. What has to
be right around them:

- **The app's `Content-Security-Policy`**: `connect-src` as for the console
  (`https://meshrelay.example.org` and `wss://meshrelay.example.org`), and
  `media-src blob:`, as the video is played from a `blob:` address. No entry for the
  media server.
- **A reverse proxy in front of MeshRelay** must pass WebSockets on
  `/api/dispatch/bodycam/stream` as it does on `/ws/dispatch`, without buffering.
- **The media server** needs no CORS setting. MeshRelay must be able to
  reach its RTSP port (8554, or the agency's read port) and read with the
  handset's login, **also when the agency has set a viewer address**: the Command
  page then plays by WebRTC, this app still through MeshRelay. If only WebRTC is
  reachable, the app shows "Could not reach the media server".
- The video passes through MeshRelay: one stream in per unit watched, one out per
  viewer.

### Recordings

The requests and the audio format are in [CONSOLE_PROTOCOL.md](CONSOLE_PROTOCOL.md),
section 10. `connect-src https://meshrelay.example.org` is enough: the audio is
fetched and decoded by the app, not played by an `<audio>` element.

## 5. Beside the Command page

An account can have **two consoles open at the same time: one on MeshRelay's own
Command page and one in another web app** (of all listed apps together). In each
of the two places the newest wins; they don't close each other.

- Each has its own channel, monitored channels, kept shared channels and unit to
  talk to.
- **On the air there is one of them, the newest press.** Units know both by the
  same name, and phones mix up two voices under one name. The other one is told
  "Interrupted by your other console".
- Neither hears the other: a console never plays its own operator. If both are on
  the same channel, both play the same units; mute one.
- A unit's direct reply goes to the console that picked or talked to that unit
  last, and to both if neither did.
- Emergencies, messages, statuses and the radio log go to both. An
  emergency is acknowledged in each by itself.
- Lists, messages and the units name the operator, not which of
  the two it was. The activity log says "(in another web app)" on connecting.
- The number of commands a second counts for both together.
