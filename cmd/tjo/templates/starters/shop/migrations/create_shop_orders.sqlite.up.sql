-- Orders and their lines. A line is a snapshot of what was bought, at the
-- price and VAT rate of that moment, so it never changes when the catalogue
-- does. Amounts are minor units, VAT included. The stock an order holds
-- lives in the inventory tables under the reference order:<public_id>.
-- receipt_claim is the send of the order's receipt under way (a token),
-- receipt_sent_at when it went out (Unix milliseconds): see shop/receipts.go.
-- payment_token is Klarna's authorization token, kept while its order may
-- be placed, so a placement whose answer was lost can be asked again, and
-- payment_token_at when it was kept (Unix milliseconds): see shop/klarna.go.
CREATE TABLE IF NOT EXISTS orders (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    public_id TEXT NOT NULL UNIQUE,
    checkout_key TEXT NOT NULL UNIQUE,
    status TEXT NOT NULL DEFAULT 'pending',
    email TEXT NOT NULL,
    currency TEXT NOT NULL,
    total_minor INTEGER NOT NULL CHECK (total_minor > 0),
    vat_minor INTEGER NOT NULL CHECK (vat_minor >= 0),
    payment_provider TEXT NOT NULL DEFAULT '',
    payment_attempt INTEGER NOT NULL DEFAULT 0,
    refund_attempt INTEGER NOT NULL DEFAULT 0,
    payment_intent_id TEXT NOT NULL DEFAULT '',
    review_reason TEXT NOT NULL DEFAULT '',
    receipt_claim TEXT NOT NULL DEFAULT '',
    receipt_claimed_at INTEGER NOT NULL DEFAULT 0,
    receipt_sent_at INTEGER NOT NULL DEFAULT 0,
    payment_token TEXT NOT NULL DEFAULT '',
    payment_token_at INTEGER NOT NULL DEFAULT 0,
    expires_at INTEGER NOT NULL,
    created_at DATETIME NOT NULL DEFAULT (rtrim(rtrim(strftime('%Y-%m-%d %H:%M:%f', 'now'), '0'), '.') || '+00:00'),
    updated_at DATETIME NOT NULL DEFAULT (rtrim(rtrim(strftime('%Y-%m-%d %H:%M:%f', 'now'), '0'), '.') || '+00:00')
);

CREATE TABLE IF NOT EXISTS order_lines (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    order_id INTEGER NOT NULL REFERENCES orders(id),
    variant_id INTEGER NOT NULL,
    sku TEXT NOT NULL,
    product_name TEXT NOT NULL,
    variant_name TEXT NOT NULL,
    quantity INTEGER NOT NULL CHECK (quantity > 0),
    unit_price_minor INTEGER NOT NULL CHECK (unit_price_minor >= 0),
    vat_rate INTEGER NOT NULL,
    total_minor INTEGER NOT NULL,
    vat_minor INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_orders_status_expires ON orders(status, expires_at);
CREATE INDEX IF NOT EXISTS idx_order_lines_order ON order_lines(order_id);
