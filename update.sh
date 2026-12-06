#!/bin/bash

# MeshRelay Server Update Script (by hand, from files you already have)
# Usage: ./update.sh [path-to-update-files]
#        ./update.sh --rollback
#
# Run it as the user that owns the install folder, or as root. The
# recommended ways to update are the dashboard's Update button and
# `git pull && sudo ./install.sh` (DEPLOYMENT.md, "Updates"); this script
# installs a ptt-server program and web/ folder you supply, and checks
# nothing about where they came from.
#
# Safety: every new file is copied next to its place first, and only then
# is the service stopped and the file renamed into place (a rename replaces
# a link itself, never the file it points to). If anything fails once the
# service is stopped, the service is started again before the script exits.
# A rollback refuses a backup folder or files that are links.

set -e

# Colors
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m' # No Color

# Determine install directory (where this script lives)
INSTALL_DIR="$(cd "$(dirname "$0")" && pwd)"
BACKUP_DIR="$INSTALL_DIR/backups"
UPDATE_DIR="${1:-$HOME/pttserver-update}"
SERVICE_NAME="ptt-server"

if [ "$(id -u)" -eq 0 ]; then
    SUDO=""
else
    SUDO="sudo"
fi

STAGED_BIN=""
STAGED_WEB=""
OLD_WEB=""
SERVICE_STOPPED=0

# cleanup runs on every exit: staged copies are removed, a web folder moved
# aside is put back if the new one did not take its place, and a service
# this script stopped is started again (it never stays stopped by mistake).
cleanup() {
    status=$?
    [ -n "$STAGED_BIN" ] && rm -f -- "$STAGED_BIN"
    [ -n "$STAGED_WEB" ] && rm -rf -- "$STAGED_WEB"
    if [ -n "$OLD_WEB" ] && [ -d "$OLD_WEB" ]; then
        if [ ! -e "$INSTALL_DIR/web" ] && [ ! -L "$INSTALL_DIR/web" ] && mv -T -- "$OLD_WEB" "$INSTALL_DIR/web"; then
            echo -e "${YELLOW}The previous web folder was put back.${NC}"
        else
            echo -e "${RED}The previous web folder is kept as $OLD_WEB: check $INSTALL_DIR/web and move it back by hand if needed.${NC}"
        fi
    fi
    if [ "$SERVICE_STOPPED" = 1 ]; then
        if [ $status -ne 0 ]; then
            echo -e "${RED}The update failed; starting the service again with what is in place.${NC}"
        fi
        $SUDO systemctl start "$SERVICE_NAME" || echo -e "${RED}Could not start $SERVICE_NAME: start it by hand (sudo systemctl start $SERVICE_NAME)${NC}"
    fi
    exit $status
}
trap cleanup EXIT

# refuse_link: a path that must not be a symbolic link.
refuse_link() {
    if [ -L "$1" ]; then
        echo -e "${RED}$1 is a symbolic link: refused (nothing was changed). Remove it and run the script again.${NC}"
        exit 1
    fi
}

# stage_binary SRC: copy SRC next to the installed program (a new file in
# the install folder, not following any link) and make it executable.
stage_binary() {
    refuse_link "$1"
    if [ ! -f "$1" ]; then
        echo -e "${RED}No ptt-server program at $1${NC}"
        exit 1
    fi
    STAGED_BIN=$(mktemp "$INSTALL_DIR/.ptt-server.update.XXXXXX")
    cp -- "$1" "$STAGED_BIN"
    chmod 755 "$STAGED_BIN"
}

# stage_web SRC: copy the web folder SRC next to the installed one, links
# copied as links (never followed).
stage_web() {
    refuse_link "$1"
    STAGED_WEB=$(mktemp -d "$INSTALL_DIR/.web.update.XXXXXX")
    cp -RP -- "$1/." "$STAGED_WEB/"
    chmod 755 "$STAGED_WEB"
}

stop_service() {
    SERVICE_STOPPED=1
    $SUDO systemctl stop "$SERVICE_NAME" 2>/dev/null || true
}

# install_staged: rename the staged files into place.
install_staged() {
    if [ -n "$STAGED_BIN" ]; then
        mv -fT -- "$STAGED_BIN" "$INSTALL_DIR/ptt-server"
        STAGED_BIN=""
        echo -e "${GREEN}  Installed the program${NC}"
    fi
    if [ -n "$STAGED_WEB" ]; then
        if [ -e "$INSTALL_DIR/web" ] || [ -L "$INSTALL_DIR/web" ]; then
            OLD_WEB="$INSTALL_DIR/.web.old.$$"
            mv -T -- "$INSTALL_DIR/web" "$OLD_WEB"
        fi
        mv -T -- "$STAGED_WEB" "$INSTALL_DIR/web"
        STAGED_WEB=""
        [ -n "$OLD_WEB" ] && rm -rf -- "$OLD_WEB"
        OLD_WEB=""
        echo -e "${GREEN}  Installed the web files${NC}"
    fi
}

echo ""
echo -e "${GREEN}=== MeshRelay Server Update ===${NC}"
echo ""

