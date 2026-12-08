# Web browser guests

A guest event can let people in from a phone's web browser, with no app and
no account. A guest scans a QR code, the page opens in the browser, they type
a name and can then listen, push to talk and share their location on the
channels the event offers. Nothing else: no texts, no emergency button, no
direct talk, no history, no other channel. The server code is
`web_guest.go`; `web_guest_test.go` and the headless page check
(`webtest/headless/run-guest.sh`) test it.

Nothing changes until an admin creates an event with web browser guests.

## Creating the event

Dashboard > Guest Events > **+ Create Event** (agency admins for their own
agency, super admins for any agency). The window has two tick boxes:

- **App guests (QR for the MeshRelay app)**: the guest event as before (a
  temporary agency, its own channel, agencies patched in).
- **Web browser guests (no app)**: a page link and QR code for browsers.
  Choose the channels the guests get:
  - with app guests ticked too, the channel the event creates is offered
    first (and ticked). With only that channel, the web guests join the
    event's temporary agency beside the app guests and share its floor.
  - the agency's own talk groups, mutual-aid, radio (LMR) and Zello channels
    can be ticked as well, or alone for a web-only event. A super admin
    first picks the agency whose channels are offered. Ad-hoc, direct and
    group channels and the EMERGENCY channel are never offered.

**Auto-expire** works as for app events (2 hours to 1 week, or never). The
event counts against the agency's guest event limit
(`guest_events_per_agency`).

After **Create Event** the dashboard shows the QR code, the page link
(`https://<host>/guest#<code>`), the channels and the expiry, with **Copy
link**. An event with both kinds of guest has a button to switch between the
app QR and the web QR. The QR buttons in the Guest Events table show them
again later.

The link is built from the address the dashboard is open at. Open the
dashboard at the address guests' phones can reach (the public HTTPS name, not
`localhost` or an address on the server's own network) before creating the
event or showing its QR.

## What a guest can do

1. Scan the QR code with the phone camera and open the page.
2. Type a name (1 to 32 characters) and press **Join**. Others see it with
   " (Guest)" after it, for example `Sam (Guest)`. A name that is already a
   unit, an account or a dispatcher's or admin's login of the agencies on the
   event's channels, or looks like one, is refused, as are names the callsign
   rules refuse.
3. Pick one of the event's channels, hold the button to talk, and turn on
   **Share my location** if wanted. The page shows who is talking.

Web guests are units like phones: they are on the channel's member list,
appear in the roster and on the dispatch console map, take the floor like a
phone (busy channel rules included), and their position goes into TAK when
the agency sends MeshRelay positions to TAK (docs/TAK_POSITIONS.md). On a
radio (LMR) or Zello channel they are guests for the bridge rules: the
channel's guest setting decides whether they may key the radio.

If the connection drops while the page is open, the page joins again by
itself.

## Ending it

Deleting the event, or its expiry, ends the app guests and the web guests
together: each page is told the event has ended and the guests leave their
channels at once. The link then stops working.

## Limits

- 50 web guests at once per event, and at most 20 channels per event.
- Guests behind one address: as for app guest events, once an event is 90%
  full an address holding half of it gets no more
  (`max_guest_event_sessions_per_address` sets a hard cap per address
  instead).
- 10 wrong links from one address in 15 minutes lock that address out of the
  guest page for 15 minutes. At most 8 connections from one address may be
  waiting to join.
- Audio and commands are size and rate limited per guest; a position is
  taken at most once a second.
- Web guests count against `max_clients`.

The page code works only on `/ws/guest`. It is not an enrolment token, a
password or a dashboard login, and it is in the part of the link after `#`,
which the browser never sends to a server or proxy.

## Phones and browsers

The page needs HTTPS (browsers allow the microphone and location only on
HTTPS pages) with a certificate the guests' phones trust; behind a reverse
proxy, the proxy must allow WebSocket upgrades (README, "Behind a reverse
proxy"). It also needs the browser's Opus audio support for web pages:

- Android: a current Chrome works.
- iPhone: needs iOS 26 or later (Safari 26). This is not yet confirmed on an
  iPhone.

A browser without that support is told so on the page. One that can only
play or only send audio is told which, and can still listen or talk.

## Downgrading

A server older than this release does not know web events. Delete events
with web browser guests before going back to an older version.
