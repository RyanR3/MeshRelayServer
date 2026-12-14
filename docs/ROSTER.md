# Roster v2 (paged full lists + deltas) — wire specification, version 1

Authoritative for the server and every client. Do not change numbers or layouts; if something here is impossible, stop and report instead of improvising.

All integers big-endian. Names are UTF-8, `u16 length | bytes`, exactly the strings the old roster packet (0x11) carries (own-agency units bare; partner-agency units as `callsign (Agency name)`). All packets travel inside the encrypted session like every other packet.

## Negotiation
- Client capability: heartbeat flag bit **0x20** (`HeartbeatFlagRoster2`). A client that sets it understands packets 0x47 and sends 0x48. The server echoes heartbeat flags as it does today.
- A client WITHOUT the flag keeps getting the old packet 0x11 exactly as before (one datagram, whole list) — unchanged.
- A client WITH the flag never gets 0x11; it gets only 0x47.
- A new client talking to an OLD server (which never sends 0x47) must keep handling 0x11 as today.

## Server -> client: packet 0x47 ROSTER2
```
0x47 | u8 ver=1 | u8 kind | u32 gen | body
```
`gen` is the roster generation of the RECIPIENT's roster view (per agency view on the server); it increases by 1 on every change to that view and never repeats within a server run. On server restart generations restart; the client treats any FULL as authoritative regardless of its number.

### kind 0 = FULL page
```
u16 pageIndex (0-based) | u16 pageCount (>=1) | u16 n | n x name
```
- A full list is split into pages; every page of one list carries the same `gen` and `pageCount`. Each 0x47 packet is at most **1100 bytes** before sealing (so it never fragments). An empty roster is one page with n = 0.
- The client collects pages for one `gen`; when it has all `pageCount` pages it REPLACES its roster with the union and sets its generation to `gen`. Pages for an older gen than one being collected are ignored; a page for a newer gen discards the partial collection and starts over. If a collection is not complete 5 s after its first page, the client discards it and sends a request (below).
- Sent: after sign-in/JOIN completes for a v2 client, in answer to a request, and when the server decides a delta would be larger than a full list.

### kind 1 = DELTA
```
u32 baseGen | u16 nAdd | nAdd x name | u16 nRemove | nRemove x name
```
- Applies only if the client's current generation == `baseGen`; then add/remove and set generation = `gen`. (`gen` may be more than baseGen + 1 when the server coalesced several changes.)
- If the client's generation != `baseGen` (missed a packet) or it has no roster yet: ignore the delta and send a request.
- A delta packet is also at most 1100 bytes; a change too big for one packet is sent as a FULL instead.
- The server coalesces changes: at most one delta per second per agency view.

### kind 2 = DIGEST
```
u16 count
```
- "At generation `gen` your roster has `count` names." Sent to v2 clients as the periodic safety net in place of the old 10 s full refresh: every 60 s to normal clients; to low-power clients only piggybacked on a packet the server is sending anyway, and at least every 5 minutes.
- If the client's generation != `gen` or its count != `count`: send a request. Otherwise nothing.
- Receiving ANY 0x47 (or any packet from the server on this session) counts as "server alive" for presence purposes; a v2 client must NOT expire roster entries just because no full list arrived (the old 30 s expiry rule applies only when talking to an old server via 0x11).

## Client -> server: packet 0x48 ROSTER2_REQUEST
```
0x48 | u8 ver=1 | u32 haveGen (0 if none)
```
- Asks for a FULL list. The server answers with FULL pages of the current generation, at most once per 5 s per client (extra requests inside the window are answered once when the window ends, not dropped). The client waits at least 5 s before repeating a request, backing off to 30 s.

## Unknown kinds / versions
A client ignores a 0x47 whose `ver` != 1 or whose `kind` it does not know. A server ignores a 0x48 whose `ver` != 1.

## Client behaviour summary
1. Set heartbeat flag 0x20 from the first heartbeat of a session.
2. On the first 0x47 of a session, stop applying the old expiry rule.
3. Maintain `generation` and the name set; expose it to the UI exactly as the old roster did (contacts, call targets, group builder, presence).
4. On disconnect / new sign-in: clear `generation` (roster shown as last known until the new FULL arrives, as today).
5. Never crash on malformed packets: bound every count by the remaining bytes; cap the roster at 20,000 names.

---

## Malformed packets (clarification)

A client ignores any 0x47 it cannot parse completely (counts bounded by the remaining bytes). A **truncated or otherwise unparseable DELTA** is treated like a DELTA the client cannot apply: ignore it **and send a request** (0x48), within the usual request back-off. A malformed FULL page or DIGEST is only ignored (a missing page is caught by the 5 s collection timeout, a lost digest by the next one). The vectors `truncated_delta`, `truncated_full`, `truncated_digest` show the three cases.

## Test vectors

`testdata/roster2_vectors.json` holds named packets made by the server's own serializer (hex of the plaintext 0x47 / 0x48), what they decode to, the receiving client's state before, and what it must do (including the packets it must ignore). `go test -run TestRoster2Vectors` checks that the server still produces and parses them.

## How this server implements it (informative)

- One view per agency: the agency's online units and those of every agency linked to it by an active mutual-aid link (labelled), never dispatch consoles or radio gateways (the login of an LMR bridge: it is reached on its channel only, so it is not listed as a unit; its name stays reserved). A login that becomes or stops being a gateway while online is removed or added like a leave or join. FULL pages list the names in alphabetical order.
- The view's generation counts every change the server sees. A FULL is always of the view as it is when sent: the same names a 0x11 sent at that moment would carry, the receiving unit itself included (unless it is a radio gateway). DELTAs publish the view at most once a second; a client that was sent a FULL of a state not yet published is brought on by the next publish with a DELTA from its own generation (or nothing, when its FULL was already of that state). DIGEST describes the published state.
- A pending change too big for one 1100-byte DELTA is published in parts, one DELTA per window: first the departures, then the arrivals that fit; the rest stays pending for the next window. Each part is a real generation (a set the client can hold), so clients never need a FULL for it. (Sending the change as FULL pages to every client of the view, which the rule "a change too big for one packet is sent as a FULL" allows, cost about 46 pages per client per second in a 5,000-unit agency under 1% churn.) FULL pages go to everyone only when the whole list is one page and smaller than the DELTA.
- A join, leave or link change refreshes the agency's view and the views of the agencies linked to it; the 10 s tick refreshes every view (time-outs).
- FULL is sent on the first heartbeat of a session that carries flag 0x20, and in answer to 0x48 (once per 5 s per client; a request inside the window is answered when it ends). A new sign-in clears the client's v2 state until its next flagged heartbeat.
- DIGEST: every 60 s to normal clients; to low-power clients on the keepalive ping or heartbeat answer the server sends anyway (at most once a minute) and at least every 5 minutes.
- Old clients (no flag) still get 0x11, but never one that cannot be sent: past what one datagram carries once sealed (65,507 bytes on Linux, 9,216 on macOS), the list is cut to the longest prefix (own agency first, alphabetical), and the server logs that once per agency per 10 minutes. The first join or leave in an agency sends 0x11 at once; further changes within that second are sent together when it ends (old clients end with the same list, at most a second later).
- Roster v2 clients are not sent other units' relayed heartbeats (they take presence from the roster).
- A unit's heartbeats are relayed to the others at most once a second (a phone sends one every 10 s); its own echo is sent for every heartbeat. Two sessions sending heartbeats for one callsign as fast as they could used to be copied tens of thousands of times a second.
