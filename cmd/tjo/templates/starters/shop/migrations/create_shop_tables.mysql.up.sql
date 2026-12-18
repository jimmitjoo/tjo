-- Products and their variants. Stock is not a column here: it lives in the
-- framework's inventory tables under the key variant-<id>, created by the
-- application at start, so reservations can never disagree with a count kept
-- somewhere else.
CREATE TABLE IF NOT EXISTS products (
    `id` INT UNSIGNED NOT NULL AUTO_INCREMENT,
    `slug` varchar(191) NOT NULL UNIQUE,
    `name` varchar(255) NOT NULL,
    `description` TEXT DEFAULT NULL,
    `image_key` varchar(255) NOT NULL DEFAULT '',
    `vat_category` varchar(50) NOT NULL DEFAULT 'standard',
    `published` tinyint(1) NOT NULL DEFAULT 0,
    `created_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    `updated_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    PRIMARY KEY (`id`),
    INDEX `idx_products_published` (`published`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

-- price_minor is the price including VAT, in the currency's minor unit
-- (öre, cent), as a consumer shop shows it.
CREATE TABLE IF NOT EXISTS product_variants (
    `id` INT UNSIGNED NOT NULL AUTO_INCREMENT,
    `product_id` INT UNSIGNED NOT NULL,
    `sku` varchar(191) NOT NULL UNIQUE,
    `name` varchar(255) NOT NULL,
    `price_minor` BIGINT NOT NULL,
    `active` tinyint(1) NOT NULL DEFAULT 1,
    `created_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    `updated_at` TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
    PRIMARY KEY (`id`),
    INDEX `idx_product_variants_product` (`product_id`),
    CONSTRAINT `chk_product_variants_price` CHECK (`price_minor` >= 0),
    FOREIGN KEY (`product_id`) REFERENCES products(`id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
