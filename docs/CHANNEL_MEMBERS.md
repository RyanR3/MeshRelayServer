# Who is on a channel (CHANNEL_MEMBERS, 0x4B and 0x4C)

This document specifies, for client implementers, how a phone asks the server
which units are on one of its channels right now: which are tuned to it, and
which have it on always-listen. It is meant for a "Who's on this channel" item
in a channel's menu.

The server code is `channel_members.go`. The packets in
`testdata/channel_members_vectors.json` are made by the server's own code and
checked by its tests; a client should decode every one of them as described
there.

CHANNEL_COUNTS (docs/CHANNEL_COUNTS.md) says how many people would hear the
phone on each channel and is kept up to date by the server. This pair answers
with names, for one channel, only when asked. The server never sends 0x4C on
its own, so it never wakes a phone in low-power mode.

Every integer is big-endian. Over a secure session (docs/SECURE_PROTOCOL.md)
both packets travel inside the secure wrapper like every other packet; the
layouts below are the inner bytes. A string is a u16 length in bytes followed
by that many bytes of UTF-8.

## 1. CHANNEL_MEMBERS_REQUEST (0x4B), phone to server

| Field | Type | Notes |
|---|---|---|
| type | u8 | 0x4B |
| version | u8 | 1 |
| requestId | u16 | chosen by the phone; the answer carries it back. Use a new one for each request, retries included |
| channel | i32 | wire channel number |

Always 8 bytes. The server ignores a request with another version, a shorter
one, and one from an address that is not signed in. It ignores bytes after
these fields.

## 2. CHANNEL_MEMBERS (0x4C), server to phone

One answer is 1 to 8 pages, each a packet of at most 1,100 bytes. Nearly every
answer is one page.

| Offset | Field | Type | Notes |
|---|---|---|---|
| 0 | type | u8 | 0x4C |
| 1 | version | u8 | 1 |
| 2 | requestId | u16 | from the request |
| 4 | channel | i32 | from the request |
| 8 | status | u8 | 0 OK; 1 NOT AVAILABLE: not a channel this phone can ask about (section 4). Treat any other value as 1 |
| 9 | chFlags | u8 | as in CHANNEL_COUNTS: bit 0 (0x01) RADIO, an LMR radio or a Zello channel would carry this phone's talk; bit 1 (0x02) CONSOLE, a dispatch console hears the channel. Ignore other bits |
| 10 | tunedTotal | u16 | units tuned to the channel, over all pages. Saturates at 65535 |
| 12 | listeningTotal | u16 | units always-listening to it and not tuned to it, over all pages. Saturates at 65535 |
| 14 | pageIndex | u8 | from 0 |
| 15 | pageCount | u8 | 1 to 8, the same on every page |
| 16 | nTuned | u16 | names that follow |
| 18 | tuned | nTuned x string | |
| | nListening | u16 | names that follow |
| | listening | nListening x string | |

Bytes after the last list are ignored (room for later fields). Status, flags
and totals are the same on every page.

The names run on from page to page: all the tuned units first, then the
listening ones. Append each page's lists to the ones before it, in pageIndex
order.

**A very busy channel.** Eight pages hold several hundred units (about 300 with
long names, 800 with short callsigns). If there are more,
the lists stop there. When the phone has every page and fewer names than
`tunedTotal` or `listeningTotal`, show the rest as a number ("and 120 more").

With status 1 the flags and totals are 0 and both lists are empty.

## 3. The names

* A unit of the phone's own agency is its callsign. A unit of another agency is
  `callsign (Agency name)`, the label the roster uses (docs/ROSTER.md).
* In each list the own agency's units come first, then the others, each part
  sorted by its bytes.
* The phone itself is never in a list.
* A unit that is tuned to the channel and also always-listens to it is listed
  once, under tuned.
* On an ad-hoc group's channel, only members are listed, and only those that hear
  the group: tuned to it, or with it on their always-listen list. A member that
  is neither hears nothing of the group and is not listed. This answer does not
  say that there are such members; docs/GROUP_MEMBERS.md lists everyone in the
  group.
