#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
# Copyright (C) 2026 R3 Systems
# Headless check of the incident guest page (web/guest.html + guest.js) in
# Google Chrome against a loopback test server: join, channel list, talk to a
# phone with Chrome's fake microphone, hear a phone, tune. Needs Google Chrome
# and Go.
#   sh webtest/headless/run-guest.sh
HERE=$(cd "$(dirname "$0")" && pwd)
cd "$HERE/../.." || exit 1
OUT=$(MESHRELAY_HEADLESS=1 go test -count=1 -run TestWebGuestPageHeadless -v . 2>&1)
STATUS=$?
echo "$OUT" | grep -v '^20[0-9][0-9]/'
exit $STATUS
