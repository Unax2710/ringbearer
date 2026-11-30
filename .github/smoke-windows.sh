#!/usr/bin/env bash
# Windows install smoke test: runs the real autostart path (per-user scheduled task), in Git Bash.
# Usage: smoke-windows.sh <ringbearer.exe>
set -euo pipefail
export MSYS_NO_PATHCONV=1 # keep /TN, /F... as schtasks and taskkill switches

HERE=$(cd "$(dirname "$0")" && pwd)
SERVER=$(cygpath -m "$HERE/smoke-server.py")
PY=$(cygpath -m "$(command -v python)") # the task gets the user's PATH, not this job's: use an absolute path
ADDR=127.0.0.1:8899
URL=http://$ADDR
TMP=$(cygpath -m "$(mktemp -d)")
# A space, an accent and an ampersand: command-line quoting, XML escaping and decoding of schtasks output.
DIR="$TMP/ring bearer é & x"
mkdir -p "$DIR"
cp "$1" "$DIR/ringbearer.exe"
BIN=$DIR/ringbearer.exe
LOGS=$DIR/logs
CFG=$DIR/relay.json
RUNKEY='HKCU\Software\Microsoft\Windows\CurrentVersion\Run'
# -sync-claude writes Claude Code's user settings: on this disposable runner, the real ~/.claude of the task's user.
CLAUDE_DIR=$(cygpath -m "$USERPROFILE")/.claude
mkdir -p "$CLAUDE_DIR"

