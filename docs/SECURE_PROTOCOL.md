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
first contact. `message` is `Authenticated[|domain=<d>][|devkey=<64 hex>]`.
`devkey` is a new device key after a QR sign-in: store it in place of the
token; it is the credential from then on.

The server keeps no state before step 3. If step 4 is lost, the client
repeats step 3 unchanged and gets the same step 4 again. A hello is good
for 10 to 20 seconds.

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
the new address moves it. The server moves it only when:

- the packet's counter is above every counter received before (a packet
  that was held back on the path and sent later from another address does
  not move the session; it is dropped);
- nobody else is signed in at the new address (another secure session);
  the packet is dropped and the phone signs in again after its liveness
  watchdog fires;
- the session has moves left: 6 at once, then one more per 10 seconds. A
  refused move drops the packet; the phone's next heartbeat tries again.

A move carries the address's sign-in and the client records of the
session's own login account. Records of any other account at the old
address stay where they are.

Future work (needs a client change): path validation. The server would
keep sending to the old address and send an encrypted challenge to the new
one, moving only when the phone echoes it (as QUIC does), so that an
on-path attacker holding a captured packet cannot point a phone's downlink
at another address even briefly. Today that window lasts until the phone's
next packet.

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
agreement. The server spends at most 2,500 at once and then 250 a second
for one source address (an IPv4 address or an IPv6 /64), and 4,000 at once
and then 1,000 a second in total. A step 3 from an address:port that was
not sent a step 2 in that time slot also takes from a small server-wide
allowance (200 at once, then 50 a second), so junk step-3 packets cannot use
up what real phones need. A hello over the limit gets the `0x45` cookie
(the client repeats step 1 with it); a step 3 over the limit, or from an
address locked out for wrong passwords, gets no answer (the client repeats
it, or starts again). These limits admit 2,000 phones signing in within 10
seconds from one NAT address.

The server stores each credential's verifier (`StoredKey`, `ServerKey`,
docs/CREDENTIALS.md) and derives none at sign-in (a one-time QR token's is
made when the token is created), so a whole fleet signs in again after a
restart at the pace of the limits above.
