#!/usr/bin/env bash
# Generate an app from one starter with this checkout's CLI, add make auth,
# start it with DEBUG=false so the production CSP applies, and drive it in
# headless Chromium (flows.cjs). Mail goes to smtpsink, so the activation and
# reset links are followed like a user follows them.
#
#   scripts/browser-e2e/run.sh <default|blog|saas|api|shop|inertia>
#
# Locally, point E2E_CHROMIUM at a Chromium binary to skip Playwright's
# browser download, e.g. E2E_CHROMIUM=/usr/bin/chromium.
#
# Environment: E2E_WORKDIR (default: a temp dir), E2E_PORT (4111),
# E2E_SMTP_PORT (2526), PLAYWRIGHT_VERSION (pinned below), and E2E_TJO: a CLI
# already built from this checkout with its template pointing here, as the
# starter CI job builds it. Without it the CLI is built on a copy.
set -euo pipefail

template=${1:?usage: run.sh <default|blog|saas|api|shop|inertia>}
repo=$(cd "$(dirname "$0")/../.." && pwd)
here="$repo/scripts/browser-e2e"
work=${E2E_WORKDIR:-$(mktemp -d)}
port=${E2E_PORT:-4111}
smtp_port=${E2E_SMTP_PORT:-2526}
playwright=${PLAYWRIGHT_VERSION:-1.66.1}
mkdir -p "$work"

pids=()
# shellcheck disable=SC2329 # invoked by the EXIT trap
cleanup() {
  for pid in "${pids[@]}"; do kill "$pid" 2>/dev/null || true; done
}
trap cleanup EXIT

# The generated go.mod must point at this checkout before the CLI is built:
# the template is embedded at build time and tjo new runs go mod tidy itself.
# Done on a copy so a local run leaves the working tree untouched.
if [ -n "${E2E_TJO:-}" ]; then
  cp "$E2E_TJO" "$work/tjo"
else
  build=$(mktemp -d)
  cp -R "$repo/." "$build/"
  printf '\nreplace github.com/jimmitjoo/tjo => %s\n' "$repo" >> "$build/cmd/tjo/templates/go.mod.txt"
  (cd "$build" && go build -o "$work/tjo" ./cmd/tjo)
  rm -rf "$build"
fi
(cd "$repo" && go build -o "$work/smtpsink" ./scripts/browser-e2e/smtpsink)

app="$work/app-$template"
rm -rf "$app"
(cd "$work" && ./tjo new "app-$template" -t "$template" -d sqlite >/dev/null)
cd "$app"
"$work/tjo" make auth >/dev/null
go mod tidy >/dev/null 2>&1

# Production mode, with mail to the sink. APP_URL has to be the address the
# browser uses: the activation link is signed against it.
set_env() {
  if grep -q "^$1=" .env; then
    sed -i.bak "s|^$1=.*|$1=$2|" .env && rm -f .env.bak
  else
    echo "$1=$2" >> .env
  fi
}
set_env DEBUG false
set_env PORT "$port"
set_env APP_URL "http://localhost:$port"
set_env SERVER_NAME localhost
set_env COOKIE_SECURE false
set_env SMTP_HOST 127.0.0.1
set_env SMTP_PORT "$smtp_port"
set_env SMTP_ENCRYPTION none
set_env SMTP_USERNAME ""
set_env SMTP_PASSWORD ""
set_env MAIL_FROM_ADDRESS app@example.com
set_env MAIL_FROM_NAME "$template app"

go build -o ./e2eapp .
./e2eapp migrate >/dev/null
if [ "$template" = blog ]; then
  # The user the flows register is the first, so id 1: the blog's author.
  set_env BLOG_AUTHOR_USER_IDS 1
fi
if [ "$template" = shop ]; then
  # The user the flows register is the first, so id 1; the demo catalogue
  # gives the storefront products to show and the panel rows to list.
  set_env SHOP_ADMIN_USER_IDS 1
  ./e2eapp seed >/dev/null
fi
if [ "$template" = inertia ]; then
  npm ci --no-audit --no-fund >/dev/null
  npm run build >/dev/null
fi

mail="$work/mail-$template"
rm -rf "$mail"
"$work/smtpsink" -addr "127.0.0.1:$smtp_port" -dir "$mail" > "$work/smtpsink-$template.log" 2>&1 &
pids+=($!)

./e2eapp > "$work/app-$template.log" 2>&1 &
pids+=($!)
for _ in $(seq 1 60); do
  curl -s -o /dev/null "http://localhost:$port/" && break
  sleep 0.5
done

status=0
E2E_BASE_URL="http://localhost:$port" E2E_MAIL_DIR="$mail" E2E_TEMPLATE="$template" \
  E2E_ARTIFACTS="$work/artifacts" \
  npx -y -p "playwright@$playwright" -c \
  "NODE_PATH=\"\$(dirname \"\$(command -v playwright)\")/..\" node \"$here/flows.cjs\"" || status=$?

if [ "$status" -ne 0 ]; then
  echo "--- app log (last 40 lines) ---"
  tail -n 40 "$work/app-$template.log" || true
fi
exit "$status"
