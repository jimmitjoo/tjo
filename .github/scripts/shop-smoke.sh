#!/usr/bin/env bash
# Smoke test a project generated with `tjo new <name> -t shop`.
#
# Usage: shop-smoke.sh <app binary> [port]
# Without a port it takes a free one. Run it from the project directory. It migrates and seeds twice (the second
# run of each has nothing to do and must still succeed), starts the app,
# walks the storefront, adds a product to the cart through the real form
# (CSRF token from the page, cookies in a jar) and reads the cart back.
set -euo pipefail

bin=$1
port=${2:-$(python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()')}
base="http://localhost:$port"
work=$(mktemp -d)
jar="$work/jar"
log="$work/app.log"

fail() { echo "::error::$*"; [ -f "$log" ] && tail -n 50 "$log"; exit 1; }

"$bin" migrate
"$bin" migrate
"$bin" seed
second=$("$bin" seed)
echo "$second"
grep -q '0 products and 0 variants created' <<<"$second" || fail "the second seed created something: $second"

PORT=$port "$bin" >"$log" 2>&1 &
pid=$!
trap 'kill "$pid" 2>/dev/null || true; rm -rf "$work"' EXIT

for _ in $(seq 1 30); do
  curl -sf -o /dev/null "$base/" && break
  sleep 1
done
curl -sf -o /dev/null "$base/" || fail "the shop did not become ready on port $port"

get() { # get <path> <want> : fetch with the cookie jar, require 200 and <want>
  local body code
  body=$(curl -s -c "$jar" -b "$jar" -w '\n%{http_code}' "$base$1")
  code=${body##*$'\n'}
  body=${body%$'\n'*}
  echo "GET $1 -> $code"
  [ "$code" = 200 ] || fail "GET $1 returned $code"
  grep -qF "$2" <<<"$body" || fail "GET $1 lacks: $2"
  printf '%s' "$body" >"$work/page.html"
}

get / 'href="/products/stoneware-mug"'
get /products 'Forest honey 350 g'
get '/products?q=honey' 'href="/products/forest-honey"'
get /products/stoneware-mug 'Add to cart'

token=$(grep -o 'name="csrf_token" value="[^"]*"' "$work/page.html" | head -1 | cut -d'"' -f4)
[ -n "$token" ] || fail "no CSRF token on the product page"
variant=$(grep -o '<option value="[0-9]*"' "$work/page.html" | head -1 | cut -d'"' -f2)
[ -n "$variant" ] || fail "no variant to add on the product page"

# A product image is a generated variant, served as WebP; the original is not served.
img=$(grep -o 'src="/media/[^"]*"' "$work/page.html" | head -1 | cut -d'"' -f2)
[ -n "$img" ] || fail "the product page has no image"
ctype=$(curl -s -o /dev/null -w '%{http_code} %{content_type}' "$base$img")
echo "GET $img -> $ctype"
[ "$ctype" = "200 image/webp" ] || fail "the product image returned $ctype"
orig=$(curl -s -o /dev/null -w '%{http_code}' "$base/media/products/stoneware-mug/stoneware-mug.png")
[ "$orig" = 404 ] || fail "the original upload was served ($orig)"
# It can carry a new visitor's session cookie, so no shared cache may keep it.
cc=$(curl -s -D - -o /dev/null "$base$img" | tr -d '\r' | grep -i '^cache-control:' || true)
echo "GET $img -> $cc"
grep -qi 'private' <<<"$cc" || fail "the product image is not private to the browser: $cc"

# price=1 is ignored: the cart prices from the database.
code=$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' -c "$jar" -b "$jar" \
  --data-urlencode "csrf_token=$token" --data-urlencode "variant_id=$variant" \
  --data-urlencode "quantity=2" --data-urlencode "price=1" "$base/cart/items")
echo "POST /cart/items -> $code"
case "$code" in "303 "*"/cart") ;; *) fail "adding to the cart returned $code" ;; esac

get /cart 'Stoneware mug'
grep -qF '458,00' "$work/page.html" || fail "the cart does not total 2 x 229,00"
grep -qF 'Added to your cart.' "$work/page.html" || fail "no confirmation after adding"

nocsrf=$(curl -s -o /dev/null -w '%{http_code}' -c "$jar" -b "$jar" --data "variant_id=$variant" "$base/cart/items")
[ "$nocsrf" = 403 ] || fail "a cart post without a CSRF token returned $nocsrf"
admin=$(curl -s -o /dev/null -w '%{http_code}' "$base/admin/")
[ "$admin" = 404 ] || fail "the admin panel answered $admin to an anonymous visitor"
slash=$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' "$base/admin")
[ "$slash" = "301 $base/admin/" ] || fail "/admin answered $slash, want 301 to /admin/"
checkout=$(curl -s -o /dev/null -w '%{http_code}' "$base/checkout")
[ "$checkout" = 404 ] || fail "/checkout answered $checkout; checkout is not built yet"

kill "$pid"
wait "$pid" 2>/dev/null || true
if grep -v '^{' "$log"; then
  fail "the app wrote log lines that are not JSON (above)"
fi
echo "shop smoke test: ok"
