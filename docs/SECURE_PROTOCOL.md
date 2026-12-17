# MeshRelay secure protocol, version 1 (MRS1)

Client-to-server protocol on UDP 5000. It replaced the challenge-response
sign-in (`0x0D`/`0x0E`/`0x08`/`0x09`) and the plaintext packets after it,
which servers no longer accept (see "No fallback" below).

Reference implementation: `secure.go` (server) and the `secPhone` type in
`secure_test.go` (client). Check a new client against
`testdata/mrs1_vectors.json`.

## Primitives

| Use | Primitive |
|---|---|
| Key agreement | X25519 |
| Key derivation | HKDF-SHA256 (`Extract` salt = ASCII `MRS1`) |
| Hash / MAC | SHA-256 / HMAC-SHA256 |
| Packet encryption | AES-256-GCM, 12-byte nonce, 16-byte tag |
| Password stretching | PBKDF2-HMAC-SHA256, 100000 iterations, 32 bytes |

All integers are big-endian. `str` is a 2-byte length followed by UTF-8 bytes.
`|` is concatenation. Labels are ASCII with no terminator.

## Server identity

The server has a permanent X25519 key pair; `S` is its 32-byte public key.
A client pins `S`:

- from the enrollment QR (`"spk"`: 64 hex characters), or
- on its first successful sign-in to that server (after step 4 verifies).

A client that has a pinned `S` for a server MUST abort when the hello reply
carries a different `S`.

## Credential and verifier

`P` = lowercase hex SHA-256 of the credential string (password, device key or
QR token), as 64 ASCII bytes. The server does not store `P`, only `StoredKey`
and `ServerKey` (docs/CREDENTIALS.md).

```
salt           = SHA-256("MRS1-salt" | S | username)
SaltedPassword = PBKDF2(P, salt, 100000, 32)
ClientKey      = HMAC(SaltedPassword, "Client Key")
StoredKey      = SHA-256(ClientKey)
ServerKey      = HMAC(SaltedPassword, "Server Key")
```

`username` is the login account name exactly as typed. A client may cache
`ClientKey`, `StoredKey` and `ServerKey` for a (server, username, credential).

## Handshake

```
1. client -> server  0x40 | 0x01 | eC[32] | cNonce[16] | [cookie[16]]
2. server -> client  0x41 | 0x01 | slot[1] | eS[32] | S[32] | sNonce[16] | tag[32]
3. client -> server  0x42 | 0x01 | slot[1] | eC[32] | cNonce[16] | nonce[12] | ct
4. server -> client  0x43 | 0x01 | nonce[12] | ct
```

`eC`, `eS` are fresh X25519 public keys. `cNonce` is 16 random bytes.
The server may answer step 1 with `0x45 | 0x01 | cookie[16]` when it is
busy; the client repeats step 1 with the cookie appended.

After step 2 both sides compute:

```
th1   = SHA-256("MRS1-th1" | eC | cNonce | eS | S | sNonce)
prk   = HKDF-Extract(salt = "MRS1", ikm = X25519(e, e) | X25519(eC, S))
kC2S  = HKDF-Expand(prk, "MRS1 hs c2s" | th1, 32)
kS2C  = HKDF-Expand(prk, "MRS1 hs s2c" | th1, 32)
kTag  = HKDF-Expand(prk, "MRS1 hs tag" | th1, 32)
```

The client MUST check `tag == HMAC(kTag, th1)` (the server holds the private
key of `S`) and that `S` is the pinned key, before sending step 3.

Step 3 ciphertext: AES-256-GCM(kC2S, random `nonce`, aad = `th1`) over

```
str username | str agency | flags[1] | proof[32] | str client_name
authMessage = SHA-256("MRS1-auth" | th1 | username)
proof       = ClientKey XOR HMAC(StoredKey, authMessage)
```

`slot` is echoed from step 2. `flags` is reserved (0).

