#!/usr/bin/env bash
# End-to-end test of the scrim core engine: builds the real binary and
# drives it as a subprocess, asserting real observable behavior rather than
# just "it ran". Each scenario uses its own --dir so repeated runs never
# collide with a stale state file from a previous run, and its own port (see
# use_port/alloc_port below) so no scenario ever binds the default 7777.
#
# Auth is on by default, so every scenario that curls the daemon directly
# must either present the token scrim itself printed (the URLs `add`/`list`/
# `link`/`open` print already carry "?t=<token>") or run against a --no-auth
# daemon.
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)" || exit 1
ALL_GROUPS=(core idle lifecycle sse canvas hub login post)

usage() {
  cat <<'EOF'
Usage: scripts/e2e.sh [--serial] [GROUP ...]
Run all groups in parallel, or stream one at a time with --serial.
Local runs can select groups by name; CI always requires the full suite.

  core       1-7    add, HTML reload, auth, stop
  idle       8      idle exit
  lifecycle  9-12   recovery, racing adds, open/link, version skew
  sse        13-14  shutdown with live SSE clients
  canvas     15-21  rendering, Markdown reload, snapshots, privacy
  hub        22,24  push, grants, OAuth, persistent canvas storage
  login      23     OIDC login, account and device lifecycle
  post       25     posted files, ?view pages, posting to a hub

SCRIM_E2E_PORT_BASE sets the start of the run's 100-port block.
SCRIM_E2E_BIN and SCRIM_E2E_FAKEIDP accept absolute paths to built executables.
EOF
}

usage_error() { echo "e2e: $*" >&2; exit 2; }

serial=false
case ${1:-} in
  -h|--help) usage; exit 0 ;;
  --serial) serial=true; shift ;;
esac
if [ "$#" -eq 0 ]; then
  set -- "${ALL_GROUPS[@]}"
elif [ -n "${CI:-}" ]; then
  usage_error "group selection is local only; CI must run the whole suite"
fi
seen=" "
for name in "$@"; do
  [[ $name =~ ^[a-z]+$ && " ${ALL_GROUPS[*]} " == *" $name "* ]] || usage_error "unknown group '$name' (see --help)"
  [[ $seen != *" $name "* ]] || usage_error "duplicate group '$name'"
  seen+="$name "
done
selected=("$@")

check_binary() {
  [[ $2 == /* && -f $2 && -x $2 ]] || usage_error "$1 must be an absolute path to an executable file"
}
if [ -n "${SCRIM_E2E_BIN:-}" ]; then check_binary SCRIM_E2E_BIN "$SCRIM_E2E_BIN"; fi
if [ -n "${SCRIM_E2E_FAKEIDP:-}" ]; then check_binary SCRIM_E2E_FAKEIDP "$SCRIM_E2E_FAKEIDP"; fi

# Each log heading starts a timed section. Bash 5 provides a subsecond clock;
# older shells (notably macOS bash) still get timings without another dependency.
clock_ms() {
  local stamp=${EPOCHREALTIME:-$SECONDS.000000}
  NOW_MS=$(( ${stamp/[.,]/} / 1000 ))
}

finish_section() {
  [ -n "$SECTION" ] || return 0
  clock_ms
  local elapsed=$((NOW_MS - SECTION_START))
  printf '  [TIME] %d ms  %s\n' "$elapsed" "${SECTION%%:*}"
  printf '%d\t%s\n' "$elapsed" "$SECTION" >>"$WORKDIR/timings" || exit 1
  SECTION=""
}

log() {
  finish_section
  printf '\n=== %s ===\n' "$1"
  SECTION=$1
  clock_ms
  SECTION_START=$NOW_MS
}

# --- Port isolation ---------------------------------------------------------
# Every scenario that starts a daemon, hub, or MCP server takes its port from
# this allocator rather than falling through to scrim's default 7777. Two
# reasons, both real: 7777 is where a developer's actual daemon lives (see the
# Test Isolation rule in AGENTS.md), and scenarios that share one port cannot
# run concurrently -- with a second copy of this suite, or with anything else
# on a shared CI runner.
#
# The block base is derived from this run's PID so two concurrent runs land in
# different 100-port blocks; SCRIM_E2E_PORT_BASE overrides it. alloc_port
# additionally skips any port something is already listening on, which closes
# the residual overlap when two runs do land in the same block. That check is
# a connect, so it is inherently racy against a listener that appears in the
# gap before the daemon binds -- it narrows the window rather than closing it,
# which is why the per-run block offset carries the real isolation.
#
# The span is deliberate: bases land on 20000..31800 (119 blocks of 100), and a
# block's last port is base+99, so the highest port this can ever hand out is
# 31899 -- above anything scrim or a dev tool claims by default, and still
# below 32768, where Linux's default ephemeral range starts. Keep that ceiling
# if you widen the range: a port already held as some other process's ephemeral
# *client* socket would fail to bind while looking free to port_in_use, which
# only detects listeners.
E2E_PORT_BLOCK=100
E2E_PORT_BASE=${SCRIM_E2E_PORT_BASE:-$((20000 + ($$ % 119) * E2E_PORT_BLOCK))}
if [[ ! $E2E_PORT_BASE =~ ^[1-9][0-9]{0,4}$ ]] || (( E2E_PORT_BASE + E2E_PORT_BLOCK > 65536 )); then
  usage_error "SCRIM_E2E_PORT_BASE must start a valid 100-port block (1-65436)"
fi
if (( E2E_PORT_BASE <= 7788 && E2E_PORT_BASE + E2E_PORT_BLOCK > 7777 )); then
  usage_error "SCRIM_E2E_PORT_BASE block must exclude the default ports 7777 and 7788"
fi
# Worker i owns base+i, base+i+stride, ... even if it skips busy ports.
# A single selected group still gets the entire block starting at base.
E2E_PORT_STRIDE=${#selected[@]}

# port_in_use succeeds when something accepts a connection on 127.0.0.1:$1.
port_in_use() {
  (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null
}

# alloc_port sets $PORT to the next free port in this run's block. It sets a
# global rather than echoing, because a `$(...)` call would advance the
# counter only inside the subshell and hand every caller the same port.
alloc_port() {
  while [ "$E2E_PORT_NEXT" -lt "$((E2E_PORT_BASE + E2E_PORT_BLOCK))" ]; do
    PORT=$E2E_PORT_NEXT
    E2E_PORT_NEXT=$((E2E_PORT_NEXT + E2E_PORT_STRIDE))
    port_in_use "$PORT" || return 0
  done
  echo "e2e: exhausted the port block at $E2E_PORT_BASE" >&2
  exit 1
}

# The person's own `scrim config set publish hub` would send these canvases to
# their real hub. /dev/null reads as no settings.
export SCRIM_CONFIG_FILE=/dev/null

# use_port gives the current scenario its own port and exports it as
# SCRIM_PORT. Exporting rather than passing --port to a single command is
# deliberate: every verb that takes commonFlags defaults --port from
# SCRIM_PORT, so add/list/open/status in the same scenario all address the
# same daemon without each call having to repeat the flag. (`hub`/`push`
# deliberately don't take commonFlags -- those callers use alloc_port and pass
# the port explicitly.)
use_port() {
  alloc_port
  SCRIM_PORT=$PORT
  export SCRIM_PORT
}

ok() {
  PASS=$((PASS + 1))
  printf '  [PASS] %s\n' "$1"
}

bad() {
  FAIL=$((FAIL + 1))
  printf '  - %s\n' "$1" >>"$REPORT.failed" || exit 1
  printf '  [FAIL] %s\n' "$1"
}

# skip records a scenario this environment can't run (a missing stub command,
# no python3). Recording it rather than just printing is what makes the
# summary able to fail the run under CI: a skip on a developer's laptop is a
# fact about that laptop, but a skip in CI means the suite quietly stopped
# verifying something while still reporting success -- the exact failure mode
# an unrun test suite has.
skip() {
  SKIPPED=$((SKIPPED + 1))
  printf '  - %s\n' "$1" >>"$REPORT.skipped" || exit 1
  printf '  [SKIP] %s\n' "$1"
}

# The parent owns the shared build and temp tree. Workers own their background
# curls, hubs, IdP, etc. On interrupt reap the workers before removing any files.
stop_jobs() {
  local pid
  for pid in $(jobs -pr); do kill -TERM "$pid" 2>/dev/null || true; done
  wait
}

cleanup() {
  local state pid
  stop_jobs
  # Self-started daemons detach, so they aren't in a worker's job table.
  for state in "$RUN_DIR"/*/*/daemon.json; do
    [ -f "$state" ] || continue
    pid=$(pid_of_state "$state")
    if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; fi
  done
  rm -rf "$RUN_DIR"
}

wait_for_file() {
  local path="$1" timeout="$2" waited=0
  while [ ! -f "$path" ]; do
    sleep 0.2
    waited=$((waited + 1))
    if [ "$waited" -gt "$((timeout * 5))" ]; then
      return 1
    fi
  done
  return 0
}

wait_for_file_gone() {
  local path="$1" timeout="$2" waited=0
  while [ -f "$path" ]; do
    sleep 0.2
    waited=$((waited + 1))
    if [ "$waited" -gt "$((timeout * 5))" ]; then
      return 1
    fi
  done
  return 0
}

pid_of_state() {
  grep -o '"pid": *[0-9]*' "$1" 2>/dev/null | grep -o '[0-9]*'
}

# stop_and_verify stops the daemon at --dir $1 and asserts it actually went
# away, instead of the `stop ... >/dev/null 2>&1 || true` form used for purely
# incidental teardown. Used where the stop follows a scenario that deliberately
# left the daemon in an unusual state (a recovered stale pid, a converged
# double-start race) -- exactly the cases where a stop that quietly failed
# would leave a live daemon behind and tell nobody.
stop_and_verify() {
  local dir="$1" label="$2" rc out
  out=$("$BIN" stop --dir "$dir" 2>&1)
  rc=$?
  if [ "$rc" -eq 0 ]; then
    ok "$label: stop exited 0"
  else
    bad "$label: stop exited 0 (rc=$rc: $out)"
  fi
  if wait_for_file_gone "$dir/daemon.json" 5; then
    ok "$label: state file removed after stop"
  else
    bad "$label: state file removed after stop"
  fi
}

# redact_secrets masks every URL-borne secret scrim mints -- "?t=" capability
# tokens and "?k=" hub link-grant secrets -- in text read from stdin, for
# diagnostics that get printed into a public repo's CI logs.
redact_secrets() {
  sed -E -e 's/([?&]t=)[A-Za-z0-9_-]+/\1<redacted>/g' -e 's/([?&]k=)[A-Za-z0-9_-]+/\1<redacted>/g'
}

# strip_query removes a "?..." suffix from a URL, if present.
strip_query() {
  echo "${1%%\?*}"
}

# with_events_path rewrites a canvas URL (which may carry a "?t=..." query)
# into its SSE events URL, preserving the query string rather than naively
# appending "/__events" after it.
with_events_path() {
  local url="$1" base query
  base="$(strip_query "$url")"
  case "$url" in
    *'?'*) query="${url#*\?}" ;;
    *) query="" ;;
  esac
  base="${base%/}/__events"
  if [ -n "$query" ]; then
    echo "${base}?${query}"
  else
    echo "$base"
  fi
}

# fetch_frame loads a canvas's shell the way a browser does (following the
# token-stripping redirect, with the cookie jar), pulls the sandboxed iframe's
# src -- /c/<id>/__raw/<frame token>/ -- out of it, and fetches that framed URL
# WITHOUT the cookie. The frame runs on an opaque origin and a browser sends it
# no SameSite=Lax cookie, so the frame token in the path has to be enough on
# its own (#138). Echoes the framed body; echoes nothing on any failure, so the
# caller's content assertions fail loudly.
fetch_frame() {
  local jar="$1" url="$2" shell src root
  shell=$(curl -fsS -L -b "$jar" -c "$jar" "$url" 2>/dev/null) || return 0
  src=$(echo "$shell" | grep -o 'id="canvas-frame" class="frame" src="[^"]*"' | sed -E 's/.*src="([^"]*)"/\1/')
  [ -n "$src" ] || return 0
  root="$(echo "$url" | sed -E 's#(https?://[^/]+).*#\1#')"
  curl -fsS "${root}${src}" 2>/dev/null || true
}

# with_status_path rewrites a canvas URL (which may carry a "?t=..." query)
# into that daemon's /api/status URL, preserving the query string so the
# same token authenticates the status call.
with_status_path() {
  local url="$1" root query
  root="$(echo "$url" | sed -E 's#(https?://[^/]+).*#\1#')"
  case "$url" in
    *'?'*) query="${url#*\?}" ;;
    *) query="" ;;
  esac
  if [ -n "$query" ]; then
    echo "${root}/api/status?${query}"
  else
    echo "${root}/api/status"
  fi
}

# sse_client_count curls /api/status at the given (already token-qualified)
# status URL and extracts the "sse_clients" count. Echoes -1 if the request
# fails or the field can't be found, so callers can poll without tripping
# `set -e`-style failures.
sse_client_count() {
  local status_url="$1" body
  body=$(curl -fsS --max-time 2 "$status_url" 2>/dev/null) || {
    echo -1
    return
  }
  echo "$body" | grep -o '"sse_clients":[0-9]*' | grep -o '[0-9]*$' || echo -1
}

# A live curl process alone doesn't prove the request reached the hub. Wait
# for the daemon to report this client before changing a file or stopping it.
wait_for_sse() {
  local url=$1 pid=$2 deadline=$((SECONDS + 5))
  while (( SECONDS < deadline )) && kill -0 "$pid" 2>/dev/null; do
    if [ "$(sse_client_count "$url")" = 1 ]; then
      kill -0 "$pid" 2>/dev/null
      return
    fi
    sleep 0.05
  done
  return 1
}

