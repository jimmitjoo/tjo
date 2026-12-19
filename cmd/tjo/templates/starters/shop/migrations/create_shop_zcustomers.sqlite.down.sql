-- DROP COLUMN is SQLite 3.35 and later (the framework's driver is newer):
-- the index on the column goes first, as SQLite refuses to drop an indexed
-- column.
DROP INDEX IF EXISTS idx_orders_customer;
ALTER TABLE orders DROP COLUMN customer_id;
DROP TABLE IF EXISTS customers;
