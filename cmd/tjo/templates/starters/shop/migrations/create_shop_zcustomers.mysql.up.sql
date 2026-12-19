-- Customers: one row per email address an order was placed with, stored
-- lower-cased and unique, so Kim@Example.com and kim@example.com are one
-- customer. orders.customer_id points at it, and an order keeps the address as
-- it was typed. PlaceOrder links the customer in the order's transaction.
-- For MySQL and MariaDB both.
--
-- The name sorts after create_shop_orders and create_shop_tables on
-- purpose (the z): tjo new numbers a starter's migrations in the order it
-- walks their files, which is by name, and this one alters orders, so it
-- must run after the migration that creates it.
--
-- The column's collation, like every other here, ignores case and accents,
-- so MySQL and MariaDB also take é and e in an address as one customer.
--
-- Orders placed before this migration are linked by their address,
-- lower-cased by the database. The backfill sets updated_at to itself, or
-- ON UPDATE CURRENT_TIMESTAMP would date every old order today.
CREATE TABLE IF NOT EXISTS customers (
    `id` INT UNSIGNED NOT NULL AUTO_INCREMENT,
    `email` varchar(255) NOT NULL,
    `notes` TEXT DEFAULT NULL,
    `created_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    `updated_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    PRIMARY KEY (`id`),
    UNIQUE KEY `uq_customers_email` (`email`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

ALTER TABLE orders
    ADD COLUMN `customer_id` INT UNSIGNED NULL,
    ADD INDEX `idx_orders_customer` (`customer_id`),
    ADD CONSTRAINT `fk_orders_customer` FOREIGN KEY (`customer_id`) REFERENCES customers(`id`);

INSERT INTO customers (`email`, `created_at`, `updated_at`)
    SELECT LOWER(`email`), MIN(`created_at`), MIN(`created_at`) FROM orders GROUP BY LOWER(`email`);
UPDATE orders JOIN customers ON customers.`email` = LOWER(orders.`email`)
    SET orders.`customer_id` = customers.`id`, orders.`updated_at` = orders.`updated_at`
    WHERE orders.`customer_id` IS NULL;
