#!/bin/bash
# MeshRelay Server installer and updater for Debian-family Linux (Ubuntu,
# Debian, Raspberry Pi OS). Install:  sudo ./install.sh
# Update:   git pull && sudo ./install.sh   (as the user who cloned the repo)
#
# Who owns what after this script (nothing else is changed on re-run):
#   - The checkout (.git and every tracked file) belongs to the user who
#     cloned it, so that user can `git pull` without sudo.
#   - The install folder, web/ and transcribe/ also have group SERVICE_USER
#     with group write, so the service can keep its state files next to the
#     binary and the dashboard self-update can replace the binary and web/.
#     The install folder and transcribe/ carry the sticky bit: the service can
#     add and replace ITS OWN files there, never the cloned files (this
#     script, the sources) that root later runs or builds.
#   - The binary and everything the server writes (config.json, users.json,
#     web_admins.json, recordings/, backups/, ...) belong to SERVICE_USER.
#
# This script runs as root in folders the service can write to. Every root
# operation there must be safe against the service swapping a file or folder
# for a symbolic link meanwhile: ownership changes use `chown -h` (never
# follows the last link) and run with `find -execdir` (inside the folder find
# opened, so a folder swapped above it is not followed); mode changes run as
# the file's owner (who cannot change anything outside its own files); new
# files are written to a root-owned temporary file and renamed into place
# (a rename replaces a link, never follows it); a path that is a symbolic
# link where a real file or folder belongs is refused.
set -e
set -o pipefail

# Colors
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
RED='\033[0;31m'
NC='\033[0m'

INSTALL_DIR="$(cd "$(dirname "$0")" && pwd)"
SERVICE_USER="ptt"
SERVICE_NAME="ptt-server"
# Go toolchains this script downloads live here, one folder per version. They
# are never put on PATH and never replace a Go installed by the system.
TOOLCHAIN_ROOT="/usr/local/lib/meshrelay-server"

die() {
    echo -e "${RED}$*${NC}" >&2
    exit 1
}

echo ""
echo -e "${GREEN}=== MeshRelay Server Installer ===${NC}"
echo ""

# Must be root
if [ "$EUID" -ne 0 ]; then
    echo -e "${RED}Please run as root: sudo ./install.sh${NC}"
    exit 1
fi

# Check OS
if ! grep -qiE 'ubuntu|debian' /etc/os-release 2>/dev/null; then
    echo -e "${YELLOW}Warning: This script is designed for Ubuntu/Debian${NC}"
    echo ""
fi

# Run a command as another user, without a login shell (the service user has
# none). runuser is part of util-linux, so it is always there.
as_user() {
    local u="$1"
    shift
    local home
    home="$(getent passwd "$u" | cut -d: -f6)"
    runuser -u "$u" -- env HOME="${home:-/}" PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" "$@"
}

# fetch URL FILE: download over HTTPS with curl or wget (curl is installed
# when neither is present).
fetch() {
    if ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
        echo -e "  Installing curl..."
        { apt-get update -qq >/dev/null 2>&1 && apt-get install -y -qq curl ca-certificates >/dev/null 2>&1; } ||
            die "  Could not install curl (no internet access?). It is needed to download Go."
    fi
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL --proto '=https' --tlsv1.2 --connect-timeout 15 --retry 2 -o "$2" "$1"
    else
        wget -q --https-only --timeout=15 --tries=3 -O "$2" "$1"
    fi
}

# version_ge HAVE NEED: true when Go version HAVE is NEED or newer.
version_ge() {
    [ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -n1)" = "$2" ]
}

# go_version BIN: "1.26.11" for that go binary, empty if it does not run.
go_version() {
    GOTOOLCHAIN=local "$1" env GOVERSION 2>/dev/null | sed -n 's/^go\([0-9][0-9.a-z]*\).*/\1/p' | head -n1
}

# Step 1: Go
echo -e "${YELLOW}[1/7] Checking Go...${NC}"
# The version is read from go.mod, the one place it is set: the `toolchain`
# line (the Go release builds use) when there is one, otherwise the `go` line.
[ -f "$INSTALL_DIR/go.mod" ] || die "  go.mod not found in $INSTALL_DIR"
GO_NEED="$(awk '$1 == "toolchain" && $2 ~ /^go[0-9]/ { sub(/^go/, "", $2); print $2; exit }' "$INSTALL_DIR/go.mod")"
if [ -z "$GO_NEED" ]; then
    GO_NEED="$(awk '$1 == "go" { print $2; exit }' "$INSTALL_DIR/go.mod")"
    # a two-part "go X.Y" line names the release goX.Y.0
    case "$GO_NEED" in *.*.*) ;; *.*) GO_NEED="${GO_NEED}.0" ;; esac
fi
[ -n "$GO_NEED" ] || die "  Could not read the Go version from go.mod"

GO_BIN=""
for cand in "$(command -v go 2>/dev/null || true)" /usr/local/go/bin/go /usr/lib/go/bin/go "$TOOLCHAIN_ROOT/go${GO_NEED}/bin/go"; do
    [ -n "$cand" ] && [ -x "$cand" ] || continue
    have="$(go_version "$cand")"
    if [ -n "$have" ] && version_ge "$have" "$GO_NEED"; then
        GO_BIN="$cand"
        break
    fi
    [ -n "$have" ] && echo -e "  $cand is Go $have, older than the $GO_NEED this version needs"
done

