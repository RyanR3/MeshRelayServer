# Signing releases

The dashboard's updater (Settings > Check for Updates) and the speech-to-text
installer check every file they download against the release's `SHA256SUMS`.
That catches a damaged download. It does not catch a release whose files and
`SHA256SUMS` were both replaced, because both come from the same place. A
signature on `SHA256SUMS`, made with a key that never leaves the maintainer's
machine, closes that gap.

The server already knows how to check one:

- `releaseSigningPublicKey` in `updater.go` holds the public half of the
  signing key (base64, 32 bytes, Ed25519). It is empty in the source today.
- When it is empty, the updater logs
  `Update: SHA256SUMS signature not checked (no release signing key is built into this server)`
  and carries on with the checksum check alone.
- When it is set and the release has a `SHA256SUMS.sig` asset, the signature
  must verify, or the update stops before anything is installed.
- When it is set and a release has no `SHA256SUMS.sig`, the updater logs
  `Update: the release has no SHA256SUMS.sig; signature not checked` and
  carries on. (This lets older unsigned releases still be installed; once
  every release is signed, this can be made a hard failure.)

## One-time: make the key pair

On the machine that builds releases (OpenSSL 3 or later):

```sh
umask 077
openssl genpkey -algorithm ed25519 -out meshrelay-release-signing.pem
openssl pkey -in meshrelay-release-signing.pem -pubout -outform DER | tail -c 32 | base64
```

The second command prints the public key, for example
`fauhEdWhzqiiSrsuUqJX2ia23TFmu4EIHw1uZiNeBZo=`.

- Keep `meshrelay-release-signing.pem` off the server, out of the repository
  and backed up offline (an encrypted USB stick in a safe is fine). Whoever has
  it can sign a release every server will install.
- Put the public key into `updater.go`:
  `var releaseSigningPublicKey = "fauhEd...BZo="`, commit, and release that
  version unsigned-but-checked. From the next release on, sign as below.

## Every release: sign SHA256SUMS

After `build.sh` has written `SHA256SUMS`:

```sh
openssl pkeyutl -sign -inkey meshrelay-release-signing.pem -rawin -in SHA256SUMS | base64 > SHA256SUMS.sig
```

Attach `SHA256SUMS.sig` to the GitHub release next to `SHA256SUMS`. Do not
edit `SHA256SUMS` after signing it; if a file changes, rebuild `SHA256SUMS`
and sign again.

To check a signature by hand (`pub.txt` holds the base64 public key):

```sh
( printf '\x30\x2a\x30\x05\x06\x03\x2b\x65\x70\x03\x21\x00'; base64 -d < pub.txt ) > pub.der
base64 -d < SHA256SUMS.sig > sig.bin
openssl pkeyutl -verify -pubin -inkey pub.der -keyform DER -rawin -in SHA256SUMS -sigfile sig.bin
```

## If the key is lost or leaked

- **Lost:** make a new pair, put the new public key into `updater.go`, and
  release. Servers still on the old key will log a failed signature check for
  that release and refuse it; update those with `install.sh` (or by hand)
  once.
- **Leaked:** the same, and tell operators: any release signed with the old
  key after the leak date must not be trusted.

## What it does not cover

- A server built from source by its operator has whatever key is in the
  source it was built from.
- Checking a release independently still means rebuilding it from the tag and
  comparing SHA-256 values: `build.sh` builds with `-trimpath`,
  `CGO_ENABLED=0` and `-buildvcs=false`, so the Linux binaries are
  reproducible with the same Go version.
