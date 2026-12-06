# Signing releases

The dashboard's updater (Settings > Check for Updates) and the speech-to-text
installer check every file they download against the release's `SHA256SUMS`.
That catches a damaged download. It does not catch a release whose files and
`SHA256SUMS` were both replaced (someone who controls the release account),
because both come from the same place. A signature on `SHA256SUMS`, made with
a key that never leaves the maintainer's machine, closes that gap.

## What the server does

- `releaseSigningPublicKey` in `updater.go` holds the public half of the
  signing key (base64, 32 bytes, Ed25519). **It is empty in the source today:
  no key has been made yet.**
- **No key built in** (today): the updater logs
  `Update: SHA256SUMS signature not checked (no release signing key is built into this server)`
  and relies on the checksum check alone. The dashboard's update dialog says
  so in plain words ("checked by checksum only").
- **A key built in**: every release must carry `SHA256SUMS.sig`, and it must be
  a valid signature by that key of the **signed text** of that release: one
  line `MeshRelay Server release <tag>` (the tag being installed, for example
  `v4.16.0`, followed by a newline), then `SHA256SUMS` exactly as attached
  (which names every file). Because the tag is signed, the files of an older
  genuine release offered under a newer tag do not verify, so an old release
  cannot be pushed past the downgrade confirmation. A release with no signature,
  a damaged one or one by another key is refused before anything is
  downloaded or replaced (`release ... is not signed ... signed releases
  only`, or `SHA256SUMS.sig is not a signature of release <tag> ...`).
  The same applies to the speech-to-text helper download, which in addition
  is taken only from the release whose tag equals the server's own version. The update dialog
  says the release must be signed.
- During a key change the variable may hold two keys separated by a comma;
  a signature by either is accepted (see "Changing the key").

Where the signing hooks in: `build.sh` writes `SHA256SUMS` and, when
`MESHRELAY_SIGNING_KEY` names the private key file, signs the signed text
(tag line plus `SHA256SUMS`) into `SHA256SUMS.sig` and checks the signature
before it says what to attach. Before it builds anything it refuses to sign
when:

- the checkout has uncommitted changes or untracked files (`git status
  --porcelain` is not empty): the signed programs would not be what the tag
  says;
- no tag points at the checked-out commit, or several do and none was named
  with `./build.sh --tag <tag>` (the tag is the version string servers check
  the signature against, so the script does not guess);
- the private key's public half is not the key (or one of the two keys)
  built into `updater.go`: servers would refuse the release. With no key in
  `updater.go` yet it signs and prints the key's public half;
- `openssl` is not OpenSSL 3 or later (see below).
Without that variable it prints whether the release is unsigned on purpose
(no key in `updater.go`) or by mistake (a key in `updater.go`: servers with
it will refuse the release).

## One-time: make the key pair (offline)

