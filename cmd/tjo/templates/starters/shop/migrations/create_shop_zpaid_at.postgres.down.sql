DROP INDEX IF EXISTS idx_orders_receipt_paid;
ALTER TABLE orders DROP COLUMN IF EXISTS paid_at;
