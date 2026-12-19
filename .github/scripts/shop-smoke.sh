#!/usr/bin/env bash
# Smoke test a project generated with `tjo new <name> -t shop`.
#
# Usage: shop-smoke.sh <app binary> [port]
# Without a port it takes a free one. Run it from the project directory. It migrates and seeds twice (the second
# run of each has nothing to do and must still succeed), checks that the fake
# payment driver refuses to start without DEBUG, starts the app with it and
# DEBUG=true, walks the storefront, adds a product to the cart through the
# real form (CSRF token from the page, cookies in a jar), and checks out:
# the order is placed, paid with the fake driver, and shown as paid; its
# receipt is mailed by the receipt job (with DEBUG and no mail configured,
# the development mailer writes it to SHOP_MAIL_DIR) and downloadable by
# the session that placed the order only.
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

# The fake driver marks orders paid at a button press: without DEBUG the
# app must refuse to start with it.
if DEBUG=false PAYMENTS_DRIVER=fake PORT=$port timeout 30 "$bin" >"$work/nodebug.log" 2>&1; then
  fail "the app started with PAYMENTS_DRIVER=fake and DEBUG=false"
fi
grep -q 'DEBUG' "$work/nodebug.log" || { cat "$work/nodebug.log"; fail "the refusal does not name DEBUG"; }
echo "PAYMENTS_DRIVER=fake without DEBUG: refused"

DEBUG=true PAYMENTS_DRIVER=fake PORT=$port SHOP_MAIL_DIR="$work/mail" SHOP_RECEIPTS_DIR="$work/receipts" "$bin" >"$log" 2>&1 &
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

# Checkout. The posted total is ignored: the order is priced by the server.
get /checkout 'Place order and pay'
grep -qF '458,00' "$work/page.html" || fail "the checkout does not total 2 x 229,00"
token=$(grep -o 'name="csrf_token" value="[^"]*"' "$work/page.html" | head -1 | cut -d'"' -f4)
key=$(grep -o 'name="checkout_key" value="[^"]*"' "$work/page.html" | head -1 | cut -d'"' -f4)
[ -n "$key" ] || fail "no checkout key on the checkout page"
csp=$(curl -s -D - -o /dev/null -c "$jar" -b "$jar" "$base/checkout" | tr -d '\r' | grep -i '^content-security-policy:' || true)
grep -qi 'stripe' <<<"$csp" && fail "the checkout page allows Stripe: $csp"
loc=$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' -c "$jar" -b "$jar" \
  --data-urlencode "csrf_token=$token" --data-urlencode "checkout_key=$key" \
  --data-urlencode "email=smoke@example.com" --data-urlencode "total_minor=1" "$base/checkout")
echo "POST /checkout -> $loc"
order=$(grep -oE '/orders/[0-9a-f]{32}/pay$' <<<"$loc" | cut -d/ -f3 || true)
[ -n "$order" ] && [ "${loc%% *}" = 303 ] || fail "placing the order returned $loc"

get "/orders/$order/pay" "/orders/$order/fake-pay"
token=$(grep -o 'name="csrf_token" value="[^"]*"' "$work/page.html" | head -1 | cut -d'"' -f4)
csp=$(curl -s -D - -o /dev/null -c "$jar" -b "$jar" "$base/orders/$order/pay" | tr -d '\r' | grep -i '^content-security-policy:' || true)
# A provider's policy is for its own pay page: the fake driver's gets none.
grep -qiE 'stripe|klarna' <<<"$csp" && fail "the fake driver's pay page allows a provider: $csp"

other=$(curl -s -o /dev/null -w '%{http_code}' "$base/orders/$order")
[ "$other" = 404 ] || fail "another session saw the order: $other"
forged=$(curl -s -o /dev/null -w '%{http_code}' --data '{"provider_intent_id":"x","status":"succeeded"}' "$base/webhooks/fake")
case "$forged" in 2*) fail "an unsigned webhook was accepted: $forged" ;; esac

paid=$(curl -s -o /dev/null -w '%{http_code} %{redirect_url}' -c "$jar" -b "$jar" \
  --data-urlencode "csrf_token=$token" "$base/orders/$order/fake-pay")
echo "POST /orders/$order/fake-pay -> $paid"
[ "$paid" = "303 $base/orders/$order" ] || fail "paying returned $paid"
get "/orders/$order" 'Paid. Thank you'
grep -qF '458,00' "$work/page.html" || fail "the order does not total 2 x 229,00"
get /cart 'Your cart is empty'

# The receipt: mailed once by the job, with its PDF, to the customer.
for _ in $(seq 1 30); do
  ls "$work"/mail/*/"receipt-$order.pdf" >/dev/null 2>&1 && break
  sleep 1
done
ls "$work"/mail/*/"receipt-$order.pdf" >/dev/null 2>&1 || fail "no receipt was mailed for order $order"
mails=$(grep -l "To: smoke@example.com" "$work"/mail/*/message.txt | wc -l)
[ "$mails" = 1 ] || fail "$mails receipt mails, want 1"
grep -qF '458,00' "$work"/mail/*/message.txt || fail "the receipt mail does not total 2 x 229,00"
head -c 5 "$work"/mail/*/"receipt-$order.pdf" | grep -qF '%PDF-' || fail "the mailed receipt is not a PDF"
echo "receipt mailed for $order"
get "/orders/$order" "/orders/$order/receipt"
rcpt=$(curl -s -o "$work/receipt.pdf" -w '%{http_code} %{content_type}' -c "$jar" -b "$jar" "$base/orders/$order/receipt")
echo "GET /orders/$order/receipt -> $rcpt"
[ "$rcpt" = "200 application/pdf" ] || fail "the receipt download returned $rcpt"
cmp -s "$work/receipt.pdf" "$work"/mail/*/"receipt-$order.pdf" || fail "the downloaded receipt is not the one mailed"
theirs=$(curl -s -o /dev/null -w '%{http_code}' "$base/orders/$order/receipt")
[ "$theirs" = 404 ] || fail "another session downloaded the receipt: $theirs"

kill "$pid"
wait "$pid" 2>/dev/null || true
if grep -v '^{' "$log"; then
  fail "the app wrote log lines that are not JSON (above)"
fi
echo "shop smoke test: ok"