`client_name` says what the phone runs: `<kind> <version>`, lowercase kind,
one space (a `/` is also accepted), then dotted numbers (`android 4.4.0`,
`ios 1.2.0`, `meshpttd 1.5.0`); anything after the numbers is ignored. The
server takes the kind as the token before the first space or slash, so a
bare kind is fine where no version check applies: the ATAK plugin sends
`atak-plugin`, the bridges `pi-bridge` and `gateway-app`. At most 64
printable ASCII bytes. Only `android` and `ios` are ever checked against the
operator's optional minimum (`min_client_versions` in config.json, or
Settings > Server Capacity): an app below it is refused in step 4 with
`This server needs MeshRelay <version> or later. Update MeshRelay.`, after
its proof was checked; that refusal is not a failed sign-in (no lockout, a
QR code is not used up). An Android or iOS app that sends no version (iOS
apps released before 2026-12 send just `ios`) is refused only when the operator also
set `refuse_unversioned_clients`. Apps show the message as it is.

```
th3 = SHA-256("MRS1-th3" | th1 | nonce(step 3) | SHA-256(ct(step 3)))
```

Step 4 ciphertext: AES-256-GCM(kS2C, random `nonce`, aad = `th3`) over

```
status[1] | session[4] | serverSig[32] | str message
```

`status` 1 = signed in; anything else = refused (`message` says why,
`session` and `serverSig` are zero). On success the client MUST check
`serverSig == HMAC(ServerKey, authMessage)`; only then does it pin `S` on a
first contact. `message` is
`Authenticated[|domain=<d>][|devkey=<64 hex>][|login=<name>|agency=<id>][|callsign=<ABBR-NAME>]`.
`devkey` is a new device key after a QR sign-in: store it in place of the
token; it is the credential from then on. `login` and `agency` are the login
hint (docs/IDENTITY.md). `callsign` is the callsign the server offers a
directory-managed account (docs/DIRECTORY_SYNC.md, "Phone callsigns"): only
`A-Z`, `0-9` and one `-`, at most 32 characters; an app that knows it uses it
as its callsign before it JOINs. Unknown fields are ignored.

The server keeps no state before step 3. If step 4 is lost, the client
repeats step 3 unchanged and gets the same step 4 again, while the session
it made lives. A step 3 is never accepted twice: once its session was
replaced by another sign-in at that address or has ended, the same step 3
gets no answer for as long as it could still verify. A hello is good for 10
to 20 seconds.

## Session

```
kDataC2S = HKDF-Expand(prk, "MRS1 data c2s" | th3, 32)
kDataS2C = HKDF-Expand(prk, "MRS1 data s2c" | th3, 32)
```

Every packet in both directions:

```
0x44 | session[4] | counter[4] | AES-256-GCM(key, nonce, aad, inner)
nonce = 8 zero bytes | counter[4]
aad   = the 9 header bytes
inner = an ordinary MeshRelay packet (type byte first), unchanged
```

Each direction has its own key and its own counter, starting at 1 and
increasing by 1 per packet. The receiver accepts a counter once, within a
window of 64 below the highest seen.

Rules:

- After step 4 the client sends and accepts ONLY `0x44` packets for that
  server (and handshake packets when it signs in again). Plaintext packets
  from the server's address are forged: drop them.
- The server finds the session by `session`, not by address. A valid packet
  from a new address moves the session there; no new sign-in is needed
  (see "Session moves" below for the limits).
- JOIN, heartbeats, audio and everything else are sent as `inner`.
- A sign-out from the server is the usual `0x09 0x02 <message>`, inside the
  session.
- A session ends before either counter could wrap: at 2^31 packets in
  either direction the server drops the session without a message, and the
  phone signs in again when its liveness watchdog fires (as after any lost
  session). Future work: a rekey step, and a 64-bit counter in the 8 zero
  bytes of the nonce.

## Session moves

A phone that changes network keeps its session: the first valid packet from
the new address moves it, and replies go there at once. The server moves it
only when:

- the packet's counter is above every counter received before (a packet
  that was held back on the path and sent later from another address does
  not move the session; it is dropped);
- nobody else is signed in at the new address (another secure session);
- the session has moves left: 6 at once, then one more per 10 seconds.

