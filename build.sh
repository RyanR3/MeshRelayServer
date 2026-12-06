#!/bin/bash

# MeshRelay Server Build Script

echo "=== MeshRelay Server Build Script ==="

# Check if Go is installed
if ! command -v go &> /dev/null; then
    echo "Error: Go is not installed"
    echo "Install Go from: https://go.dev/dl/"
    exit 1
fi

echo "Go version:"
go version

# --tag <tag>: the release's tag, when more than one tag points at the
# checked-out commit (a signed build refuses to guess).
RELEASE_TAG=""
while [ $# -gt 0 ]; do
    case "$1" in
        --tag) RELEASE_TAG="$2"; shift 2 ;;
        --tag=*) RELEASE_TAG="${1#--tag=}"; shift ;;
        *) echo "Error: unknown argument $1 (usage: ./build.sh [--tag <tag>])"; exit 1 ;;
    esac
done

# signing_preflight: before anything is built, a signed release must come
# from a clean checkout of exactly one tag, with OpenSSL 3 or later, and
# with the private key whose public half is built into updater.go (when one
# is). Sets RELEASE_TAG. docs/RELEASE_SIGNING.md.
signing_preflight() {
    local v tags n builtin keypub k ok
    v=$(openssl version 2>/dev/null)
    case "$v" in
        "OpenSSL "[3-9]*) ;;
        *) echo "Error: signing needs OpenSSL 3 or later, found: ${v:-no openssl}. The openssl that ships with macOS is LibreSSL:"
           echo "  install OpenSSL (for example 'brew install openssl') and put its bin folder first in PATH."
           return 1 ;;
    esac
    if [ -n "$(git status --porcelain 2>/dev/null)" ]; then
        echo "Error: the checkout has uncommitted or untracked changes; a signed release is built from a clean checkout of its tag:"
        git status --short
        return 1
    fi
    tags=$(git tag --points-at HEAD 2>/dev/null)
    if [ -n "$RELEASE_TAG" ]; then
        if ! printf '%s\n' "$tags" | grep -qxF -- "$RELEASE_TAG"; then
            echo "Error: tag $RELEASE_TAG does not point at the checked-out commit (tags here: ${tags:-none})"
            return 1
        fi
    else
        n=$(printf '%s' "$tags" | grep -c .)
        if [ "$n" -eq 0 ]; then
            echo "Error: a signed release must be built from its tag, and no tag points at the checked-out commit"
            return 1
        fi
        if [ "$n" -gt 1 ]; then
            echo "Error: several tags point at the checked-out commit ($(echo $tags)): name the release with ./build.sh --tag <tag>"
            return 1
        fi
        RELEASE_TAG="$tags"
    fi
    if [ ! -r "$MESHRELAY_SIGNING_KEY" ]; then
        echo "Error: MESHRELAY_SIGNING_KEY ($MESHRELAY_SIGNING_KEY) is not a readable file"
        return 1
    fi
    keypub=$(openssl pkey -in "$MESHRELAY_SIGNING_KEY" -pubout -outform DER | tail -c 32 | base64 | tr -d '\n')
    if [ -z "$keypub" ]; then
        echo "Error: could not read the public key of $MESHRELAY_SIGNING_KEY"
        return 1
    fi
    builtin=$(sed -n 's/^var releaseSigningPublicKey = "\([^"]*\)".*/\1/p' updater.go)
    if [ -z "$builtin" ]; then
        echo "  Note: updater.go has no release signing key yet, so servers built from it check updates by checksum only."
        echo "  This key's public half is $keypub"
        return 0
    fi
    ok=0
    for k in $(printf '%s' "$builtin" | tr ',' ' '); do
        [ "$k" = "$keypub" ] && ok=1
    done
    if [ "$ok" != 1 ]; then
        echo "Error: $MESHRELAY_SIGNING_KEY is not the release signing key built into updater.go"
        echo "  (its public half is $keypub; updater.go has $builtin): servers would refuse this release."
        return 1
    fi
}

if [ -n "$MESHRELAY_SIGNING_KEY" ]; then
    signing_preflight || exit 1
elif [ -n "$RELEASE_TAG" ] && ! git tag --points-at HEAD 2>/dev/null | grep -qxF -- "$RELEASE_TAG"; then
    echo "Error: tag $RELEASE_TAG does not point at the checked-out commit"
    exit 1
fi

# Determine version from git tag
if [ -n "$RELEASE_TAG" ]; then
    VERSION="$RELEASE_TAG"
else
    VERSION=$(git describe --tags --always 2>/dev/null || echo "dev")
fi
echo "Building version: $VERSION"

# go.mod and go.sum are used exactly as committed: a release build never
# rewrites them (no `go mod tidy` here), and the downloaded modules must match
# go.sum.
export GOFLAGS=-mod=readonly

echo ""
echo "Downloading dependencies..."
go mod download
go mod verify || { echo "Error: downloaded modules do not match go.sum"; exit 1; }

# Release builds are reproducible: no local paths (-trimpath), no VCS stamp
# (-buildvcs=false: a release must not depend on the checkout's state), and
# no cgo for the Linux targets, so the same tag and Go version give the same
# SHA-256 anywhere (docs/RELEASE_SIGNING.md).
BUILD_FLAGS=(-trimpath -buildvcs=false -ldflags "-X main.Version=${VERSION}")

echo ""
echo "Building server (macOS)..."
go build "${BUILD_FLAGS[@]}" -o ptt-server