group_core() {
# --- Scenario 1 + 2: self-start on `add`, HTML served with injected script ---
log "Scenario 1+2: add self-starts daemon; canvas HTML is served with injected SSE script"
DIR1="$WORKDIR/s1"
use_port
OUT=$("$BIN" add e2e-test --title "E2E" --dir "$DIR1" --idle-timeout 5m 2>&1)
CANVAS_DIR=$(echo "$OUT" | sed -n '1p')
CANVAS_URL=$(echo "$OUT" | sed -n '2p')

if [ -f "$DIR1/daemon.json" ]; then
  ok "state file created after add"
else
  bad "state file created after add"
fi

PID1=$(pid_of_state "$DIR1/daemon.json")
if [ -n "${PID1:-}" ] && kill -0 "$PID1" 2>/dev/null; then
  ok "daemon pid ($PID1) is alive"
else
  bad "daemon pid is alive"
fi

# Port isolation is a property of this suite, not just a convention, so assert
# it rather than trusting use_port: the daemon must have bound the port the
# allocator handed out, and it must not be 7777. If SCRIM_PORT ever stopped
# reaching the spawned daemon, every scenario would silently fall back onto a
# developer's real port and this is the assertion that catches it.
BOUND_PORT=$(grep -o '"port": *[0-9]*' "$DIR1/daemon.json" 2>/dev/null | grep -o '[0-9]*$')
if [ "${BOUND_PORT:-}" = "$SCRIM_PORT" ] && [ "${BOUND_PORT:-}" != "7777" ]; then
  ok "daemon bound the allocated isolated port ($BOUND_PORT), not the default 7777"
else
  bad "daemon bound the allocated isolated port (state says ${BOUND_PORT:-none}, allocator said $SCRIM_PORT)"
fi

# The link `add` just printed is opened before the agent has written anything.
if grep -q "Waiting for your agent" <<<"$(fetch_frame "$WORKDIR/jar-waiting.txt" "$CANVAS_URL")"; then
  ok "a canvas with no files yet serves the waiting page"
else
  bad "a canvas with no files yet serves the waiting page"
fi

# Then it writes the files index.html needs, and index.html itself last.
echo 'h1 { color: teal }' >"$CANVAS_DIR/style.css"
echo 'console.log(1)' >"$CANVAS_DIR/app.js"
if grep -q 'href="./app.js?view"' <<<"$(fetch_frame "$WORKDIR/jar-waiting.txt" "$CANVAS_URL")"; then
  ok "a canvas with files and no index lists them"
else
  bad "a canvas with files and no index lists them"
fi
rm "$CANVAS_DIR/style.css" "$CANVAS_DIR/app.js"

echo '<html><body><h1>Hello E2E</h1></body></html>' >"$CANVAS_DIR/index.html"

# CANVAS_URL already carries "?t=<token>" (auth is on by default). A valid
# query token now redirects (302) to the same URL with the token stripped
# (see internal/server/auth.go) rather than serving the request directly,
# so this follows the redirect (-L) and picks up/resends the cookie it sets
# along the way (-b/-c a shared jar) -- exactly what a real browser does --
# rather than expecting the first hop itself to return content. This is
# also the first half of the "valid token succeeds" auth assertion.
JAR1="$WORKDIR/jar1.txt"
SHELL_BODY=$(curl -fsS -L -b "$JAR1" -c "$JAR1" "$CANVAS_URL" || true)

# Feed grep -q directly: with pipefail an early match on a large page can
# otherwise give the writer SIGPIPE and invert the assertion.
# The canvas ROOT now serves the shell (#126): scrim's own chrome around an
# iframe pointing at the canvas through a frame token (#138).
if grep -q 'id="menu-btn"' <<<"$SHELL_BODY" && grep -Eq 'src="/c/[^/]+/__raw/[A-Za-z0-9_-]{43}/"' <<<"$SHELL_BODY"; then
  ok "canvas root serves the shell (menu + iframe pointing at __raw/<frame token>/)"
else
  bad "canvas root serves the shell (menu + iframe pointing at __raw/<frame token>/)"
fi
# The iframe is sandboxed onto an opaque origin: scripts yes, same-origin never.
if grep -q 'sandbox="allow-scripts' <<<"$SHELL_BODY" && ! grep -q "allow-same-origin" <<<"$SHELL_BODY"; then
  ok "shell iframe is sandboxed without allow-same-origin"
else
  bad "shell iframe is sandboxed without allow-same-origin"
fi
# The shell holds the canvas's ONE EventSource and relays reloads into the
# frame; the frame itself must not open a second one.
if [ "$(grep -c "new EventSource(" <<<"$SHELL_BODY")" = "1" ] && grep -q 'data-events-url="/c/' <<<"$SHELL_BODY"; then
  ok "shell holds the canvas's one live-reload EventSource"
else
  bad "shell holds the canvas's one live-reload EventSource"
fi

# The canvas's own content is served on the framed path, authorized by the
# frame token alone (fetch_frame sends no cookie, like the sandboxed frame).
BODY=$(fetch_frame "$JAR1" "$CANVAS_URL")
if grep -q "Hello E2E" <<<"$BODY"; then
  ok "served HTML contains original content"
else
  bad "served HTML contains original content"
fi
if grep -q 'scrim: "ready"' <<<"$BODY" && ! grep -q "__events" <<<"$BODY"; then
  ok "served HTML contains the injected postMessage reload listener, not an EventSource"
else
  bad "served HTML contains the injected postMessage reload listener, not an EventSource"
fi

# --- Scenario 3: SSE fires on file change ---
log "Scenario 3: touching a canvas file delivers an SSE reload event"
EVENTS_URL="$(with_events_path "$CANVAS_URL")"
SSE_OUT="$WORKDIR/sse-out.txt"
: >"$SSE_OUT"
# Authenticate via the cookie JAR1 already holds (from the request above)
# rather than the query token -- this is what a real browser's own
# EventSource connection does too (the injected reload script's SSE URL
# never carries a token), and it avoids the token-redirect entirely for a
# long-lived streaming connection.
curl -fsS -N --max-time 12 -b "$JAR1" "$(strip_query "$EVENTS_URL")" >"$SSE_OUT" 2>/dev/null &
CURL_PID=$!
wait_for_sse "$(with_status_path "$CANVAS_URL")" "$CURL_PID" || bad "HTML SSE client did not register before the file change"
echo '<html><body><h1>Updated</h1></body></html>' >"$CANVAS_DIR/index.html"

SSE_DEADLINE=$((SECONDS + 6))
GOT_RELOAD=0
while [ $SECONDS -lt $SSE_DEADLINE ]; do
  if grep -q "event: reload" "$SSE_OUT" 2>/dev/null; then
    GOT_RELOAD=1
    break
  fi
  sleep 0.2
done
kill "$CURL_PID" 2>/dev/null || true
wait "$CURL_PID" 2>/dev/null || true

if [ "$GOT_RELOAD" -eq 1 ]; then
  ok "SSE reload event received within 6s of file change"
else
  bad "SSE reload event received within 6s of file change"
fi

# --- Scenario 4: auth rejects a request with no token ---
log "Scenario 4: a request without a token is rejected with 401"
NO_TOKEN_URL="$(strip_query "$CANVAS_URL")"
STATUS=$(curl -s -o /dev/null -w '%{http_code}' "$NO_TOKEN_URL")
if [ "$STATUS" = "401" ]; then
  ok "request with no token gets 401"
else
  bad "request with no token gets 401 (got $STATUS)"
fi
# Same assertion against the SSE endpoint specifically -- it's gated too,
# not just static/index routes.
NO_TOKEN_EVENTS_URL="$(strip_query "$EVENTS_URL")"
SSE_STATUS=$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 "$NO_TOKEN_EVENTS_URL")
if [ "$SSE_STATUS" = "401" ]; then
  ok "SSE endpoint with no token gets 401"
else
  bad "SSE endpoint with no token gets 401 (got $SSE_STATUS)"
fi

# --- Scenario 5: auth accepts a request with a valid token ---
log "Scenario 5: a request with a valid token redirects (302), and following it succeeds (200)"
STATUS=$(curl -s -o /dev/null -w '%{http_code}' "$CANVAS_URL")
if [ "$STATUS" = "302" ]; then
  ok "request with a valid token gets 302 (token-stripping redirect)"
else
  bad "request with a valid token gets 302 (got $STATUS)"
fi
FOLLOWED_STATUS=$(curl -s -o /dev/null -w '%{http_code}' -L -b "$JAR1" -c "$JAR1" "$CANVAS_URL")
if [ "$FOLLOWED_STATUS" = "200" ]; then
  ok "following the redirect (cookie-authenticated) gets 200"
else
  bad "following the redirect (cookie-authenticated) gets 200 (got $FOLLOWED_STATUS)"
fi

# --- Scenario 6: --no-auth bypasses gating entirely ---
log "Scenario 6: --no-auth disables gating entirely"
# DIR1's daemon is still running at this point (it's stopped in Scenario 7,
# below), so the use_port call here is load-bearing beyond the suite-wide
# isolation rule: without a distinct port this daemon could not bind at all.
DIR_NOAUTH="$WORKDIR/s-noauth"
use_port
OUT_NOAUTH=$("$BIN" add noauth-test --dir "$DIR_NOAUTH" --no-auth --idle-timeout 5m 2>&1)
NOAUTH_CANVAS_DIR=$(echo "$OUT_NOAUTH" | sed -n '1p')
NOAUTH_CANVAS_URL=$(echo "$OUT_NOAUTH" | sed -n '2p')
if [ -f "$DIR_NOAUTH/daemon.json" ]; then
  ok "--no-auth: daemon started"
else
  bad "--no-auth: daemon started"
fi
if grep -q '?t=' <<<"$NOAUTH_CANVAS_URL"; then
  bad "--no-auth: printed canvas URL should carry no token query param (got $NOAUTH_CANVAS_URL)"
else
  ok "--no-auth: printed canvas URL carries no token query param"
fi
# The canvas has no index.html yet -- write one so the 200 asserted below
# really does prove --no-auth let the request through. Without a file the
# request would 404 for lack of content (auth blocking is a 401), and the
# assertion would fail for the wrong reason.
echo '<html><body>no-auth e2e</body></html>' >"$NOAUTH_CANVAS_DIR/index.html"
STATUS=$(curl -s -o /dev/null -w '%{http_code}' "$NOAUTH_CANVAS_URL")
if [ "$STATUS" = "200" ]; then
  ok "--no-auth: request with no token at all gets 200"
else
  bad "--no-auth: request with no token at all gets 200 (got $STATUS)"
fi
"$BIN" stop --dir "$DIR_NOAUTH" >/dev/null 2>&1 || true

# --- Scenario 7: stop cleanly stops the daemon, canvas files survive ---
log "Scenario 7: stop cleanly stops the daemon; canvas files survive"
STOP_OUT=$("$BIN" stop --dir "$DIR1" 2>&1)
if wait_for_file_gone "$DIR1/daemon.json" 5; then
  ok "state file removed after stop"
else
  bad "state file removed after stop"
fi
if [ -n "${PID1:-}" ] && ! kill -0 "$PID1" 2>/dev/null; then
  ok "daemon process exited after stop"
else
  bad "daemon process exited after stop"
fi
if [ -f "$CANVAS_DIR/index.html" ]; then
  ok "canvas files still exist on disk after stop"
else
  bad "canvas files still exist on disk after stop"
fi
echo "(stop said: $STOP_OUT)"
}

group_idle() {
# --- Scenario 8: idle-exit ---
log "Scenario 8: daemon exits on its own after --idle-timeout with no SSE clients"
DIR5="$WORKDIR/s5"
use_port
"$BIN" add idle-test --dir "$DIR5" --idle-timeout 3s >/dev/null
if [ -f "$DIR5/daemon.json" ]; then
  ok "idle-exit scenario: daemon started"
else
  bad "idle-exit scenario: daemon started"
fi
if wait_for_file_gone "$DIR5/daemon.json" 12; then
  ok "daemon exited on its own within bounded wait after idle timeout"
else
  bad "daemon exited on its own within bounded wait after idle timeout"
fi

}

group_lifecycle() {
# --- Scenario 9: stale-pid recovery ---
log "Scenario 9: stale-pid recovery after a simulated crash"
DIR6="$WORKDIR/s6"
use_port
"$BIN" add stale-test --dir "$DIR6" >/dev/null
PID6=$(pid_of_state "$DIR6/daemon.json")
if [ -z "${PID6:-}" ]; then
  bad "stale-pid scenario: got a pid to kill"
else
  kill -9 "$PID6" 2>/dev/null || true
  # Give the OS a moment to reap the process.
  DEADLINE=$((SECONDS + 5))
  while kill -0 "$PID6" 2>/dev/null && [ $SECONDS -lt $DEADLINE ]; do sleep 0.2; done

  RECOVER_OUT=$("$BIN" add stale-test-2 --dir "$DIR6" 2>&1)
  RECOVER_RC=$?
  # The recovering `add` must itself succeed. This replaces a block that
  # computed the same exit status and then discarded it in an empty `if`,
  # which also read `$?` after an assignment (the assignment's status, not the
  # command's) and so could never have been meaningful.
  if [ "$RECOVER_RC" -eq 0 ]; then
    ok "stale-pid scenario: the recovering add exited 0"
  else
    bad "stale-pid scenario: the recovering add exited 0 (rc=$RECOVER_RC: $RECOVER_OUT)"
  fi
  if [ -f "$DIR6/daemon.json" ]; then
    NEWPID=$(pid_of_state "$DIR6/daemon.json")
    if [ -n "${NEWPID:-}" ] && [ "$NEWPID" != "$PID6" ] && kill -0 "$NEWPID" 2>/dev/null; then
      ok "stale state detected and a fresh daemon was spawned (old pid $PID6, new pid $NEWPID)"
    else
      bad "stale state detected and a fresh daemon was spawned"
    fi
  else
    bad "stale state detected and a fresh daemon was spawned (no state file after recovery)"
  fi
fi
stop_and_verify "$DIR6" "stale-pid scenario"

# --- Scenario 10: double-start race converges on one daemon ---
log "Scenario 10: concurrent adds converge on exactly one daemon"
DIR7="$WORKDIR/s7"
use_port
# Keep the racers' output inside $WORKDIR so the EXIT trap cleans it up, and
# so the diagnostics dump below can still read it (the previous /tmp files
# were captured but never examined, then deleted -- which is why the one
# historical flake here was never characterized).
RACE_OUT_A="$WORKDIR/race-a.out"
RACE_OUT_B="$WORKDIR/race-b.out"
S10_FAIL_START=$FAIL
"$BIN" add race-a --dir "$DIR7" >"$RACE_OUT_A" 2>&1 &
RACE_PID_A=$!
"$BIN" add race-b --dir "$DIR7" >"$RACE_OUT_B" 2>&1 &
RACE_PID_B=$!
wait "$RACE_PID_A"
RACE_RC_A=$?
wait "$RACE_PID_B"
RACE_RC_B=$?

# Assert both racers actually succeeded. `add` calls daemon.Ensure BEFORE it
# creates the canvas, so a racer that loses the spawn lock (or whose health
# re-check misses) exits non-zero without ever creating its canvas. Without
# this check that surfaces further down as the much vaguer "both racing
# canvases exist" failure, hiding which racer failed and why.
if [ "$RACE_RC_A" -eq 0 ] && [ "$RACE_RC_B" -eq 0 ]; then
  ok "double-start race: both racers exited 0"
else
  bad "double-start race: both racers exited 0 (race-a=$RACE_RC_A, race-b=$RACE_RC_B)"
fi

if wait_for_file "$DIR7/daemon.json" 15; then
  ok "double-start race: a daemon came up"
else
  bad "double-start race: a daemon came up"
fi

# A losing racer may still be exiting. Wait for convergence on the actual
# daemon PID, not a fixed settle interval or a particular binary name.
RACE_PID=$(pid_of_state "$DIR7/daemon.json")
DEADLINE=$((SECONDS + 5))
while :; do
  MATCHES=$(pgrep -f " serve --dir $DIR7( |$)" 2>/dev/null)
  if [ -n "$RACE_PID" ] && [ "$MATCHES" = "$RACE_PID" ]; then break; fi
  if [ "$SECONDS" -ge "$DEADLINE" ]; then break; fi
  sleep 0.1
done
MATCHING_PIDS=$(printf '%s\n' "$MATCHES" | grep -c '^[0-9]')
if [ -n "$RACE_PID" ] && [ "$MATCHES" = "$RACE_PID" ]; then
  ok "exactly one 'scrim serve' process is running for the racing dir (found $MATCHING_PIDS)"
else
  bad "exactly one 'scrim serve' process is running for the racing dir (found $MATCHING_PIDS)"
fi

LIST_OUT=$("$BIN" list --dir "$DIR7" 2>&1)
if grep -q "race-a" <<<"$LIST_OUT" && grep -q "race-b" <<<"$LIST_OUT"; then
  ok "both racing canvases exist against the single converged daemon"
else
  bad "both racing canvases exist against the single converged daemon"
fi

# On any scenario-10 failure, dump everything needed to diagnose it. This
# scenario is timing-sensitive and has historically failed only under
# conditions nobody could reproduce afterwards, so the evidence has to be
# emitted at failure time -- there is no second chance to collect it.
if [ "$FAIL" -ne "$S10_FAIL_START" ]; then
  printf '  --- scenario 10 diagnostics ---\n'
  # Indent for readability, and redact both URL-borne secrets -- these
  # diagnostics land in CI logs and this repo is public. "?t=" is the
  # capability token; "?k=" is a hub link-grant secret. This scenario does no
  # sharing so no "?k=" can appear in its output today, but redacting only the
  # secret that happens to be reachable is how the next reuse of this block
  # leaks the other one.
  printf '  race-a exit=%s output:\n' "$RACE_RC_A"
  if [ -s "$RACE_OUT_A" ]; then redact_secrets <"$RACE_OUT_A" | sed 's/^/    /'; else printf '    (empty)\n'; fi
  printf '  race-b exit=%s output:\n' "$RACE_RC_B"
  if [ -s "$RACE_OUT_B" ]; then redact_secrets <"$RACE_OUT_B" | sed 's/^/    /'; else printf '    (empty)\n'; fi
  printf '  daemon log (%s):\n' "$DIR7/daemon.log"
  if [ -s "$DIR7/daemon.log" ]; then redact_secrets <"$DIR7/daemon.log" | sed 's/^/    /'; else printf '    (absent or empty)\n'; fi
  printf '  canvases on disk:\n'
  # shellcheck disable=SC2012 # canvas ids are validated [A-Za-z0-9._-]; ls is fine here
  S10_CANVASES=$(ls -1 "$DIR7/canvases" 2>/dev/null | sed 's/^/    /')
  printf '%s\n' "${S10_CANVASES:-    (none)}"
  printf '  matching processes:\n'
  # shellcheck disable=SC2009 # we want the full argv, and `pgrep -a` is not portable to macOS
  S10_PS=$(ps -Ao pid,ppid,command | grep "serve --dir $DIR7" | grep -v grep | sed 's/^/    /' || true)
  printf '%s\n' "${S10_PS:-    (none)}"
  printf '  --- end diagnostics ---\n'
fi

stop_and_verify "$DIR7" "double-start race"

# --- Scenario 11: open prints the URL by default and never launches a
# browser unless explicitly opted in (--browser or SCRIM_OPEN_BROWSER=1) ---
# A stub "open"/"xdg-open" is put on PATH ahead of the real one so the
# opt-in case can assert a launch was actually attempted without ever
# popping a real browser tab on the machine running this script.
log "Scenario 11: open prints the URL by default (no browser launch); --browser/SCRIM_OPEN_BROWSER opts in"
DIR_OPEN="$WORKDIR/s-open"
use_port
"$BIN" add open-test --dir "$DIR_OPEN" --idle-timeout 5m >/dev/null

STUB_BIN_DIR="$WORKDIR/stub-bin"
mkdir -p "$STUB_BIN_DIR"
BROWSER_MARKER="$WORKDIR/browser-launch-marker"
case "$(uname -s)" in
Darwin) STUB_CMD_NAME="open" ;;
Linux) STUB_CMD_NAME="xdg-open" ;;
*) STUB_CMD_NAME="" ;;
esac
if [ -n "$STUB_CMD_NAME" ]; then
  cat >"$STUB_BIN_DIR/$STUB_CMD_NAME" <<EOF