On the machine that builds releases, ideally with networking off, with
OpenSSL 3 or later (`openssl version`; the LibreSSL that ships with macOS
cannot do this, use Homebrew's `openssl`):

```sh
umask 077
openssl genpkey -algorithm ed25519 -out meshrelay-release-signing.pem
openssl pkey -in meshrelay-release-signing.pem -pubout -outform DER | tail -c 32 | base64
```

The second command prints the public key: 44 characters ending in `=`.

- Keep `meshrelay-release-signing.pem` off every server, out of the
  repository and out of cloud sync folders. Keep two copies offline (for
  example two encrypted USB sticks in different places). Whoever has it can
  sign a release that every MeshRelay server will install.
- Optionally protect it with a passphrase:
  `openssl pkey -in meshrelay-release-signing.pem -aes256 -out meshrelay-release-signing.enc.pem`
  (then delete the unencrypted file and use the `.enc.pem` below; OpenSSL
  asks for the passphrase when signing).

## One-time: build the public key in

1. Put the public key into `updater.go`:
   `var releaseSigningPublicKey = "<the 44 characters>"`
2. Commit, tag, and build that release **signed** (next section). From this
   release on, servers refuse anything unsigned, including the helper
   download of their own version, so the first release with the key must
   already carry `SHA256SUMS.sig`.
3. Servers still on an older version update to it as before (checksum only,
   which is the last time that applies); after that, every update is
   signature-checked.

(A build can also set the key without editing the source:
`-ldflags "-X main.releaseSigningPublicKey=<key>"`. Release builds should not:
a server built from the tag must have the same key as the release.)

## Every release: sign SHA256SUMS

```sh
MESHRELAY_SIGNING_KEY=/path/to/meshrelay-release-signing.pem ./build.sh
```

Signing needs **OpenSSL 3 or later** first in `PATH` (`openssl version`
must start with `OpenSSL 3` or higher). The `openssl` that ships with macOS
is LibreSSL, which cannot sign with Ed25519 this way: install OpenSSL (for
example `brew install openssl`) and put its `bin` folder first in `PATH`.
`build.sh` checks this before building.

Build from a clean checkout of the release's tag (`git checkout v4.16.0`;
`git status` shows nothing). If more than one tag points at that commit,
name it: `./build.sh --tag v4.16.0`. `build.sh` signs the
tag line plus `SHA256SUMS` into `SHA256SUMS.sig`, verifies it, and lists it
among the files to attach. Attach `SHA256SUMS.sig` to the GitHub release
next to `SHA256SUMS`. Do not edit `SHA256SUMS` after signing it; if any file
changes, run `build.sh` again.

By hand, the same thing (`v4.16.0` stands for the release's tag):

```sh
{ printf 'MeshRelay Server release %s\n' v4.16.0; cat SHA256SUMS; } > signed.txt
openssl pkeyutl -sign -inkey meshrelay-release-signing.pem -rawin -in signed.txt | base64 | tr -d '\n' > SHA256SUMS.sig
```

A signature made over `SHA256SUMS` alone (without the tag line) is not
accepted.

To check a signature by hand (`pub.txt` holds the base64 public key):

```sh
( printf '\x30\x2a\x30\x05\x06\x03\x2b\x65\x70\x03\x21\x00'; base64 -d < pub.txt ) > pub.der
base64 -d < SHA256SUMS.sig > sig.bin
{ printf 'MeshRelay Server release %s\n' v4.16.0; cat SHA256SUMS; } > signed.txt
openssl pkeyutl -verify -pubin -inkey pub.der -keyform DER -rawin -in signed.txt -sigfile sig.bin
```

## Changing the key

**Planned change** (the old key is still safe):

1. Make a new pair as above.
2. Set `releaseSigningPublicKey = "<new>,<old>"` and release that version
   signed with the **old** key. Servers install it because the old key signs
   it.
3. From the next release on, sign with the **new** key. Once you expect
   every server to be on a version with the new key, drop the old one from
   the variable in a later release.

**Lost key:** make a new pair, set `releaseSigningPublicKey = "<new>"` and
release. Servers on an older version cannot verify that release and refuse
it; update them once with `git pull && sudo ./install.sh` (or by hand), after
which they follow the new key.

**Leaked key:** the same as a lost key, and tell operators: any release
signed with the old key after the leak date must not be installed, and
servers should be updated by `install.sh` from a tag they checked.

## What it does not cover

- A server built from source by its operator has whatever key is in the
  source it was built from.
- Checking a release independently still means rebuilding it from the tag and
  comparing SHA-256 values: `build.sh` builds with `-trimpath`,
  `CGO_ENABLED=0`, `-buildvcs=false` and `-mod=readonly` (it never rewrites
  `go.mod` or `go.sum`), so the Linux binaries are reproducible with the same
  Go version. `web.tar.gz` is not byte-for-byte reproducible (tar timestamps);
  compare its unpacked files with `web/` at the tag instead.
