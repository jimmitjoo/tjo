#!/usr/bin/env bash
# Smoke test a project generated with `tjo new <name> -t <template>`.
#
# Usage: starter-smoke.sh <template> <app binary> [port]
# Covers default, blog, saas and api (shop has shop-smoke.sh).
# Run from the generated project directory.
set -euo pipefail

template=$1
bin=$2
port=${3:-$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()')}
base="http://localhost:$port"
work=$(mktemp -d)
log="$work/app.log"
pid=""

# Bound every HTTP probe so a server that accepts connections but never answers
# fails fast instead of hanging the CI job until GitHub's 360-minute limit.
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
  echo "::error::[$template] $*"
  [ -f "$log" ] && tail -n 50 "$log"
  exit 1
}

wait_ready() {
  local path=$1
  for _ in $(seq 1 30); do
    if curl -sf -o /dev/null "$base$path"; then
      return 0
    fi
    sleep 1
  done
  fail "generated app did not become ready on port $port ($path)"
}

stop_and_check_json_log() {
  if [ -n "$pid" ]; then
    kill "$pid" 2>/dev/null || true
    wait "$pid" 2>/dev/null || true
    pid=""
  fi
  # Everything the app logs goes through its Logger as JSON (#135).
  if grep -v '^{' "$log"; then
    fail "the app wrote log lines that are not JSON (above)"
  fi
}

# The deploy step for a server that has only the binary. Twice, because the
# second run has nothing to apply and must still succeed.
"$bin" migrate
"$bin" migrate

if [ "$template" = "api" ]; then
  # Without JWT_SECRET, /api/v1 must fail closed with 503 rather than falling
  # back to a public secret.
  JWT_SECRET="" PORT="$port" "$bin" >"$log" 2>&1 &
  pid=$!
  wait_ready "/"
  code=$(curl -s -o /dev/null -w '%{http_code}' "$base/api/v1/resources")
  echo "GET /api/v1/resources (unset JWT_SECRET) -> $code"
  [ "$code" = "503" ] || fail "expected 503 without JWT_SECRET, got $code"
  stop_and_check_json_log

  # With a valid 32-byte JWT_SECRET, /api/v1 answers JSON and enforces auth
  # without requiring HTML CSRF tokens.
  JWT_SECRET="0123456789abcdef0123456789abcdef" PORT="$port" "$bin" >"$log" 2>&1 &
  pid=$!
  wait_ready "/"

  res_meta=$(curl -s -o "$work/res.json" -w '%{http_code} %{content_type}' "$base/api/v1/resources")
  echo "GET /api/v1/resources -> $res_meta"
  case "$res_meta" in
    "401 application/problem+json"*) ;;
    *) fail "expected 401 application/problem+json from /api/v1/resources, got: $res_meta" ;;
  esac

  login_meta=$(curl -s -o "$work/login.json" -w '%{http_code} %{content_type}' \
    -X POST -H 'Content-Type: application/json' -d '{' "$base/api/v1/auth/login")
  echo "POST /api/v1/auth/login (bad JSON) -> $login_meta"
  case "$login_meta" in
    "400 application/problem+json"*) ;;
    *) fail "expected 400 application/problem+json from /api/v1/auth/login, got: $login_meta" ;;
  esac

  stop_and_check_json_log
  echo "[$template] smoke test: ok"
  exit 0
fi

# HTML starters: default, blog, saas, inertia.
# Inertia serves its built Vite manifest and asset version checks in production mode.
if [ "$template" = "inertia" ]; then
  DEBUG=false PORT="$port" "$bin" >"$log" 2>&1 &
else
  PORT="$port" "$bin" >"$log" 2>&1 &
fi
pid=$!
wait_ready "/"

curl -sf -o "$work/page.html" -w "[$template] GET / -> %{http_code}\n" "$base/"

# Every asset the page references must resolve. A bare curl of / is 200 even
# when the hero image and every favicon 404.
grep -oE '(src|href)="/[^"]*"' "$work/page.html" | cut -d'"' -f2 | sort -u | while IFS= read -r asset; do
  code=$(curl -s -o /dev/null -w '%{http_code}' "$base$asset")
  echo "$asset -> $code"
  if [ "$code" != "200" ]; then
    echo "::error::[$template] $asset returned $code"
    exit 1
  fi
done

# CSRF only mounts when the session exists; an empty token means the app is
# serving without CSRF protection.
if ! grep -q 'csrf_token" content="..*"' "$work/page.html"; then
  fail "CSRF token is empty: session middleware did not mount"
fi

case "$template" in
  blog)
    posts_code=$(curl -s -o /dev/null -w '%{http_code}' "$base/posts")
    echo "GET /posts -> $posts_code"
    [ "$posts_code" = "200" ] || fail "GET /posts returned $posts_code, want 200 (blogRoutes not wired?)"

    new_code=$(curl -s -o /dev/null -w '%{http_code}' "$base/posts/new")
    echo "GET /posts/new (anonymous) -> $new_code"
    case "$new_code" in
      303|401|403) ;;
      *) fail "GET /posts/new returned $new_code, want redirect or 401/403 (not 404)" ;;
    esac
    ;;
  saas)
    teams_new=$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' "$base/teams/new")
    echo "GET /teams/new (anonymous) -> $teams_new"
    case "$teams_new" in
      "303 "*"/login") ;;
      *) fail "GET /teams/new returned $teams_new, want 303 to /login" ;;
    esac

    webhook_code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$base/webhooks/stripe")
    echo "POST /webhooks/stripe (no Stripe keys) -> $webhook_code"
    [ "$webhook_code" = "503" ] || fail "POST /webhooks/stripe returned $webhook_code, want 503"
    ;;
  inertia)
    grep -q 'data-page="' "$work/page.html" || fail "GET / missing data-page attribute"

    tasks_anon=$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' "$base/tasks")
    echo "GET /tasks (anonymous) -> $tasks_anon"
    case "$tasks_anon" in
      "303 "*"/login") ;;
      *) fail "GET /tasks returned $tasks_anon, want 303 to /login" ;;
    esac

    stale_code=$(curl -s -o /dev/null -w '%{http_code}' \
      -H 'X-Inertia: true' -H 'X-Inertia-Version: outdated' "$base/")
    echo "GET / (X-Inertia stale version) -> $stale_code"
    [ "$stale_code" = "409" ] || fail "stale Inertia GET / returned $stale_code, want 409"
    ;;
  default)
    ;;
  *)
    fail "unknown starter template: $template"
    ;;
esac

stop_and_check_json_log
echo "[$template] smoke test: ok"