#!/usr/bin/env bash
echo "\$@" > "$BROWSER_MARKER"
EOF
  chmod +x "$STUB_BIN_DIR/$STUB_CMD_NAME"
fi

# (a) default: no --browser, no env -- prints the URL, exits 0, and the
# stub is never invoked (no "could not open a browser" notice either, since
# openBrowser is never even called).
rm -f "$BROWSER_MARKER"
OPEN_OUT=$(PATH="$STUB_BIN_DIR:$PATH" "$BIN" open open-test --dir "$DIR_OPEN" 2>"$WORKDIR/open.stderr")
OPEN_STATUS=$?
OPEN_ERR=$(cat "$WORKDIR/open.stderr")
if [ "$OPEN_STATUS" -eq 0 ]; then
  ok "open (default) exits 0"
else
  bad "open (default) exits 0 (got $OPEN_STATUS)"
fi
if grep -q "^http://" <<<"$OPEN_OUT"; then
  ok "open (default) prints the canvas URL to stdout"
else
  bad "open (default) prints the canvas URL to stdout"
fi
if [ -f "$BROWSER_MARKER" ]; then
  bad "open (default) must NOT launch a browser (stub was invoked)"
else
  ok "open (default) does not launch a browser"
fi
if grep -q "could not open a browser" <<<"$OPEN_ERR"; then
  bad "open (default) must not print the auto-open notice (browser launch was never attempted)"
else
  ok "open (default) prints no auto-open notice"
fi
if grep -q "browser launch is opt-in" <<<"$OPEN_ERR"; then
  ok "open (default) prints the opt-in hint on stderr"
else
  bad "open (default) prints the opt-in hint on stderr"
fi

# (b) --browser opts in: same URL on stdout, plus an actual launch attempt.
if [ -n "$STUB_CMD_NAME" ]; then
  rm -f "$BROWSER_MARKER"
  OPEN_OUT=$(PATH="$STUB_BIN_DIR:$PATH" "$BIN" open open-test --dir "$DIR_OPEN" --browser 2>"$WORKDIR/open.stderr")
  OPEN_STATUS=$?
  if [ "$OPEN_STATUS" -eq 0 ]; then
    ok "open --browser exits 0"
  else
    bad "open --browser exits 0 (got $OPEN_STATUS)"
  fi
  if [ -f "$BROWSER_MARKER" ]; then
    ok "open --browser attempts a browser launch (stub invoked)"
  else
    bad "open --browser attempts a browser launch (stub invoked)"
  fi
else
  skip "Scenario 11(b): no stub command for uname -s=$(uname -s)"
fi

# (c) SCRIM_OPEN_BROWSER=1 opts in persistently, without the flag.
if [ -n "$STUB_CMD_NAME" ]; then
  rm -f "$BROWSER_MARKER"
  OPEN_OUT=$(PATH="$STUB_BIN_DIR:$PATH" SCRIM_OPEN_BROWSER=1 "$BIN" open open-test --dir "$DIR_OPEN" 2>"$WORKDIR/open.stderr")
  OPEN_STATUS=$?
  if [ "$OPEN_STATUS" -eq 0 ]; then
    ok "SCRIM_OPEN_BROWSER=1 open exits 0"
  else
    bad "SCRIM_OPEN_BROWSER=1 open exits 0 (got $OPEN_STATUS)"
  fi
  if [ -f "$BROWSER_MARKER" ]; then
    ok "SCRIM_OPEN_BROWSER=1 attempts a browser launch without --browser (stub invoked)"
  else
    bad "SCRIM_OPEN_BROWSER=1 attempts a browser launch without --browser (stub invoked)"
  fi
else
  skip "Scenario 11(c): no stub command for uname -s=$(uname -s)"
fi

rm -f "$WORKDIR/open.stderr" "$BROWSER_MARKER"

# --- Scenario 11b: link is permanently print-only -- no flag, no env var
# reaches it (it doesn't even parse --browser), so the only thing worth
# proving here is that it prints the canonical URL and never attempts a
# launch, reusing the same PATH-stub trick as scenario 11. ---
log "Scenario 11b: link prints the canonical URL and never launches a browser"
if [ -n "$STUB_CMD_NAME" ]; then
  rm -f "$BROWSER_MARKER"
  LINK_OUT=$(PATH="$STUB_BIN_DIR:$PATH" SCRIM_OPEN_BROWSER=1 "$BIN" link open-test --dir "$DIR_OPEN" 2>"$WORKDIR/link.stderr")
  LINK_STATUS=$?
  LINK_ERR=$(cat "$WORKDIR/link.stderr")
  if [ "$LINK_STATUS" -eq 0 ]; then
    ok "link <id> exits 0"
  else
    bad "link <id> exits 0 (got $LINK_STATUS)"
  fi
  if grep -q "^http://" <<<"$LINK_OUT"; then
    ok "link <id> prints the canvas URL to stdout"
  else
    bad "link <id> prints the canvas URL to stdout"
  fi
  if [ -f "$BROWSER_MARKER" ]; then
    bad "link <id> must NOT launch a browser, even with SCRIM_OPEN_BROWSER=1 set (stub was invoked)"
  else
    ok "link <id> does not launch a browser, even with SCRIM_OPEN_BROWSER=1 set"
  fi
  if grep -q "browser launch is opt-in" <<<"$LINK_ERR"; then
    bad "link <id> must not print open's opt-in hint (link has no launch path to hint about)"
  else
    ok "link <id> prints no opt-in hint"
  fi
  rm -f "$WORKDIR/link.stderr" "$BROWSER_MARKER"
else
  skip "Scenario 11b: no stub command for uname -s=$(uname -s)"
fi

"$BIN" stop --dir "$DIR_OPEN" >/dev/null 2>&1 || true

# --- Scenario 12: version-skew restart ---
# The actual browser-launch exec (open/xdg-open/cmd) is exercised via the
# PATH-stub trick in scenario 11 above -- the platform command-selection
# logic itself (internal/openurl) is covered by unit tests; see
# internal/openurl/openurl_test.go.
log "Scenario 12: a CLI built at a different version transparently restarts a mismatched daemon"
DIR8="$WORKDIR/s8"
BIN2="$WORKDIR/.e2e-scrim-v2"
use_port
"$BIN" add version-test --dir "$DIR8" --idle-timeout 5m >/dev/null
PID8=$(pid_of_state "$DIR8/daemon.json")
if [ -n "${PID8:-}" ] && kill -0 "$PID8" 2>/dev/null; then
  ok "version-skew scenario: initial daemon started (pid $PID8)"
else
  bad "version-skew scenario: initial daemon started"
fi

# $BIN's own version is whatever `go build` picked up automatically (a git
# commit hash, since this is a git checkout) -- an explicit -ldflags override
# here is guaranteed to differ from it, without relying on the "dev" sentinel
# exemption (which deliberately skips this check).
if (cd "$REPO_ROOT" && go build -ldflags "-X github.com/jedwards1230/scrim/internal/version.Version=v9.9.9-e2e" -o "$BIN2" .); then
  ok "version-skew scenario: built a second binary at a distinct explicit version"
else
  bad "version-skew scenario: built a second binary at a distinct explicit version"
fi

# `list` self-starts (calls daemon.Ensure) without creating a new canvas.
"$BIN2" list --dir "$DIR8" >/dev/null 2>&1

RESTARTED=0
NEWPID8=""
DEADLINE=$((SECONDS + 15))
while [ $SECONDS -lt $DEADLINE ]; do
  NEWPID8=$(pid_of_state "$DIR8/daemon.json" 2>/dev/null)
  if [ -n "${NEWPID8:-}" ] && [ "$NEWPID8" != "$PID8" ] && kill -0 "$NEWPID8" 2>/dev/null; then
    RESTARTED=1
    break
  fi
  sleep 0.2
done

if [ "$RESTARTED" -eq 1 ]; then
  ok "version-mismatched daemon (pid $PID8) was replaced by a fresh one (pid $NEWPID8)"
else
  bad "version-mismatched daemon (pid $PID8) was replaced by a fresh one"
fi
if [ -n "${PID8:-}" ] && ! kill -0 "$PID8" 2>/dev/null; then
  ok "old daemon process (pid $PID8) actually exited"
else
  bad "old daemon process (pid $PID8) actually exited"
fi
if grep -q "v9.9.9-e2e" "$DIR8/daemon.json" 2>/dev/null; then
  ok "new daemon's state file reports the new CLI's version"
else
  bad "new daemon's state file reports the new CLI's version"
fi

"$BIN2" stop --dir "$DIR8" >/dev/null 2>&1 || true
}

group_sse() {
# --- Scenario 13: stop succeeds promptly despite an open SSE connection ---
# Regression test for issue #11: a browser tab left open on a canvas holds
# its SSE connection open indefinitely, which used to block
# http.Server.Shutdown from completing until its own 5s internal deadline --
# often racing past `stop`'s own ~5s wait window and reporting a spurious
# timeout even though the daemon went on to exit anyway.
log "Scenario 13: stop succeeds within a few seconds despite an open SSE connection (issue #11)"
DIR9="$WORKDIR/s9"
use_port
OUT9=$("$BIN" add sse-stop-test --dir "$DIR9" --idle-timeout 5m 2>&1)
CANVAS_DIR9=$(echo "$OUT9" | sed -n '1p')
CANVAS_URL9=$(echo "$OUT9" | sed -n '2p')
echo '<html><body>sse-stop e2e</body></html>' >"$CANVAS_DIR9/index.html"

EVENTS_URL9="$(with_events_path "$CANVAS_URL9")"
STATUS_URL9="$(with_status_path "$CANVAS_URL9")"
SSE_OUT9="$WORKDIR/sse-stop-out.txt"
: >"$SSE_OUT9"
# A query token now redirects (302) rather than serving the request
# directly (see internal/server/auth.go), which would prevent this
# long-lived streaming connection from ever registering. Prime a cookie
# with a quick, redirect-followed throwaway request first, then open the
# actual SSE connection cookie-authenticated (no token in its URL at all,
# exactly like a real browser's own EventSource) so it's server directly
# rather than redirected.
JAR9="$WORKDIR/jar9.txt"
curl -fsS -L -o /dev/null -b "$JAR9" -c "$JAR9" "$CANVAS_URL9"
# --max-time is a generous safety net against a leaked process if an
# assertion below fails partway through -- it's well beyond how long this
# scenario should ever actually take, and the connection is explicitly
# killed right after use regardless of pass/fail.
curl -fsS -N --max-time 60 -b "$JAR9" "$(strip_query "$EVENTS_URL9")" >"$SSE_OUT9" 2>/dev/null &
SSE_CURL_PID=$!

if wait_for_sse "$STATUS_URL9" "$SSE_CURL_PID"; then
  ok "sse-stop scenario: SSE connection is open and registered with the hub before stop"
else
  bad "sse-stop scenario: SSE connection is open and registered with the hub before stop (hub sse_clients never reached 1)"
fi

STOP_START=$SECONDS
STOP_OUT9=$("$BIN" stop --dir "$DIR9" 2>&1)
STOP_STATUS=$?
STOP_ELAPSED=$((SECONDS - STOP_START))

if [ "$STOP_STATUS" -eq 0 ]; then
  ok "sse-stop scenario: stop exits 0 despite an open SSE connection (was: timed out waiting for daemon to stop)"
else
  bad "sse-stop scenario: stop exits 0 despite an open SSE connection (exit $STOP_STATUS: $STOP_OUT9)"
fi
if [ "$STOP_ELAPSED" -le 4 ]; then
  ok "sse-stop scenario: stop completed in ${STOP_ELAPSED}s (bounded well under the old ~5s timeout)"
else
  bad "sse-stop scenario: stop completed in ${STOP_ELAPSED}s, want <= 4s"
fi
if wait_for_file_gone "$DIR9/daemon.json" 5; then
  ok "sse-stop scenario: state file removed after stop"
else
  bad "sse-stop scenario: state file removed after stop"
fi

# Clean up the SSE connection regardless of how the assertions above went --
# by now the daemon should already have closed it on its way out, but kill
# it explicitly rather than relying on that.
kill "$SSE_CURL_PID" 2>/dev/null || true
wait "$SSE_CURL_PID" 2>/dev/null || true

# --- Scenario 14: SIGTERM to the daemon exits promptly despite an open SSE
# connection (issue #11, the ctx.Done() path specifically) ---
# Scenario 13 covers `scrim stop`, which goes through initiateShutdown /
# s.stopCh. A signal delivered straight to the daemon process instead goes
# through Run's ctx.Done() case (signal.NotifyContext in cli/serve.go) --
# a separate path that shipped without hub.closeAll wired in, even after
# PR #12's fix for the stop path. This sends SIGTERM directly to the daemon
# process (not via `scrim stop`) to exercise that path specifically.
log "Scenario 14: SIGTERM to the daemon process exits promptly despite an open SSE connection (issue #11, ctx.Done path)"
DIR10="$WORKDIR/s10"
use_port
OUT10=$("$BIN" add sigterm-test --dir "$DIR10" --idle-timeout 5m 2>&1)
CANVAS_DIR10=$(echo "$OUT10" | sed -n '1p')
CANVAS_URL10=$(echo "$OUT10" | sed -n '2p')
echo '<html><body>sigterm e2e</body></html>' >"$CANVAS_DIR10/index.html"

EVENTS_URL10="$(with_events_path "$CANVAS_URL10")"
STATUS_URL10="$(with_status_path "$CANVAS_URL10")"
SSE_OUT10="$WORKDIR/sse-sigterm-out.txt"
: >"$SSE_OUT10"
# See the identical comment in Scenario 13: prime a cookie via a
# redirect-followed throwaway request, then open the actual SSE connection
# cookie-authenticated so it's served directly instead of redirected.
JAR10="$WORKDIR/jar10.txt"
curl -fsS -L -o /dev/null -b "$JAR10" -c "$JAR10" "$CANVAS_URL10"
curl -fsS -N --max-time 60 -b "$JAR10" "$(strip_query "$EVENTS_URL10")" >"$SSE_OUT10" 2>/dev/null &
SSE_CURL_PID10=$!

if wait_for_sse "$STATUS_URL10" "$SSE_CURL_PID10"; then
  ok "sigterm scenario: SSE connection is open and registered with the hub before signal"
else
  bad "sigterm scenario: SSE connection is open and registered with the hub before signal (hub sse_clients never reached 1)"
fi

PID10=$(pid_of_state "$DIR10/daemon.json")
SIGTERM_START=$SECONDS
kill -TERM "$PID10" 2>/dev/null || true

SIGTERM_DEADLINE=$((SECONDS + 5))
EXITED10=0
while [ $SECONDS -lt $SIGTERM_DEADLINE ]; do
  if ! kill -0 "$PID10" 2>/dev/null; then
    EXITED10=1
    break
  fi
  sleep 0.1
done
SIGTERM_ELAPSED=$((SECONDS - SIGTERM_START))

if [ "$EXITED10" -eq 1 ]; then
  ok "sigterm scenario: daemon process exited after SIGTERM despite an open SSE connection (${SIGTERM_ELAPSED}s)"
else
  bad "sigterm scenario: daemon process exited after SIGTERM despite an open SSE connection"
fi
if [ "$SIGTERM_ELAPSED" -le 4 ]; then
  ok "sigterm scenario: exited in ${SIGTERM_ELAPSED}s (bounded well under the old ~5s timeout)"
else
  bad "sigterm scenario: exited in ${SIGTERM_ELAPSED}s, want <= 4s"
fi
if wait_for_file_gone "$DIR10/daemon.json" 5; then
  ok "sigterm scenario: state file removed after SIGTERM"
else
  bad "sigterm scenario: state file removed after SIGTERM"
fi

kill "$SSE_CURL_PID10" 2>/dev/null || true
wait "$SSE_CURL_PID10" 2>/dev/null || true
}

