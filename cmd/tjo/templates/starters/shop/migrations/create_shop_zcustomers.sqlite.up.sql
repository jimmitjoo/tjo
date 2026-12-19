-- Customers: one row per email address an order was placed with, stored
-- lower-cased and unique, so Kim@Example.com and kim@example.com are one
-- customer. orders.customer_id points at it, and an order keeps the address as
-- it was typed. PlaceOrder links the customer in the order's transaction.
--
-- The name sorts after create_shop_orders and create_shop_tables on
-- purpose (the z): tjo new numbers a starter's migrations in the order it
-- walks their files, which is by name, and this one alters orders, so it
-- must run after the migration that creates it.
--
-- Orders placed before this migration are linked by their address with
-- its ASCII letters lower-cased, as PlaceOrder does it. SQLite's LOWER
-- folds ASCII letters only (without the ICU extension, which the starter
-- does not load). Run again, the backfill adds and changes nothing.
--
-- Migrate with checkout stopped (see docs/shop.md): an order placed by a
-- binary from before the migration is linked to no customer.
CREATE TABLE IF NOT EXISTS customers (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    email TEXT NOT NULL UNIQUE,
    notes TEXT,
    created_at DATETIME NOT NULL DEFAULT (rtrim(rtrim(strftime('%Y-%m-%d %H:%M:%f', 'now'), '0'), '.') || '+00:00'),
    updated_at DATETIME NOT NULL DEFAULT (rtrim(rtrim(strftime('%Y-%m-%d %H:%M:%f', 'now'), '0'), '.') || '+00:00')
);

ALTER TABLE orders ADD COLUMN customer_id INTEGER REFERENCES customers(id);
CREATE INDEX IF NOT EXISTS idx_orders_customer ON orders(customer_id);

INSERT INTO customers (email, created_at, updated_at)
    SELECT LOWER(email), MIN(created_at), MIN(created_at) FROM orders GROUP BY LOWER(email)
    ON CONFLICT (email) DO NOTHING;
UPDATE orders SET customer_id = (SELECT customers.id FROM customers WHERE customers.email = LOWER(orders.email))
    WHERE customer_id IS NULL;
