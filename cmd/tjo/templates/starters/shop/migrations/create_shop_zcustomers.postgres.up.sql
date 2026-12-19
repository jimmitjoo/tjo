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
-- Orders placed before this migration are linked by their address,
-- lower-cased by the database.
CREATE TABLE IF NOT EXISTS customers (
    id SERIAL PRIMARY KEY,
    email character varying(255) NOT NULL UNIQUE,
    notes TEXT,
    created_at TIMESTAMP NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMP NOT NULL DEFAULT NOW()
);

ALTER TABLE orders ADD COLUMN IF NOT EXISTS customer_id INT REFERENCES customers(id);
CREATE INDEX IF NOT EXISTS idx_orders_customer ON orders(customer_id);

INSERT INTO customers (email, created_at, updated_at)
    SELECT LOWER(email), MIN(created_at), MIN(created_at) FROM orders GROUP BY LOWER(email);
UPDATE orders SET customer_id = customers.id FROM customers
    WHERE customers.email = LOWER(orders.email) AND orders.customer_id IS NULL;