echo ""
echo "Building server (Linux amd64)..."
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build "${BUILD_FLAGS[@]}" -o ptt-server-linux

echo ""
echo "Building server (Linux arm64)..."
# Raspberry Pi deployments are aarch64. Releases have always shipped this
# artifact; it just used to be built by hand.
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build "${BUILD_FLAGS[@]}" -o ptt-server-linux-arm64

if [ $? -eq 0 ]; then
    echo ""
    echo "Build successful! Version: $VERSION"

    echo ""
    echo "Packaging web dashboard..."
    # The dashboard ships as web.tar.gz (the updater extracts it beside the
    # binary). It was hand-built before, which let a stale bundle reach a
    # release; build it here from the current web/ every time.
    # No macOS metadata (._* files, xattrs): Linux tar warns about them.
    COPYFILE_DISABLE=1 tar -czf web.tar.gz --no-xattrs --no-mac-metadata --exclude "*.bak" --exclude ".DS_Store" --exclude "._*" web/ 2>/dev/null \
        || tar -czf web.tar.gz --exclude "*.bak" --exclude ".DS_Store" web/

    # Speech-to-text helper (transcribe/, built separately with Docker by
    # transcribe/build.sh — slow, so it is not rebuilt here). The dashboard's
    # Transcription > Install downloads it from the release and checks it
    # against SHA256SUMS, so every release must carry it.
    HELPERS=""
    for h in mrtranscribe-linux-amd64 mrtranscribe-linux-amd64-basic mrtranscribe-linux-arm64 mrtranscribe-linux-arm64-basic; do
        if [ -f "transcribe/dist/$h" ]; then
            cp "transcribe/dist/$h" "$h"
            HELPERS="$HELPERS $h"
        else
            echo "  WARNING: transcribe/dist/$h missing — run transcribe/build.sh before releasing"
        fi
    done

    echo "Generating SHA256SUMS..."
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum ptt-server ptt-server-linux ptt-server-linux-arm64 web.tar.gz $HELPERS > SHA256SUMS
    else
        # macOS fallback (shasum -a 256), normalized to "<hash>  <file>" format
        shasum -a 256 ptt-server ptt-server-linux ptt-server-linux-arm64 web.tar.gz $HELPERS > SHA256SUMS
    fi
    [ -f THIRD_PARTY_LICENSES.txt ] || echo "  WARNING: THIRD_PARTY_LICENSES.txt missing — releases must include it"

    # Release signature (docs/RELEASE_SIGNING.md). The private key never
    # lives in this folder: MESHRELAY_SIGNING_KEY names it (for example on an
    # encrypted USB stick). A server with a public key built in refuses a
    # release without a valid SHA256SUMS.sig. What is signed is a first line
    # naming the release's tag, then SHA256SUMS: servers check the signature
    # against the tag they install, so an older release cannot be offered
    # under a newer number.
    rm -f SHA256SUMS.sig
    SIG_ASSET=""
    if [ -n "$MESHRELAY_SIGNING_KEY" ]; then
        # Checked before the build (signing_preflight); again here, in case
        # something changed the checkout while it ran.
        if [ -n "$(git status --porcelain 2>/dev/null)" ]; then
            echo "Error: the checkout changed during the build; not signed:"
            git status --short
            exit 1
        fi
        { printf 'MeshRelay Server release %s\n' "$VERSION"; cat SHA256SUMS; } > .release-signed.txt
        if openssl pkeyutl -sign -inkey "$MESHRELAY_SIGNING_KEY" -rawin -in .release-signed.txt | base64 | tr -d '\n' > SHA256SUMS.sig &&
            openssl pkey -in "$MESHRELAY_SIGNING_KEY" -pubout > .release-signing-pub.pem &&
            base64 -d < SHA256SUMS.sig > .release-signing-sig.bin 2>/dev/null &&
            openssl pkeyutl -verify -pubin -inkey .release-signing-pub.pem -rawin -in .release-signed.txt -sigfile .release-signing-sig.bin >/dev/null; then
            SIG_ASSET=" SHA256SUMS.sig,"
            echo "  SHA256SUMS signed for release $VERSION and the signature checked (SHA256SUMS.sig)"
        else
            echo "Error: signing SHA256SUMS with $MESHRELAY_SIGNING_KEY failed"
            rm -f SHA256SUMS.sig .release-signing-pub.pem .release-signing-sig.bin .release-signed.txt
            exit 1
        fi
        rm -f .release-signing-pub.pem .release-signing-sig.bin .release-signed.txt
    elif grep -qE '^var releaseSigningPublicKey = "[^"]+"' updater.go; then
        echo "  WARNING: updater.go has a release signing key, but MESHRELAY_SIGNING_KEY is not set:"
        echo "  this release is NOT signed, and servers with that key will refuse it."
    else
        echo "  SHA256SUMS is not signed (no release signing key yet; see docs/RELEASE_SIGNING.md)"
    fi
    echo "  Attach to the GitHub release: binaries, web.tar.gz,$HELPERS, SHA256SUMS,$SIG_ASSET THIRD_PARTY_LICENSES.txt"
    echo "  SHA256SUMS written:"
    cat SHA256SUMS

    echo ""
    echo "Run the server with:"
    echo "  ./ptt-server"
    echo ""
    echo "Access dashboard at:"
    echo "  http://localhost:8080  (web_port in config.json; https:// once TLS is set up there)"
else
    echo ""
    echo "Build failed"
    exit 1
fi