When a move is refused the packet is still handled (it is the phone's own),
and answered at the address the session is at.

The address a session signed in from is its **home**: the phone proved it
receives there by answering the hello reply. A move back home, or back to
the address the session was at just before, is always allowed and gives
back the move spent on leaving (30 at once, then one a second), so packets
replayed from other addresses between the phone's own cannot use up its
moves, and a phone that flaps between two networks never runs out. The way
back to an address other than home is used up by taking it. Whoever
controls a session's packets can therefore move it about twice a second
after the first few dozen moves, not thousands of times; each move walks
only the client records of the session's agency. Away from home:

- for 40 seconds after leaving, every packet for the session is also sent
  home, so a phone whose packets were replayed from elsewhere keeps hearing
  everything until its own next packet brings the session back;
- every moved session has an allowance of its own, never shared with the
  other sessions of its login: large replies to requests (`0x11` roster,
  `0x47` full roster pages, `0x34` transcript history, `0x36` recording
  audio, `0x39` catalog pages, `0x3C`/`0x3E` channel images) come out of a
  credit that starts empty at each new address and grows by three times
  the bytes received from there plus 16 KB a second, up to 160 KB (above
  the full roster of a 5,000-unit agency), so a phone that stays at its new
  address gets its roster, history and recordings at normal speed within a
  few seconds and one forged packet buys nothing at once; everything else
  (audio, heartbeats, texts) has 16 KB a second, up to 32 KB saved (it
  starts empty at sign-in and fills at that rate), which
  covers two busy channels heard together (a 24 kbit/s stream is about
  5.5 KB a second with packet overhead). No holder of a shared login (a
  crew, a guest event) can reduce what another holder's moved phone
  receives, and any number of a login's phones behind one NAT that all
  rebound hear a busy channel completely;
- only small packets beyond a session's own allowance are counted per login
  account and destination address (an IPv4 address or an IPv6 /64):
  `away_bytes_per_destination`, default 256 KB a second after 512 KB at
  once, and per login account over all destinations,
  `away_bytes_per_account` (default 4 MB a second after 8 MB at once).
  These bound only what goes beyond the per-session allowances (several
  channels at once, very large text bursts). Past either, packets are not
  sent and the server logs one line a minute for that account (and
  address). Large replies beyond a session's credit are not sent either
  (one log line a minute per session); the app asks again.

A new sign-in from the new address lifts both limits.

The released apps give the server no faster proof of a new address: none
answers a challenge or echoes a value unique to its session, and the only
packet some of them answer by signing in again (an in-session sign-out,
`0x09 0x02`) makes the iOS app, the ATAK plugin and the Gateway app stop for
good. Android, iOS, the ATAK plugin and the Gateway app sign in again by
themselves when they see a network change; a move without a new sign-in is
mostly a NAT rebinding, or the Pi bridge and MeshPTT, which keep their
session.

A move carries the address's sign-in and the client records of the
session's own login account. Records of any other account at the old
address stay where they are.

What remains (needs a client change): path validation. The server would
send an encrypted challenge to the new address and move only when the phone
echoes it (as QUIC does). No released app answers such a challenge. Until
then, someone on the phone's path who sends the phone's packets from
another address before the phone's own arrive (or drops the phone's own)
can point the session's downlink there; the phone keeps receiving the
copies sent home for 40 seconds, and its own next packet brings the session
back. An account holder who can forge source addresses can still point its
own sessions at a third party's address. Each session parked there brings
its own allowance (16 KB a second of small packets, up to 32 KB saved but
starting empty at sign-in, so signing sessions out and in again brings no
fresh allowance, and up
to 16 KB a second of large replies plus three times what the forged
requests carry, 160 KB at most at once), and beyond those the login shares
the per-destination budget. So one login with N sessions parked on one
address can send it about N x 32 KB + 256 KB a second by default: with the
default 50 sessions per login (`max_sessions_per_account`) about 1.8 MB a
second (15 Mbit/s); with a guest event's 500 sessions
(`max_sessions_per_guest_event`) about 16 MB a second (130 Mbit/s). Over
all third parties together one login can send N x 32 KB + 4 MB a second.
Measured in-process with 49 sessions of one login parked on one address and
a talker at 400 KB a second: about 1.2 MB a second reach that address, and
about 1.0 to 1.1 MB a second when the sessions are signed out and in again
70 to 160 times a second (before the allowance started empty at sign-in,
that churn reached 3.3 to 6.3 MB a second). Each login counts separately. The sessions-per-account limits are what
bound this; lower them for logins that do not need many phones.

