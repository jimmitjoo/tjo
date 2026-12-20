ALTER TABLE orders DROP INDEX `idx_orders_receipt_paid`;
ALTER TABLE orders DROP COLUMN `paid_at`;
