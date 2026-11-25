#!/usr/bin/env bash
# End-to-end Hub + Runner harness for AgentRepo Agent integration tests.
#
#   driver.sh start     build, start Hub, pair + start Runner, wait until online
#   driver.sh status    login again and print devices / sessions / runs
#   driver.sh ui        open the Hub in a browser, log in, screenshot
#   driver.sh stop      stop Runner then Hub (data directories are kept)
#   driver.sh reset     stop and delete the harness data directories
#
# Everything runs against its own port / data directories, so it never touches
# work/hub or work/runner. Verified on Windows 11 + Git Bash; the POSIX branch
# uses the same commands with pgrep/kill.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
cd "$ROOT"

PORT="${PORT:-17433}"
# Outside the repo on purpose: Runner workspaces created inside this Git
# worktree are treated as subdirectories of the repo, and a code-checkpoint
# restore then looks for a relative path that does not exist.
DATA_ROOT="${DATA_ROOT:-$(cd "$ROOT/.." && pwd)/agentrepo-skill-data}"
HUB_DATA_DIR="${HUB_DATA_DIR:-$DATA_ROOT/hub}"
RUNNER_DATA_DIR="${RUNNER_DATA_DIR:-$DATA_ROOT/runner}"
STATE_DIR="${STATE_DIR:-work/skill-state}"
ADMIN_PASSWORD="${AGENTREPO_ADMIN_PASSWORD:-agentrepo-skill-pass}"
DEVICE_NAME="${DEVICE_NAME:-skill-runner}"
HUB_URL="http://127.0.0.1:${PORT}"
COOKIE_JAR="$STATE_DIR/cookies.txt"
HUB_LOG="$STATE_DIR/hub.log"
RUNNER_LOG="$STATE_DIR/runner.log"

# Its own binary name: Windows locks a running .exe, and bin/agentrepo.exe is
# usually occupied by the developer's local Hub/Runner.
BIN="${BIN:-bin/agentrepo-skill}"
case "$(uname -s)" in
  MINGW*|MSYS*|CYGWIN*) BIN="$BIN.exe" ;;
esac
BIN_NAME="$(basename "$BIN")"

log() { printf '[driver] %s\n' "$*" >&2; }
die() { log "ERROR: $*"; exit 1; }

mkdir -p "$STATE_DIR" "$HUB_DATA_DIR" "$RUNNER_DATA_DIR"

# Git Bash's $! after `( exec native.exe ) &` is the MSYS wrapper PID, not the
# Windows PID taskkill needs. Match on a marker from the command line instead.
pids_for() {
  local marker="$1"
  case "$(uname -s)" in
    MINGW*|MSYS*|CYGWIN*)
      powershell -NoProfile -Command \
        "Get-CimInstance Win32_Process -Filter \"Name='$BIN_NAME'\" | Where-Object { \$_.CommandLine -like '*$marker*' } | ForEach-Object { \$_.ProcessId }" \
        2>/dev/null | tr -d '\r'
      ;;
    *) pgrep -f -- "$marker" 2>/dev/null || true ;;
  esac
}

stop_pid() {
  local pid="$1"
  [ -n "$pid" ] || return 0
  case "$(uname -s)" in
    MINGW*|MSYS*|CYGWIN*) taskkill //F //PID "$pid" >/dev/null 2>&1 || true ;;
    *) kill "$pid" 2>/dev/null || true ;;
  esac
}

stop_matching() {
  local marker="$1" pid
  for pid in $(pids_for "$marker"); do stop_pid "$pid"; done
}

running() {
  [ -n "$(pids_for "$1")" ]
}

wait_http() {
  local url="$1" tries="${2:-60}"
  for _ in $(seq 1 "$tries"); do
    if curl -fsS -o /dev/null --max-time 2 "$url" 2>/dev/null; then return 0; fi
    sleep 0.5
  done
  return 1
}

login() {
  local body out
  body=$(printf '{"password":"%s"}' "$ADMIN_PASSWORD")
  out=$(curl -sS -c "$COOKIE_JAR" -X POST \
    -H 'Content-Type: application/json' \
    --data-binary "$body" \
    "$HUB_URL/api/auth/login")
  printf '%s' "$out" | grep -q '"authenticated":true' || {
    log "login failed: $out"
    return 1
  }
}

# Admin mutation routes reject requests without a matching Origin header.
api_post() {
  local path="$1" body="$2"
  curl -sS -b "$COOKIE_JAR" -X POST \
    -H 'Content-Type: application/json' \
    -H "Origin: $HUB_URL" \
    --data-binary "$body" \
    "$HUB_URL$path"
}

existing_device_identity() {
  # A paired Runner saves its identity here and no longer needs a pair token.
  [ -f "$RUNNER_DATA_DIR/runner/device.json" ]
}

create_pair_token() {
  local body out
  body='{"deviceName":"'"$DEVICE_NAME"'","allowedRepos":["*"],"confirmAllRepos":true}'
  out=$(api_post /api/hub/devices/pairing-tokens "$body")
  printf '%s' "$out" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p'
}