## No fallback

Servers from the release that removed the old sign-in (v4.15.0) speak
only this protocol. They do not answer the old challenge request (`0x0D`)
or auth request (`0x08`) and drop every plaintext packet from the network.
An app that still sends the old sign-in gets, at most, one failed auth reply
`0x09 | 0x00 | str "This server needs a newer MeshRelay app. Update
MeshRelay."`, and only when that reply is no larger than what it sent (an
auth request carrying a 64-character proof always is; a challenge request
rarely). Nothing is stored or counted for it.

Clients MUST NOT fall back to the old protocol: with no `0x41` or `0x45`
after their retries, a sign-in has failed (no answer), whatever the server.
A client that falls back lets anyone who can drop its hello push it onto a
sign-in that a passive observer can crack, and the server would refuse it
anyway.

Clients that sign in with this protocol and send nothing in plaintext
afterwards: MeshRelay for Android 3.16.4 and later (4.0.4 is the public
release), MeshRelay for iOS 1.0.1 build 5 and later, the ATAK plugin 1.2 and
later, MeshRelay Lite with an Android app of 4.0.4 or later, the Gateway app
1.5 and later, the Pi bridge built from 2026-11-22 on, and MeshPTT firmware
1.5.0 and later. Older ones must be updated (docs/UPGRADING-old-sign-in-removal.md).

## First contact

A phone that has no pinned `S` for a server (a password typed into a new
app, not a QR code) trusts the first `S` it sees. An attacker on the path at
that moment can answer the hello with its own key: the phone checks
`serverSig` and refuses to sign in, but it has already sent a proof the
attacker can test password guesses against offline (each guess costs the
100,000-round PBKDF2). With a copy of the server's `users.json` the attacker
could also produce `serverSig` for that account and be pinned instead of the
server. Enrolment by QR code avoids both: the QR carries `spk`, so the phone
pins the real `S` before it proves anything. Prefer QR enrolment, and give a
typed-password user the server's fingerprint (dashboard) to compare.

## Padding (forged-source protection)

UDP source addresses can be forged, so the server never sends an address
that has not signed in more bytes than it received, with one budgeted
exception: the hello reply (`0x41`, 115 bytes) to a 50-byte hello.

A short hello is answered in full within a budget per source address (an
IPv4 address or an IPv6 /64: 32 at once, then 2 per second) and for the
whole server (2000 at once, then 500 per second). Past the budget it gets
the 18-byte `0x45` cookie; a hello that returns the cookie has shown it
receives at that address and is always answered.

A hello padded to at least the size of its reply cannot amplify and is
always answered, so **new clients should pad**:
`0x40 | 0x01 | eC[32] | cNonce[16] | cookie-or-16-zero-bytes | zero bytes`,
115 bytes or more in total. Bytes 50-65 carry the cookie when the server sent
one, zeros otherwise. Servers up to 4.8.0 ignore the padding too.

Once every client pads, the budget for short hellos can be turned off and
the amplification factor is below 1 for every unauthenticated packet.

## Server load limits

Each hello the server answers and each step 3 it opens costs it a key
agreement. They come out of two separate budgets:

