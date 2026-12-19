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
    id SERIAL PRIMARY KEY,
    public_id character varying(32) NOT NULL UNIQUE,
    checkout_key character varying(64) NOT NULL UNIQUE,
    status character varying(20) NOT NULL DEFAULT 'pending',
    email character varying(255) NOT NULL,
    currency character varying(3) NOT NULL,
    total_minor BIGINT NOT NULL CHECK (total_minor > 0),
    vat_minor BIGINT NOT NULL CHECK (vat_minor >= 0),
    payment_provider character varying(32) NOT NULL DEFAULT '',
    payment_attempt INT NOT NULL DEFAULT 0,
    refund_attempt INT NOT NULL DEFAULT 0,
    payment_intent_id character varying(64) NOT NULL DEFAULT '',
    review_reason character varying(255) NOT NULL DEFAULT '',
    receipt_claim character varying(32) NOT NULL DEFAULT '',
    receipt_claimed_at BIGINT NOT NULL DEFAULT 0,
    receipt_sent_at BIGINT NOT NULL DEFAULT 0,
    payment_token character varying(255) NOT NULL DEFAULT '',
    payment_token_at BIGINT NOT NULL DEFAULT 0,
    expires_at BIGINT NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMP NOT NULL DEFAULT NOW()
);

CREATE TABLE IF NOT EXISTS order_lines (
    id SERIAL PRIMARY KEY,
    order_id INT NOT NULL REFERENCES orders(id),
    variant_id INT NOT NULL,
    sku character varying(191) NOT NULL,
    product_name character varying(255) NOT NULL,
    variant_name character varying(255) NOT NULL,
    quantity INT NOT NULL CHECK (quantity > 0),
    unit_price_minor BIGINT NOT NULL CHECK (unit_price_minor >= 0),
    vat_rate INT NOT NULL,
    total_minor BIGINT NOT NULL,
    vat_minor BIGINT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_orders_status_expires ON orders(status, expires_at);
CREATE INDEX IF NOT EXISTS idx_order_lines_order ON order_lines(order_id);
