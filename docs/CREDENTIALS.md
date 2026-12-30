# Stored credentials

What the server keeps for each way of signing in, what a copy of its files
allows, and what is planned next. Code: `credentials.go`, `secure.go`.

## Phones: sign-in verifiers

A phone signs in (docs/SECURE_PROTOCOL.md) with a password, a device key
(from a QR code) or a QR token. Both sides start from `P` = lowercase hex
SHA-256 of that credential:

```
salt           = SHA-256("MRS1-salt" | S | login name)     S = server public key
SaltedPassword = PBKDF2-HMAC-SHA256(P, salt, 100000, 32)
StoredKey      = SHA-256(HMAC(SaltedPassword, "Client Key"))
ServerKey      = HMAC(SaltedPassword, "Server Key")
```

The salt and the iteration count are fixed by the protocol, so the server
needs only `StoredKey` and `ServerKey` to check a sign-in and to prove
itself to the phone. That is all `users.json` holds now, for passwords and
device keys alike:

```json
"password": {"name": "unit7", "server": "<first 8 bytes of SHA-256(S), hex>",
             "stored_key": "<hex>", "server_key": "<hex>"},
"devices": [{"id": "…", "verifiers": [{"name": "unit7", …}, {"name": "old-name", …}]}]
```

One verifier per login name the credential signs in with: a device key has
one for the account's name and one for each former login that lists it
(docs/IDENTITY.md). No client changed for this.

Servers up to v4.14.0 stored `P` itself (`"password_hash"`, device `"hash"`).
`P` is what the phone derives everything from, so a copy of the file signed
in as every account ("pass-the-hash"). Those values are converted once, at
the first start of v4.15.0 (below), and are never written again.

### What a copy of users.json allows now

- It does **not** sign in. A sign-in needs `ClientKey`; the file holds
  `StoredKey = SHA-256(ClientKey)`.
- It does allow guessing each account's password offline, at the cost of one
  100,000-round PBKDF2-SHA256 per guess and account (the salt is per server
  and per name, so no table helps, and every account is attacked separately).
  Device keys and QR tokens are 256- and 128-bit random values: guessing them
  is hopeless. Short or common passwords are the risk.
- With `ServerKey`, someone who also sits on a phone's network path can
  answer as this server to that account's phones (and be pinned by a phone
  meeting the server for the first time). It cannot do so without the
  server's identity key for phones that already pinned the real one.

So `users.json`, its backups and `.mrusers` exports stay secrets
(docs/HARDENING.md), but a leak no longer hands over the accounts.

### What a verifier ties a credential to

- **The login name.** After a rename the password's verifier no longer
  matches: the admin sets a new password (the Edit reply warns, the Users
  list marks the account "Set a new password"). Renaming back makes the old
  one work again. Enrolled phones keep signing in with the name they were
  enrolled under (former logins); the server cannot give a key a verifier for
  a new name, so the `|login=` hint is sent only to a key that has one.
- **The server identity key.** Accounts moved to another server work only
  when the identity key goes with them (Settings → Move users, "identity
  key" on export and import). The import preview counts the accounts that
  would sign in nowhere. With a damaged or missing `server_identity.key` (and
  accounts stored) the server starts without making a new key and keeps phone
  sign-in off until the key is restored or a super admin accepts a new
  identity: a new key would make every stored credential useless. Stored
  credentials that fit no key in use (restored or imported without their key)
  are reported in the log and on the dashboard (README, `server_identity.key`).

### QR tokens and guest events

One-time QR tokens live in memory only, for 15 minutes; their verifier is
made when the token is created. A guest event's QR token is kept in
`guest_events.json`, because the dashboard shows the event's QR again; it is
a shared, expiring guest login (the event's account has its verifier).
The self-service page (docs/SELF_ENROLL.md) issues the same one-time tokens,
in memory only like the dashboard's; a new one from the page ends the
previous unused one from the page, and switching the page off (server or
agency) ends the unused ones it gave.

### Conversion at start-up

At the first start of v4.15.0 or later, `users.json` is read, every stored `P`
is turned into its verifiers (on all CPU cores; about 10-15 ms per verifier
on a desktop core, several times that on a Raspberry Pi), and:

1. the file as it was is copied to `users.json.before-verifiers-<time>`
   (owner-only, 0600);
2. the converted file replaces `users.json` atomically (a temp file renamed
   over it): a crash leaves either the old file or the new one, never half,
   and the next start finishes the job;
3. the log says so, names the backup and says to delete it once phones sign
   in. The backup holds the old values: each one signs in as its account.

Nothing is done when no old value is left, so later starts change nothing.
A server older than v4.15.0 cannot use the converted file (its phone
accounts would have no password): going back means restoring the backup,
and losing what changed since.

Old-format `.mrusers` exports (format version 1) are converted the same way
when imported, with the identity key the server will have after the import.
New exports (format version 2) carry the verifiers.

## Dashboard logins

`web_admins.json` holds bcrypt hashes. An old unsalted SHA-256 left from an
early version is the phone sign-in's `P` too, so at start it is wrapped as
`sha256+<bcrypt of that hex>` (a backup `web_admins.json.before-verifiers-<time>`
is kept) and replaced by a plain bcrypt hash at the account's next sign-in.
A dashboard password is no longer stored as SHA-256 when bcrypt refuses it
(over 72 bytes): the change is refused instead.

## Future protocol version: per-account random salt (not implemented)

Today the salt is `SHA-256("MRS1-salt" | S | name)`: unique per server and
name, so precomputed tables do not work, but fixed. A random salt per
account needs a client change, because the phone must learn the salt (and
the cost) before it computes its proof, and the hello does not carry the
name. A design for "MRS2":

```
1. 0x40 hello                      (as MRS1, version 2)
2. 0x41 hello reply                (as MRS1)
3. 0x42 | 2 | slot | eC | cNonce | nonce | AEAD(kC2S, th1)[str name | str agency | flags]
4. 0x46 | 2 | nonce | AEAD(kS2C, th3)[kdf id | cost | salt(16..32)]
5. 0x47 | 2 | nonce | AEAD(kC2S, th4)[proof(32) | str client]
6. 0x43 auth reply                 (as MRS1, over th5)
```

- The packet numbers above are placeholders: `0x46` and `0x47` are now used
  inside the session (channel counts, docs/CHANNEL_COUNTS.md; roster v2,
  docs/ROSTER.md), so a real MRS2 would take numbers no packet uses yet
  (0x46 to 0x50 are all taken).
- The salt goes inside the handshake encryption, so a passive observer does
  not learn which accounts exist or their salts. For a name that is no
  account the server answers with `HMAC(server secret, name)` as the salt
  and the usual cost, so steps 3-4 do not reveal which names exist.
- The verifier is stored with its salt, KDF and cost: the cost can be raised
  per account (PBKDF2 600,000 rounds, or Argon2id) at its next password
  change, without a protocol change.
- The salt no longer holds the name or `S`: a rename keeps the password and
  the device keys, and accounts move to a server with another identity key
  with nothing to redo.
- One more round trip per sign-in; the server keeps no state between steps 4
  and 5 (it re-derives the hello as today).

Worth scheduling: the main gains are operational (renames and moves keep
every credential, cost can be raised over time). The security gain over
today's server-and-name salt is small. If it is done, consider an augmented
PAKE (OPAQUE) in the same version: a fake server on a first contact would
then learn nothing it can test passwords against (docs/SECURE_PROTOCOL.md,
"First contact").
