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
    `id` INT UNSIGNED NOT NULL AUTO_INCREMENT,
    `public_id` varchar(32) NOT NULL UNIQUE,
    `checkout_key` varchar(64) NOT NULL UNIQUE,
    `status` varchar(20) NOT NULL DEFAULT 'pending',
    `email` varchar(255) NOT NULL,
    `currency` varchar(3) NOT NULL,
    `total_minor` BIGINT NOT NULL,
    `vat_minor` BIGINT NOT NULL,
    `payment_provider` varchar(32) NOT NULL DEFAULT '',
    `payment_attempt` INT NOT NULL DEFAULT 0,
    `refund_attempt` INT NOT NULL DEFAULT 0,
    `payment_intent_id` varchar(64) NOT NULL DEFAULT '',
    `review_reason` varchar(255) NOT NULL DEFAULT '',
    `receipt_claim` varchar(32) NOT NULL DEFAULT '',
    `receipt_claimed_at` BIGINT NOT NULL DEFAULT 0,
    `receipt_sent_at` BIGINT NOT NULL DEFAULT 0,
    `payment_token` varchar(255) NOT NULL DEFAULT '',
    `payment_token_at` BIGINT NOT NULL DEFAULT 0,
    `expires_at` BIGINT NOT NULL,
    `created_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    `updated_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    PRIMARY KEY (`id`),
    INDEX `idx_orders_status_expires` (`status`, `expires_at`),
    CONSTRAINT `chk_orders_total` CHECK (`total_minor` > 0),
    CONSTRAINT `chk_orders_vat` CHECK (`vat_minor` >= 0)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS order_lines (
    `id` INT UNSIGNED NOT NULL AUTO_INCREMENT,
    `order_id` INT UNSIGNED NOT NULL,
    `variant_id` INT UNSIGNED NOT NULL,
    `sku` varchar(191) NOT NULL,
    `product_name` varchar(255) NOT NULL,
    `variant_name` varchar(255) NOT NULL,
    `quantity` INT NOT NULL,
    `unit_price_minor` BIGINT NOT NULL,
    `vat_rate` INT NOT NULL,
    `total_minor` BIGINT NOT NULL,
    `vat_minor` BIGINT NOT NULL,
    PRIMARY KEY (`id`),
    INDEX `idx_order_lines_order` (`order_id`),
    CONSTRAINT `chk_order_lines_quantity` CHECK (`quantity` > 0),
    CONSTRAINT `chk_order_lines_price` CHECK (`unit_price_minor` >= 0),
    FOREIGN KEY (`order_id`) REFERENCES orders(`id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