group_canvas() {
# --- Scenario 15: index.md renders via the skeleton, and SSE live-reload
# still fires when the markdown file itself is touched ---
log "Scenario 15: a canvas with only index.md renders via goldmark + the skeleton, and SSE live-reload works when the .md file is touched"
DIR11="$WORKDIR/s11"
use_port
OUT11=$("$BIN" add md-test --dir "$DIR11" --idle-timeout 5m 2>&1)
CANVAS_DIR11=$(echo "$OUT11" | sed -n '1p')
CANVAS_URL11=$(echo "$OUT11" | sed -n '2p')
printf '# Hello Markdown\n\nSome *body* text.\n' >"$CANVAS_DIR11/index.md"

# A valid query token now redirects (302) to a token-stripped URL rather
# than serving the request directly (see internal/server/auth.go) -- follow
# it (-L), picking up and resending the cookie it sets along the way
# (-b/-c a jar), just like a real browser would.
JAR11="$WORKDIR/jar11.txt"
SHELL11=$(curl -fsS -L -b "$JAR11" -c "$JAR11" "$CANVAS_URL11" || true)
if grep -q 'id="menu-btn"' <<<"$SHELL11"; then
  ok "index.md scenario: the canvas root serves the shell"
else
  bad "index.md scenario: the canvas root serves the shell"
fi
# Content assertions run against the framed canvas the shell points at.
BODY11=$(fetch_frame "$JAR11" "$CANVAS_URL11")
if grep -q "<h1 id=\"hello-markdown\">Hello Markdown</h1>" <<<"$BODY11"; then
  ok "index.md scenario: response contains goldmark-rendered heading"
else
  bad "index.md scenario: response contains goldmark-rendered heading"
fi
if grep -q "scrim:skeleton" <<<"$BODY11"; then
  ok "index.md scenario: response is wrapped in scrim's skeleton"
else
  bad "index.md scenario: response is wrapped in scrim's skeleton"
fi
if grep -q 'scrim: "ready"' <<<"$BODY11" && grep -q "<script>" <<<"$BODY11"; then
  ok "index.md scenario: response contains the injected reload listener <script>"
else
  bad "index.md scenario: response contains the injected reload listener <script>"
fi

# Authenticate the long-lived SSE connection via the cookie JAR11 already
# holds (from the request above), not the query token -- exactly like a
# real browser's own EventSource connection (see the identical pattern and
# comment in Scenario 3) -- so it's served directly instead of redirected.
EVENTS_URL11="$(with_events_path "$CANVAS_URL11")"
SSE_OUT11="$WORKDIR/sse-md-out.txt"
: >"$SSE_OUT11"
curl -fsS -N --max-time 12 -b "$JAR11" "$(strip_query "$EVENTS_URL11")" >"$SSE_OUT11" 2>/dev/null &
CURL_PID11=$!
wait_for_sse "$(with_status_path "$CANVAS_URL11")" "$CURL_PID11" || bad "Markdown SSE client did not register before the file change"
printf '# Hello Markdown\n\nUpdated *body* text.\n' >"$CANVAS_DIR11/index.md"

SSE_DEADLINE11=$((SECONDS + 6))
GOT_RELOAD11=0
while [ $SECONDS -lt $SSE_DEADLINE11 ]; do
  if grep -q "event: reload" "$SSE_OUT11" 2>/dev/null; then
    GOT_RELOAD11=1
    break
  fi
  sleep 0.2
done
kill "$CURL_PID11" 2>/dev/null || true
wait "$CURL_PID11" 2>/dev/null || true

if [ "$GOT_RELOAD11" -eq 1 ]; then
  ok "index.md scenario: SSE reload event received within 6s of touching the .md file"
else
  bad "index.md scenario: SSE reload event received within 6s of touching the .md file"
fi
"$BIN" stop --dir "$DIR11" >/dev/null 2>&1 || true

# --- Scenario 16: a bare HTML fragment (no doctype/html tag) is wrapped in
# the skeleton ---
log "Scenario 16: an HTML fragment with no doctype/html wrapper renders wrapped in the skeleton"
DIR12="$WORKDIR/s12"
use_port
OUT12=$("$BIN" add fragment-test --dir "$DIR12" --idle-timeout 5m 2>&1)
CANVAS_DIR12=$(echo "$OUT12" | sed -n '1p')
CANVAS_URL12=$(echo "$OUT12" | sed -n '2p')
printf '<h1>Just a fragment</h1>\n<p>no doctype or html tag here</p>\n' >"$CANVAS_DIR12/index.html"

# Load the shell (following the token-stripping redirect with a jar, same as
# Scenario 15), then read the canvas itself through its frame URL.
BODY12=$(fetch_frame "$WORKDIR/jar12.txt" "$CANVAS_URL12")
if grep -q "Just a fragment" <<<"$BODY12"; then
  ok "fragment scenario: response contains the fragment's original content"
else
  bad "fragment scenario: response contains the fragment's original content"
fi
if grep -q 'name="viewport"' <<<"$BODY12" && grep -q "scrim:skeleton" <<<"$BODY12"; then
  ok "fragment scenario: response contains the skeleton's viewport meta tag and marker"
else
  bad "fragment scenario: response contains the skeleton's viewport meta tag and marker"
fi
"$BIN" stop --dir "$DIR12" >/dev/null 2>&1 || true

# --- Scenario 17: a complete HTML document passes through unwrapped ---
log "Scenario 17: a complete HTML document (with <!doctype html>) is served byte-equivalent to the original modulo reload-script injection only"
DIR13="$WORKDIR/s13"
use_port
OUT13=$("$BIN" add complete-test --dir "$DIR13" --idle-timeout 5m 2>&1)
CANVAS_DIR13=$(echo "$OUT13" | sed -n '1p')
CANVAS_URL13=$(echo "$OUT13" | sed -n '2p')
printf '<!doctype html>\n<html><head><title>e2e complete</title></head><body><h1>Complete Doc</h1></body></html>\n' >"$CANVAS_DIR13/index.html"

# Load the shell (following the token-stripping redirect with a jar, same as
# Scenario 15), then assert against the framed canvas: the "a complete document
# is NOT skeleton-wrapped" invariant lives with the canvas content, which the
# shell frames rather than rewrites.
BODY13=$(fetch_frame "$WORKDIR/jar13.txt" "$CANVAS_URL13")
if grep -q "<title>e2e complete</title>" <<<"$BODY13" && grep -q "<h1>Complete Doc</h1>" <<<"$BODY13"; then
  ok "complete-document scenario: original document content is present verbatim"
else
  bad "complete-document scenario: original document content is present verbatim"
fi
if grep -q "scrim:skeleton" <<<"$BODY13"; then
  bad "complete-document scenario: skeleton must NOT be applied to a complete document (found scrim:skeleton marker)"
else
  ok "complete-document scenario: skeleton is not applied (no scrim:skeleton marker)"
fi
DOCTYPE_COUNT13=$(echo "$BODY13" | grep -oi "<!doctype" | wc -l | tr -d ' ')
HTML_TAG_COUNT13=$(echo "$BODY13" | grep -oi "<html" | wc -l | tr -d ' ')
if [ "$DOCTYPE_COUNT13" = "1" ] && [ "$HTML_TAG_COUNT13" = "1" ]; then
  ok "complete-document scenario: no double-wrapping (exactly one <!doctype> and one <html> tag)"
else
  bad "complete-document scenario: no double-wrapping (found $DOCTYPE_COUNT13 <!doctype>, $HTML_TAG_COUNT13 <html> tags)"
fi
if grep -q 'name="viewport"' <<<"$BODY13"; then
  bad "complete-document scenario: no duplicate viewport tag introduced by the skeleton (found one, original had none)"
else
  ok "complete-document scenario: no viewport tag introduced by the skeleton (original had none)"
fi
if grep -q 'scrim: "ready"' <<<"$BODY13" && grep -q "<script>" <<<"$BODY13"; then
  ok "complete-document scenario: reload-script injection still applies"
else
  bad "complete-document scenario: reload-script injection still applies"
fi
"$BIN" stop --dir "$DIR13" >/dev/null 2>&1 || true

# --- Scenario 18: add --title/--desc/--icon renders in the dashboard gallery ---
log "Scenario 18: add --title/--desc/--icon renders in the dashboard gallery"
DIR14="$WORKDIR/s14"
use_port
"$BIN" add gallery-test --title "Gallery Title" --desc "Gallery Desc" --icon "🎨" --dir "$DIR14" --idle-timeout 5m >/dev/null
if [ -f "$DIR14/daemon.json" ]; then
  ok "gallery scenario: daemon started"
else
  bad "gallery scenario: daemon started"
fi

# `open` with no id prints the dashboard's own (token-qualified) URL on its
# first stdout line and always exits 0, whether or not a real browser is
# available (see Scenario 11) -- the same mechanism used there to get a
# fully-qualified URL without hardcoding the auth token here.
#
# The dashboard URL carries a valid query token, which now redirects (302) to
# a token-stripped URL rather than serving the request directly (see
# internal/server/auth.go) -- follow it (-L), picking up and resending the
# cookie it sets along the way (-b/-c a jar), just like a real browser would
# (same pattern as Scenario 5/21).
DASHBOARD_URL14=$("$BIN" open --dir "$DIR14" 2>/dev/null | head -1)
JAR14="$WORKDIR/jar14.txt"
BODY14=$(curl -fsS -L -b "$JAR14" -c "$JAR14" "$DASHBOARD_URL14" || true)
if grep -q "Gallery Title" <<<"$BODY14"; then
  ok "gallery scenario: dashboard HTML contains the canvas title"
else
  bad "gallery scenario: dashboard HTML contains the canvas title"
fi
if grep -q "Gallery Desc" <<<"$BODY14"; then
  ok "gallery scenario: dashboard HTML contains the canvas description"
else
  bad "gallery scenario: dashboard HTML contains the canvas description"
fi
if grep -q "🎨" <<<"$BODY14"; then
  ok "gallery scenario: dashboard HTML contains the canvas icon"
else
  bad "gallery scenario: dashboard HTML contains the canvas icon"
fi
"$BIN" stop --dir "$DIR14" >/dev/null 2>&1 || true

# --- Scenario 19: snap + snaps are pure filesystem operations (no daemon) ---
log "Scenario 19: snap + snaps are pure filesystem operations, no daemon required"
DIR15="$WORKDIR/s15"
use_port
CANVAS_DIR15=$("$BIN" path snaptest --dir "$DIR15")
mkdir -p "$CANVAS_DIR15"
echo '<html><body>v1</body></html>' >"$CANVAS_DIR15/index.html"

SNAP_OUT=$("$BIN" snap snaptest --label mysnap --dir "$DIR15" 2>&1)
if [ -f "$DIR15/daemon.json" ]; then
  bad "snap scenario: snap did not self-start the daemon (found daemon.json)"
else
  ok "snap scenario: snap did not self-start the daemon"
fi
if grep -q "mysnap" <<<"$SNAP_OUT"; then
  ok "snap scenario: snap reports the label"
else
  bad "snap scenario: snap reports the label"
fi

SNAPS_OUT=$("$BIN" snaps snaptest --dir "$DIR15" 2>&1)
if grep -q "mysnap" <<<"$SNAPS_OUT"; then
  ok "snaps scenario: snaps lists the snapshot"
else
  bad "snaps scenario: snaps lists the snapshot"
fi

# --- Scenario 20: modify after a snapshot, then revert restores it ---
log "Scenario 20: modify after a snapshot, then revert (default: latest) restores the pre-modification contents"
DIR16="$WORKDIR/s16"
use_port
CANVAS_DIR16=$("$BIN" path reverttest --dir "$DIR16")
mkdir -p "$CANVAS_DIR16"
echo '<html><body>pre-modification</body></html>' >"$CANVAS_DIR16/index.html"

"$BIN" snap reverttest --dir "$DIR16" >/dev/null 2>&1

echo '<html><body>MODIFIED</body></html>' >"$CANVAS_DIR16/index.html"
echo "extra" >"$CANVAS_DIR16/extra.txt"

"$BIN" revert reverttest --dir "$DIR16" >/dev/null 2>&1
if [ -f "$DIR16/daemon.json" ]; then
  bad "revert scenario: revert did not self-start the daemon (found daemon.json)"
else
  ok "revert scenario: revert did not self-start the daemon"
fi
if grep -q "pre-modification" "$CANVAS_DIR16/index.html" 2>/dev/null; then
  ok "revert scenario: canvas contents match the pre-modification snapshot"
else
  bad "revert scenario: canvas contents match the pre-modification snapshot"
fi
if [ ! -f "$CANVAS_DIR16/extra.txt" ]; then
  ok "revert scenario: a file added after the snapshot is gone post-revert (replace, not merge)"
else
  bad "revert scenario: a file added after the snapshot is gone post-revert (replace, not merge)"
fi

# revert takes its own "prerevert" safety snapshot of the pre-revert state
# before restoring -- confirm it actually did.
PREREVERT_SNAPS=$("$BIN" snaps reverttest --dir "$DIR16" 2>&1)
if grep -q "prerevert" <<<"$PREREVERT_SNAPS"; then
  ok "revert scenario: a prerevert safety snapshot was taken automatically"
else
  bad "revert scenario: a prerevert safety snapshot was taken automatically"
fi

# --- Scenario 21: privacy -- the daemon log never contains tokens, canvas
# paths, or canvas IDs ---
# This is the load-bearing regression test for the whole privacy-hardening
# epic: it drives a mix of real traffic (a successful, cookie-authenticated
# canvas request following the token-stripping redirect; a genuine 404; a
# 401 for a missing token; a 401 for a wrong token) through a daemon, then
# greps its ENTIRE log output -- both the log file (item 2) and, since the
# daemon's stdout/stderr are fully redirected to that same file (cmd.Stdout
# = cmd.Stderr = logFile in spawnAndWait), there is nothing else to check
# separately -- for the capability token, any "/c/" path fragment, and the
# canvas ID. It's run twice for stability, since a flaky pass here would be
# far worse than a flaky pass anywhere else in this suite.
log "Scenario 21: privacy -- daemon log never contains tokens, paths, or canvas IDs"

run_privacy_scenario() {
  local n="$1"
  local dir="$WORKDIR/privacy-$n"
  local id="privacy-test-$n"
  local jar="$WORKDIR/privacy-cookies-$n.txt"
  local out canvas_dir canvas_url token base body status

  # Each run is a full scenario in its own right (own dir, own daemon), so it
  # takes its own port too. Safe to call here: this is a plain function, not a
  # subshell, so the allocator's counter advances for the caller as well.
  use_port

  out=$("$BIN" add "$id" --dir "$dir" --idle-timeout 5m 2>&1)
  canvas_dir=$(echo "$out" | sed -n '1p')
  canvas_url=$(echo "$out" | sed -n '2p')
  echo '<html><body>privacy e2e content</body></html>' >"$canvas_dir/index.html"

  token=$(echo "$canvas_url" | sed -E 's/.*[?&]t=([^&]*).*/\1/')
  base="$(strip_query "$canvas_url")"

  # 1. A successful request: follow the token-stripping redirect (-L),
  # picking up and resending the cookie it sets along the way (-b/-c), just
  # like a real browser would.
  # The content itself is framed by the shell (#126); fetch_frame loads the
  # shell with the jar and then the frame on its frame token alone.
  body=$(fetch_frame "$jar" "$canvas_url")
  if grep -q "privacy e2e content" <<<"$body"; then
    ok "privacy run $n: successful canvas request serves real content"
  else
    bad "privacy run $n: successful canvas request serves real content"
  fi

  # 2. A genuine 404: cookie-authenticated (from step 1's jar), no query
  # token, for a path that doesn't exist.
  status=$(curl -s -o /dev/null -w '%{http_code}' -b "$jar" "${base}does-not-exist.html")
  if [ "$status" = "404" ]; then
    ok "privacy run $n: nonexistent path gets 404"
  else
    bad "privacy run $n: nonexistent path gets 404 (got $status)"
  fi

  # 3. 401 for no token and no cookie at all.
  status=$(curl -s -o /dev/null -w '%{http_code}' "$base")
  if [ "$status" = "401" ]; then
    ok "privacy run $n: no token/cookie gets 401"
  else
    bad "privacy run $n: no token/cookie gets 401 (got $status)"
  fi

  # 4. 401 for a wrong token.
  status=$(curl -s -o /dev/null -w '%{http_code}' "${base}?t=totally-wrong-token")
  if [ "$status" = "401" ]; then
    ok "privacy run $n: wrong token gets 401"
  else
    bad "privacy run $n: wrong token gets 401 (got $status)"
  fi

  "$BIN" stop --dir "$dir" >/dev/null 2>&1 || true
  wait_for_file_gone "$dir/daemon.json" 5 || true

  local logfile="$dir/daemon.log"
  if [ -f "$logfile" ]; then
    ok "privacy run $n: daemon log file exists"
  else
    bad "privacy run $n: daemon log file exists"
    return
  fi

  if grep -qF "$token" "$logfile"; then
    bad "privacy run $n: daemon log does not contain the capability token"
  else
    ok "privacy run $n: daemon log does not contain the capability token"
  fi
  if grep -qF "/c/" "$logfile"; then
    bad "privacy run $n: daemon log does not contain a /c/ path fragment"
  else
    ok "privacy run $n: daemon log does not contain a /c/ path fragment"
  fi
  if grep -qF "$id" "$logfile"; then
    bad "privacy run $n: daemon log does not contain the canvas ID"
  else
    ok "privacy run $n: daemon log does not contain the canvas ID"
  fi
}

run_privacy_scenario 1
run_privacy_scenario 2
}

