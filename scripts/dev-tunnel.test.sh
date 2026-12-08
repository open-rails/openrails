#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
script="$repo_root/scripts/dev-tunnel.sh"
tmpd="$(mktemp -d)"
trap 'rm -rf "$tmpd"' EXIT

fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# 1. Missing ngrok
if PATH="/usr/bin:/bin" "$script" --preflight 2>"$tmpd/err1"; then
  fail "expected missing ngrok to fail"
fi
grep -q 'ngrok.*not installed' "$tmpd/err1" || fail "missing actionable ngrok error"
echo "PASS 1: missing ngrok"

# Mock binaries
mkdir -p "$tmpd/bin"
cat >"$tmpd/bin/ngrok" <<'MOCK'
#!/usr/bin/env bash
printf '%s\n' "$@" >"$MOCK_ARGS_FILE"
if [[ -n "${MOCK_NGROK_PID_FILE:-}" ]]; then
  echo "$$" >"$MOCK_NGROK_PID_FILE"
fi
log_file=""
for arg in "$@"; do
  case "$arg" in
    --log=*) log_file="${arg#--log=}" ;;
  esac
done

case "${MOCK_NGROK_MODE:-log}" in
  fail)
    echo 'lvl=eror msg="failed to start tunnel: invalid authtoken"' >>"$log_file"
    exit 1
    ;;
  log)
    # Simulates web_addr: false (no /api/tunnels server at all); logs quoted URL.
    echo "lvl=info msg=\"started tunnel\" obj=tunnels addr=http://127.0.0.1:3054 url=\"${MOCK_LOG_URL}\"" >>"$log_file"
    trap 'exit 0' TERM INT
    while true; do sleep 0.2; done
    ;;
  die-mid)
    echo "lvl=info msg=\"started tunnel\" obj=tunnels addr=http://127.0.0.1:3054 url=${MOCK_LOG_URL}" >>"$log_file"
    sleep 1
    echo 'lvl=eror msg="tunnel session disconnected"' >>"$log_file"
    exit 1
    ;;
  api)
    exec node -e '
      const fs = require("node:fs");
      const http = require("node:http");
      const logFile = process.env.LOG_FILE;
      const payload = process.env.MOCK_TUNNELS_JSON;
      const bindHost = process.env.MOCK_API_HOST || "127.0.0.1";
      const srv = http.createServer((req, res) => {
        if (req.url === "/api/tunnels") {
          res.writeHead(200, { "Content-Type": "application/json" });
          res.end(payload);
          return;
        }
        res.writeHead(404);
        res.end();
      });
      srv.listen(0, bindHost, () => {
        const port = srv.address().port;
        const formatted = bindHost.includes(":") ? `[${bindHost}]:${port}` : `${bindHost}:${port}`;
        fs.appendFileSync(logFile, `lvl=info msg="starting web service" addr="${formatted}"\n`);
      });
      process.on("SIGTERM", () => srv.close(() => process.exit(0)));
      process.on("SIGINT", () => srv.close(() => process.exit(0)));
    '
    ;;
esac
MOCK
chmod +x "$tmpd/bin/ngrok"

cat >"$tmpd/bin/fake-task" <<'MOCK'
#!/usr/bin/env bash
if [[ -n "${MOCK_TASK_PID_FILE:-}" ]]; then
  echo "$$" >"$MOCK_TASK_PID_FILE"
fi
if [[ -n "${MOCK_TASK_OUT:-}" ]]; then
  printf 'DEV_TUNNEL=%s\nPUBLIC_URL=%s\nAUTH_KEYS_PATH=%s\nARGS=%s\n' \
    "${DEV_TUNNEL:-}" "${PUBLIC_URL:-}" "${AUTH_KEYS_PATH:-}" "$*" >"$MOCK_TASK_OUT"
fi
if [[ "${MOCK_TASK_HOLD:-0}" == "1" ]]; then
  trap 'exit 0' TERM INT
  while true; do sleep 0.2; done
fi
MOCK
chmod +x "$tmpd/bin/fake-task"