wait_device_online() {
  for _ in $(seq 1 120); do
    local devices
    devices=$(curl -sS -b "$COOKIE_JAR" "$HUB_URL/api/hub/devices" || true)
    if printf '%s' "$devices" | grep -q '"online":true'; then return 0; fi
    sleep 1
  done
  return 1
}

cmd_start() {
  if running "--port $PORT" || running "--hub-url $HUB_URL"; then
    die "harness already running (PORT=$PORT). Run '$0 stop' first."
  fi

  log "building $BIN"
  go build -trimpath -o "$BIN" ./cmd/agentrepo

  log "starting Hub on $HUB_URL (data: $HUB_DATA_DIR)"
  : > "$HUB_LOG"
  AGENTREPO_ADMIN_PASSWORD="$ADMIN_PASSWORD" \
    "$BIN" hub --port "$PORT" --data-dir "$HUB_DATA_DIR" \
    >"$HUB_LOG" 2>&1 &
  wait_http "$HUB_URL/api/auth/status" 60 || { tail -20 "$HUB_LOG" >&2; die "Hub did not answer"; }

  log "logging in as administrator"
  login || die "administrator login failed"

  local token=""
  if existing_device_identity; then
    log "reusing paired Runner identity in $RUNNER_DATA_DIR"
  else
    token=$(create_pair_token)
    [ -n "$token" ] || die "could not create a Runner pairing token"
    log "created pairing token"
  fi

  log "starting Runner (data: $RUNNER_DATA_DIR)"
  : > "$RUNNER_LOG"
  local pair_args=()
  [ -n "$token" ] && pair_args=(--pair-token "$token")
  "$BIN" runner \
    --hub-url "$HUB_URL" \
    --data-dir "$RUNNER_DATA_DIR" \
    --device-name "$DEVICE_NAME" \
    "${pair_args[@]}" \
    >"$RUNNER_LOG" 2>&1 &

  wait_device_online || { tail -30 "$RUNNER_LOG" >&2; die "Runner never came online"; }
  log "Runner online"

  cat <<EOF
Hub:      $HUB_URL
Login:    管理员口令 / $ADMIN_PASSWORD
Logs:     $HUB_LOG
          $RUNNER_LOG
Next:
  $0 status     # devices, sessions, runs
  $0 ui         # browser login + screenshot
EOF
}

cmd_status() {
  login || die "administrator login failed (is the Hub running?)"
  echo "== devices"
  curl -sS -b "$COOKIE_JAR" "$HUB_URL/api/hub/devices"
  echo
  echo "== sessions (id, agent, current run state)"
  curl -sS -b "$COOKIE_JAR" "$HUB_URL/api/hub/sessions" | python -c '
import json, sys
for v in json.load(sys.stdin):
    st = v.get("state", {})
    run = st.get("runs", {}).get(st.get("currentRun") or "", {})
    failure = (run.get("failure") or {}).get("reason") or ""
    print(f"{v.get(\"id\",\"\")}  {v.get(\"agent\",\"\"):8}  {run.get(\"state\",\"\"):12}  {failure}")
' 2>/dev/null || curl -sS -b "$COOKIE_JAR" "$HUB_URL/api/hub/sessions"
}

cmd_ui() {
  command -v playwright-cli >/dev/null 2>&1 || die "playwright-cli is not installed"
  local shot="$ROOT/$STATE_DIR/hub.png"
  playwright-cli -s=agentrepo open "$HUB_URL" >/dev/null
  playwright-cli -s=agentrepo fill \
    "getByRole('textbox', { name: '管理员口令' })" "$ADMIN_PASSWORD" >/dev/null
  playwright-cli -s=agentrepo click \
    "getByRole('button', { name: '登录' })" >/dev/null
  sleep 1
  playwright-cli -s=agentrepo screenshot --filename="$shot" >/dev/null
  playwright-cli -s=agentrepo snapshot >/dev/null
  log "screenshot: $shot"
}

cmd_stop() {
  # Prefer a graceful Runner stop: it reports stop evidence, releases the
  # runtime and writes stopped-runtime.json, so the next start registers a
  # fresh runtime without an administrator replacement confirmation.
  if running "--hub-url $HUB_URL" && [ -x "$BIN" ]; then
    log "stopping Runner gracefully"
    "$BIN" runner-stop --data-dir "$RUNNER_DATA_DIR" >/dev/null 2>&1 || true
    for _ in $(seq 1 40); do
      running "--hub-url $HUB_URL" || break
      sleep 0.5
    done
  fi
  stop_matching "--hub-url $HUB_URL"
  stop_matching "--port $PORT"
  log "stopped"
}

cmd_reset() {
  cmd_stop
  rm -rf "$HUB_DATA_DIR" "$RUNNER_DATA_DIR" "$STATE_DIR"
  log "removed $HUB_DATA_DIR, $RUNNER_DATA_DIR, $STATE_DIR"
}

case "${1:-}" in
  start) cmd_start ;;
  status) cmd_status ;;
  ui) cmd_ui ;;
  stop) cmd_stop ;;
  reset) cmd_reset ;;
  *) die "usage: $0 {start|status|ui|stop|reset}" ;;
esac
