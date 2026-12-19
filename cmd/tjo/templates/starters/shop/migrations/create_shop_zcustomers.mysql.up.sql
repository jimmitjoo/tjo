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
-- The address is utf8mb4_bin, unlike the shop's other text: compared
-- byte for byte, as on PostgreSQL and SQLite. The shop's own collation
-- ignores case and accents, and would take é and e, or ß and ss, as one
-- customer. PlaceOrder lower-cases the ASCII letters, and nothing else.
--
-- Orders placed before this migration are linked by their address with
-- its ASCII letters lower-cased, as PlaceOrder does it: a REPLACE for each
-- letter (REPLACE matches bytes), not LOWER, which also folds É to é and
-- the Kelvin sign to k. The backfill sets updated_at to itself, or ON
-- UPDATE CURRENT_TIMESTAMP would date every old order today. Run again,
-- it adds and changes nothing.
--
-- Migrate with checkout stopped (see docs/shop.md): adding the foreign key
-- copies the orders table, and an order placed by a binary from before
-- the migration is linked to no customer.
CREATE TABLE IF NOT EXISTS customers (
    `id` INT UNSIGNED NOT NULL AUTO_INCREMENT,
    `email` varchar(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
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
    SELECT o.`email`, MIN(o.`created_at`), MIN(o.`created_at`)
    FROM (
        SELECT REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(`email`, 'A', 'a'), 'B', 'b'), 'C', 'c'), 'D', 'd'), 'E', 'e'), 'F', 'f'), 'G', 'g'), 'H', 'h'), 'I', 'i'), 'J', 'j'), 'K', 'k'), 'L', 'l'), 'M', 'm'), 'N', 'n'), 'O', 'o'), 'P', 'p'), 'Q', 'q'), 'R', 'r'), 'S', 's'), 'T', 't'), 'U', 'u'), 'V', 'v'), 'W', 'w'), 'X', 'x'), 'Y', 'y'), 'Z', 'z') COLLATE utf8mb4_bin AS `email`, `created_at` FROM orders
    ) AS o
    WHERE NOT EXISTS (SELECT 1 FROM customers WHERE customers.`email` = o.`email`)
    GROUP BY o.`email`;
UPDATE orders JOIN customers ON customers.`email` = REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(REPLACE(orders.`email`, 'A', 'a'), 'B', 'b'), 'C', 'c'), 'D', 'd'), 'E', 'e'), 'F', 'f'), 'G', 'g'), 'H', 'h'), 'I', 'i'), 'J', 'j'), 'K', 'k'), 'L', 'l'), 'M', 'm'), 'N', 'n'), 'O', 'o'), 'P', 'p'), 'Q', 'q'), 'R', 'r'), 'S', 's'), 'T', 't'), 'U', 'u'), 'V', 'v'), 'W', 'w'), 'X', 'x'), 'Y', 'y'), 'Z', 'z') COLLATE utf8mb4_bin
    SET orders.`customer_id` = customers.`id`, orders.`updated_at` = orders.`updated_at`
    WHERE orders.`customer_id` IS NULL;