# 2. NGROK_URL validation (http, path, port range, :443 normalization)
for bad in \
  "http://openrails-dev-3053.ngrok.app" \
  "https://openrails-dev-3053.ngrok.app/admin" \
  "https://openrails-dev-3053.ngrok.app:99999" \
  "https://openrails-dev-3053.ngrok.app:0" \
  "https://openrails-dev-3053.ngrok.app:0443"; do
  if PATH="$tmpd/bin:$PATH" NGROK_URL="$bad" "$script" --preflight 2>/dev/null; then
    fail "expected NGROK_URL=$bad to be rejected"
  fi
done
PATH="$tmpd/bin:$PATH" NGROK_URL="https://openrails-dev-3053.ngrok.app:443/" "$script" --preflight
echo "PASS 2: NGROK_URL validation (http, path, port range, :443)"

# 3. Reuse XDG development: totp.key + log-based discovery (web_addr: false) + :443 normalization + warning
state_home="$tmpd/xdg-state"
if command -v sha256sum >/dev/null 2>&1; then
  dev_hash="$(printf '%s' 'http://localhost:3054' | sha256sum | awk '{print $1}')"
else
  dev_hash="$(printf '%s' 'http://localhost:3054' | shasum -a 256 | awk '{print $1}')"
fi
mkdir -p "$state_home/authkit/development/$dev_hash"
dev_totp_secret="c2VjcmV0dG90cGtleTEyMzQ1Njc4OTAxMjM0NTY3ODkwMTI="
printf '  development:%s  \n' "$dev_totp_secret" >"$state_home/authkit/development/$dev_hash/totp.key"

case3_tmp="$tmpd/case3-tmp"
export MOCK_ARGS_FILE="$tmpd/args3"
export MOCK_TASK_OUT="$tmpd/task3"
export MOCK_NGROK_MODE="log"
export MOCK_LOG_URL="https://openrails-dev-3053.ngrok.app"
PATH="$tmpd/bin:$PATH" \
  XDG_STATE_HOME="$state_home" \
  DEV_TUNNEL_TMP_DIR="$case3_tmp" \
  TASK_EXE="$tmpd/bin/fake-task" \
  NGROK_URL="https://openrails-dev-3053.ngrok.app:443/" \
  "$script" >"$tmpd/out3" 2>"$tmpd/err3"

grep -qx -- 'http://127.0.0.1:3054' "$tmpd/args3" || fail "ngrok did not target http://127.0.0.1:3054"
grep -qx -- '--url=https://openrails-dev-3053.ngrok.app' "$tmpd/args3" || fail ":443 was not stripped from --url"
grep -q '^DEV_TUNNEL=1$' "$tmpd/task3" || fail "DEV_TUNNEL=1 missing"
grep -q '^PUBLIC_URL=https://openrails-dev-3053.ngrok.app$' "$tmpd/task3" || fail "PUBLIC_URL mismatch"
grep -q '^ARGS=--parallel dev:api dev:console dev:seed PUBLIC_URL=https://openrails-dev-3053.ngrok.app$' "$tmpd/task3" || fail "task args mismatch"
grep -q 'WARNING:.*public internet' "$tmpd/err3" || fail "missing public exposure warning"
[[ "$(cat "$case3_tmp/dev-tunnel-auth/totp.key")" == "$dev_totp_secret" ]] || fail "XDG development: totp.key was not reused/stripped"
[[ "$(stat -c %a "$case3_tmp/dev-tunnel-auth/totp.key")" == "600" ]] || fail "totp.key mode != 600"
[[ "$(stat -c %a "$case3_tmp/dev-tunnel-auth/keys.json")" == "600" ]] || fail "keys.json mode != 600"
# Verify no leftover mktemp files
stray="$(find "$case3_tmp/dev-tunnel-auth" -maxdepth 1 -name '*.??????' | wc -l)"
[[ "$stray" -eq 0 ]] || fail "found stray temp files in dev-tunnel-auth"
echo "PASS 3: XDG totp.key reuse, log discovery (web_addr: false), :443 strip, 127.0.0.1 target, warning"