group_hub() {
# --- Scenario 22: hub central store -- push, curl-served canvas, wrong/
# missing push token rejected on writes, CIDR-denied hub returns 403 on
# reads ---
# Every hub instance here uses its own isolated --data dir under $WORKDIR
# (so the existing cleanup() trap's daemon.json glob finds and kills it if
# anything below fails) and its own allocated port -- never the default
# daemon's ~/.scrim or port 7777. `hub` and `push` don't take commonFlags, so
# these ports come straight from alloc_port and are passed explicitly rather
# than inherited from SCRIM_PORT.
log "Scenario 22: hub central store (push, curl-served canvas, push-token gate, CIDR gate)"
HUB1_DATA="$WORKDIR/hub1-data"
alloc_port
HUB1_PORT=$PORT
HUB_PUSH_TOKEN="e2e-hub-push-token"
HUB_ATTESTOR_TOKEN="e2e-hub-attestor-token"
DIR_PUSH_SRC="$WORKDIR/push-src"
use_port

# A local canvas that will be pushed to the hub. It's never served from
# here in this scenario -- `scrim push` reads it straight off disk -- so the
# local daemon that `add` self-started is stopped again immediately.
OUT_PUSH=$("$BIN" add hub-push-test --dir "$DIR_PUSH_SRC" --idle-timeout 5m --title "Hub Push Test" 2>&1)
PUSH_SRC_CANVAS_DIR=$(echo "$OUT_PUSH" | sed -n '1p')
echo '<html><body><h1>hub e2e content</h1></body></html>' >"$PUSH_SRC_CANVAS_DIR/index.html"
"$BIN" stop --dir "$DIR_PUSH_SRC" >/dev/null 2>&1 || true

"$BIN" hub --data "$HUB1_DATA" --port "$HUB1_PORT" --push-token "$HUB_PUSH_TOKEN" --attestor-token "$HUB_ATTESTOR_TOKEN" --allow 127.0.0.0/8 >"$WORKDIR/hub1.log" 2>&1 &
HUB1_PID=$!
if wait_for_file "$HUB1_DATA/daemon.json" 10; then
  ok "hub scenario: hub 1 started"
else
  bad "hub scenario: hub 1 started"
fi

# stdout and stderr are captured apart: scripts substitute `$(scrim push ...)`,
# so stdout must stay EXACTLY the URL line, with the ownership report on stderr.
PUSH_ERR_FILE="$WORKDIR/push.stderr"
PUSH_OUT=$("$BIN" push hub-push-test --to "http://127.0.0.1:$HUB1_PORT" --token "$HUB_PUSH_TOKEN" --dir "$DIR_PUSH_SRC" 2>"$PUSH_ERR_FILE")
PUSH_ERR=$(cat "$PUSH_ERR_FILE")
if [ "$PUSH_OUT" = "http://127.0.0.1:$HUB1_PORT/c/hub-push-test/" ]; then
  ok "hub scenario: push stdout is exactly the hub canvas URL"
else
  bad "hub scenario: push stdout is exactly the hub canvas URL (got: $PUSH_OUT)"
fi
# An admin-token push to a hub with no OIDC: owned by admin, visible to anyone
# past the read gate, and no "nobody can see this" warning (visibility is not
# enforced here, so it would be false).
if grep -q "^owner: admin$" <<<"$PUSH_ERR" &&
  grep -q "^visible to: anyone allowed to browse this hub" <<<"$PUSH_ERR" &&
  ! grep -q "^warning:" <<<"$PUSH_ERR"; then
  ok "hub scenario: push reports owner + visibility on stderr, no warning without OIDC"
else
  bad "hub scenario: push reports owner + visibility on stderr, no warning without OIDC (got: $PUSH_ERR)"
fi

HUB_SHELL=$(curl -fsS "http://127.0.0.1:$HUB1_PORT/c/hub-push-test/" || true)
if grep -q 'id="menu-btn"' <<<"$HUB_SHELL"; then
  ok "hub scenario: hub serves the canvas shell at the canvas root"
else
  bad "hub scenario: hub serves the canvas shell at the canvas root"
fi
# The pushed canvas itself is framed by the shell (#126) on a frame token (#138).
HUB_BODY=$(fetch_frame "$WORKDIR/hub1-jar.txt" "http://127.0.0.1:$HUB1_PORT/c/hub-push-test/")
if grep -q "hub e2e content" <<<"$HUB_BODY"; then
  ok "hub scenario: hub serves the pushed canvas HTML"
else
  bad "hub scenario: hub serves the pushed canvas HTML"
fi
if grep -q 'scrim: "ready"' <<<"$HUB_BODY" && grep -q "<script>" <<<"$HUB_BODY"; then
  ok "hub scenario: hub-served framed canvas has the injected reload listener"
else
  bad "hub scenario: hub-served framed canvas has the injected reload listener"
fi
# The frame path is token-only: a well-formed but unknown token is refused.
STATUS=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$HUB1_PORT/c/hub-push-test/__raw/AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA/")
if [ "$STATUS" = "404" ]; then
  ok "hub scenario: an unknown frame token is refused (404)"
else
  bad "hub scenario: an unknown frame token is refused (got $STATUS, want 404)"
fi

# Deep paths never serve canvas content on the hub's origin. A browser's page
# navigation to a deeper HTML path is redirected into the shell, which frames
# that page; any other request (here, curl with no Fetch Metadata) still gets
# the bytes, but only under a CSP sandbox with nosniff.
DEEP_HDRS=$(curl -s -o /dev/null -D - -H 'Sec-Fetch-Dest: document' "http://127.0.0.1:$HUB1_PORT/c/hub-push-test/index.html" | tr -d '\r')
if grep -q '^HTTP/1.1 302' <<<"$DEEP_HDRS" && grep -qi '^location: /c/hub-push-test/?page=index.html$' <<<"$DEEP_HDRS"; then
  ok "hub scenario: a page navigation to a deep HTML path is redirected into the shell"
else
  bad "hub scenario: a page navigation to a deep HTML path is redirected into the shell (got: $DEEP_HDRS)"
fi
DEEP_SHELL=$(curl -fsS "http://127.0.0.1:$HUB1_PORT/c/hub-push-test/?page=index.html" || true)
if grep -Eq 'src="/c/hub-push-test/__raw/[A-Za-z0-9_-]{43}/index.html"' <<<"$DEEP_SHELL"; then
  ok "hub scenario: the shell frames the requested deep page"
else
  bad "hub scenario: the shell frames the requested deep page"
fi
DEEP_RAW_HDRS=$(curl -s -o /dev/null -D - "http://127.0.0.1:$HUB1_PORT/c/hub-push-test/index.html" | tr -d '\r')
if grep -q '^HTTP/1.1 200' <<<"$DEEP_RAW_HDRS" &&
  grep -qi '^content-security-policy: sandbox allow-scripts' <<<"$DEEP_RAW_HDRS" &&
  ! grep -qi 'allow-same-origin' <<<"$DEEP_RAW_HDRS" &&
  grep -qi '^x-content-type-options: nosniff$' <<<"$DEEP_RAW_HDRS"; then
  ok "hub scenario: a deep path fetched without navigation is served sandboxed"
else
  bad "hub scenario: a deep path fetched without navigation is served sandboxed (got: $DEEP_RAW_HDRS)"
fi
SHELL_HDRS=$(curl -s -o /dev/null -D - "http://127.0.0.1:$HUB1_PORT/c/hub-push-test/" | tr -d '\r')
if grep -qi "^content-security-policy: frame-src 'self'" <<<"$SHELL_HDRS"; then
  ok "hub scenario: the shell restricts its frame to this origin"
else
  bad "hub scenario: the shell restricts its frame to this origin (got: $SHELL_HDRS)"
fi

# A write (push) with no bearer token at all -> 401.
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST "http://127.0.0.1:$HUB1_PORT/api/push/hub-push-test" --data-binary "")
if [ "$STATUS" = "401" ]; then
  ok "hub scenario: push with no bearer token gets 401"
else
  bad "hub scenario: push with no bearer token gets 401 (got $STATUS)"
fi
# A write (push) with the wrong bearer token -> 401.
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer wrong-token" "http://127.0.0.1:$HUB1_PORT/api/push/hub-push-test" --data-binary "")
if [ "$STATUS" = "401" ]; then
  ok "hub scenario: push with wrong bearer token gets 401"
else
  bad "hub scenario: push with wrong bearer token gets 401 (got $STATUS)"
fi

# The liveness/readiness probe is gate-exempt: an unauthenticated,
# non-browser request (no bearer, no session -- exactly a kubelet probe)
# gets 200 with no body, even though this hub CIDR-restricts ordinary reads
# to loopback. It needs no OIDC (this hub has none) and reveals nothing (#47).
STATUS=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$HUB1_PORT/healthz")
if [ "$STATUS" = "200" ]; then
  ok "hub scenario: unauthenticated GET /healthz gets 200 (gate-exempt probe)"
else
  bad "hub scenario: unauthenticated GET /healthz gets 200 (got $STATUS)"
fi

# The readiness probe is gate-exempt the same way, and reports ready while
# every state store under meta/ is readable.
BODY=$(curl -s -w '\n%{http_code}' "http://127.0.0.1:$HUB1_PORT/readyz")
if [ "$(tail -n1 <<<"$BODY")" = "200" ] && grep -q '"status":"ready"' <<<"$BODY"; then
  ok "hub scenario: unauthenticated GET /readyz reports ready"
else
  bad "hub scenario: unauthenticated GET /readyz reports ready (got $BODY)"
fi

# --- User-minted tokens acting as their owner (#50) ---
# The admin push token mints per-principal device tokens (owner_email); a canvas
# created with a device token is owned by that principal, and another principal's
# token can't WRITE it. (The "can't SEE it" half is private-by-default, an
# OIDC-only read feature, covered as a Go integration test.) All against the
# already-running non-OIDC hub1.
ALICE_TOK=$(curl -fsS -X POST -H "Authorization: Bearer $HUB_PUSH_TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"alice-laptop","owner_email":"alice@example.com"}' \
  "http://127.0.0.1:$HUB1_PORT/api/tokens" | grep -o '"token":"[^"]*"' | cut -d'"' -f4)
BOB_TOK=$(curl -fsS -X POST -H "Authorization: Bearer $HUB_PUSH_TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"bob-laptop","owner_email":"bob@example.com"}' \
  "http://127.0.0.1:$HUB1_PORT/api/tokens" | grep -o '"token":"[^"]*"' | cut -d'"' -f4)
if [ -n "$ALICE_TOK" ] && [ -n "$BOB_TOK" ]; then
  ok "token scenario: admin minted device tokens for alice + bob"
else
  bad "token scenario: admin minted device tokens for alice + bob"
fi

# Alice's token creates a canvas -> owned by alice (owner echoed in the response).
CREATE_RESP=$(curl -fsS -X POST -H "Authorization: Bearer $ALICE_TOK" -H "Content-Type: application/json" \
  -d '{"id":"alice-canvas"}' "http://127.0.0.1:$HUB1_PORT/api/canvases" || true)
if grep -q '"owner":"alice@example.com"' <<<"$CREATE_RESP"; then
  ok "token scenario: canvas created with alice's token is owned by alice"
else
  bad "token scenario: canvas created with alice's token is owned by alice (got: $CREATE_RESP)"
fi

# Bob's token cannot write alice's canvas -> 403.
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X PUT -H "Authorization: Bearer $BOB_TOK" \
  --data-binary "nope" "http://127.0.0.1:$HUB1_PORT/api/canvases/alice-canvas/files/x.html")
if [ "$STATUS" = "403" ]; then
  ok "token scenario: bob's token cannot write alice's canvas (403)"
else
  bad "token scenario: bob's token cannot write alice's canvas (got $STATUS)"
fi

# Bob's token can create + write his OWN canvas.
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $BOB_TOK" -H "Content-Type: application/json" \
  -d '{"id":"bob-canvas"}' "http://127.0.0.1:$HUB1_PORT/api/canvases")
if [ "$STATUS" = "201" ]; then
  ok "token scenario: bob's token creates his own canvas (201)"
else
  bad "token scenario: bob's token creates his own canvas (got $STATUS)"
fi

# A revoked token stops authorizing. Mint a throwaway token, revoke it as
# admin via DELETE, then confirm a create with it is rejected (401).
THROWAWAY_TOK=$(curl -fsS -X POST -H "Authorization: Bearer $HUB_PUSH_TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"alice-revoke-me","owner_email":"alice@example.com"}' \
  "http://127.0.0.1:$HUB1_PORT/api/tokens")
REVOKE_ID=$(echo "$THROWAWAY_TOK" | grep -o '"id":"[^"]*"' | head -1 | cut -d'"' -f4)
REVOKE_RAW=$(echo "$THROWAWAY_TOK" | grep -o '"token":"[^"]*"' | cut -d'"' -f4)
curl -s -o /dev/null -X DELETE -H "Authorization: Bearer $HUB_PUSH_TOKEN" "http://127.0.0.1:$HUB1_PORT/api/tokens/$REVOKE_ID"
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $REVOKE_RAW" -H "Content-Type: application/json" \
  -d '{"id":"should-fail"}' "http://127.0.0.1:$HUB1_PORT/api/canvases")
if [ "$STATUS" = "401" ]; then
  ok "token scenario: a revoked token no longer authorizes writes (401)"
else
  bad "token scenario: a revoked token no longer authorizes writes (got $STATUS)"
fi

# --- Forwarded-actor attribution (#51, #215) ---
# The attestor carries X-Scrim-Actor-* headers (as scrim mcp attaches from a
# validated OAuth token). A canvas created that way is owned by the ACTOR; the
# same headers with NO credential are ignored (a spoof buys nothing), and on the
# admin push token, which speaks for no person, they are refused. All against
# the running Open hub1.
ACTOR_CREATE=$(curl -fsS -X POST -H "Authorization: Bearer $HUB_ATTESTOR_TOKEN" \
  -H "X-Scrim-Actor-Email: carol@example.com" -H "X-Scrim-Actor-Id: sub-carol" \
  -H "Content-Type: application/json" -d '{"id":"carol-canvas"}' \
  "http://127.0.0.1:$HUB1_PORT/api/canvases" || true)
if grep -q '"owner":"carol@example.com"' <<<"$ACTOR_CREATE"; then
  ok "actor scenario: attestor + X-Scrim-Actor-* attributes the canvas to the actor"
else
  bad "actor scenario: attestor + actor headers attributes to the actor (got: $ACTOR_CREATE)"
fi

# The SAME actor headers with NO bearer are ignored → anonymous → 401.
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
  -H "X-Scrim-Actor-Email: carol@example.com" -H "Content-Type: application/json" \
  -d '{"id":"spoofed"}' "http://127.0.0.1:$HUB1_PORT/api/canvases")
if [ "$STATUS" = "401" ]; then
  ok "actor scenario: spoofed X-Scrim-Actor-* without a bearer is ignored (401)"
else
  bad "actor scenario: spoofed actor header without a bearer ignored (got $STATUS)"
fi

# The attestor with no complete actor is refused (403), never read as admin.
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $HUB_ATTESTOR_TOKEN" \
  -H "X-Scrim-Actor-Id: sub-carol" -H "Content-Type: application/json" \
  -d '{"id":"emailless-actor"}' "http://127.0.0.1:$HUB1_PORT/api/canvases")
if [ "$STATUS" = "403" ]; then
  ok "actor scenario: attestor + actor headers without an email is refused (403)"
else
  bad "actor scenario: emailless forwarded actor refused (got $STATUS)"
fi

# The admin push token with a complete actor is refused (403, names the
# attestor), neither as the actor nor as the admin.
BODY=$(curl -s -w ' %{http_code}' -X POST -H "Authorization: Bearer $HUB_PUSH_TOKEN" \
  -H "X-Scrim-Actor-Email: carol@example.com" -H "X-Scrim-Actor-Id: sub-carol" \
  -H "Content-Type: application/json" -d '{"id":"admin-as-carol"}' "http://127.0.0.1:$HUB1_PORT/api/canvases")
if [[ "$BODY" == *" 403" ]] && grep -q 'attestor' <<<"$BODY" && [ ! -d "$HUB1_DATA/canvases/admin-as-carol" ]; then
  ok "actor scenario: the admin token carrying a forwarded actor is refused (403, names the attestor)"
else
  bad "actor scenario: admin token + actor refused (got: $BODY)"
fi

# --- Share grants + devices (#52, #188) ---
# Mint a device for dave. A device acts fully as its owner (#184): its token
# creates a canvas dave owns and may share it to anyone dave could -- there is
# no per-device allowance. A mint that still asks for one is refused (400).
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $HUB_PUSH_TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"dave-laptop","owner_email":"dave@example.com","allowed_grant_targets":{"emails":["erin@example.com"]}}' \
  "http://127.0.0.1:$HUB1_PORT/api/tokens")
if [ "$STATUS" = "400" ]; then
  ok "device scenario: a mint carrying the removed allowed_grant_targets is refused (400)"
else
  bad "device scenario: mint with allowed_grant_targets refused (got $STATUS)"
fi

DAVE_TOK=$(curl -fsS -X POST -H "Authorization: Bearer $HUB_PUSH_TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"dave-laptop","owner_email":"dave@example.com"}' \
  "http://127.0.0.1:$HUB1_PORT/api/tokens" | grep -o '"token":"[^"]*"' | cut -d'"' -f4)
case "$DAVE_TOK" in
  scrim_dev_*) ok "device scenario: a device token carries the scrim_dev_ prefix" ;;
  *) bad "device scenario: device token prefix (got a token without scrim_dev_)" ;;
esac
curl -fsS -X POST -H "Authorization: Bearer $DAVE_TOK" -H "Content-Type: application/json" \
  -d '{"id":"dave-canvas"}' "http://127.0.0.1:$HUB1_PORT/api/canvases" >/dev/null 2>&1 || true

STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $DAVE_TOK" -H "Content-Type: application/json" \
  -d '{"kind":"user","target":"erin@example.com"}' "http://127.0.0.1:$HUB1_PORT/api/canvases/dave-canvas/grants")
