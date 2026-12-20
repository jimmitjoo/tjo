-- When an order became paid (Unix milliseconds, 0 if never), written in the
-- transaction that moves it to paid (shop/orders.go, toPaid). The state
-- machine lets an order into paid once at most. The receipt sweep reads it
-- through idx_orders_receipt_paid: the unsent orders paid in the last
-- ReceiptSweepFor, a short range of the index, however many orders were
-- never paid (#274). It used to read every unsent order's history each
-- minute.
--
-- The name sorts after create_shop_orders on purpose (the z), as
-- create_shop_zcustomers does: tjo new numbers a starter's migrations in the
-- order of their file names, and this one alters orders.
--
-- Orders paid before this migration keep paid_at 0, so the sweep does not
-- give their receipts a new job. It cannot be filled in here: the order
-- history (tjo_state_history) is made when the application starts, after
-- its migrations. See docs/shop.md.
-- For MySQL and MariaDB both.
ALTER TABLE orders
    ADD COLUMN `paid_at` BIGINT NOT NULL DEFAULT 0,
    ADD INDEX `idx_orders_receipt_paid` (`receipt_sent_at`, `paid_at`);