# --- Rollback Mode ---
if [ "$1" = "--rollback" ]; then
    refuse_link "$BACKUP_DIR"
    LATEST_BACKUP=$(ls -td "$BACKUP_DIR"/*/ 2>/dev/null | head -1)
    if [ -z "$LATEST_BACKUP" ]; then
        echo -e "${RED}No backups found in $BACKUP_DIR${NC}"
        exit 1
    fi
    LATEST_BACKUP="${LATEST_BACKUP%/}"
    refuse_link "$LATEST_BACKUP"

    echo -e "${YELLOW}Rolling back to: $(basename "$LATEST_BACKUP")${NC}"
    echo ""

    [ -e "$LATEST_BACKUP/ptt-server" ] || [ -L "$LATEST_BACKUP/ptt-server" ] && stage_binary "$LATEST_BACKUP/ptt-server"
    [ -e "$LATEST_BACKUP/web" ] || [ -L "$LATEST_BACKUP/web" ] && stage_web "$LATEST_BACKUP/web"
    if [ -z "$STAGED_BIN" ] && [ -z "$STAGED_WEB" ]; then
        echo -e "${RED}$LATEST_BACKUP holds no ptt-server and no web folder: nothing to roll back${NC}"
        exit 1
    fi

    stop_service
    install_staged

    $SUDO systemctl start "$SERVICE_NAME"
    SERVICE_STOPPED=0
    echo ""
    echo -e "${GREEN}Rollback complete!${NC}"
    $SUDO systemctl status "$SERVICE_NAME" --no-pager || true
    exit 0
fi

# --- Update Mode ---

# Check for update files
if [ ! -d "$UPDATE_DIR" ]; then
    echo -e "${RED}Update directory not found: $UPDATE_DIR${NC}"
    echo ""
    echo "Place your update files in ~/pttserver-update/ or specify a path:"
    echo "  ./update.sh /path/to/update/files"
    echo ""
    echo "The update directory should contain:"
    echo "  ptt-server    (the binary)"
    echo "  web/          (the web folder)"
    exit 1
fi

if [ ! -f "$UPDATE_DIR/ptt-server" ]; then
    echo -e "${RED}No ptt-server binary found in $UPDATE_DIR${NC}"
    exit 1
fi

echo "Install directory: $INSTALL_DIR"
echo "Update from:       $UPDATE_DIR"
echo ""

# Prompt for sudo upfront
[ -n "$SUDO" ] && sudo -v

# 1. Create backup (a new folder; the old program and web files copied
# into it, links not followed)
TIMESTAMP=$(date +%Y%m%d-%H%M%S)
refuse_link "$BACKUP_DIR"
mkdir -p "$BACKUP_DIR"
BACKUP_PATH="$BACKUP_DIR/$TIMESTAMP"
mkdir -- "$BACKUP_PATH" # a new folder: fails if anything is already there

echo -e "${YELLOW}[1/5] Creating backup...${NC}"
if [ -f "$INSTALL_DIR/ptt-server" ] && [ ! -L "$INSTALL_DIR/ptt-server" ]; then
    cp -- "$INSTALL_DIR/ptt-server" "$BACKUP_PATH/ptt-server"
fi
if [ -d "$INSTALL_DIR/web" ] && [ ! -L "$INSTALL_DIR/web" ]; then
    cp -RP -- "$INSTALL_DIR/web" "$BACKUP_PATH/web"
fi
echo -e "  Backup saved to: $BACKUP_PATH"

# 2. Copy the new files next to their places, while the service still runs
# (a copy that fails stops the update here, with the service untouched)
echo -e "${YELLOW}[2/5] Copying the update...${NC}"
stage_binary "$UPDATE_DIR/ptt-server"
if [ -d "$UPDATE_DIR/web" ]; then
    # The installed web folder plus the update's files over it (extra
    # files are kept, as before).
    refuse_link "$INSTALL_DIR/web"
    STAGED_WEB=$(mktemp -d "$INSTALL_DIR/.web.update.XXXXXX")
    [ -d "$INSTALL_DIR/web" ] && cp -RP -- "$INSTALL_DIR/web/." "$STAGED_WEB/"
    refuse_link "$UPDATE_DIR/web"
    cp -RP -- "$UPDATE_DIR/web/." "$STAGED_WEB/"
    chmod 755 "$STAGED_WEB"
fi

# 3. Stop service
echo -e "${YELLOW}[3/5] Stopping service...${NC}"
stop_service
echo -e "  Service stopped"

# 4. Rename the new files into place, start service
echo -e "${YELLOW}[4/5] Installing update and starting the service...${NC}"
install_staged
$SUDO systemctl start "$SERVICE_NAME"
SERVICE_STOPPED=0
echo -e "  Service started"

# 5. Verify
echo -e "${YELLOW}[5/5] Verifying...${NC}"
sleep 1
echo ""
$SUDO systemctl status "$SERVICE_NAME" --no-pager || true

echo ""
echo -e "${GREEN}Update complete!${NC}"
echo ""
echo "Data files preserved (not overwritten):"
echo "  - config.json"
echo "  - users.json"
echo "  - web_admins.json"
echo ""
echo -e "To rollback: ${YELLOW}./update.sh --rollback${NC}"
echo ""
