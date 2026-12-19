ALTER TABLE orders DROP FOREIGN KEY `fk_orders_customer`;
ALTER TABLE orders DROP INDEX `idx_orders_customer`;
ALTER TABLE orders DROP COLUMN `customer_id`;
DROP TABLE IF EXISTS customers;
