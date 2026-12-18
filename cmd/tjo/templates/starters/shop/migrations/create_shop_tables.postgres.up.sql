-- Products and their variants. Stock is not a column here: it lives in the
-- framework's inventory tables under the key variant-<id>, created by the
-- application at start, so reservations can never disagree with a count kept
-- somewhere else.
CREATE TABLE IF NOT EXISTS products (
    id SERIAL PRIMARY KEY,
    slug character varying(191) NOT NULL UNIQUE,
    name character varying(255) NOT NULL,
    description TEXT,
    image_key character varying(255) NOT NULL DEFAULT '',
    vat_category character varying(50) NOT NULL DEFAULT 'standard',
    published boolean NOT NULL DEFAULT false,
    created_at TIMESTAMP NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMP NOT NULL DEFAULT NOW()
);

-- price_minor is the price including VAT, in the currency's minor unit
-- (öre, cent), as a consumer shop shows it.
CREATE TABLE IF NOT EXISTS product_variants (
    id SERIAL PRIMARY KEY,
    product_id INT NOT NULL REFERENCES products(id),
    sku character varying(191) NOT NULL UNIQUE,
    name character varying(255) NOT NULL,
    price_minor BIGINT NOT NULL CHECK (price_minor >= 0),
    active boolean NOT NULL DEFAULT true,
    created_at TIMESTAMP NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMP NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_products_published ON products(published);
CREATE INDEX IF NOT EXISTS idx_product_variants_product ON product_variants(product_id);