if [ "$STATUS" = "201" ]; then
  ok "grant scenario: a device's share_canvas grant succeeds (201)"
else
  bad "grant scenario: device grant succeeds (got $STATUS)"
fi

STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $DAVE_TOK" -H "Content-Type: application/json" \
  -d '{"kind":"user","target":"mallory@example.com"}' "http://127.0.0.1:$HUB1_PORT/api/canvases/dave-canvas/grants")
if [ "$STATUS" = "201" ]; then
  ok "grant scenario: a device shares to any target its owner could (201)"
else
  bad "grant scenario: device shares as its owner (got $STATUS)"
fi

# list_grants shows the granted target and never leaks a secret/hash.
GRANTS=$(curl -fsS -H "Authorization: Bearer $HUB_PUSH_TOKEN" "http://127.0.0.1:$HUB1_PORT/api/canvases/dave-canvas/grants" || true)
if grep -q 'erin@example.com' <<<"$GRANTS" && ! grep -q 'link_secret' <<<"$GRANTS"; then
  ok "grant scenario: list_grants shows the grant and leaks no secret"
else
  bad "grant scenario: list_grants shows the grant, no secret (got: $GRANTS)"
fi

# --- Principal autocomplete (#53) ---
# The share dialog's grantee-autocomplete source. A shape check (a JSON array),
# runnable here because it's a session-gated READ that a loopback caller reaches
# through this non-OIDC hub's CIDR gate. Granting erin above observed her in the
# display-only registry, so the unfiltered list is a non-empty array.
PRINCIPALS=$(curl -fsS "http://127.0.0.1:$HUB1_PORT/api/principals" || true)
case "$PRINCIPALS" in
  \[*\]) ok "principals scenario: GET /api/principals returns a JSON array" ;;
  *) bad "principals scenario: GET /api/principals returns a JSON array (got: $PRINCIPALS)" ;;
esac

# The q= prefix filter still returns an array, and finds the observed grantee.
PRINCIPALS_Q=$(curl -fsS "http://127.0.0.1:$HUB1_PORT/api/principals?q=erin" || true)
case "$PRINCIPALS_Q" in
  \[*erin@example.com*\]) ok "principals scenario: GET /api/principals?q= filters to the matching principal" ;;
  \[*\]) bad "principals scenario: prefix filter should surface the observed grantee (got: $PRINCIPALS_Q)" ;;
  *) bad "principals scenario: prefix-filtered principals returns an array (got: $PRINCIPALS_Q)" ;;
esac

# --- Ownership moves on an Open hub (#192) ---
# A canvas the admin push token creates on an Open hub is admin-owned, and
# stays so: an Open hub has no accounts, so the operator's transfer and the
# operator migration both refuse (409), and a device token cannot call them
# at all (403). The Accounts-hub half runs in the login scenario below.
curl -fsS -X POST -H "Authorization: Bearer $HUB_PUSH_TOKEN" -H "Content-Type: application/json" \
  -d '{"id":"legacy-canvas"}' "http://127.0.0.1:$HUB1_PORT/api/canvases" >/dev/null 2>&1 || true
LEGACY_GRANTS=$(curl -fsS -H "Authorization: Bearer $HUB_PUSH_TOKEN" "http://127.0.0.1:$HUB1_PORT/api/canvases/legacy-canvas/grants" || true)
if grep -q '"owner":"admin"' <<<"$LEGACY_GRANTS"; then
  ok "ownership scenario: an admin-created canvas on an Open hub is admin-owned"
else
  bad "ownership scenario: admin-created canvas is admin-owned (got: $LEGACY_GRANTS)"
fi
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $HUB_PUSH_TOKEN" -H "Content-Type: application/json" \
  -d '{"to":"dave@example.com"}' "http://127.0.0.1:$HUB1_PORT/api/canvases/legacy-canvas/transfer")
MSTATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $HUB_PUSH_TOKEN" "http://127.0.0.1:$HUB1_PORT/api/operator-migration")
if [ "$STATUS" = "409" ] && [ "$MSTATUS" = "409" ]; then
  ok "ownership scenario: transfer and the operator migration refuse on an Open hub (409)"
else
  bad "ownership scenario: transfer/migration refuse on an Open hub (got $STATUS / $MSTATUS)"
fi
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $DAVE_TOK" -H "Content-Type: application/json" \
  -d '{"to":"dave@example.com"}' "http://127.0.0.1:$HUB1_PORT/api/canvases/legacy-canvas/transfer")
if [ "$STATUS" = "403" ]; then
  ok "ownership scenario: a device token cannot transfer a canvas (403)"
else
  bad "ownership scenario: device-token transfer refused (got $STATUS)"
fi
# The admin token passes the gate on any path, so its answer is the router's.
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $HUB_PUSH_TOKEN" "http://127.0.0.1:$HUB1_PORT/api/canvases/legacy-canvas/claim")
if [ "$STATUS" = "404" ] || [ "$STATUS" = "405" ]; then
  ok "ownership scenario: the claim endpoint is gone"
else
  bad "ownership scenario: the claim endpoint is gone (got $STATUS)"
fi

ERIN_TOK=$(curl -fsS -X POST -H "Authorization: Bearer $HUB_PUSH_TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"erin-laptop","owner_email":"erin@example.com"}' \
  "http://127.0.0.1:$HUB1_PORT/api/tokens" | grep -o '"token":"[^"]*"' | cut -d'"' -f4)

# --- Create/copy never take over an existing canvas ---
# POST /api/canvases on an id that already exists is a write to that canvas:
# erin's token cannot re-create dave's canvas (403), and dave stays the owner.
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $ERIN_TOK" \
  -H "Content-Type: application/json" -d '{"id":"dave-canvas","title":"taken"}' \
  "http://127.0.0.1:$HUB1_PORT/api/canvases")
DAVE_OWNER=$(curl -fsS -H "Authorization: Bearer $HUB_PUSH_TOKEN" "http://127.0.0.1:$HUB1_PORT/api/canvases/dave-canvas/grants" || true)
if [ "$STATUS" = "403" ] && grep -q '"owner":"dave@example.com"' <<<"$DAVE_OWNER"; then
  ok "takeover scenario: creating an existing canvas you cannot write is refused (403), owner unchanged"
else
  bad "takeover scenario: create over another's canvas refused (got $STATUS, $DAVE_OWNER)"
fi

# Nor can erin copy a canvas of hers OVER dave's (the copy target is authorized).
curl -fsS -X POST -H "Authorization: Bearer $ERIN_TOK" -H "Content-Type: application/json" \
  -d '{"id":"erin-canvas"}' "http://127.0.0.1:$HUB1_PORT/api/canvases" >/dev/null 2>&1 || true
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $ERIN_TOK" \
  -H "Content-Type: application/json" -d '{"to":"dave-canvas","overwrite":true}' \
  "http://127.0.0.1:$HUB1_PORT/api/canvases/erin-canvas/copy")
DAVE_OWNER=$(curl -fsS -H "Authorization: Bearer $HUB_PUSH_TOKEN" "http://127.0.0.1:$HUB1_PORT/api/canvases/dave-canvas/grants" || true)
if [ "$STATUS" = "403" ] && grep -q '"owner":"dave@example.com"' <<<"$DAVE_OWNER"; then
  ok "takeover scenario: copying over a canvas you cannot write is refused (403), owner unchanged"
else
  bad "takeover scenario: copy over another's canvas refused (got $STATUS, $DAVE_OWNER)"
fi

# NOTE: the OIDC-dependent read halves -- #49 private-by-default (unauth
# API/SSE 401, browser 302 login), owner-only visibility, each share-grant
# kind's VIEW enforcement (user/group/everyone/link via ?k=), the #50 "second
# token can't SEE the first's canvas", and a #52 grant RECIPIENT actually
# viewing the shared canvas -- all require a live OIDC IdP, which an
# OIDC-configured hub fails closed without at startup. Standing up a real IdP
# in shell is impractical, so those live as Go httptest+oidctest integration
# tests in internal/server/hubgate_identity_test.go, hubgate_forwarded_test.go, and
# handlers_tokens_test.go instead (per the PR contract). Doable here without
# OIDC and covered above: healthz, token-as-owner writes, forwarded-actor attribution
# + spoof rejection (#51), device grants + list_grants (#52, #188), and the
# Open-hub refusal of ownership moves (#192).

# --- OAuth protected-resource mode for `scrim mcp --http` (#33) ---
# scrim mcp --http can be an RFC 9728 OAuth 2.0 protected resource. Two contract
# points are assertable without a real IdP: the protected-resource metadata is
# served UNAUTHENTICATED (200), and any /mcp request without a valid bearer is
# refused 401 with a WWW-Authenticate challenge. Minting a real IdP's JWT in
# shell is impractical, so the ACCEPT + per-tool-scope paths live in Go tests
# (internal/mcpserver/oauth_test.go); the reject + discovery paths need only the
# AS's discovery document reachable at startup (JWKS is fetched lazily and never
# for these paths). A tiny static file server provides that doc, so the scenario
# is skipped cleanly where python3 is unavailable.
if command -v python3 >/dev/null 2>&1; then
  # `scrim mcp` takes commonFlags, so use_port also keeps any local daemon it
  # ensures off the default port; the fake AS and the MCP HTTP listener take
  # their ports explicitly.
  use_port
  alloc_port
  OAUTH_ISS_PORT=$PORT
  alloc_port
  OAUTH_MCP_PORT=$PORT
  OAUTH_DIR="$WORKDIR/oauth-issuer"
  ISS="http://127.0.0.1:$OAUTH_ISS_PORT"
  mkdir -p "$OAUTH_DIR/.well-known"
  cat >"$OAUTH_DIR/.well-known/openid-configuration" <<EOF
{"issuer":"$ISS","authorization_endpoint":"$ISS/authorize","token_endpoint":"$ISS/token","jwks_uri":"$ISS/jwks","response_types_supported":["code"],"subject_types_supported":["public"],"id_token_signing_alg_values_supported":["RS256"]}
EOF
  python3 -m http.server "$OAUTH_ISS_PORT" --directory "$OAUTH_DIR" >"$WORKDIR/oauth-issuer.log" 2>&1 &
  OAUTH_ISS_PID=$!
  ISS_UP=0
  for _ in $(seq 1 25); do
    if curl -fsS "$ISS/.well-known/openid-configuration" >/dev/null 2>&1; then ISS_UP=1; break; fi
    sleep 0.2
  done
  if [ "$ISS_UP" = "1" ]; then
    ok "oauth scenario: fake AS discovery document is being served"
  else
    bad "oauth scenario: fake AS discovery document is being served"
  fi

  # OAuth needs --hub and the attestor. No request here gets as far as the hub, so
  # its URL names none.
  SCRIM_PUSH_TOKEN="" SCRIM_ATTESTOR_TOKEN="$(openssl rand -hex 16)" \
    "$BIN" mcp --dir "$WORKDIR/oauth-mcp" --http "127.0.0.1:$OAUTH_MCP_PORT" \
    --hub "http://127.0.0.1:1" --oauth-issuer "$ISS" --oauth-audience "scrim-mcp" >"$WORKDIR/oauth-mcp.log" 2>&1 &
  OAUTH_MCP_PID=$!
  MCP_UP=0
  for _ in $(seq 1 25); do
    if curl -fsS "http://127.0.0.1:$OAUTH_MCP_PORT/healthz" >/dev/null 2>&1; then MCP_UP=1; break; fi
    sleep 0.2
  done
  if [ "$MCP_UP" = "1" ]; then
    ok "oauth scenario: scrim mcp --http started in OAuth protected-resource mode"
  else
    bad "oauth scenario: scrim mcp --http started in OAuth mode (log: $(cat "$WORKDIR/oauth-mcp.log"))"
  fi

  # Metadata endpoint: 200, unauthenticated, advertising the AS + scopes.
  META=$(curl -fsS "http://127.0.0.1:$OAUTH_MCP_PORT/.well-known/oauth-protected-resource" || true)
  if grep -q '"authorization_servers"' <<<"$META" && grep -q 'scrim:write' <<<"$META"; then
    ok "oauth scenario: protected-resource metadata is served 200 unauthenticated"
  else
    bad "oauth scenario: protected-resource metadata served unauthenticated (got: $META)"
  fi

  # A /mcp request with NO bearer → 401 carrying a WWW-Authenticate challenge.
  STATUS=$(curl -s -o /dev/null -w '%{http_code}' -D "$WORKDIR/oauth-h1.txt" -X POST \
    -H "Content-Type: application/json" -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' \
    "http://127.0.0.1:$OAUTH_MCP_PORT/mcp")
  if [ "$STATUS" = "401" ] && grep -qi "WWW-Authenticate: Bearer" "$WORKDIR/oauth-h1.txt"; then
    ok "oauth scenario: /mcp with no bearer is 401 with a WWW-Authenticate challenge"
  else
    bad "oauth scenario: /mcp no bearer is 401 + WWW-Authenticate (got $STATUS; $(cat "$WORKDIR/oauth-h1.txt"))"
  fi

  # A garbage bearer → 401 pointing at the resource metadata (RFC 9728 §5.1).
  STATUS=$(curl -s -o /dev/null -w '%{http_code}' -D "$WORKDIR/oauth-h2.txt" -X POST \
    -H "Authorization: Bearer not-a-real-jwt" -H "Content-Type: application/json" \
    -d '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list"}}' \
    "http://127.0.0.1:$OAUTH_MCP_PORT/mcp")
  if [ "$STATUS" = "401" ] && grep -qi "resource_metadata=" "$WORKDIR/oauth-h2.txt"; then
    ok "oauth scenario: /mcp with a garbage bearer is 401 pointing at resource_metadata"
  else
    bad "oauth scenario: /mcp garbage bearer is 401 + resource_metadata (got $STATUS; $(cat "$WORKDIR/oauth-h2.txt"))"
  fi

  kill -TERM "$OAUTH_MCP_PID" 2>/dev/null || true
  kill -TERM "$OAUTH_ISS_PID" 2>/dev/null || true
else
  skip "oauth scenario: python3 unavailable to serve a fake AS discovery doc"
fi

# A second hub, with a CIDR allowlist that deliberately excludes loopback --
# a 127.0.0.1 read against it must be refused (403), not merely
# unauthenticated (401).
HUB2_DATA="$WORKDIR/hub2-data"
alloc_port
HUB2_PORT=$PORT
"$BIN" hub --data "$HUB2_DATA" --port "$HUB2_PORT" --push-token "e2e-hub2-push-token" --allow 10.0.0.0/8 >"$WORKDIR/hub2.log" 2>&1 &
HUB2_PID=$!
if wait_for_file "$HUB2_DATA/daemon.json" 10; then
  ok "hub scenario: hub 2 (10.0.0.0/8-only allowlist) started"
else
  bad "hub scenario: hub 2 (10.0.0.0/8-only allowlist) started"
fi

STATUS=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$HUB2_PORT/")
if [ "$STATUS" = "403" ]; then
  ok "hub scenario: a 127.0.0.1 read against a 10.0.0.0/8-only allowlist gets 403"
else
  bad "hub scenario: a 127.0.0.1 read against a 10.0.0.0/8-only allowlist gets 403 (got $STATUS)"
fi

# Stop both hubs. A hub's own /api/stop is gated behind the push token as a
# write (not exposed via `scrim stop`'s query-token apiclient call), so it's
# stopped the way a container runtime/systemd actually would: a signal to
# the process, same as Scenario 14's SIGTERM-to-the-daemon path.
kill -TERM "$HUB1_PID" 2>/dev/null || true
kill -TERM "$HUB2_PID" 2>/dev/null || true
if wait_for_file_gone "$HUB1_DATA/daemon.json" 5; then
  ok "hub scenario: hub 1 stopped cleanly on SIGTERM"
else
  bad "hub scenario: hub 1 stopped cleanly on SIGTERM"
fi
if wait_for_file_gone "$HUB2_DATA/daemon.json" 5; then
  ok "hub scenario: hub 2 stopped cleanly on SIGTERM"
else
  bad "hub scenario: hub 2 stopped cleanly on SIGTERM"
fi

# Scenario 24 pushes the canvas prepared in 22 with the same admin token.
run_storage
}

group_login() {
# --- scrim login / whoami / logout (#189) ---
# A real OIDC hub against a fake IdP (internal/oidc/oidctest/fakeidp, built
# here; it signs every authorization in as one fixed person). `scrim login`
# runs the real loopback + PKCE flow: it prints the sign-in URL (--no-browser),
# curl plays the browser through the confirmation form, the IdP and the hub's
# callback, and lands on the CLI's loopback listener, which exchanges the code
# for a device token. Every CLI call here uses a throwaway HOME/XDG_CONFIG_HOME
# and SCRIM_CREDENTIALS_FILE -- never the real user config dir.
log "Scenario 23: scrim login (loopback + PKCE against an OIDC hub), whoami, push as the person, two hubs, logout"
LOGIN_ROOT="$WORKDIR/login"
mkdir -p "$LOGIN_ROOT/home" "$LOGIN_ROOT/xdg"
CREDS="$LOGIN_ROOT/creds/credentials.json"
login_cli=(env HOME="$LOGIN_ROOT/home" XDG_CONFIG_HOME="$LOGIN_ROOT/xdg" SCRIM_CREDENTIALS_FILE="$CREDS" SCRIM_PUSH_TOKEN="" "$BIN")
lc() { "${login_cli[@]}" "$@"; }
file_mode() { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }
NAV=(-H 'Sec-Fetch-Mode: navigate' -H 'Sec-Fetch-Dest: document' -H 'Sec-Fetch-Site: same-origin')

FAKEIDP=${SCRIM_E2E_FAKEIDP:-$WORKDIR/.e2e-fakeidp}
if [ -n "${SCRIM_E2E_FAKEIDP:-}" ]; then
  ok "login scenario: using prebuilt fake IdP"
elif (cd "$REPO_ROOT" && go build -o "$FAKEIDP" ./internal/oidc/oidctest/fakeidp); then
  ok "login scenario: fake IdP built"
else
  bad "login scenario: fake IdP built"
fi
alloc_port
IDP_PORT=$PORT
"$FAKEIDP" --addr "127.0.0.1:$IDP_PORT" --subject e2e-person-sub --email person@e2e.example --email-verified >"$LOGIN_ROOT/idp.out" 2>&1 &
IDP_PID=$!
for _ in $(seq 1 50); do grep -q '^http' "$LOGIN_ROOT/idp.out" 2>/dev/null && break; sleep 0.1; done
ISSUER=$(grep -m1 '^http' "$LOGIN_ROOT/idp.out")

LHUB_DATA="$WORKDIR/login-hub-data"
alloc_port
LHUB_PORT=$PORT
LHUB="http://127.0.0.1:$LHUB_PORT"
"$BIN" hub --data "$LHUB_DATA" --port "$LHUB_PORT" --push-token e2e-login-admin --operator-email person@e2e.example \
  --oidc-issuer "$ISSUER" --oidc-client-id scrim-hub-test --oidc-client-secret test-client-secret \
  --oidc-redirect-url "$LHUB/auth/callback" --oidc-secure-cookies=false >"$WORKDIR/login-hub.log" 2>&1 &
LHUB_PID=$!
if [ -n "$ISSUER" ] && wait_for_file "$LHUB_DATA/daemon.json" 10; then
  ok "login scenario: OIDC hub started against the fake IdP"
else
  bad "login scenario: OIDC hub started against the fake IdP"
fi

# A non-loopback redirect is refused before any sign-in starts.
STATUS=$(curl -s -o /dev/null -w '%{http_code}' "$LHUB/cli/login?redirect_uri=http%3A%2F%2Fevil.example%2Fcallback&code_challenge=$(printf 'x%.0s' $(seq 1 43))&code_challenge_method=S256&state=s")
if [ "$STATUS" = "400" ]; then
  ok "login scenario: a non-loopback redirect_uri is refused (400)"
else
  bad "login scenario: a non-loopback redirect_uri is refused (400) (got $STATUS)"
fi

# Launch the CLI directly so the job PID is the listener, not a wrapper shell.
"${login_cli[@]}" login --hub "$LHUB" --no-browser --name "e2e laptop" >"$LOGIN_ROOT/login.out" 2>"$LOGIN_ROOT/login.err" &
LOGIN_PID=$!
AUTH_URL=""
for _ in $(seq 1 50); do
  AUTH_URL=$(grep -m1 -o "$LHUB/cli/login?[^ ]*" "$LOGIN_ROOT/login.err" 2>/dev/null || true)
  [ -n "$AUTH_URL" ] && break
  sleep 0.1
done
if [ -n "$AUTH_URL" ] && grep -q 'redirect_uri=http%3A%2F%2F127.0.0.1%3A' <<<"$AUTH_URL" && grep -q 'code_challenge_method=S256' <<<"$AUTH_URL"; then
  ok "login scenario: scrim login printed a sign-in URL with a loopback redirect and an S256 challenge"
else
  bad "login scenario: scrim login printed a sign-in URL with a loopback redirect and an S256 challenge"
fi
PAGE=$(curl -s "${NAV[@]}" "$AUTH_URL")
if grep -q 'e2e laptop' <<<"$PAGE" && grep -q 'method="post"' <<<"$PAGE"; then
  ok "login scenario: the hub's confirmation page names the device and posts a form"
else
  bad "login scenario: the hub's confirmation page names the device and posts a form"
fi
# Another site auto-submitting the form (a cross-site navigation) skips the
# confirmation page, so the hub refuses it.
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -H 'Sec-Fetch-Mode: navigate' -H 'Sec-Fetch-Dest: document' -H 'Sec-Fetch-Site: cross-site' \
  --data "${AUTH_URL#*\?}" "$LHUB/cli/login")
if [ "$STATUS" = "403" ]; then
  ok "login scenario: a cross-site form POST to /cli/login is refused (403)"
else
  bad "login scenario: a cross-site form POST to /cli/login is refused (403) (got $STATUS)"
fi
# Continue: POST the same parameters, then follow the IdP and the hub's
# callback all the way to the CLI's loopback listener.
LOOPBACK_BODY=$(curl -sL -c "$LOGIN_ROOT/jar" -b "$LOGIN_ROOT/jar" "${NAV[@]}" --data "${AUTH_URL#*\?}" "$LHUB/cli/login")
wait "$LOGIN_PID"
LOGIN_RC=$?
if [ "$LOGIN_RC" = 0 ] && grep -q 'close this tab' <<<"$LOOPBACK_BODY" && grep -q 'person@e2e.example' "$LOGIN_ROOT/login.out"; then
  ok "login scenario: the browser flow completes and scrim login reports the person"
else
  bad "login scenario: the browser flow completes and scrim login reports the person (rc $LOGIN_RC)"
  cat "$LOGIN_ROOT/login.err" "$LOGIN_ROOT/login.out"
fi
if [ -f "$CREDS" ] && [ "$(file_mode "$CREDS")" = "600" ]; then
  ok "login scenario: the credential file is mode 600"
else
  bad "login scenario: the credential file is mode 600"
fi
if grep -q 'scrim_dev_' "$LOGIN_ROOT/login.err" "$LOGIN_ROOT/login.out"; then
  bad "login scenario: the device token never appears in scrim login's output"
else
  ok "login scenario: the device token never appears in scrim login's output"
fi
LHUB_TOKEN=$(grep -o '"token": *"scrim_dev_[^"]*"' "$CREDS" | head -1 | sed 's/.*"\(scrim_dev_[^"]*\)"/\1/')

WHO=$(lc whoami 2>&1)
if grep -q 'account: person@e2e.example (sub e2e-person-sub)' <<<"$WHO" && grep -q 'device:  e2e laptop' <<<"$WHO"; then
  ok "login scenario: whoami shows the account (with its sub) and the device"
else
  bad "login scenario: whoami shows the account (with its sub) and the device"
  echo "$WHO"
fi

LOGIN_SRC="$WORKDIR/login-src"
mkdir -p "$LOGIN_SRC/canvases/mine" "$LOGIN_SRC/canvases/other"
echo '<h1>mine</h1>' >"$LOGIN_SRC/canvases/mine/index.html"
echo '<h1>other</h1>' >"$LOGIN_SRC/canvases/other/index.html"
PUSH_ERR=$(lc push mine --dir "$LOGIN_SRC" --to "$LHUB" 2>&1 >/dev/null)
if grep -q 'owner: person@e2e.example' <<<"$PUSH_ERR"; then
  ok "login scenario: push with no --token/env pushes as the logged-in person"
else
  bad "login scenario: push with no --token/env pushes as the logged-in person"
  echo "$PUSH_ERR"
fi
PUSH_ERR=$(SCRIM_PUSH_TOKEN=e2e-login-admin HOME="$LOGIN_ROOT/home" XDG_CONFIG_HOME="$LOGIN_ROOT/xdg" SCRIM_CREDENTIALS_FILE="$CREDS" \
  "$BIN" push other --dir "$LOGIN_SRC" --to "$LHUB" 2>&1 >/dev/null)
if grep -q 'SCRIM_PUSH_TOKEN overrides the stored login' <<<"$PUSH_ERR"; then
  ok "login scenario: SCRIM_PUSH_TOKEN shadowing the stored login is announced"
else
  bad "login scenario: SCRIM_PUSH_TOKEN shadowing the stored login is announced"
fi

# `scrim config set publish hub`: add, and scrim mcp on stdio without --hub, use
# the logged-in hub. Without the login they refuse; nothing falls back to local.
PUB_CREDS="$CREDS"
pub() { "${login_cli[@]:0:3}" SCRIM_CREDENTIALS_FILE="$PUB_CREDS" SCRIM_PUSH_TOKEN="" SCRIM_CONFIG_FILE="$LOGIN_ROOT/config.json" "$BIN" "$@"; }
# mcp_call TOOL ARGS runs one stdio session and prints the replies.
mcp_call() {
  {
    printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"e2e","version":"0"}}}'
    printf '%s\n' '{"jsonrpc":"2.0","method":"notifications/initialized"}'
    printf '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"%s","arguments":%s}}\n' "$1" "$2"
    sleep 2 # stdin closing ends the session
  } | pub mcp --dir "$LOGIN_SRC" 2>/dev/null
}
pub config set publish hub >/dev/null
OUT=$(pub add by-default --dir "$LOGIN_SRC" 2>/dev/null)
if grep -qx "$LHUB/c/by-default/" <<<"$OUT" && [ -d "$LOGIN_SRC/canvases/by-default" ]; then
  ok "publish scenario: add creates the canvas on the hub, with a local directory"