if [ -z "$GO_BIN" ]; then
    # Official toolchain from go.dev for this machine, checked against the
    # SHA-256 that go.dev publishes before it is unpacked.
    case "$(dpkg --print-architecture 2>/dev/null || uname -m)" in
        amd64 | x86_64) GOARCH_DL=amd64 ;;
        arm64 | aarch64) GOARCH_DL=arm64 ;;
        armhf | armel | armv6l | armv7l) GOARCH_DL=armv6l ;;
        i386 | i686) GOARCH_DL=386 ;;
        *) die "  No Go download for this machine ($(uname -m)). Install Go $GO_NEED or newer and re-run." ;;
    esac
    GO_FILE="go${GO_NEED}.linux-${GOARCH_DL}.tar.gz"
    echo -e "  Downloading Go ${GO_NEED} (${GOARCH_DL}) from go.dev..."
    mkdir -p "$TOOLCHAIN_ROOT"
    GO_TMP="$(mktemp -d "$TOOLCHAIN_ROOT/.download.XXXXXX")"
    trap 'rm -rf "$GO_TMP"' EXIT
    if ! fetch "https://go.dev/dl/?mode=json&include=all" "$GO_TMP/releases.json" ||
        ! fetch "https://go.dev/dl/${GO_FILE}" "$GO_TMP/$GO_FILE"; then
        die "  Could not download Go ${GO_NEED} from go.dev.
  This machine needs internet access (HTTPS to go.dev and dl.google.com) to
  fetch it, and to proxy.golang.org for the build's modules. Alternatively
  install Go ${GO_NEED} or newer as /usr/local/go and re-run."
    fi
    GO_FILE_RE="${GO_FILE//./\\.}"
    GO_SHA="$(tr -d ' \t\r\n' <"$GO_TMP/releases.json" | grep -o "\"filename\":\"${GO_FILE_RE}\"[^}]*" |
        grep -o '"sha256":"[0-9a-f]\{64\}"' | head -n1 | cut -d'"' -f4 || true)"
    [ -n "$GO_SHA" ] || die "  go.dev does not list a checksum for ${GO_FILE}; not installing it."
    if ! echo "${GO_SHA}  $GO_TMP/$GO_FILE" | sha256sum -c --status; then
        die "  Checksum MISMATCH for ${GO_FILE} (expected ${GO_SHA}); the download was not used."
    fi
    echo -e "  Checksum verified (${GO_SHA})"
    tar -C "$GO_TMP" -xzf "$GO_TMP/$GO_FILE"
    [ "$(go_version "$GO_TMP/go/bin/go")" = "$GO_NEED" ] || die "  The downloaded Go does not run on this machine."
    rm -rf "$TOOLCHAIN_ROOT/go${GO_NEED}"
    mv "$GO_TMP/go" "$TOOLCHAIN_ROOT/go${GO_NEED}"
    rm -rf "$GO_TMP"
    trap - EXIT
    # Older toolchains from earlier updates are no longer needed.
    find "$TOOLCHAIN_ROOT" -mindepth 1 -maxdepth 1 -type d -name 'go[0-9]*' ! -name "go${GO_NEED}" -exec rm -rf {} +
    GO_BIN="$TOOLCHAIN_ROOT/go${GO_NEED}/bin/go"
fi
echo -e "  Using Go $(go_version "$GO_BIN") ($GO_BIN)"

# Step 2: Service user (it must exist before ownership is sorted out)
echo -e "${YELLOW}[2/7] Checking service user...${NC}"
if ! id "$SERVICE_USER" &>/dev/null; then
    # A system account: no home, no login shell, no password, not in sudo.
    # Its one sudo right (restarting this service) is set up below.
    NOLOGIN="$(command -v nologin || echo /usr/sbin/nologin)"
    [ -x "$NOLOGIN" ] || NOLOGIN=/bin/false
    useradd --system --no-create-home --home-dir /nonexistent --shell "$NOLOGIN" "$SERVICE_USER"
    echo -e "  Created system user: ${SERVICE_USER} (no login, no sudo except restarting ${SERVICE_NAME})"
else
    echo -e "  User ${SERVICE_USER} already exists"
fi

# Step 3: Ownership of the checkout
echo -e "${YELLOW}[3/7] Checking ownership...${NC}"
if [ -d "$INSTALL_DIR/.git" ]; then
    SRC_OWNER="$(stat -c %U "$INSTALL_DIR/.git")"
else
    SRC_OWNER="$(stat -c %U "$INSTALL_DIR")"
fi
if [ "$SRC_OWNER" = "$SERVICE_USER" ] || [ "$SRC_OWNER" = "UNKNOWN" ]; then
    # Installed by an older install.sh, which gave the whole folder to the
    # service user (so `git pull` as yourself failed). Hand the checkout back
    # to the user running sudo; the server's own files stay as they are.
    SRC_OWNER="${SUDO_USER:-root}"
    [ "$SRC_OWNER" != "$SERVICE_USER" ] || die "  Run this as the user who cloned the repository: sudo ./install.sh"
    echo -e "  Returning the checkout to ${SRC_OWNER} (it belonged to ${SERVICE_USER})"
    # git checks the owner of the work tree's top folder as well as .git.
    chown "$SRC_OWNER:" "$INSTALL_DIR"
    if [ -d "$INSTALL_DIR/.git" ]; then
        chown -R "$SRC_OWNER:" "$INSTALL_DIR/.git"
        # Every tracked file, and each folder that holds one.
        as_user "$SRC_OWNER" git -C "$INSTALL_DIR" ls-files -z | (
            cd "$INSTALL_DIR"
            while IFS= read -r -d '' f; do
                [ -e "$f" ] || [ -L "$f" ] || continue
                chown -h "$SRC_OWNER:" "$f"
                d="$(dirname "$f")"
                while [ "$d" != "." ]; do
                    chown -h "$SRC_OWNER:" "$d"
                    d="$(dirname "$d")"
                done
            done
        )
    fi
