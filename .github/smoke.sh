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
trap 'rc=$?; [ $rc -eq 0 ] || debug; [ -z "${SMOKE_ARTIFACTS:-}" ] || cp -R "$LOGS" "$SMOKE_ARTIFACTS/" 2>/dev/null || true; "$BIN" uninstall >/dev/null 2>&1 || true; exit $rc' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
# wait_for <seconds> <command...>: retries the command once a second.
wait_for() { local n=$1; shift; for _ in $(seq "$n"); do "$@" && return 0; sleep 1; done; return 1; }
up() { curl -fsS -m 2 "$URL/admin/status" >/dev/null 2>&1; }
down() { ! up; }
# pgrep -f also matches the shell running this script, hence the anchor on the executable path.
# This matches both the supervisor (run --supervise) and the relay it starts.
procs() { pgrep -f "^$BIN run " || true; }
sup_pid() { cat "$LOGS/supervisor.pid" 2>/dev/null || true; }
# The relay's pid is in watch.log.
relay_pid() { grep -o 'relay started, pid [0-9]*' "$LOGS/watch.log" 2>/dev/null | tail -n 1 | grep -o '[0-9]*$' || true; }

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

# A relay killed by another program is not restarted (an EDR's kill must not be fought): the supervisor exits
# with code 0, which the service manager leaves alone. A crash is restarted: covered by TestRelayCrashed.
sup=$(sup_pid)
[ -n "$sup" ] || fail "no supervisor.pid in $LOGS"
relay=$(relay_pid)
[ -n "$relay" ] || fail "relay pid not found in watch.log"
kill -9 "$relay"
wait_for 15 down || fail "the relay still answers after being killed"
sup_gone() { ! kill -0 "$sup" 2>/dev/null; }
wait_for 15 sup_gone || fail "supervisor $sup did not exit after its relay was killed"
grep -q 'stopped by another program' "$LOGS/watch.log" || fail "watch.log does not say why the relay stopped"
sleep 15
down || fail "a killed relay came back: the service manager restarted a supervisor that exited with code 0"
[ -z "$(procs)" ] || fail "processes left after the relay was killed: $(procs)"

# Back with install, as docs/install.md says.
"$BIN" install -addr "$ADDR" -config "$CFG" -logs "$LOGS"
wait_for 30 up || fail "/admin/status does not answer after re-install"
sup=$(sup_pid)

# A killed supervisor is the service manager's job: systemd after RestartSec=5, launchd throttled to once per 10 s.
# The old relay must go with it, else it keeps the port and /admin/status answers from an orphan.
relay=$(relay_pid)
kill -9 "$sup"
sup_back() { local n; n=$(sup_pid); [ -n "$n" ] && [ "$n" != "$sup" ] && kill -0 "$n" 2>/dev/null && [ "$(relay_pid)" != "$relay" ] && up; }
wait_for 40 sup_back || fail "supervisor not restarted by the service manager within 40 s (supervisor.pid: $(sup_pid))"
! kill -0 "$relay" 2>/dev/null || fail "relay $relay outlived its killed supervisor"

"$BIN" status | tee "$TMP/status.txt"
grep -q 'registered: true' "$TMP/status.txt" || fail "status does not report a registration"

"$BIN" uninstall
wait_for 15 down || fail "port still open 15 s after uninstall"
[ -z "$(procs)" ] || fail "supervisor or relay left after uninstall: $(procs)"
[ -z "$(pgrep -f smoke-server.py || true)" ] || fail "smoke-server.py left after uninstall"
"$BIN" status >"$TMP/status2.txt" || true # non-zero expected: nothing registered
grep -q 'registered: false' "$TMP/status2.txt" || fail "status still reports a registration: $(cat "$TMP/status2.txt")"
if [ "$(uname)" = Linux ]; then
  ! systemctl --user is-enabled ringbearer.service >/dev/null 2>&1 || fail "unit still enabled"
else
  ! launchctl print "gui/$(id -u)/io.github.ringbearer" >/dev/null 2>&1 || fail "launch agent still loaded"
fi
echo "smoke OK"