# 4. API fallback via logged web service addr (with quoted addr and multi-port filter)
case4_tmp="$tmpd/case4-tmp"
export MOCK_ARGS_FILE="$tmpd/args4"
export MOCK_TASK_OUT="$tmpd/task4"
export MOCK_NGROK_MODE="api"
export LOG_FILE="$case4_tmp/dev-ngrok.log"
export MOCK_API_HOST="127.0.0.1"
export MOCK_TUNNELS_JSON='{"tunnels":[{"public_url":"https://other.ngrok.app","config":{"addr":"http://127.0.0.1:8080"}},{"public_url":"http://ephemeral.ngrok-free.app","config":{"addr":"http://127.0.0.1:3054"}},{"public_url":"https://ephemeral.ngrok-free.app","config":{"addr":"http://127.0.0.1:3054"}}]}'
PATH="$tmpd/bin:$PATH" \
  AUTH_KEYS_PATH="$case3_tmp/dev-tunnel-auth" \
  DEV_TUNNEL_TMP_DIR="$case4_tmp" \
  TASK_EXE="$tmpd/bin/fake-task" \
  "$script" >"$tmpd/out4" 2>"$tmpd/err4"
grep -q '^PUBLIC_URL=https://ephemeral.ngrok-free.app$' "$tmpd/task4" || fail "API fallback URL mismatch"
echo "PASS 4: API fallback via logged web service addr"

# 5. SIGTERM tears down both fake task and fake ngrok promptly without hanging
case5_tmp="$tmpd/case5-tmp"
export MOCK_ARGS_FILE="$tmpd/args5"
export MOCK_TASK_OUT="$tmpd/task5"
export MOCK_TASK_HOLD="1"
export MOCK_NGROK_MODE="log"
export MOCK_LOG_URL="https://sigterm-test.ngrok-free.app"
export MOCK_NGROK_PID_FILE="$tmpd/ngrok5.pid"
export MOCK_TASK_PID_FILE="$tmpd/task5.pid"

PATH="$tmpd/bin:$PATH" \
  AUTH_KEYS_PATH="$case3_tmp/dev-tunnel-auth" \
  DEV_TUNNEL_TMP_DIR="$case5_tmp" \
  TASK_EXE="$tmpd/bin/fake-task" \
  "$script" >"$tmpd/out5" 2>"$tmpd/err5" &
runner_pid=$!

for _ in $(seq 1 40); do
  [[ -s "$tmpd/ngrok5.pid" && -s "$tmpd/task5.pid" ]] && break
  sleep 0.1
done
[[ -s "$tmpd/ngrok5.pid" && -s "$tmpd/task5.pid" ]] || fail "runner did not start mock ngrok and task"
npid="$(cat "$tmpd/ngrok5.pid")"
tpid="$(cat "$tmpd/task5.pid")"

kill -TERM "$runner_pid"
for _ in $(seq 1 30); do
  kill -0 "$runner_pid" 2>/dev/null || break
  sleep 0.1
done
if kill -0 "$runner_pid" 2>/dev/null; then
  kill -KILL "$runner_pid" "$npid" "$tpid" 2>/dev/null || true
  fail "dev-tunnel.sh hung on SIGTERM"
fi
wait "$runner_pid" || true
if kill -0 "$npid" 2>/dev/null; then
  kill -KILL "$npid" 2>/dev/null || true
  fail "ngrok child leaked after SIGTERM"
fi
if kill -0 "$tpid" 2>/dev/null; then
  kill -KILL "$tpid" 2>/dev/null || true
  fail "task child leaked after SIGTERM"
fi
echo "PASS 5: SIGTERM cleanly stops dev-tunnel.sh, fake task, and fake ngrok"

# 6. Mid-session ngrok exit stops fake task and exits non-zero
case6_tmp="$tmpd/case6-tmp"
export MOCK_ARGS_FILE="$tmpd/args6"
export MOCK_TASK_OUT="$tmpd/task6"
export MOCK_TASK_HOLD="1"
export MOCK_NGROK_MODE="die-mid"
export MOCK_LOG_URL="https://mid-die.ngrok-free.app"
export MOCK_NGROK_PID_FILE="$tmpd/ngrok6.pid"
export MOCK_TASK_PID_FILE="$tmpd/task6.pid"

