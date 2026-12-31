# Members of a group (GROUP_MEMBERS, 0x4D and 0x4E)

This document specifies, for client implementers, how the phone that made an
ad-hoc group invites more units to it while the group is on, takes units out of
it, and shows who is in it.

The server code is `group_members.go`. The packets in
`testdata/group_members_vectors.json` are made by the server's own code and
checked by its tests. A client should build every request and decode every
answer as described there.

A group is made with GROUP_CREATE_ADHOC (0x2A), which carries the first list of
units. Until now that was the only time an app could invite. An invite sent here
is the same packet (GROUP_INVITE, 0x28): the invited phone needs no change, and
the unit is in the group once its user accepts (0x29).

Every integer is big-endian. Both packets are accepted and sent only inside the
secure session (docs/SECURE_PROTOCOL.md); the layouts below are the inner bytes.
A string is a u16 length in bytes followed by that many bytes of UTF-8.

## 1. GROUP_MEMBERS_REQUEST (0x4D), phone to server

| Offset | Field | Type | Notes |
|---|---|---|---|
| 0 | type | u8 | 0x4D |
| 1 | version | u8 | 1 |
| 2 | requestId | u16 | chosen by the phone; the answer carries it back. A new one for each new request, the **same** one when repeating a request (section 5) |
| 4 | op | u8 | 0 LIST; 1 INVITE; 2 REMOVE |
| 5 | channel | i32 | the group's channel number |
| 9 | nNames | u8 | 0 to 50; 0 for LIST |
| 10 | names | nNames x string | units to invite or take out |

A name is written exactly as the roster shows it: the callsign for a unit of
the phone's own agency, `callsign (Agency name)` for a partner agency's
(docs/ROSTER.md). For REMOVE, send the name as the answer below lists it.

Keep a request under 1,000 bytes, so that it fits in one datagram. If more
units are picked, send several requests, each after the answer to the one
before. The server ignores a request of more than 4,096 bytes.

The server ignores (no answer) a request with another version, one that is
truncated or has more than 50 names, and one from an address that is not signed
in. It ignores bytes after the names.

## 2. GROUP_MEMBERS (0x4E), server to phone

One answer is 1 to 8 pages, each a packet of at most 1,100 bytes. Nearly every
answer is one page. The server never sends it on its own.

| Offset | Field | Type | Notes |
|---|---|---|---|
| 0 | type | u8 | 0x4E |
| 1 | version | u8 | 1 |
| 2 | requestId | u16 | from the request |
| 4 | op | u8 | from the request |
| 5 | channel | i32 | from the request |
| 9 | status | u8 | 0 OK; 1 NOT AVAILABLE; 2 NOT THE MAKER (section 3). Treat any other value as 1 |
| 10 | flags | u8 | bit 0 (0x01) MAKER: this phone made the group and may INVITE and REMOVE. Ignore other bits |
| 11 | unitsTotal | u16 | units in the list, over all pages |
| 13 | pageIndex | u8 | from 0 |
| 14 | pageCount | u8 | 1 to 8, the same on every page |
| 15 | nResults | u8 | the request's nNames, 0 for LIST |
| 16 | results | nResults x u8 | what became of each name, in the request's order |
| | nUnits | u16 | units that follow on this page |
| | units | nUnits x (u8 unitFlags, string name) | |

Everything up to and including the results is the same on every page (apart
from pageIndex). Append the units of each page to those before it, in pageIndex
order. With all pages and fewer units than `unitsTotal`, show the rest as a
number. Bytes after the units are ignored. With a status other than 0 there are
no results and no units.

**Results**

| Value | INVITE | REMOVE |
|---|---|---|
| 0 | invited: the invite was sent | taken out, or its invite withdrawn |
| 1 | a member already | |
| 2 | already asked less than 30 seconds ago, and has not answered | |
| 3 | not available: no such unit is signed in, or its agency is not linked with this one | not in the group |
| 4 | | made the group: it cannot be taken out |

Treat any other value as 3.

**unitFlags**

| Bit | Name | Meaning |
|---|---|---|
| 0x01 | MAKER | made the group |
| 0x02 | WAITING | invited, has not accepted. Sent to the maker's phone only |
| 0x04 | ONLINE | signed in to the server now |
| 0x08 | SELF | this phone |

Ignore other bits. The list is what the group looks like **after** the request:
the members first (the maker, then the phone's own agency, then partner
agencies, each part sorted), then the waiting ones in the same order.

This is not CHANNEL_MEMBERS (0x4C). That one names the units that would hear
this phone now; this one names everyone in the group, whether or not they are
tuned to it, listening to it or online.

## 3. Who may ask