else
  bad "publish scenario: add creates the canvas on the hub (got: $OUT)"
fi
OUT=$(mcp_call add '{"id":"by-agent"}')
if grep -q "$LHUB/c/by-agent/" <<<"$OUT" && grep -q 'person@e2e.example' <<<"$OUT"; then
  ok "publish scenario: scrim mcp without --hub creates the canvas on the hub, as the person"
else
  bad "publish scenario: scrim mcp without --hub uses the hub (got: $OUT)"
fi
PUB_CREDS="$LOGIN_ROOT/no-login.json"
OUT=$(mcp_call add '{"id":"nowhere"}')
if grep -q 'scrim login --hub' <<<"$OUT" && grep -q '"isError":true' <<<"$OUT" && [ ! -d "$LOGIN_SRC/canvases/nowhere" ]; then
  ok "publish scenario: scrim mcp without the login refuses and says how to log in"
else
  bad "publish scenario: scrim mcp without the login refuses (got: $OUT)"
fi

# ...and the admin token it shadowed with creates nothing on an Accounts hub
# (#192): the push of a new canvas is refused with the `scrim login` hint.
if grep -q 'cannot create a canvas' <<<"$PUSH_ERR" && grep -q 'scrim login' <<<"$PUSH_ERR"; then
  ok "recovery scenario: scrim push of a new canvas with the admin token is refused, pointing at scrim login"
else
  bad "recovery scenario: scrim push of a new canvas with the admin token is refused, pointing at scrim login"
  echo "$PUSH_ERR"
fi

# --- The admin push token is recovery-only; the operator migration (#192) ---
# Two canvases with no owner on record stand in for ones the admin token
# created before the cutover: they are admin-owned, which no signed-in person
# can see. The operator (person@e2e.example, signed in above with the address
# verified, and named by --operator-email) gets one by transfer and the other
# by the migration.
for id in legacy-a legacy-b; do
  mkdir -p "$LHUB_DATA/canvases/$id"
  echo "<h1>$id</h1>" >"$LHUB_DATA/canvases/$id/index.html"
done
ADMIN_H=(-H 'Authorization: Bearer e2e-login-admin')
BODY=$(curl -s -w ' %{http_code}' "${ADMIN_H[@]}" -H 'Content-Type: application/json' -d '{"id":"admin-new"}' "$LHUB/api/canvases")
if [[ "$BODY" == *" 403" ]] && grep -q 'scrim login' <<<"$BODY"; then
  ok "recovery scenario: an admin-token create is 403 with the scrim login hint"
else
  bad "recovery scenario: an admin-token create is 403 with the scrim login hint (got: $BODY)"
fi
BODY=$(curl -s -w ' %{http_code}' "${ADMIN_H[@]}" -H 'X-Scrim-Actor-Id: sub-victim' -H 'X-Scrim-Actor-Email: victim@e2e.example' \
  -H 'Content-Type: application/json' -d '{"id":"actor-new"}' "$LHUB/api/canvases")
# The admin token speaks for no person: with actor headers it is refused
# outright, pointing at the attestor, rather than refused only a create.
if [[ "$BODY" == *" 403" ]] && grep -q 'attestor' <<<"$BODY" && [ ! -d "$LHUB_DATA/canvases/actor-new" ]; then
  ok "recovery scenario: the admin token carrying a forwarded actor is refused (403, names the attestor)"
else
  bad "recovery scenario: admin token + actor create refused (got: $BODY)"
fi
STATUS=$(curl -s -o /dev/null -w '%{http_code}' "${ADMIN_H[@]}" -H 'Content-Type: application/json' \
  -d '{"name":"x","owner_email":"person@e2e.example"}' "$LHUB/api/tokens")
if [ "$STATUS" = "403" ]; then
  ok "recovery scenario: an admin-token device mint is 403"
else
  bad "recovery scenario: an admin-token device mint is 403 (got $STATUS)"
fi
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X PUT "${ADMIN_H[@]}" --data-binary '<h1>fixed</h1>' "$LHUB/api/canvases/legacy-a/files/index.html")
case "$STATUS" in
  2*) ok "recovery scenario: the admin token still fixes an existing canvas" ;;
  *) bad "recovery scenario: the admin token still fixes an existing canvas (got $STATUS)" ;;
esac
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $LHUB_TOKEN" -H 'Content-Type: application/json' \
  -d '{"to":"person@e2e.example"}' "$LHUB/api/canvases/legacy-a/transfer")
if [ "$STATUS" = "403" ]; then
  ok "recovery scenario: a device token cannot transfer a canvas, even to its own person (403)"
else
  bad "recovery scenario: device-token transfer refused (got $STATUS)"
fi
OUT=$(curl -s "${ADMIN_H[@]}" -H 'Content-Type: application/json' -d '{"to":"person@e2e.example","from":"admin"}' "$LHUB/api/canvases/legacy-a/transfer")
if grep -q '"owner":"person@e2e.example"' <<<"$OUT" && grep -q '"previous_owner":"admin"' <<<"$OUT"; then
  ok "recovery scenario: the admin token transfers a canvas to an account, recording its previous owner"
else
  bad "recovery scenario: admin transfer to an account (got: $OUT)"
fi
OUT=$(curl -s -X POST "${ADMIN_H[@]}" "$LHUB/api/operator-migration?dry_run=true")
B_OWNER=$(curl -s "${ADMIN_H[@]}" "$LHUB/api/canvases/legacy-b/grants")
if grep -q '"dry_run":true' <<<"$OUT" && grep -q '"id":"legacy-b"' <<<"$OUT" && ! grep -q '"id":"legacy-a"' <<<"$OUT" \
  && grep -q '"owner":"admin"' <<<"$B_OWNER" && grep -q '"admin_devices":\[\]' <<<"$OUT"; then
  ok "recovery scenario: the migration's dry run lists the admin-owned canvas and moves nothing"
else
  bad "recovery scenario: migration dry run (got: $OUT / $B_OWNER)"
fi
OUT=$(curl -s -X POST "${ADMIN_H[@]}" "$LHUB/api/operator-migration")
AGAIN=$(curl -s -X POST "${ADMIN_H[@]}" "$LHUB/api/operator-migration")
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $LHUB_TOKEN" "$LHUB/api/canvases/legacy-b/files/index.html")
if grep -q '"id":"legacy-b","previous_owner":"admin"' <<<"$OUT" && grep -q '"canvases":\[\]' <<<"$AGAIN" && [ "$STATUS" = "200" ]; then
  ok "recovery scenario: the migration moves it to the operator, who can now read it, and a re-run moves nothing"
else
  bad "recovery scenario: migration (got: $OUT / re-run: $AGAIN / operator read $STATUS)"
fi

# A second (Open) hub, logged in with --token-stdin: two hubs, two logins.
OHUB_DATA="$WORKDIR/login-open-hub-data"
alloc_port
OHUB_PORT=$PORT
OHUB="http://127.0.0.1:$OHUB_PORT"
"$BIN" hub --data "$OHUB_DATA" --port "$OHUB_PORT" --push-token e2e-open-admin >"$WORKDIR/login-open-hub.log" 2>&1 &
OHUB_PID=$!
wait_for_file "$OHUB_DATA/daemon.json" 10 || true
OTOK=$(curl -s -H 'Authorization: Bearer e2e-open-admin' -H 'Content-Type: application/json' \
  -d '{"name":"ci box","owner_email":"person@e2e.example"}' "$OHUB/api/tokens" | grep -o '"token": *"[^"]*"' | sed 's/.*"\([^"]*\)"$/\1/')