* Radio gateways and dispatch consoles are not named. RADIO and CONSOLE stand
  for them.
* Two agencies may have the same name, so the same label can appear twice.
* Names are text typed by users. Show them as plain text.

## 4. Who is listed, and who may ask

**Listed:** exactly the units that would hear this phone if it talked on the
channel now, by the rule of CHANNEL_COUNTS section 4. That is the relay's own
rule: the phone's agency, the agencies the channel is shared or linked with,
nobody else, and never a disabled account or an expired guest. As with the
counts, the lists do not depend on whether the phone may talk there: on a
listen-only channel they still say who is listening.

`tunedTotal + listeningTotal` is therefore the channel's current count. The
number the phone shows from CHANNEL_COUNTS can differ for a few seconds, since a
count that falls is held back. Show the lists as they are.

**May ask:** a phone gets an answer for a channel it has:

* its agency's talkgroups (one past the agency's channel count only while the
  phone is tuned or always-listening to it; only its own agency is ever there);
* its agency's active mutual-aid channels;
* LMR bridge channels (not paused), Zello channels and shared channels that
  reach its agency. A shared channel need not be tuned or always-listened to,
  although CHANNEL_COUNTS gives no number for it until it is;
* ad-hoc groups it is a member of. Only members are listed.

Otherwise, being tuned to a number or having it on the always-listen list gives
no right to ask about it. An LMR gateway login may ask about its own bridge channel only.

Everything else is answered with status 1: a channel that does not exist, one
that belongs to other agencies, a private group the phone is not in, and the
EMERGENCY channel (99). These answers are the same byte for byte apart from the
requestId and the channel, so they do not tell whether the channel exists.

## 5. Timing, limits and older servers

* The server answers a phone **at most once a second**. A request that comes
  sooner is answered when the second is over. If several come, only the newest
  is answered.
* The answers count against the phone's budget for large replies, which it
  shares with requested rosters. A phone used by hand never reaches it; past it,
  answers come late.
* The server has no flag for this feature, and the phone declares nothing. A
  server from before it ignores 0x4B and **never answers**.

What a client should do:

1. Send the request when the user opens the view, and show that it is loading.
2. Accept a page only if its requestId is the one of the newest request. Ignore
   every other 0x4C, and any that is malformed or of another version.
3. If the answer is not complete after 3 seconds, send the request once more
   with a new requestId and drop the pages so far.
4. If that is not complete after 3 more seconds, stop and say that there was no
   answer and that the server may be too old for this. Do not disconnect:
   silence here says nothing about the connection.
5. Once a server has answered (either status), it is known to support the
   feature for the rest of the session.
6. The lists are a snapshot. While the view is open, ask again when the user
   refreshes, or every 10 seconds at most. Do not ask while the view is closed.

## 6. Privacy

Without this pair a phone learns the names of units in other agencies only from
a mutual-aid roster, on an LMR bridge that lists both agencies, or when they
talk. This answer also names the units of
other agencies that are **silently** on a shared channel, an LMR bridge or a
Zello channel, including one shared with every agency. It goes only to phones
of agencies that have the same channel, one channel at a time, and it does not
merge rosters: a unit that is not on the channel is never named.

Invited guests and guest events get the answer like any phone, for the channels
they have.

## 7. Examples

Request 1 for talkgroup 5:

```
4b 01 00 01 00 00 00 05
```

The answer: ALPHA tuned, BRAVO always-listening, a console hears the channel:

```
4c 01 00 01 00 00 00 05 00 02 00 01 00 01 00 01
00 01 00 05 41 4c 50 48 41
00 01 00 05 42 52 41 56 4f
```

Request 2 for channel 60, which this phone does not have:

```
4c 01 00 02 00 00 00 3c 01 00 00 00 00 00 00 01
00 00 00 00
```