if PATH="$tmpd/bin:$PATH" \
  AUTH_KEYS_PATH="$case3_tmp/dev-tunnel-auth" \
  DEV_TUNNEL_TMP_DIR="$case6_tmp" \
  TASK_EXE="$tmpd/bin/fake-task" \
  "$script" >"$tmpd/out6" 2>"$tmpd/err6"; then
  fail "expected mid-session ngrok death to exit non-zero"
fi
grep -q 'ngrok exited unexpectedly' "$tmpd/err6" || fail "missing mid-session ngrok exit message"
tpid6="$(cat "$tmpd/task6.pid")"
if kill -0 "$tpid6" 2>/dev/null; then
  kill -KILL "$tpid6" 2>/dev/null || true
  fail "task child leaked after mid-session ngrok exit"
fi
echo "PASS 6: mid-session ngrok exit stops task and exits non-zero"

# 7. Early ngrok failure surfaces log fast
case7_tmp="$tmpd/case7-tmp"
export MOCK_ARGS_FILE="$tmpd/args7"
export MOCK_TASK_HOLD="0"
export MOCK_NGROK_MODE="fail"
if PATH="$tmpd/bin:$PATH" \
  AUTH_KEYS_PATH="$case3_tmp/dev-tunnel-auth" \
  DEV_TUNNEL_TMP_DIR="$case7_tmp" \
  TASK_EXE="$tmpd/bin/fake-task" \
  "$script" >"$tmpd/out7" 2>"$tmpd/err7"; then
  fail "expected early ngrok failure to exit non-zero"
fi
grep -q 'invalid authtoken' "$tmpd/err7" || fail "missing early ngrok failure log"
echo "PASS 7: early ngrok failure"

# 8. dev:seed guard matrix (via Taskfile)
assert_seed_refuses() {
  local label="$1"
  local pattern="$2"
  shift 2
  local out
  out="$(cd "$repo_root" && env "$@" task dev:seed 2>&1)"
  grep -q "$pattern" <<<"$out" || fail "dev:seed did not refuse $label (got: $out)"
}

assert_seed_refuses "non-loopback PUBLIC_URL without DEV_TUNNEL" "PUBLIC_URL is not localhost" \
  PUBLIC_URL=https://billing.prod.example.com
assert_seed_refuses "http PUBLIC_URL with DEV_TUNNEL=1" "DEV_TUNNEL=1 requires an https:// PUBLIC_URL" \
  DEV_TUNNEL=1 PUBLIC_URL=http://insecure.example.com
assert_seed_refuses "non-loopback DATABASE_URL" "DATABASE_URL is not localhost" \
  DEV_TUNNEL=1 PUBLIC_URL=https://openrails-dev-3053.ngrok.app DATABASE_URL=postgres://u:p@prod.db:5432/db
assert_seed_refuses "non-loopback DATABASE_SESSION_URL" "DATABASE_SESSION_URL is not localhost" \
  DEV_TUNNEL=1 PUBLIC_URL=https://openrails-dev-3053.ngrok.app DATABASE_SESSION_URL=postgres://u:p@prod.db:5432/db
assert_seed_refuses "non-loopback HOST" "HOST is not localhost" \
  DEV_TUNNEL=1 PUBLIC_URL=https://openrails-dev-3053.ngrok.app HOST=0.0.0.0
assert_seed_refuses "non-loopback PGHOST" "PGHOST is not localhost" \
  DEV_TUNNEL=1 PUBLIC_URL=https://openrails-dev-3053.ngrok.app PGHOST=prod.db
assert_seed_refuses "non-loopback PGHOSTADDR" "PGHOSTADDR is not localhost" \
  DEV_TUNNEL=1 PUBLIC_URL=https://openrails-dev-3053.ngrok.app PGHOSTADDR=10.0.0.5
assert_seed_refuses "non-empty PGSERVICE" "PGSERVICE is set" \
  DEV_TUNNEL=1 PUBLIC_URL=https://openrails-dev-3053.ngrok.app PGSERVICE=prod
assert_seed_refuses "non-empty OPENRAILS_CONFIG" "OPENRAILS_CONFIG is set" \
  DEV_TUNNEL=1 PUBLIC_URL=https://openrails-dev-3053.ngrok.app OPENRAILS_CONFIG=/etc/openrails/config.yaml
echo "PASS 8: dev:seed safety guard refuses all 9 non-local configurations"
