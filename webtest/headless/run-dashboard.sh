#!/bin/sh
# Headless check of the dashboard (index.html + app.js) as a super admin:
# every page opens, the Settings "Move users" export/preview/import flow and
# the guest event window (also at a phone size), the Users page's single sign-on
# marker and Switch to single sign-on, the Directory sync page's Approve all window,
# against a fake in-page server (no network, no real server). Needs Google Chrome.
#   sh webtest/headless/run-dashboard.sh
set -e
HERE=$(cd "$(dirname "$0")" && pwd)
WEB="$HERE/../../web"
CHROME=${CHROME:-"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"}
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
cp -R "$WEB" "$TMP/site"
cp "$HERE/dashboard-pre.js" "$HERE/dashboard-run.js" "$TMP/site/"
python3 - "$TMP/site" <<'PY'
import re, sys, os
d = sys.argv[1]
s = open(os.path.join(d, 'index.html')).read()
s = re.sub(r'<script src="vendor/chartjs/[^"]+"></script>\n?', '', s)   # Chart.js: stubbed (dashboard-pre.js)
s = s.replace('<head>', '<head>\n<script src="dashboard-pre.js"></script>', 1)
s = re.sub(r'(<script src="app\.js\?v=\d+"></script>)', r'\1\n<script src="dashboard-run.js"></script>', s)
open(os.path.join(d, 'harness.html'), 'w').write(s)
PY
OUT=$("$CHROME" --headless=new --disable-gpu --no-first-run --window-size=1400,1000 \
  --user-data-dir="$TMP/prof" --allow-file-access-from-files --virtual-time-budget=60000 \
  --dump-dom "file://$TMP/site/harness.html" 2>/dev/null | sed -n '/===RESULT===/,/===END===/p')
echo "$OUT"
# The guest event create window again at a phone size.
PHONE=$("$CHROME" --headless=new --disable-gpu --no-first-run --window-size=390,844 \
  --user-data-dir="$TMP/prof2" --allow-file-access-from-files --virtual-time-budget=20000 \
  --dump-dom "file://$TMP/site/harness.html#guest-window-size" 2>/dev/null | sed -n '/===RESULT===/,/===END===/p')
echo "$PHONE"
echo "$OUT" | grep -q "ALL PASSED"
echo "$PHONE" | grep -q "ALL PASSED"