RC=0
printf '%s\n' "$OTOK" | lc login --hub "$OHUB" --token-stdin >/dev/null 2>&1 || RC=$?
LOGINS=$(grep -c '"token"' "$CREDS")
# Captured, not piped: grep -q stops at the device line, and whoami dies of
# SIGPIPE if it still has lines to write.
OPEN_WHO=$(lc whoami --hub "$OHUB" 2>&1)
LOGIN_WHO=$(lc whoami --hub "$LHUB" 2>&1)
if [ "$RC" = 0 ] && [ "$LOGINS" = "2" ] \
  && grep -q 'device:  ci box' <<<"$OPEN_WHO" \
  && grep -q 'device:  e2e laptop' <<<"$LOGIN_WHO"; then
  ok "login scenario: --token-stdin adds a second hub's login alongside the first"
else
  bad "login scenario: --token-stdin adds a second hub's login alongside the first (rc=$RC, logins=$LOGINS: $OPEN_WHO / $LOGIN_WHO)"
fi
if printf 'not-a-token\n' | lc login --hub "$OHUB" --token-stdin >/dev/null 2>&1; then
  bad "login scenario: --token-stdin refuses a token the hub rejects"
else
  ok "login scenario: --token-stdin refuses a token the hub rejects"
fi

# Logout from the reachable OIDC hub revokes the device there.
OUT=$(lc logout --hub "$LHUB" 2>&1)
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $LHUB_TOKEN" "$LHUB/api/whoami")
if grep -q 'revoked on the hub' <<<"$OUT" && [ "$STATUS" = "401" ] && ! grep -q "$LHUB" "$CREDS"; then
  ok "login scenario: logout revokes the device on the hub (its token now 401) and forgets it"
else
  bad "login scenario: logout revokes the device on the hub (its token now 401) and forgets it (whoami $STATUS)"
  echo "$OUT"
fi

# Logout from a hub that is down still forgets the login, and says the
# device is still active there.
kill -TERM "$OHUB_PID" 2>/dev/null || true
wait_for_file_gone "$OHUB_DATA/daemon.json" 5 || true
OUT=$(lc logout --hub "$OHUB" 2>&1)
RC=$?
if [ "$RC" = 0 ] && grep -q 'still active there' <<<"$OUT" && ! grep -q "$OHUB" "$CREDS"; then
  ok "login scenario: logout with the hub unreachable removes the login locally and says so"
else
  bad "login scenario: logout with the hub unreachable removes the login locally and says so"
  echo "$OUT"
fi

kill -TERM "$LHUB_PID" 2>/dev/null || true
wait_for_file_gone "$LHUB_DATA/daemon.json" 5 || true
kill -TERM "$IDP_PID" 2>/dev/null || true
}

run_storage() {
log "Scenario 24: canvas storage (#200) survives a hub restart and goes with its canvas"
HUB3_DATA="$WORKDIR/hub3-data"
alloc_port
HUB3_PORT=$PORT
HUB3="http://127.0.0.1:$HUB3_PORT"
start_hub3() {
  "$BIN" hub --data "$HUB3_DATA" --port "$HUB3_PORT" --push-token "$HUB_PUSH_TOKEN" --allow 127.0.0.0/8 >>"$WORKDIR/hub3.log" 2>&1 &
  HUB3_PID=$!
  wait_for_file "$HUB3_DATA/daemon.json" 10
}
stop_hub3() {
  kill -TERM "$HUB3_PID" 2>/dev/null || true
  wait_for_file_gone "$HUB3_DATA/daemon.json" 5
}
if start_hub3; then
  ok "storage scenario: hub started"
else
  bad "storage scenario: hub started"
fi
"$BIN" push hub-push-test --to "$HUB3" --token "$HUB_PUSH_TOKEN" --dir "$DIR_PUSH_SRC" >/dev/null 2>&1 || true
DATA_URL="$HUB3/api/canvases/hub-push-test/data/shared/score"

STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X PUT -H "Authorization: Bearer $HUB_PUSH_TOKEN" \
  -H 'Content-Type: application/json' --data '{"best": 42}' "$DATA_URL")
if [ "$STATUS" = "204" ]; then
  ok "storage scenario: the admin push token writes a canvas's shared data"
else
  bad "storage scenario: the admin push token writes a canvas's shared data (got $STATUS)"
fi
STATUS=$(curl -s -o /dev/null -w '%{http_code}' -X PUT -H 'Content-Type: application/json' --data '1' "$DATA_URL")
if [ "$STATUS" = "401" ]; then
  ok "storage scenario: a browser with no credential cannot write shared data on an Open hub"
else
  bad "storage scenario: a browser with no credential cannot write shared data on an Open hub (got $STATUS)"
fi
FRAME=$(fetch_frame "$WORKDIR/hub3-jar.txt" "$HUB3/c/hub-push-test/")
if grep -q "window.scrim.storage" <<<"$FRAME"; then
  ok "storage scenario: the hub's framed canvas carries the scrim.storage client"
else
  bad "storage scenario: the hub's framed canvas carries the scrim.storage client"
fi

stop_hub3 || true
if start_hub3; then
  ok "storage scenario: hub restarted on the same data dir"
else
  bad "storage scenario: hub restarted on the same data dir"
fi
BODY=$(curl -s "$DATA_URL" || true)
if [ "$BODY" = '{"key":"score","value":{"best":42}}' ]; then
  ok "storage scenario: shared data survives a hub restart (read by a CIDR-allowed browser)"
else
  bad "storage scenario: shared data survives a hub restart (got: $BODY)"
fi

curl -s -o /dev/null -X DELETE -H "Authorization: Bearer $HUB_PUSH_TOKEN" "$HUB3/api/canvases/hub-push-test"
"$BIN" push hub-push-test --to "$HUB3" --token "$HUB_PUSH_TOKEN" --dir "$DIR_PUSH_SRC" >/dev/null 2>&1 || true
BODY=$(curl -s "$DATA_URL" || true)
if grep -q '"code":"key_not_found"' <<<"$BODY"; then
  ok "storage scenario: deleting a canvas deletes its data (a recreated id starts empty)"
else
  bad "storage scenario: deleting a canvas deletes its data (got: $BODY)"
fi
if stop_hub3; then
  ok "storage scenario: hub stopped cleanly"
else
  bad "storage scenario: hub stopped cleanly"
fi

}

group_post() {
# --- Scenario 25: scrim post, ?view, and the same through a hub ---
log "Post scenario: a file becomes a rendered page, reposts in place, and never overwrites another canvas"
use_port
DIR_POST="$WORKDIR/post"
POST_SRC="$WORKDIR/post-src"
mkdir -p "$POST_SRC"
printf 'package main\n\nfunc main() { println("one") }\n' >"$POST_SRC/main.go"
POST_JAR="$WORKDIR/post-jar.txt"

# expect asserts that text $2 does ("has") or does not ("no") contain $3.
expect() {
  local label="$1" body="$2" mode="$3" want="$4"
  if [ "$mode" = has ] && grep -qF -- "$want" <<<"$body"; then
    ok "post scenario: $label"
  elif [ "$mode" = no ] && [ -n "$body" ] && ! grep -qF -- "$want" <<<"$body"; then
    ok "post scenario: $label"
  else
    bad "post scenario: $label"
  fi
}

POST_URL=$("$BIN" post "$POST_SRC/main.go" --dir "$DIR_POST" 2>"$WORKDIR/post.err")
case "$POST_URL" in
  http://127.0.0.1:"$PORT"/c/main-go-*) ok "post scenario: post self-starts the daemon and prints the page's URL" ;;
  *) bad "post scenario: post self-starts the daemon and prints the page's URL (stderr: $(redact_secrets <"$WORKDIR/post.err"))" ;;
esac
BODY=$(fetch_frame "$POST_JAR" "$POST_URL")
expect "the canvas opens as highlighted code" "$BODY" has '>func</span>'

POST_BASE="$(strip_query "$POST_URL")"
if curl -fsS -b "$POST_JAR" "${POST_BASE}main.go" | cmp -s - "$POST_SRC/main.go"; then
  ok "post scenario: the file's own URL still returns the raw bytes"
else
  bad "post scenario: the file's own URL still returns the raw bytes"
fi
BODY=$(curl -fsS -b "$POST_JAR" "${POST_BASE}main.go?view" || true)
expect "?view returns the rendered page" "$BODY" has '>func</span>'

printf 'package main\n\nfunc main() { println("two") }\n' >"$POST_SRC/main.go"
POST_URL2=$("$BIN" post "$POST_SRC/main.go" --dir "$DIR_POST" 2>/dev/null)
if [ -n "$POST_URL" ] && [ "$POST_URL2" = "$POST_URL" ]; then
  ok "post scenario: posting the same file again keeps its URL"
else
  bad "post scenario: posting the same file again keeps its URL"
fi
BODY=$(fetch_frame "$POST_JAR" "$POST_URL")
expect "the repost replaced the content" "$BODY" has 'two'

printf '\033[31mred <script>alert(1)</script>\033[0m\n' |
  "$BIN" post - --name build.log --id post-log --dir "$DIR_POST" >"$WORKDIR/post-log.url" 2>/dev/null
BODY=$(fetch_frame "$POST_JAR" "$(cat "$WORKDIR/post-log.url")")
expect "stdin posts a log, escaped" "$BODY" has 'red &lt;script&gt;'
expect "a posted log carries no raw escape byte" "$BODY" no $'\033'

"$BIN" add post-canvas --dir "$DIR_POST" >/dev/null 2>&1
printf '<h1>mine</h1>' >"$DIR_POST/canvases/post-canvas/index.html"
"$BIN" post "$POST_SRC/main.go" --id post-canvas --dir "$DIR_POST" >"$WORKDIR/post-refused.out" 2>/dev/null
RC=$?
if [ "$RC" -eq 1 ] && [ ! -s "$WORKDIR/post-refused.out" ] &&
  [ "$(ls -A "$DIR_POST/canvases/post-canvas")" = index.html ]; then
  ok "post scenario: a canvas with other content is refused and left alone"
else
  bad "post scenario: a canvas with other content is refused and left alone (rc=$RC)"
fi
mkfifo "$WORKDIR/post-stdin"
"$BIN" post - --dir "$DIR_POST" <>"$WORKDIR/post-stdin" >/dev/null 2>&1 &
POST_WAIT_PID=$!
sleep 0.5
kill -TERM "$POST_WAIT_PID" 2>/dev/null || true
for _ in $(seq 25); do
  kill -0 "$POST_WAIT_PID" 2>/dev/null || break
  sleep 0.2
done
if kill -0 "$POST_WAIT_PID" 2>/dev/null; then
  bad "post scenario: a signal ends a post waiting on stdin"
  kill -KILL "$POST_WAIT_PID" 2>/dev/null || true
else
  ok "post scenario: a signal ends a post waiting on stdin"
fi
stop_and_verify "$DIR_POST" "post scenario"

alloc_port
HUB4_DATA="$WORKDIR/hub4"
HUB_PUSH_TOKEN="e2e-post-token"
HUB4="http://127.0.0.1:$PORT"
"$BIN" hub --data "$HUB4_DATA" --port "$PORT" --push-token "$HUB_PUSH_TOKEN" --allow 127.0.0.0/8 >"$WORKDIR/hub4.log" 2>&1 &
HUB4_PID=$!
if wait_for_file "$HUB4_DATA/daemon.json" 10; then
  ok "post scenario: hub started"
else
  bad "post scenario: hub started"
fi
POST_HUB_URL=$("$BIN" post "$POST_SRC/main.go" --id posted --to "$HUB4" --token "$HUB_PUSH_TOKEN" --dir "$WORKDIR/post-unused" 2>/dev/null)
if [ "$POST_HUB_URL" = "$HUB4/c/posted/" ]; then
  ok "post scenario: --to prints exactly the hub's URL"
else
  bad "post scenario: --to prints exactly the hub's URL (got: $POST_HUB_URL)"
fi
if [ ! -e "$WORKDIR/post-unused" ]; then
  ok "post scenario: --to keeps nothing locally"
else
  bad "post scenario: --to keeps nothing locally"
fi
BODY=$(fetch_frame "$WORKDIR/hub4-jar.txt" "$HUB4/c/posted/")
expect "the hub frames the rendered page" "$BODY" has '>func</span>'
HEADERS=$(curl -sS -D - -o /dev/null "$HUB4/c/posted/main.go?view" || true)
expect "a hub's ?view is sandboxed" "$HEADERS" has 'Content-Security-Policy: sandbox'
expect "a hub's ?view is nosniff" "$HEADERS" has 'X-Content-Type-Options: nosniff'
LOCATION=$(curl -sS -o /dev/null -w '%{redirect_url}' -H 'Sec-Fetch-Dest: document' "$HUB4/c/posted/main.go?view" || true)
expect "opening ?view in a browser tab goes through the shell" "$LOCATION" has '/c/posted/?page=main.go'
kill -TERM "$HUB4_PID" 2>/dev/null || true
if wait_for_file_gone "$HUB4_DATA/daemon.json" 5; then
  ok "post scenario: hub stopped cleanly"
else
  bad "post scenario: hub stopped cleanly"
fi
}

# --- Group runner -----------------------------------------------------------
# Always isolate group state in a subshell, even in serial mode. The EXIT trap
# preserves counts from interrupted groups; only reaching the end marks a group
# complete. No worker is allowed to remove another worker's files or binaries.
finish_group() {
  stop_jobs
  printf '%d %d %d %d\n' "$PASS" "$FAIL" "$SKIPPED" "$complete" >"$REPORT.counts" || exit 1
}

run_group() {
  WORKDIR="$RUN_DIR/$1"
  REPORT=$WORKDIR
  E2E_PORT_NEXT=$((E2E_PORT_BASE + $2))
  PASS=0 FAIL=0 SKIPPED=0 complete=0
  trap finish_group EXIT
  trap 'exit 143' TERM
  trap 'exit 129' HUP
  if ! $serial; then exec >"$REPORT.log" 2>&1 || exit 1; fi
  mkdir "$WORKDIR" || exit 1
  "group_$1" || exit "$?"
  finish_section
  complete=1
}

collect_group() {
  local group=$1 report="$RUN_DIR/$1" rc=0 passed failed skipped complete
  wait "$2" || rc=$?
  if ! $serial; then cat "$report.log" || bad "$group: cannot read worker log"; fi
  if [ -f "$report.counts" ] && read -r passed failed skipped complete <"$report.counts" &&
    [[ "$passed $failed $skipped" =~ ^[0-9]+\ [0-9]+\ [0-9]+$ ]]; then
    PASS=$((PASS + passed))
    FAIL=$((FAIL + failed))
    SKIPPED=$((SKIPPED + skipped))
  else
    bad "$group: missing or invalid worker counts (exit $rc)"
    return
  fi
  if [ "$rc" -ne 0 ] || [ "$complete" != 1 ] || (( passed + failed + skipped == 0 )); then
    bad "$group: worker did not complete (exit $rc)"
  fi
}

RUN_DIR=$(mktemp -d) || exit 1
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
WORKDIR=$RUN_DIR
REPORT="$RUN_DIR/suite"
PASS=0 FAIL=0 SKIPPED=0 SECTION=""
BIN=${SCRIM_E2E_BIN:-$RUN_DIR/.e2e-scrim}
if [ -n "${SCRIM_E2E_BIN:-}" ]; then
  ok "using prebuilt scrim"
else
  log "Building scrim"
  if ! (cd "$REPO_ROOT" && go build -o "$BIN" .); then
    echo "build failed" >&2
    exit 1
  fi
  ok "build"
  finish_section
fi

printf 'Running groups: %s\n' "${selected[*]}"
for i in "${!selected[@]}"; do
  run_group "${selected[i]}" "$i" &
  pids[i]=$!
  if $serial; then collect_group "${selected[i]}" "${pids[i]}"; fi
done
if ! $serial; then
  # Replay complete logs in a stable order, without interleaving diagnostics.
  for i in "${!selected[@]}"; do collect_group "${selected[i]}" "${pids[i]}"; done
fi

# --- Summary ---
if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  {
    echo '### Shell e2e: slowest scenarios'
    echo '```'
    LC_ALL=C sort -nr "$RUN_DIR"/*/timings | awk 'NR <= 5 { print $1 " ms  " substr($0, index($0, "\t") + 1) }'
    echo '```'
  } >>"$GITHUB_STEP_SUMMARY"
fi
printf '\n=== Summary ===\n'
echo "passed: $PASS"
echo "failed: $FAIL"
echo "skipped: $SKIPPED"
if [ "$SKIPPED" -gt 0 ]; then
  echo "skipped scenarios:"
  cat "$RUN_DIR"/*.skipped
fi
if [ "$FAIL" -gt 0 ]; then
  echo "failed scenarios:"
  cat "$RUN_DIR"/*.failed
  exit 1
fi
# A skip is a legitimate outcome on a developer's machine (no python3, an
# unrecognized uname) but not in CI, where the runner image is a controlled
# input: a skip there means this suite silently stopped verifying something
# and still reported green. Fail instead, so the missing dependency gets
# installed or the scenario gets removed on purpose.
if [ "$SKIPPED" -gt 0 ] && [ -n "${CI:-}" ]; then
  echo "e2e: $SKIPPED scenario(s) skipped under CI -- CI must run the whole suite" >&2
  exit 1
fi
echo "all scenarios passed"