- **Proven**: a hello that returns a valid `0x45` cookie for its
  address:port (the sender receives there, so it is not a forged source),
  and the step 3 that follows it.
  - Server-wide: measured at start-up (the best of 12 short runs spread
    over some 100 ms, so other start-up work does not make it too low) and
    once more a minute later (the higher figure is kept), a third of the
    handshake workers' time, between 1,000 and 8,000 a second (four
    seconds' worth at once). The log says the figure.
  - One source address (an IPv4 address or an IPv6 /64): 2,500 at once,
    then 250 a second.
  - Key agreements from one address not followed by a completed sign-in:
    1,000 at once, then 40 a second; each sign-in that completes gives its
    two back. Past that, only a port's hello served at most once per 10
    seconds (at most 200 at once and 50 a second per address, plus two for
    every sign-in that completes) and the step 3 after it are served. A
    real phone starts every attempt from a new port, so 2,000 phones behind
    one NAT never notice; one device behind the address that returns
    cookies from thousands of ports and never signs in is held to those
    rates whatever number of ports it uses.
  - A port's first hello may not take the last 100 of either allowance
    above. A hello from a port within 2 seconds of its first refusal may:
    every app follows the cookie it gets back one round trip later, so a
    phone's second try is served ahead of a device that uses each of
    thousands of ports once. A port gets such a window once per 2 minutes
    (as long as a NAT keeps a mapping, so a phone is not handed a port
    another device used within it). A device that sends every port's
    hello twice to look like a phone competes with the phones' second
    tries again; it then gets a share in proportion to what it sends.
  - The step 3 after an answered hello is served with it (it is the
    same sign-in).
  - One address:port: 4 hellos at once, then one a second, and 4 again
    after a sign-in from it completes (a client that keeps its socket). Port
    allowances and the record of which address:port was sent a step 2 are
    kept by exact address:port; an entry shared with another sender is
    taken over or kept apart, never a reason to refuse it.
  - Addresses where a phone is signed in, or signed in within 10 minutes,
    come first. One login account's completed sign-ins give their budget
    back and give their address that priority up to 1,000 at once (a guest
    event's whole login coming back after a restart, with room), then 10 a
    second; past that they still complete, but give nothing back, and the
    addresses they come from lose the priority for a minute (the log says
    which account, once a minute). Otherwise one valid login signing in
    again and again from a few addresses kept every address that had not
    signed in recently out of the budget. Any other address, while the server-wide budget is below
    half, gets at most 4 % of the server-wide rate, may not take its last
    eighth, and an address sending more than 10 proven requests a second
    may not take its last quarter.
- **Open**: every other hello, and the step 3 that follows it: 1,000 at once
  and then 100 a second per source address, 2,000 at once and then 500 a
  second in total. A step 3 from an address:port that was not sent a step 2
  in that time slot also takes from a small server-wide allowance (200 at
  once, then 50 a second), so junk step-3 packets cannot use up what real
  phones need.

Forged or cookie-less hellos can therefore use up the open budget only. A
hello over the open budget, or whose step-2 record could not be kept, gets
the `0x45` cookie; the client repeats step 1 with it and is served from the
proven budget. A step 3 over the limit, or from an address locked out for
wrong passwords (unless it follows a step 2 sent there), gets no answer
(the client repeats it, or starts again). Every hello answered with a
cookie is counted, by reason, in a once-a-minute log line.

What remains: a returning phone (at an address with a live or recent
sign-in) is not held back by strangers. A first-time phone at a new address
competes, request for request, with every other new address for the last
part of the server-wide budget. In simulations on the slowest setting
(1,000 a second) none of these stopped a phone elsewhere from signing in:
4 to 250 addresses returning cookies flat out from many ports; up to 1,000
addresses each staying under 10 proven requests a second. 2,000 phones
behind one address sign in within the same 2 to 3 seconds with 0 to 30 such
addresses attacking; 200 phones behind the same address as a device with
3,000 ports did so with a median of 0.1 s and the last after 15 s (Android
back-off). An attacker holding a valid login can make its own addresses
"signed in" and so share the returning phones' priority; that is bounded by
the per-address limits above and is visible in the log as that account's
sign-ins. The hellos themselves can still fill the server's receive queue
(that needs a link, not an amplifier).

The server stores each credential's verifier (`StoredKey`, `ServerKey`,
docs/CREDENTIALS.md) and derives none at sign-in (a one-time QR token's is
made when the token is created), so a whole fleet signs in again after a
restart at the pace of the limits above.

Time slots for the hello (and the cookie) are counted on the server's
monotonic clock from its start, so a wall clock set back never brings back
a slot whose step 3 the server has already forgotten.