* **LIST:** any member of the group. Only the maker is shown the waiting ones.
* **INVITE and REMOVE:** only the maker, that is the unit that made the group, by
  agency, callsign and login account. Another member gets status 2.
* Everyone else gets status 1: a unit that is not in the group (an invited one
  that has not accepted included), and any channel that is not a live group: one
  that has ended, a talkgroup, a mutual-aid channel, a number nothing is on.
  These answers do not tell which it is. Dispatch consoles get no answer.

The server also answers status 1 to an op it does not know.

## 4. What the requests do

**INVITE** sends GROUP_INVITE (0x28) to each unit that can be invited, as making
the group does: a phone signed in now, of the maker's agency or of one linked to
it by mutual aid. Radio gateways, dispatch consoles and browser guests cannot be
invited (result 3). Nothing changes for the other members.

A unit that has not answered can be asked again after 30 seconds (result 0, and
its phone shows the invite again). A unit that declined is no longer waiting,
and can be invited again.

**REMOVE** takes a member out. Its phone is told that the channel is gone
(CHANNEL_SWITCH, 0x0A, active 0), and it no longer hears the group or can talk in
it. It can come back only with a new invite. For a waiting unit the invite is
withdrawn: accepting it later does nothing. Its phone is not told. A name that
fits two units (two partner agencies of the same name) takes nobody out.

To end the whole group the maker sends GROUP_DISBAND (0x2B), as before. The same
packet from another member takes that member out of the group; when it was the
last member, the group ends. A member leaves in no other way: one that signs out,
loses its connection or is on another channel stays in the list, without the
ONLINE bit. A group has no time limit.

INVITE and REMOVE are written to the agency's activity log with the maker's
callsign, like the dashboard's.

## 5. Timing, limits and older servers

* The server carries out **6 requests at once, then one every 2 seconds**, per
  phone. One over that is dropped, not queued.
* A request sent again **with the same bytes**, requestId included, within a
  minute gets the same results without being carried out a second time, as long
  as no other INVITE or REMOVE came between. The unit list in it is the current
  one.
* The server has no flag for this feature, and the phone declares nothing. A
  server from before it ignores 0x4D and **never answers**.

What a client should do:

1. When the user opens the group's members (or its channel menu), send LIST and
   show that it is loading. Offer "Add members" and "Remove" only when the
   answer has the MAKER flag. Do not decide it from what the app remembers: the
   app may have restarted, or the callsign changed.
2. Send one request at a time. Accept a page only if its requestId and op are
   those of the request waiting for an answer. Ignore every other 0x4E, and any
   that is malformed or of another version.
3. If the answer is not complete after 3 seconds, send the same bytes once more.
   Pages received so far may be kept only if you drop them when a page arrives a
   second time; the simplest is to start over.
4. If that is not complete after 3 more seconds, stop and say that there was no
   answer and that the server may be too old for this. Do not disconnect:
   silence here says nothing about the connection. After INVITE or REMOVE, do
   not say that it failed: it may have been carried out.
5. Once a server has answered (any status), it is known to support the feature
   for the rest of the session. If it did not answer, hide "Add members" until
   the next sign-in, or let the user try again.
6. For "Add members", offer the units of the roster that are not in the list as
   members. Mark the waiting ones as invited.
7. After INVITE show, by name, the ones that were not invited and why (results 1
   to 3), and refresh the list from the same answer.
8. Status 1 after the group was shown means that it has ended or that this phone
   is no longer in it. Status 2: only the unit that made the group can change it.
9. While the list is open, ask again when the user refreshes, or every 10
   seconds at most, to see who has accepted. Do not ask while it is closed.
10. Show names as plain text. They are typed by users.

## 6. Examples

Request 1: who is in the group on channel 60?

```
4d 01 00 01 00 00 00 00 3c 00
```

The answer to its maker, ALPHA. BRAVO is in the group and offline:

```
4e 01 00 01 00 00 00 00 3c 00 01 00 02 00 01 00
00 02
0d 00 05 41 4c 50 48 41
00 00 05 42 52 41 56 4f
```

Request 2: invite CHARLIE and BRAVO:

```
4d 01 00 02 01 00 00 00 3c 02
00 07 43 48 41 52 4c 49 45
00 05 42 52 41 56 4f
```

The answer: CHARLIE was invited and is waiting, BRAVO is a member already:

```
4e 01 00 02 01 00 00 00 3c 00 01 00 03 00 01 02
00 01
00 03
0d 00 05 41 4c 50 48 41
00 00 05 42 52 41 56 4f
06 00 07 43 48 41 52 4c 49 45
```

The answer to request 3 (LIST) for a channel that is not a group this phone is
in:

```
4e 01 00 03 00 00 00 00 3d 01 00 00 00 00 01 00
00 00
```