debug() {
  echo "::group::debug"
  ls -la "$LOGS" 2>&1 || true
  for f in "$LOGS"/*.log; do echo "--- $f"; tail -n 40 "$f"; done 2>&1 || true
  schtasks /Query /TN ringbearer /V /FO LIST 2>&1 || true
  schtasks /Query /TN ringbearer /XML 2>&1 || true
  tasklist /FI "IMAGENAME eq ringbearer.exe" 2>&1 || true
  echo "::endgroup::"
}
trap 'rc=$?; [ $rc -eq 0 ] || debug; [ -z "${SMOKE_ARTIFACTS:-}" ] || cp -R "$LOGS" "$CLAUDE_DIR/settings.json" "$SMOKE_ARTIFACTS/" 2>/dev/null || true; "$BIN" uninstall >/dev/null 2>&1 || true; exit $rc' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
# wait_for <seconds> <command...>: retries the command once a second.
wait_for() { local n=$1; shift; for _ in $(seq "$n"); do "$@" && return 0; sleep 1; done; return 1; }
up() { curl -fsS -m 2 "$URL/admin/status" >/dev/null 2>&1; }
down() { ! up; }
sup_pid() { cat "$LOGS/supervisor.pid" 2>/dev/null || true; }
# Supervisor and relay share one image name: the relay's pid is in watch.log.
relay_pid() { grep -o 'relay started, pid [0-9]*' "$LOGS/watch.log" 2>/dev/null | tail -n 1 | grep -o '[0-9]*$' || true; }
procs() { tasklist /FI "IMAGENAME eq ringbearer.exe" /NH | grep -c ringbearer.exe || true; }
noprocs() { [ "$(procs)" = 0 ]; }
servers() { powershell -NoProfile -Command "@(Get-CimInstance Win32_Process -Filter \"Name like 'python%'\" | Where-Object { \$_.CommandLine -like '*smoke-server*' }).Count"; }
parent_of() { powershell -NoProfile -Command "\$p = (Get-CimInstance Win32_Process -Filter 'ProcessId=$1').ParentProcessId; (Get-Process -Id \$p).ProcessName"; }

cat > "$CFG" <<JSON
{"mcpServers":{"smoke":{"command":"$PY","args":["$SERVER"]}}}
JSON

# Migration: the Run value of an older version must go away.
reg add "$RUNKEY" /v ringbearer /t REG_SZ /d '"C:\nowhere\ringbearer.exe" run --supervise' /f >/dev/null

"$BIN" install -addr "$ADDR" -config "$CFG" -logs "$LOGS" -sync-claude
wait_for 30 up || fail "/admin/status does not answer after install"
! reg query "$RUNKEY" /v ringbearer >/dev/null 2>&1 || fail "the old Run value is still there"
schtasks /Query /TN ringbearer >/dev/null || fail "no scheduled task"
! ls "$LOGS"/*.xml >/dev/null 2>&1 || fail "the task XML was left in the logs folder"
sup=$(sup_pid)
echo "supervisor pid $sup, parent: $(parent_of "$sup")" # Task Scheduler (svchost), not this shell

code=$(curl -sS -m 20 -o "$TMP/init.json" -w '%{http_code}' -X POST "$URL/servers/smoke/mcp" \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"1"}}}')
[ "$code" = 200 ] || fail "initialize returned HTTP $code: $(cat "$TMP/init.json")"
grep -q '"smoke"' "$TMP/init.json" || fail "unexpected initialize reply: $(cat "$TMP/init.json")"

# Dashboard Disable/Enable is mirrored into Claude Code's deniedMcpServers (-sync-claude).
put_smoke() {
  curl -fsS -m 20 -o "$TMP/put.json" -X PUT "$URL/admin/config/servers/smoke" -H 'Content-Type: application/json' -H 'X-Ringbearer: 1' \
    -d "{\"command\":\"$PY\",\"args\":[\"$SERVER\"],\"enabled\":$1}"
}
denied() { grep -qF "$URL/servers/smoke/mcp" "$CLAUDE_DIR/settings.json" 2>/dev/null; }
allowed() { ! denied; }
put_smoke false || fail "dashboard: disable failed (curl $?): $(cat "$TMP/put.json" 2>&1)"
wait_for 10 denied || fail "disabling did not add the deny entry: $(cat "$CLAUDE_DIR/settings.json" 2>&1)"
put_smoke true || fail "dashboard: enable failed (curl $?): $(cat "$TMP/put.json" 2>&1)"
wait_for 10 allowed || fail "enabling did not remove the deny entry: $(cat "$CLAUDE_DIR/settings.json")"

# A relay killed by another program is not restarted (an EDR's kill must not be fought): its supervisor exits.
# A crash is restarted: covered by TestRelayCrashed.
relay=$(relay_pid)
[ -n "$relay" ] || fail "relay pid not found in watch.log"
taskkill /F /PID "$relay" >/dev/null
wait_for 15 down || fail "the relay still answers after being killed"
wait_for 15 noprocs || fail "the supervisor did not exit after its relay was killed: $(procs) process(es)"
grep -q 'stopped by another program' "$LOGS/watch.log" || fail "watch.log does not say why the relay stopped"
[ ! -e "$LOGS/supervisor.pid" ] || fail "supervisor.pid left behind"
sleep 10
down || fail "a killed relay came back"

# Back with install, as docs/install.md says.
"$BIN" install -addr "$ADDR" -config "$CFG" -logs "$LOGS"
wait_for 30 up || fail "/admin/status does not answer after re-install"
sup=$(sup_pid)

"$BIN" status | tee "$TMP/status.txt"
grep -q 'registered: true (scheduled task ringbearer)' "$TMP/status.txt" || fail "status does not report the task"
grep -qF "ring bearer é & x" "$TMP/status.txt" || fail "status lost the folder name read back from the task"

# A killed supervisor is not restarted before the next logon or install (documented behaviour).
taskkill /F /PID "$sup" >/dev/null
wait_for 15 down || fail "the relay still answers after its supervisor was killed"
sleep 20
down || fail "a killed supervisor came back: docs/install.md says it does not"

# install twice: exactly one supervisor and one relay afterwards.
"$BIN" install -addr "$ADDR" -config "$CFG" -logs "$LOGS"
"$BIN" install -addr "$ADDR" -config "$CFG" -logs "$LOGS"
wait_for 30 up || fail "/admin/status does not answer after re-install"
sleep 5
[ "$(procs)" = 2 ] || fail "expected 2 ringbearer.exe processes (supervisor, relay), got $(procs)"

"$BIN" uninstall
wait_for 15 down || fail "port still open 15 s after uninstall"
wait_for 10 noprocs || fail "ringbearer.exe processes left after uninstall: $(procs)"
[ "$(servers | tr -d '\r')" = 0 ] || fail "smoke-server.py left after uninstall"
! schtasks /Query /TN ringbearer >/dev/null 2>&1 || fail "scheduled task still there"
! reg query "$RUNKEY" /v ringbearer >/dev/null 2>&1 || fail "Run value present after uninstall"
"$BIN" status >"$TMP/status2.txt" || true # non-zero expected: nothing registered
grep -q 'registered: false' "$TMP/status2.txt" || fail "status still reports a registration: $(cat "$TMP/status2.txt")"
sleep 15
down || fail "something answers again 15 s after uninstall"
echo "smoke OK"
