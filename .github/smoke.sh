#!/usr/bin/env bash
# Install smoke test: runs the real autostart path (systemd user unit on Linux, launchd agent on macOS).
# Usage: smoke.sh <ringbearer binary>
set -euo pipefail

BIN=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")
HERE=$(cd "$(dirname "$0")" && pwd)
ADDR=127.0.0.1:8899
URL=http://$ADDR
TMP=$(mktemp -d)
LOGS=$TMP/logs
CFG=$TMP/relay.json

debug() {
  echo "::group::debug"
  ls -la "$LOGS" 2>&1 || true
  for f in "$LOGS"/*.log; do echo "--- $f"; tail -n 40 "$f"; done 2>&1 || true
  if [ "$(uname)" = Linux ]; then
    systemctl --user status ringbearer.service --no-pager -l 2>&1 || true
    journalctl --user -u ringbearer.service --no-pager -n 60 2>&1 || true
  else
    launchctl print "gui/$(id -u)/io.github.ringbearer" 2>&1 || true
  fi
  echo "::endgroup::"
}
trap 'rc=$?; [ $rc -eq 0 ] || debug; "$BIN" uninstall >/dev/null 2>&1 || true; exit $rc' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
# wait_for <seconds> <command...>: retries the command once a second.
wait_for() { local n=$1; shift; for _ in $(seq "$n"); do "$@" && return 0; sleep 1; done; return 1; }
up() { curl -fsS -m 2 "$URL/admin/status" >/dev/null 2>&1; }
down() { ! up; }
# pgrep -f also matches the shell running this script, hence the anchor on the executable path.
relay_pids() { pgrep -f "^$BIN run " || true; }

if [ "$(uname)" = Linux ]; then
  # A bare runner has no user manager: linger starts it, the env var lets systemctl --user find its bus.
  sudo loginctl enable-linger "$(id -un)"
  export XDG_RUNTIME_DIR=/run/user/$(id -u)
  wait_for 30 systemctl --user show-environment >/dev/null 2>&1 || fail "user manager not up"
fi

cat > "$CFG" <<JSON
{"mcpServers":{"smoke":{"command":"python3","args":["$HERE/smoke-server.py"]}}}
JSON

"$BIN" install -addr "$ADDR" -config "$CFG" -logs "$LOGS"
wait_for 30 up || fail "/admin/status does not answer after install"

code=$(curl -sS -m 20 -o "$TMP/init.json" -w '%{http_code}' -X POST "$URL/servers/smoke/mcp" \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"1"}}}')
[ "$code" = 200 ] || fail "initialize returned HTTP $code: $(cat "$TMP/init.json")"
grep -q '"smoke"' "$TMP/init.json" || fail "unexpected initialize reply: $(cat "$TMP/init.json")"

pids=$(relay_pids)
[ -n "$pids" ] || fail "relay process not found"
# shellcheck disable=SC2086
kill -9 $pids
# The service manager may restart instantly, so no "went down" check: wait for a new pid that answers.
restarted() { local n; n=$(relay_pids); [ -n "$n" ] && [ "$n" != "$pids" ] && up; }
wait_for 15 restarted || fail "relay not restarted by the service manager within 15 s"

"$BIN" status | tee "$TMP/status.txt"
grep -q 'registered: true' "$TMP/status.txt" || fail "status does not report a registration"

"$BIN" uninstall
wait_for 15 down || fail "port still open 15 s after uninstall"
[ -z "$(relay_pids)" ] || fail "relay process left after uninstall: $(relay_pids)"
[ -z "$(pgrep -f smoke-server.py || true)" ] || fail "smoke-server.py left after uninstall"
"$BIN" status >"$TMP/status2.txt" || true # non-zero expected: nothing registered
grep -q 'registered: false' "$TMP/status2.txt" || fail "status still reports a registration: $(cat "$TMP/status2.txt")"
if [ "$(uname)" = Linux ]; then
  ! systemctl --user is-enabled ringbearer.service >/dev/null 2>&1 || fail "unit still enabled"
else
  ! launchctl print "gui/$(id -u)/io.github.ringbearer" >/dev/null 2>&1 || fail "launch agent still loaded"
fi
echo "smoke OK"
