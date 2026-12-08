#!/usr/bin/env bash
set -euo pipefail

# Explicit opt-in helper for `task dev:tunnel`: starts a local ngrok HTTPS
# tunnel to Vite (127.0.0.1:3054), exposes that URL as PUBLIC_URL, and runs
# the same local dev stack as `task dev`.

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

task_exe="${TASK_EXE:-task}"
vite_host="127.0.0.1"
vite_port=3054
vite_target="http://${vite_host}:${vite_port}"
tmp_dir="${DEV_TUNNEL_TMP_DIR:-$repo_root/tmp}"
ngrok_log="$tmp_dir/dev-ngrok.log"
ngrok_pid=""
task_pid=""
sleep_pid=""
tmp_files=()

terminate_pids() {
  local pids=()
  local pid
  for pid in "$@"; do
    if [[ -n "$pid" ]] && kill -0 "$pid" 2>/dev/null; then
      kill -TERM "$pid" 2>/dev/null || true
      pids+=("$pid")
    fi
  done
  (( ${#pids[@]} > 0 )) || return 0

  local i alive
  for i in $(seq 1 50); do
    alive=0
    for pid in "${pids[@]}"; do
      if kill -0 "$pid" 2>/dev/null; then
        alive=1
        break
      fi
    done
    (( alive == 0 )) && break
    sleep 0.1
  done

  for pid in "${pids[@]}"; do
    if kill -0 "$pid" 2>/dev/null; then
      kill -KILL "$pid" 2>/dev/null || true
    fi
    wait "$pid" 2>/dev/null || true
  done
}

cleanup() {
  trap - EXIT INT TERM
  if [[ -n "$sleep_pid" ]] && kill -0 "$sleep_pid" 2>/dev/null; then
    kill -TERM "$sleep_pid" 2>/dev/null || true
    wait "$sleep_pid" 2>/dev/null || true
  fi
  terminate_pids "$task_pid" "$ngrok_pid"
  if (( ${#tmp_files[@]} > 0 )); then
    rm -f "${tmp_files[@]}" 2>/dev/null || true
  fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if ! command -v ngrok >/dev/null 2>&1; then
  cat >&2 <<'EOF'
task dev:tunnel: `ngrok` is not installed or not on PATH.
Install ngrok (https://ngrok.com/download) and authenticate with `ngrok config add-authtoken <token>`, then retry `task dev:tunnel`.
EOF
  exit 1
fi

normalize_https_url() {
  local raw="${1%/}"
  local lower
  lower="$(printf '%s' "$raw" | tr '[:upper:]' '[:lower:]')"
  # Strip explicit default HTTPS port :443.
  lower="${lower%:443}"
  printf '%s' "$lower"
}

expected_url=""
if [[ -n "${NGROK_URL:-}" ]]; then
  expected_url="${NGROK_URL%/}"
  # Require an explicit https:// origin without path, query, fragment, or userinfo.
  if [[ ! "$expected_url" =~ ^https://([A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?\.)+[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(:([0-9]+))?$ ]]; then
    echo "task dev:tunnel: NGROK_URL must be an https:// origin (for example https://openrails-dev-3053.ngrok.app), got: $NGROK_URL" >&2
    exit 1
  fi
  port="${BASH_REMATCH[5]:-}"
  if [[ -n "$port" ]]; then
    if [[ "$port" =~ ^0 ]] || (( 10#$port < 1 || 10#$port > 65535 )); then
      echo "task dev:tunnel: NGROK_URL port must be between 1 and 65535, got: $NGROK_URL" >&2
      exit 1
    fi
    if (( 10#$port == 443 )); then
      expected_url="${expected_url%:443}"
    fi
  fi
fi

if [[ "${1:-}" == "--preflight" ]]; then
  exit 0
fi

sha256_hex() {
  if command -v sha256sum >/dev/null 2>&1; then
    printf '%s' "$1" | sha256sum | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    printf '%s' "$1" | shasum -a 256 | awk '{print $1}'
  elif command -v openssl >/dev/null 2>&1; then
    printf '%s' "$1" | openssl dgst -sha256 | awk '{print $NF}'
  else
    return 1
  fi
}

ensure_auth_keys() {
  if [[ -n "${AUTH_KEYS_PATH:-}" ]]; then
    return 0
  fi
  local dir="$tmp_dir/dev-tunnel-auth"
  mkdir -p "$dir"
  chmod 700 "$dir"
  if [[ ! -f "$dir/keys.json" ]]; then
    local entry tmp_keys
    entry="$(go -C "$repo_root/server" run github.com/open-rails/authkit/cmd/keygen -alg ML-DSA-65 -kid dev-tunnel)"
    tmp_keys="$(mktemp "$dir/keys.json.XXXXXX")"
    tmp_files+=("$tmp_keys")
    chmod 600 "$tmp_keys"
    printf '{"signing_keys":[\n%s\n]}\n' "$entry" >"$tmp_keys"
    mv "$tmp_keys" "$dir/keys.json"
  fi
  if [[ ! -f "$dir/totp.key" ]]; then
    local tmp_totp state_home dev_hash dev_totp copied_totp=""
    tmp_totp="$(mktemp "$dir/totp.key.XXXXXX")"
    tmp_files+=("$tmp_totp")
    chmod 600 "$tmp_totp"
    state_home="${XDG_STATE_HOME:-$HOME/.local/state}"
    dev_hash="$(sha256_hex "http://localhost:${vite_port}" 2>/dev/null || true)"
    dev_totp="${state_home}/authkit/development/${dev_hash}/totp.key"
    if [[ -n "$dev_hash" && -f "$dev_totp" ]]; then
      copied_totp="$(tr -d '\r\n' <"$dev_totp" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')"
      copied_totp="${copied_totp#development:}"
      copied_totp="$(printf '%s' "$copied_totp" | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')"
    fi
    if [[ -n "$copied_totp" ]]; then
      printf '%s\n' "$copied_totp" >"$tmp_totp"
    else
      head -c 32 /dev/urandom | base64 >"$tmp_totp"
    fi
    mv "$tmp_totp" "$dir/totp.key"
  fi
  chmod 600 "$dir/keys.json" "$dir/totp.key"
  export AUTH_KEYS_PATH="$dir"
}

extract_tunnel_url_from_log() {
  local log_file="$1"
  local want_url="$2"
  [[ -f "$log_file" ]] || return 1

  local want_norm=""
  if [[ -n "$want_url" ]]; then
    want_norm="$(normalize_https_url "$want_url")"
  fi

  local line raw_url norm_url
  while IFS= read -r line; do
    [[ "$line" == *'msg="started tunnel"'* ]] || continue
    raw_url="$(printf '%s\n' "$line" | sed -nE 's/.*[[:space:]]url="([^"]+)".*/\1/p')"
    if [[ -z "$raw_url" ]]; then
      raw_url="$(printf '%s\n' "$line" | sed -nE 's/.*[[:space:]]url=([^[:space:]]+).*/\1/p')"
    fi
    raw_url="${raw_url%/}"
    [[ "$raw_url" == https://* ]] || continue
    norm_url="$(normalize_https_url "$raw_url")"
    if [[ -n "$want_norm" && "$norm_url" != "$want_norm" ]]; then
      continue
    fi
    printf '%s' "${raw_url%:443}"
    return 0
  done <"$log_file"
  return 1
}

detect_ngrok_api_addr() {
  local log_file="$1"
  [[ -f "$log_file" ]] || return 1

  local line addr
  while IFS= read -r line; do
    [[ "$line" == *'msg="starting web service"'* ]] || continue
    addr="$(printf '%s\n' "$line" | sed -nE 's/.*[[:space:]]addr="([^"]+)".*/\1/p')"
    if [[ -z "$addr" ]]; then
      addr="$(printf '%s\n' "$line" | sed -nE 's/.*[[:space:]]addr=([^[:space:]]+).*/\1/p')"
    fi
    if [[ "$addr" =~ ^(127\.0\.0\.1|localhost|\[::1\]):[0-9]+$ ]]; then
      printf '%s' "$addr"
      return 0
    fi
  done <"$log_file"
  return 1
}

extract_tunnel_url_from_api() {
  local json="$1"
  local want_url="$2"
  local port="$3"
  local want_norm=""
  if [[ -n "$want_url" ]]; then
    want_norm="$(normalize_https_url "$want_url")"
  fi

  if command -v node >/dev/null 2>&1; then
    node -e '
      const data = JSON.parse(process.argv[1]);
      const want = process.argv[2];
      const port = process.argv[3];
      const tunnels = Array.isArray(data.tunnels) ? data.tunnels : [];
      const addrRe = new RegExp(`:${port}/?$`);
      for (const t of tunnels) {
        let pub = typeof t.public_url === "string" ? t.public_url.replace(/\/+$/, "") : "";
        const addr = typeof t.config?.addr === "string" ? t.config.addr : "";
        if (!pub.startsWith("https://")) continue;
        pub = pub.replace(/:443$/, "");
        if (addr && !addrRe.test(addr)) continue;
        if (want && pub.toLowerCase() !== want) continue;
        process.stdout.write(pub);
        process.exit(0);
      }
      process.exit(1);
    ' "$json" "$want_norm" "$port" 2>/dev/null
    return $?
  fi
  if command -v jq >/dev/null 2>&1; then
    printf '%s' "$json" | jq -er --arg want "$want_norm" --arg port ":$port" '
      .tunnels // []
      | map(
          select(
            (.public_url // "" | startswith("https://"))
            and ((.config.addr // "") == "" or ((.config.addr | sub("/+$"; "")) | endswith($port)))
            and ($want == "" or ((.public_url | sub("/+$"; "") | sub(":443$"; "") | ascii_downcase) == $want))
          )
          | (.public_url | sub("/+$"; "") | sub(":443$"; ""))
        )
      | first // empty
    ' 2>/dev/null
    return $?
  fi
  if command -v python3 >/dev/null 2>&1; then
    python3 -c '
import json, sys
data = json.loads(sys.argv[1])
want = sys.argv[2]
port = ":" + sys.argv[3]
for t in data.get("tunnels") or []:
    pub = (t.get("public_url") or "").rstrip("/")
    addr = ((t.get("config") or {}).get("addr") or "").rstrip("/")
    if not pub.startswith("https://"):
        continue
    if pub.endswith(":443"):
        pub = pub[:-4]
    if addr and not addr.endswith(port):
        continue
    if want and pub.lower() != want:
        continue
    sys.stdout.write(pub)
    sys.exit(0)
sys.exit(1)
' "$json" "$want_norm" "$port" 2>/dev/null
    return $?
  fi
  echo "task dev:tunnel: need node, jq, or python3 to read ngrok tunnel metadata" >&2
  return 2
}

ensure_auth_keys

mkdir -p "$tmp_dir"
: >"$ngrok_log"

ngrok_args=(http "$vite_target" --log="$ngrok_log" --log-format=logfmt)
if [[ -n "$expected_url" ]]; then
  ngrok_args+=(--url="$expected_url")
fi

ngrok "${ngrok_args[@]}" >/dev/null 2>&1 &
ngrok_pid=$!

tunnel_url=""
for _ in $(seq 1 30); do
  if ! kill -0 "$ngrok_pid" 2>/dev/null; then
    echo "task dev:tunnel: ngrok exited before opening a tunnel:" >&2
    tail -n 20 "$ngrok_log" >&2 || true
    exit 1
  fi
  if url="$(extract_tunnel_url_from_log "$ngrok_log" "$expected_url")"; then
    if [[ -n "$url" ]]; then
      tunnel_url="$url"
      break
    fi
  fi
  if api_addr="$(detect_ngrok_api_addr "$ngrok_log")"; then
    if tunnels_json="$(curl -fsSg --max-time 2 "http://${api_addr}/api/tunnels" 2>/dev/null)"; then
      rc=0
      url="$(extract_tunnel_url_from_api "$tunnels_json" "$expected_url" "$vite_port")" || rc=$?
      if [[ $rc -eq 0 && -n "$url" ]]; then
        tunnel_url="$url"
        break
      elif [[ $rc -eq 2 ]]; then
        exit 1
      fi
    fi
  fi
  sleep 0.5 &
  sleep_pid=$!
  wait "$sleep_pid" 2>/dev/null || true
  sleep_pid=""
done

if [[ -z "$tunnel_url" ]]; then
  echo "task dev:tunnel: timed out waiting for ngrok tunnel to start (see tmp/dev-ngrok.log):" >&2
  tail -n 20 "$ngrok_log" >&2 || true
  exit 1
fi

echo "task dev:tunnel: forwarding ${tunnel_url} -> ${vite_target} (ngrok log: tmp/dev-ngrok.log)"
echo "WARNING: ${tunnel_url} exposes this local dev console (and default operator@localhost.test) on the public internet. Enroll 2FA on first sign-in, use test/sandbox PSP keys only, and stop the tunnel when done." >&2

DEV_TUNNEL=1 PUBLIC_URL="$tunnel_url" "$task_exe" --parallel dev:api dev:console dev:seed PUBLIC_URL="$tunnel_url" &
task_pid=$!

exit_code=0
while true; do
  if ! kill -0 "$task_pid" 2>/dev/null; then
    wait "$task_pid" || exit_code=$?
    task_pid=""
    break
  fi
  if ! kill -0 "$ngrok_pid" 2>/dev/null; then
    echo "task dev:tunnel: ngrok exited unexpectedly; stopping local dev stack:" >&2
    tail -n 20 "$ngrok_log" >&2 || true
    ngrok_pid=""
    exit_code=1
    break
  fi
  sleep 0.5 &
  sleep_pid=$!
  wait "$sleep_pid" 2>/dev/null || true
  sleep_pid=""
done

exit "$exit_code"
