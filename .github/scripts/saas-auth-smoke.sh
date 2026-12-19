#!/usr/bin/env bash
# Verify that an authenticated user on the SaaS starter (after `tjo make auth`)
# reaches /teams/new with 200 OK instead of 404.
#
# Usage: saas-auth-smoke.sh [port]
# Run from the generated SaaS project directory after `tjo make auth`.
set -euo pipefail

port=${1:-$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()')}
base="http://localhost:$port"
work=$(mktemp -d)
jar="$work/jar"
log="$work/app.log"
bin="$work/saas-auth-app"
pid=""

# Bound every HTTP probe so a wedged server fails fast instead of hanging CI.
curl() {
  command curl --connect-timeout 5 --max-time 15 "$@"
}

cleanup() {
  if [ -n "$pid" ]; then
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT

fail() {
  echo "::error::[saas+auth] $*"
  [ -f "$log" ] && tail -n 50 "$log"
  exit 1
}

go build -o "$bin" .
"$bin" migrate
"$bin" migrate

PORT="$port" "$bin" >"$log" 2>&1 &
pid=$!

ready=0
for _ in $(seq 1 30); do
  if curl -sf -o /dev/null "$base/register"; then
    ready=1
    break
  fi
  sleep 1
done
[ "$ready" -eq 1 ] || fail "saas+auth app did not become ready on port $port"

# Register a new account through the real form.
reg_token=$(curl -s -c "$jar" -b "$jar" "$base/register" | grep -o 'name="csrf_token" value="[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$reg_token" ] || fail "no CSRF token on /register"

reg_res=$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' -c "$jar" -b "$jar" \
  --data-urlencode "csrf_token=$reg_token" \
  --data-urlencode "first_name=Ada" \
  --data-urlencode "last_name=Lovelace" \
  --data-urlencode "email=ada@example.com" \
  --data-urlencode "password=hunter2hunter2" \
  --data-urlencode "verify_password=hunter2hunter2" \
  "$base/register")
echo "POST /register -> $reg_res"
case "$reg_res" in
  "303 "*) ;;
  *) fail "expected 303 from POST /register, got: $reg_res" ;;
esac

# Activate the user directly in SQLite (no mail server in this smoke step;
# full email activation is covered by the browser job).
python3 - <<'PY'
import os, sqlite3, sys

db_name = ""
with open(".env") as f:
    for line in f:
        line = line.strip()
        if line.startswith("DATABASE_NAME="):
            db_name = line.split("=", 1)[1].strip()
            break
if not db_name:
    sys.exit("DATABASE_NAME not set in .env")
db_path = db_name if os.path.isabs(db_name) else os.path.join("data", db_name)
if not os.path.exists(db_path):
    sys.exit(f"sqlite db not found at {db_path}")
conn = sqlite3.connect(db_path)
cur = conn.execute("UPDATE users SET user_active = 1 WHERE email = 'ada@example.com'")
conn.commit()
if cur.rowcount != 1:
    sys.exit(f"expected 1 activated user row, got {cur.rowcount}")
conn.close()
PY

# Sign in through the real login form.
login_token=$(curl -s -c "$jar" -b "$jar" "$base/login" | grep -o 'name="csrf_token" value="[^"]*"' | head -1 | cut -d'"' -f4)
[ -n "$login_token" ] || fail "no CSRF token on /login"

login_res=$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' -c "$jar" -b "$jar" \
  --data-urlencode "csrf_token=$login_token" \
  --data-urlencode "email=ada@example.com" \
  --data-urlencode "password=hunter2hunter2" \
  "$base/login")
echo "POST /login -> $login_res"
case "$login_res" in
  "303 "*) ;;
  *) fail "expected 303 from POST /login, got: $login_res" ;;
esac

# Verify authenticated access to /teams/new.
body=$(curl -s -c "$jar" -b "$jar" -w '\n%{http_code}' "$base/teams/new")
code=${body##*$'\n'}
body=${body%$'\n'*}
echo "GET /teams/new (authenticated) -> $code"
[ "$code" = "200" ] || fail "authenticated GET /teams/new returned $code, want 200"
grep -q 'action="/teams"' <<<"$body" || fail "/teams/new page lacks team creation form"
grep -q 'name="csrf_token" value="[^"]' <<<"$body" || fail "/teams/new form lacks CSRF token"

kill "$pid" 2>/dev/null || true
wait "$pid" 2>/dev/null || true
pid=""
if grep -v '^{' "$log"; then
  fail "the app wrote log lines that are not JSON (above)"
fi

echo "[saas+auth] /teams/new smoke test: ok"