fi
[ "$SRC_OWNER" != "$SERVICE_USER" ] || die "  The checkout must not belong to ${SERVICE_USER}."
SRC_GROUP="$(id -gn "$SRC_OWNER")"

# A folder of the checkout that root works in must be a real folder, not a
# symbolic link (the service could have put one in its place).
real_dir() {
    [ -d "$1" ] && [ ! -L "$1" ]
}
# find with a fixed PATH (-execdir refuses a PATH with relative entries).
safe_find() {
    env PATH=/usr/sbin:/usr/bin:/sbin:/bin find -P "$@"
}
# config_text: config.json's content, read only while it is a regular file
# and never for long (the service could swap in a named pipe, which would
# hang the installer).
config_text() {
    local c="$INSTALL_DIR/config.json"
    [ -f "$c" ] && [ ! -L "$c" ] && timeout 10 cat -- "$c" 2>/dev/null
}
# NOFOLLOW_CHMOD MODE FILE...: add MODE bits (g+r or g+rwx) to each FILE
# through a descriptor opened without following a link, so a link swapped
# in between find's check and the change is refused, not followed; a file
# with other hard links is left alone. Run as the file's owner.
NOFOLLOW_CHMOD='
import os, stat, sys
bits = {"g+r": stat.S_IRGRP, "g+rwx": stat.S_IRWXG}[sys.argv[1]]
bad = 0
for p in sys.argv[2:]:
    try:
        fd = os.open(p, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except OSError as e:
        print("  not changed: %s (%s)" % (p, e.strerror), file=sys.stderr)
        bad = 1
        continue
    try:
        st = os.fstat(fd)
        if stat.S_ISDIR(st.st_mode) or (stat.S_ISREG(st.st_mode) and st.st_nlink == 1):
            os.fchmod(fd, stat.S_IMODE(st.st_mode) | bits)
        else:
            print("  not changed: %s (not a folder or a file with one link)" % p, file=sys.stderr)
            bad = 1
    finally:
        os.close(fd)
sys.exit(bad)
'

# Folders the service writes into: group SERVICE_USER, group-writable.
chgrp "$SERVICE_USER" "$INSTALL_DIR"
chmod g+rwx,+t "$INSTALL_DIR"
for sub in transcribe web; do
    if [ -L "$INSTALL_DIR/$sub" ]; then
        die "  $INSTALL_DIR/$sub is a symbolic link, not the checkout's folder: not touching it.
  If you did not put it there, treat this server as compromised (docs/HARDENING.md)."
    fi
done
if real_dir "$INSTALL_DIR/transcribe"; then
    chown -h "$SRC_OWNER:$SERVICE_USER" "$INSTALL_DIR/transcribe"
    as_user "$SRC_OWNER" chmod g+rwx,+t "$INSTALL_DIR/transcribe"
fi
if real_dir "$INSTALL_DIR/web"; then
    # The self-update renames new files into web/, so only the folders need
    # group write; the service only has to read the files. The folders are
    # given to the checkout's owner; files a self-update left behind stay
    # the service's own (it could replace them anyway), so the service can
    # never move a file of the checkout's owner it wrote itself.
    chown -h "$SRC_OWNER:$SERVICE_USER" "$INSTALL_DIR/web"
    safe_find "$INSTALL_DIR/web" -mindepth 1 -type d -execdir chown -h "$SRC_OWNER:$SERVICE_USER" {} +
    # A file with other hard links (one could be a root-owned file elsewhere)
    # is left alone and named.
    safe_find "$INSTALL_DIR/web" -mindepth 1 ! -type d -links 1 -execdir chgrp -h "$SERVICE_USER" {} +
    safe_find "$INSTALL_DIR/web" -mindepth 1 -type f ! -links 1 -printf "  ${YELLOW}Left alone (it has other hard links): %p${NC}\n"
    # Modes as the owner of each entry: neither can change a file it does
    # not own, wherever a link swapped in meanwhile points.
    as_user "$SRC_OWNER" chmod g+rwx "$INSTALL_DIR/web"
    if command -v python3 >/dev/null 2>&1; then
        safe_find "$INSTALL_DIR/web" -mindepth 1 -type d -user "$SRC_OWNER" -execdir runuser -u "$SRC_OWNER" -- python3 -I -c "$NOFOLLOW_CHMOD" g+rwx {} + || true
        safe_find "$INSTALL_DIR/web" -type f -links 1 -user "$SRC_OWNER" -execdir runuser -u "$SRC_OWNER" -- python3 -I -c "$NOFOLLOW_CHMOD" g+r {} + || true
        safe_find "$INSTALL_DIR/web" -type f -links 1 -user "$SERVICE_USER" -execdir runuser -u "$SERVICE_USER" -- python3 -I -c "$NOFOLLOW_CHMOD" g+r {} + || true
    else
        # Without Python: chmod as each entry's owner (a link swapped in
        # between the check and the change is followed, but only to files
        # that owner could change anyway).
        echo -e "  ${YELLOW}python3 not found: web/ modes set with chmod, which follows a link swapped in during the run${NC}"
        safe_find "$INSTALL_DIR/web" -mindepth 1 -type d -user "$SRC_OWNER" -execdir runuser -u "$SRC_OWNER" -- chmod g+rwx {} +
        safe_find "$INSTALL_DIR/web" -type f -links 1 -user "$SRC_OWNER" -execdir runuser -u "$SRC_OWNER" -- chmod g+r {} +
        safe_find "$INSTALL_DIR/web" -type f -links 1 -user "$SERVICE_USER" -execdir runuser -u "$SERVICE_USER" -- chmod g+r {} +
    fi
fi
echo -e "  Checkout: ${SRC_OWNER}:${SRC_GROUP}; the service (${SERVICE_USER}) writes its own files only"

# The service user must be able to pass through every folder above the
# install folder. Grant exactly that, to that user only, where it is missing.
missing=()
p="$INSTALL_DIR"
while [ "$p" != "/" ]; do
    p="$(dirname "$p")"
    runuser -u "$SERVICE_USER" -- test -x "$p" 2>/dev/null || missing=("$p" "${missing[@]}")
done
if [ ${#missing[@]} -gt 0 ]; then
    if ! command -v setfacl >/dev/null 2>&1 && command -v apt-get >/dev/null 2>&1; then
        echo -e "  Installing acl (to let ${SERVICE_USER} pass through ${missing[*]})..."
        apt-get install -y -qq acl >/dev/null 2>&1 || { apt-get update -qq >/dev/null 2>&1 && apt-get install -y -qq acl >/dev/null 2>&1; } || true
    fi
    for p in "${missing[@]}"; do
        if command -v setfacl >/dev/null 2>&1 && setfacl -m "u:${SERVICE_USER}:x" "$p" 2>/dev/null &&
            runuser -u "$SERVICE_USER" -- test -x "$p" 2>/dev/null; then
            echo -e "  Allowed ${SERVICE_USER} (only) to pass through $p (ACL u:${SERVICE_USER}:x)"
        else
            die "  The service user ${SERVICE_USER} cannot enter $p, so it cannot reach $INSTALL_DIR,
  and an ACL could not be set there. This script no longer opens parent
  folders to everyone. Either install the acl package (sudo apt install acl)
  and re-run, or clone the server somewhere ${SERVICE_USER} can reach, e.g.:
    sudo mkdir -p /opt/MeshRelayServer && sudo chown ${SRC_OWNER}: /opt/MeshRelayServer
    git clone <repository URL> /opt/MeshRelayServer && cd /opt/MeshRelayServer && sudo ./install.sh"
        fi
    done
fi

# Step 4: Build binary, as the checkout's owner (never as root), into a
# temporary file that root then moves into place.
echo -e "${YELLOW}[4/7] Building server...${NC}"
cd "$INSTALL_DIR"
# The version is the git tag (`git describe`), read as the checkout's owner so
# git's ownership check never gets in the way. No git metadata: "dev".
VERSION=""
if [ -d "$INSTALL_DIR/.git" ] && command -v git >/dev/null 2>&1; then
    VERSION="$(as_user "$SRC_OWNER" git -C "$INSTALL_DIR" describe --tags --always 2>/dev/null || true)"
fi
if [ -z "$VERSION" ]; then
    VERSION="dev"
    echo -e "  ${YELLOW}No git metadata: building as version \"dev\" (clone with git to get the release version)${NC}"
fi
BUILD_TMP="$(mktemp -d)"
trap 'rm -rf "$BUILD_TMP"' EXIT
chown "$SRC_OWNER:" "$BUILD_TMP"
# The build reads a clean copy of the sources, never this folder: the
# service may write files here (see the top), and Go compiles every .go file
# in a folder, so a file it dropped here would end up in the binary. With
# git, the copy holds the tracked Go files only; without git, every Go file
# must belong to the checkout's owner (or root).
BUILD_SRC="$BUILD_TMP/src"
mkdir "$BUILD_SRC"
chown "$SRC_OWNER:" "$BUILD_SRC"
if [ -d "$INSTALL_DIR/.git" ] && command -v git >/dev/null 2>&1; then
    as_user "$SRC_OWNER" git -C "$INSTALL_DIR" ls-files -z -- go.mod go.sum '*.go' >"$BUILD_TMP/inputs" ||
        die "  Could not list the tracked source files (git ls-files)."
    UNTRACKED="$(as_user "$SRC_OWNER" git -C "$INSTALL_DIR" ls-files --others -- '*.go' 'go.work*' 'vendor/*' 2>/dev/null || true)"
    if [ -n "$UNTRACKED" ]; then
        echo -e "  ${RED}Go files in ${INSTALL_DIR} that are not part of the release (left out of the build):${NC}"
        echo "$UNTRACKED" | sed 's/^/    /'
        echo -e "  ${RED}If you did not put them there, treat this server as compromised (docs/HARDENING.md).${NC}"
    fi
else
    # Without git: the Go files at the top of the folder (the only place the
    # server's sources are), go.mod and go.sum. A file there that is not Go
    # source (a web file the service moved there) is left out, loudly.
    : >"$BUILD_TMP/inputs"
    for f in go.mod go.sum; do printf '%s\0' "$f" >>"$BUILD_TMP/inputs"; done
    for p in "$INSTALL_DIR"/*.go; do
        [ -e "$p" ] || [ -L "$p" ] || continue
        f="${p##*/}"
        if [ -f "$p" ] && [ ! -L "$p" ] && ! grep -qm1 -E '^package [A-Za-z_][A-Za-z0-9_]*' "$p"; then
            echo -e "  ${RED}$f is not Go source: left out of the build.${NC}"
            echo -e "  ${RED}If you did not put it there, treat this server as compromised (docs/HARDENING.md).${NC}"
            continue
        fi
        printf '%s\0' "$f" >>"$BUILD_TMP/inputs"
    done
fi
while IFS= read -r -d '' f; do
    [ -f "$INSTALL_DIR/$f" ] && [ ! -L "$INSTALL_DIR/$f" ] || die "  Source file $f is missing or not a regular file; not building."
    owner="$(stat -c %U "$INSTALL_DIR/$f")"
    [ "$owner" = "$SRC_OWNER" ] || [ "$owner" = "root" ] ||
        die "  Source file $f belongs to ${owner}, not to ${SRC_OWNER}: not building it into the server.
  If you did not put it there, treat this server as compromised (docs/HARDENING.md)."
done <"$BUILD_TMP/inputs"
(cd "$INSTALL_DIR" && tar --null -T "$BUILD_TMP/inputs" -cf -) | as_user "$SRC_OWNER" tar -C "$BUILD_SRC" -xf - ||
    die "  Could not copy the sources for the build."
GO_ENV=(GOTOOLCHAIN=local GOWORK=off GOFLAGS=-mod=readonly CGO_ENABLED=0)
if ! as_user "$SRC_OWNER" env -C "$BUILD_SRC" "${GO_ENV[@]}" "$GO_BIN" mod download; then
    die "  Could not download the Go modules (proxy.golang.org). Check this machine's internet access and re-run."
fi
as_user "$SRC_OWNER" env -C "$BUILD_SRC" "${GO_ENV[@]}" "$GO_BIN" build -trimpath -buildvcs=false \
    -ldflags "-X main.Version=${VERSION}" -o "$BUILD_TMP/ptt-server" . ||
    die "  Build failed; the installed server was not changed."
# Replace by rename: works while the old binary is running, and leaves the
# service user as owner so the dashboard self-update can replace it too.
# The work file has a new random name made by root (the folder's sticky bit
# keeps the service from removing or renaming it), so nothing the service
# put in the folder, of any name or type, can stop or redirect this step;
# mv -T never moves it into a folder planted at ptt-server.
PTT_TMP="$(mktemp "$INSTALL_DIR/.ptt-server.install.XXXXXX")" || die "  Could not create a work file in $INSTALL_DIR."
install -o "$SERVICE_USER" -g "$SERVICE_USER" -m 0755 "$BUILD_TMP/ptt-server" "$PTT_TMP" &&
    mv -fT "$PTT_TMP" "$INSTALL_DIR/ptt-server" ||
    { rm -f "$PTT_TMP"; die "  Could not put the new program in place as $INSTALL_DIR/ptt-server (is something else there?); the installed server was not changed."; }
rm -rf "$BUILD_TMP"
trap - EXIT
echo -e "  ${GREEN}Built version: ${VERSION}${NC}"

# Step 5: Create config if missing. A new install serves the dashboard over
# HTTPS from the start, with the server's own self-signed certificate (for
# this machine's addresses; its fingerprint is printed at the end), until a
# real certificate is configured. Plain HTTP sent admin passwords in the clear.
echo -e "${YELLOW}[5/7] Checking config...${NC}"
NEW_CONFIG=0
# The service can replace config.json: a link there is never written through.
if [ -L "$INSTALL_DIR/config.json" ]; then
    die "  $INSTALL_DIR/config.json is a symbolic link: not writing through it.
  If you did not put it there, treat this server as compromised (docs/HARDENING.md);
  otherwise replace it with the file itself and re-run."
fi
if [ -e "$INSTALL_DIR/config.json" ] && [ ! -f "$INSTALL_DIR/config.json" ]; then
    die "  $INSTALL_DIR/config.json is not a regular file (a folder, a named pipe or a device): not reading it.
  If you did not put it there, treat this server as compromised (docs/HARDENING.md);
  otherwise replace it with the file itself and re-run."
fi
if [ ! -e "$INSTALL_DIR/config.json" ]; then
    NEW_CONFIG=1
    # Written to a root-owned temporary file (the service cannot replace it:
    # the folder has the sticky bit), then renamed into place.
    CONF_TMP="$(mktemp "$INSTALL_DIR/.config.json.XXXXXX")"
    cat > "$CONF_TMP" << 'CONF'
{
  "ptt_port": 5000,
  "web_port": 8080,
  "max_clients": 1000,
  "max_channels": 100,
  "log_level": "INFO",
  "users_file": "users.json",
  "web_admins_file": "web_admins.json",
  "agencies_file": "agencies.json",
  "tls_self_signed": true
}
CONF
    chown "$SERVICE_USER:$SERVICE_USER" "$CONF_TMP"
    chmod 600 "$CONF_TMP"
    mv -fT "$CONF_TMP" "$INSTALL_DIR/config.json"
    echo -e "  Created config.json (dashboard on HTTPS with a self-signed certificate)"
else
    echo -e "  config.json exists (preserved)"
    if ! config_text | grep -qE '"(tls_cert_file|tls_self_signed|trust_proxy)"'; then
        echo -e "  ${YELLOW}The dashboard is served over plain HTTP: passwords cross the network in the clear.${NC}"
        echo -e "  ${YELLOW}To serve it over HTTPS with the server's own certificate, add \"tls_self_signed\": true${NC}"
        echo -e "  ${YELLOW}to config.json and restart (the address becomes https://...:8080).${NC}"
    fi
fi

# Restrict sensitive data files to the service user, owner-read/write only.
# The service can replace these files, so a symbolic link is never followed
# (root would otherwise change the owner of whatever it points at): the
# owner change does not follow links (chown -h), a file with other hard
# links is left alone, and the mode is set by the service user itself, who
# cannot change a file it does not own if a link was swapped in meanwhile.
for f in config.json users.json web_admins.json agencies.json mutual_aid.json guest_events.json server_identity.key; do
    if [ -f "$INSTALL_DIR/$f" ] && [ ! -L "$INSTALL_DIR/$f" ] && [ "$(stat -c %h "$INSTALL_DIR/$f")" = 1 ]; then
        chown -h "$SERVICE_USER:$SERVICE_USER" "$INSTALL_DIR/$f"
        as_user "$SERVICE_USER" chmod 600 "$INSTALL_DIR/$f" 2>/dev/null ||
            echo -e "  ${YELLOW}Could not make $f owner-only (it changed while this ran?); check it.${NC}"
    fi
done
echo -e "  Sensitive files belong to ${SERVICE_USER}, owner-only (chmod 600)"

# Step 6: Install systemd service + firewall
echo -e "${YELLOW}[6/7] Installing service...${NC}"
# The service runs setcap before each start (to bind ports below 1024).
if ! command -v setcap >/dev/null 2>&1 && [ ! -x /sbin/setcap ]; then
    echo -e "  Installing setcap (libcap2-bin)..."
    apt-get install -y -qq libcap2-bin >/dev/null 2>&1 ||
        { apt-get update -qq >/dev/null 2>&1 && apt-get install -y -qq libcap2-bin >/dev/null 2>&1; } ||
        echo -e "  ${YELLOW}Could not install libcap2-bin; the service needs /sbin/setcap to start${NC}"
fi
UNIT_EXISTED=0
[ -f /etc/systemd/system/${SERVICE_NAME}.service ] && UNIT_EXISTED=1
cat > /etc/systemd/system/${SERVICE_NAME}.service << EOF
[Unit]
Description=MeshRelay PTT Server
After=network.target

[Service]
Type=simple
User=${SERVICE_USER}
WorkingDirectory=${INSTALL_DIR}
ExecStartPre=+/sbin/setcap cap_net_bind_service=+ep ${INSTALL_DIR}/ptt-server
ExecStart=${INSTALL_DIR}/ptt-server
AmbientCapabilities=CAP_NET_BIND_SERVICE
# A core dump would hold every live session key. (A fuller sandbox is in
# ptt-server.service.d/hardening.conf.example, see docs/HARDENING.md.)
LimitCORE=0
Restart=always
RestartSec=5
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
EOF

# systemd is PID 1 on every supported install; without it (a container, a
# chroot) the unit file is written but not enabled or started.
if [ -d /run/systemd/system ]; then
    HAVE_SYSTEMD=1
    systemctl daemon-reload
    systemctl enable "$SERVICE_NAME" >/dev/null 2>&1
    echo -e "  Service installed and enabled"
else
    HAVE_SYSTEMD=0
    echo -e "  ${YELLOW}systemd is not running here: service file written, not enabled or started${NC}"
fi

# Firewall: the phones' UDP port for everyone; the dashboard only from the
# local networks (an earlier install's wider rule is left as it is). Admins
# elsewhere come in over a VPN, or from addresses you allow (docs/HARDENING.md).
if command -v ufw &>/dev/null && ufw status 2>/dev/null | grep -q "active"; then
    ufw allow 5000/udp comment 'MeshRelay PTT' >/dev/null 2>&1 || true
    for net in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16; do
        ufw allow from "$net" to any port 8080 proto tcp comment 'MeshRelay Dashboard (LAN)' >/dev/null 2>&1 || true
    done
    echo -e "  Firewall: opened UDP 5000 to all, TCP 8080 (dashboard) to local networks only"
    echo -e "  To let one more admin address in: sudo ufw allow from <address> to any port 8080 proto tcp"
else
    echo -e "  Firewall: UFW not active (see docs/HARDENING.md for rules)"
fi

# Sudoers: restrict ptt user to only restart its own service (for self-update).
# Written at the first install and refreshed while it exists; if an
# administrator removed it (docs/HARDENING.md), it stays removed.
SUDOERS_FILE="/etc/sudoers.d/ptt-server"
if [ "$UNIT_EXISTED" = 0 ] || [ -f "$SUDOERS_FILE" ]; then
    echo "${SERVICE_USER} ALL=(root) NOPASSWD: /usr/bin/systemctl restart ${SERVICE_NAME}" > "$SUDOERS_FILE"
    chmod 440 "$SUDOERS_FILE"
    echo -e "  Sudoers: ${SERVICE_USER} can only restart ${SERVICE_NAME}"
else
    echo -e "  Sudoers: ${SUDOERS_FILE} was removed, left removed (the dashboard update then asks for a manual restart)"
fi

# Router port forwarding reminder. The public address is looked up at
# api.ipify.org (which then learns this server's address);
# MESHRELAY_NO_IP_LOOKUP=1 sudo -E ./install.sh skips that.
PUBLIC_IP="unknown"
if [ "${MESHRELAY_NO_IP_LOOKUP:-0}" != 1 ]; then
    PUBLIC_IP=$(curl -s --max-time 5 https://api.ipify.org 2>/dev/null || echo "unknown")
fi
echo ""
echo -e "${YELLOW}============================================${NC}"
echo -e "${YELLOW}  ACTION REQUIRED: Router Port Forwarding${NC}"
echo -e "${YELLOW}============================================${NC}"
echo ""
echo -e "  Log into your router and forward this port to this server:"
echo ""
echo -e "  ${GREEN}UDP 5000${NC}  → PTT audio (required for phones outside this network)"
echo -e "  ${GREEN}TCP 80${NC}    → Only during the optional domain certificate setup below (close it after)"
echo ""
echo -e "  ${YELLOW}Do NOT forward the dashboard (TCP 8080 / 443) to the internet.${NC} Reach it from"
echo -e "  the local network, over a VPN (WireGuard, Tailscale, your router's VPN), or allow"
echo -e "  only your admins' addresses in the firewall. See docs/HARDENING.md."
echo ""
if [ "$PUBLIC_IP" != "unknown" ]; then
    echo -e "  This server's public IP appears to be: ${GREEN}${PUBLIC_IP}${NC}"
fi
echo -e "  This server's local IP is: ${GREEN}$(hostname -I 2>/dev/null | awk '{print $1}')${NC}"
echo ""
read -r -p "  Press Enter once port forwarding is configured (or to skip for now)..." _ || true

# Optional Step: FQDN + TLS via Let's Encrypt
echo ""
echo -e "${YELLOW}[Optional] Set up a domain name with HTTPS (Let's Encrypt)?${NC}"
echo -e "  Requires a domain already pointed at this server's public IP (${PUBLIC_IP})."
echo -e "  If you haven't created a DNS A record yet, do that now before continuing."
echo ""
DOMAIN=""
read -r -p "  Enter your domain (e.g. ptt.example.com), or press Enter to skip: " DOMAIN || true
if [ -n "$DOMAIN" ]; then
    echo ""
    echo -e "${YELLOW}  Before continuing, make sure:${NC}"
    echo -e "  1. Your domain registrar has an A record: ${GREEN}${DOMAIN}${NC} → ${GREEN}${PUBLIC_IP}${NC}"
    echo -e "  2. Router port 80 is forwarded to this server (needed for verification)"
    echo -e "  3. DNS has had time to propagate (can take a few minutes)"
    echo ""
    read -r -p "  Press Enter when the A record is set and DNS is propagated, or Ctrl+C to abort: " _ || true
    echo -e "${YELLOW}  Installing certbot...${NC}"
    apt-get install -y -qq certbot

    # Open port 80 temporarily for ACME challenge
    if command -v ufw &>/dev/null && ufw status 2>/dev/null | grep -q "active"; then
        ufw allow 80/tcp >/dev/null 2>&1 || true
    fi

    echo -e "${YELLOW}  Requesting certificate for ${DOMAIN}...${NC}"
    if certbot certonly --standalone --non-interactive --agree-tos --register-unsafely-without-email -d "$DOMAIN"; then
        CERT_DIR="/etc/letsencrypt/live/${DOMAIN}"

        # Copy certs into the install directory so the ptt service user can read them
        # without needing to navigate letsencrypt's restrictive directory permissions.
        # Removed first, never written through: the service can put a
        # symbolic link there. The key is readable by the service only.
        # Each goes to a root-owned temporary file, then is renamed over
        # whatever is there (a rename never follows a link).
        for pem in fullchain.pem:644 privkey.pem:600; do
            PEM_TMP="$(mktemp "$INSTALL_DIR/.${pem%%:*}.XXXXXX")"
            install -o "$SERVICE_USER" -g "$SERVICE_USER" -m "${pem##*:}" "$CERT_DIR/${pem%%:*}" "$PEM_TMP"
            mv -fT "$PEM_TMP" "$INSTALL_DIR/${pem%%:*}"
        done

        # Update config.json to point at the local cert copies. Python in
        # isolated mode (-I): this folder, where the service may write, is not
        # searched for modules.
        python3 -I - <<PYEOF
import json, os, pwd, stat, tempfile
path = "${INSTALL_DIR}/config.json"
# Never through a link the service planted: read with O_NOFOLLOW, write a
# new file and rename it over the old one.
# O_NONBLOCK and the type check: a named pipe swapped in does not hang it.
fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
if not stat.S_ISREG(os.fstat(fd).st_mode):
    raise SystemExit(path + " is not a regular file: not changed")
with os.fdopen(fd) as f:
    cfg = json.load(f)
cfg["tls_cert_file"] = "fullchain.pem"
cfg["tls_key_file"]  = "privkey.pem"
cfg["web_port"]      = 443
fd, tmp = tempfile.mkstemp(dir="${INSTALL_DIR}", prefix=".config.json.")
with os.fdopen(fd, "w") as f:
    json.dump(cfg, f, indent=2)
u = pwd.getpwnam("${SERVICE_USER}")
os.chown(tmp, u.pw_uid, u.pw_gid)
os.chmod(tmp, 0o600)
os.replace(tmp, path)
print("  config.json updated")
PYEOF

        # Also allow the service to bind to port 443
        setcap 'cap_net_bind_service=+ep' "${INSTALL_DIR}/ptt-server" 2>/dev/null || true

        # The dashboard moves to 443 (local networks only, like 8080 before;
        # see docs/HARDENING.md to allow an admin's address), 8080 closes.
        if command -v ufw &>/dev/null && ufw status 2>/dev/null | grep -q "active"; then
            for net in 10.0.0.0/8 172.16.0.0/12 192.168.0.0/16; do
                ufw allow from "$net" to any port 443 proto tcp comment 'MeshRelay Dashboard HTTPS (LAN)' >/dev/null 2>&1 || true
                ufw delete allow from "$net" to any port 8080 proto tcp >/dev/null 2>&1 || true
            done
            ufw delete allow 8080/tcp >/dev/null 2>&1 || true
            ufw delete allow 80/tcp >/dev/null 2>&1 || true
        fi

        # Set up auto-renewal and service restart
        RENEW_HOOK="/etc/letsencrypt/renewal-hooks/deploy/ptt-server-restart.sh"
        cat > "$RENEW_HOOK" << HOOK
#!/bin/bash
# Re-copy renewed certs into the server directory and restart. Each goes to
# a root-owned temporary file, renamed over what is there (never written
# through a link the service could have put in its place).
set -e
for pem in fullchain.pem:644 privkey.pem:600; do
    tmp="\$(mktemp "${INSTALL_DIR}/.\${pem%%:*}.XXXXXX")"
    install -o ${SERVICE_USER} -g ${SERVICE_USER} -m "\${pem##*:}" "/etc/letsencrypt/live/${DOMAIN}/\${pem%%:*}" "\$tmp"
    mv -fT "\$tmp" "${INSTALL_DIR}/\${pem%%:*}"
done
systemctl restart ${SERVICE_NAME}
HOOK
        chmod +x "$RENEW_HOOK"

        echo -e "  ${GREEN}TLS certificate installed for ${DOMAIN}${NC}"
        echo -e "  ${GREEN}Dashboard will be available at https://${DOMAIN}${NC}"
        echo -e "  Auto-renewal configured via certbot"
        DASHBOARD_URL="https://${DOMAIN}"
    else
        echo -e "  ${RED}Certificate request failed.${NC}"
        echo -e "  Make sure ${DOMAIN} points to this server's public IP and port 80 is reachable."
        echo -e "  Continuing without TLS..."
        DASHBOARD_URL="http://$(hostname -I 2>/dev/null | awk '{print $1}'):8080"
        # Re-close port 80 if we opened it
        if command -v ufw &>/dev/null && ufw status 2>/dev/null | grep -q "active"; then
            ufw delete allow 80/tcp >/dev/null 2>&1 || true
        fi
    fi
else
    if config_text | grep -q '"tls_self_signed": *true'; then
        echo -e "  Skipping — the dashboard uses the server's own self-signed HTTPS certificate"
        DASHBOARD_URL="https://$(hostname -I 2>/dev/null | awk '{print $1}'):8080"
    elif config_text | grep -q '"tls_cert_file"'; then
        echo -e "  Skipping — a certificate is already configured"
        DASHBOARD_URL="https://$(hostname -I 2>/dev/null | awk '{print $1}'):$(config_text | sed -n 's/.*"web_port": *\([0-9]*\).*/\1/p' | head -n1)"
    else
        echo -e "  Skipping — dashboard will be available over HTTP"
        DASHBOARD_URL="http://$(hostname -I 2>/dev/null | awk '{print $1}'):8080"
    fi
fi

# Step 7: Start service
echo -e "${YELLOW}[7/7] Starting server...${NC}"
if [ "$HAVE_SYSTEMD" != 1 ]; then
    echo -e "  ${YELLOW}Not started: systemd is not running on this machine.${NC}"
    echo -e "  Build and files are in place in ${INSTALL_DIR}; start ./ptt-server as ${SERVICE_USER} by other means."
    exit 0
fi
systemctl restart "$SERVICE_NAME"
sleep 2

# Verify and print info
if systemctl is-active --quiet "$SERVICE_NAME"; then
    echo ""
    echo -e "${GREEN}============================================${NC}"
    echo -e "${GREEN}  MeshRelay Server is running!${NC}"
    echo -e "${GREEN}============================================${NC}"
    echo ""
    echo -e "  Dashboard:  ${GREEN}${DASHBOARD_URL}${NC}"
    if [ -f "${INSTALL_DIR}/initial_admin_password.txt" ]; then
        echo -e "  Login:      admin, one-time password (deleted once you change it at your first sign-in):"
        echo -e "              sudo cat ${INSTALL_DIR}/initial_admin_password.txt"
    else
        echo -e "  Login:      your existing dashboard accounts"
    fi
    SELF_CRT="${INSTALL_DIR}/tls/selfsigned.crt"
    if [ -f "$SELF_CRT" ] && config_text | grep -q '"tls_self_signed": *true' &&
        command -v openssl >/dev/null 2>&1; then
        echo -e "  Certificate: self-signed. Your browser will warn once; accept it only if it shows"
        echo -e "              SHA-256 $(openssl x509 -in "$SELF_CRT" -noout -fingerprint -sha256 | sed 's/.*=//')"
    fi
    echo -e "  PTT Port:   UDP 5000"
    echo -e "  Hardening:  docs/HARDENING.md (firewall, VPN, service sandbox, backups)"
    echo ""
    echo -e "  Logs:       journalctl -u ${SERVICE_NAME} -f"
    echo -e "  Status:     systemctl status ${SERVICE_NAME}"
    echo -e "  Restart:    sudo systemctl restart ${SERVICE_NAME}"
    echo ""
    echo -e "  To update:  git pull && sudo ./install.sh"
    echo ""
else
    echo ""
    echo -e "${RED}Server failed to start. Check logs:${NC}"
    echo "  journalctl -u ${SERVICE_NAME} --no-pager -n 20"
    echo ""
    exit 1
fi
