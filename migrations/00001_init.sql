-- +goose Up
-- +goose StatementBegin
CREATE TABLE users (
    id            TEXT PRIMARY KEY,
    email         TEXT NOT NULL UNIQUE,
    name          TEXT NOT NULL,
    role          TEXT NOT NULL CHECK (role IN ('customer', 'restaurant', 'rider', 'admin')),
    password_hash TEXT NOT NULL,
    default_lat   DOUBLE PRECISION NOT NULL DEFAULT 28.6139,
    default_lng   DOUBLE PRECISION NOT NULL DEFAULT 77.2090,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE restaurants (
    id            TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    name          TEXT NOT NULL,
    lat           DOUBLE PRECISION NOT NULL,
    lng           DOUBLE PRECISION NOT NULL,
    prep_time_sec INT NOT NULL DEFAULT 600 CHECK (prep_time_sec > 0),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE menu_items (
    id            TEXT PRIMARY KEY,
    restaurant_id TEXT NOT NULL REFERENCES restaurants(id) ON DELETE CASCADE,
    name          TEXT NOT NULL,
    price_paise   BIGINT NOT NULL CHECK (price_paise > 0),
    is_default    BOOLEAN NOT NULL DEFAULT false
);

CREATE INDEX idx_menu_items_restaurant ON menu_items(restaurant_id);

CREATE TABLE riders (
    user_id    TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    capacity   INT NOT NULL DEFAULT 1 CHECK (capacity > 0),
    load       INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT riders_load_bounds CHECK (load BETWEEN 0 AND capacity)
);

CREATE TABLE orders (
    id            TEXT PRIMARY KEY,
    customer_id   TEXT NOT NULL REFERENCES users(id),
    restaurant_id TEXT NOT NULL REFERENCES restaurants(id),
    rider_id      TEXT REFERENCES riders(user_id),
    status        TEXT NOT NULL CHECK (status IN ('PLACED', 'ACCEPTED', 'READY', 'PICKED_UP', 'DELIVERED', 'CANCELLED')),
    total_paise   BIGINT NOT NULL CHECK (total_paise >= 0),
    items         JSONB NOT NULL DEFAULT '[]'::jsonb,
    paid_at       TIMESTAMPTZ,
    drop_lat      DOUBLE PRECISION NOT NULL,
    drop_lng      DOUBLE PRECISION NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_orders_customer ON orders(customer_id, created_at DESC);
CREATE INDEX idx_orders_restaurant ON orders(restaurant_id, created_at DESC);
CREATE INDEX idx_orders_rider ON orders(rider_id) WHERE rider_id IS NOT NULL;
CREATE INDEX idx_orders_status ON orders(status);

CREATE TABLE offers (
    id         TEXT PRIMARY KEY,
    order_id   TEXT NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    rider_id   TEXT NOT NULL REFERENCES riders(user_id),
    status     TEXT NOT NULL CHECK (status IN ('PENDING', 'ACCEPTED', 'EXPIRED', 'CANCELLED')),
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Guarantees at most one active offer and at most one accepted offer per order.
CREATE UNIQUE INDEX uq_offers_one_pending_per_order ON offers(order_id) WHERE status = 'PENDING';
CREATE UNIQUE INDEX uq_offers_one_accepted_per_order ON offers(order_id) WHERE status = 'ACCEPTED';
CREATE INDEX idx_offers_rider_pending ON offers(rider_id, expires_at) WHERE status = 'PENDING';

CREATE TABLE order_events (
    id          BIGSERIAL PRIMARY KEY,
    order_id    TEXT NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    from_status TEXT,
    to_status   TEXT NOT NULL,
    actor_id    TEXT,
    actor_role  TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_order_events_order ON order_events(order_id, created_at ASC);

CREATE TABLE idempotency_keys (
    customer_id TEXT NOT NULL REFERENCES users(id),
    key         TEXT NOT NULL,
    body_hash   TEXT NOT NULL,
    order_id    TEXT NOT NULL REFERENCES orders(id),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (customer_id, key)
);

CREATE TABLE payment_events (
    event_id     TEXT PRIMARY KEY,
    order_id     TEXT NOT NULL REFERENCES orders(id),
    amount_paise BIGINT NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE jobs (
    id         BIGSERIAL PRIMARY KEY,
    kind       TEXT NOT NULL,
    order_id   TEXT NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    payload    JSONB NOT NULL DEFAULT '{}'::jsonb,
    run_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    attempts   INT NOT NULL DEFAULT 0,
    status     TEXT NOT NULL DEFAULT 'PENDING' CHECK (status IN ('PENDING', 'DONE', 'FAILED')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_jobs_pending_run_at ON jobs(run_at ASC) WHERE status = 'PENDING';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS jobs;
DROP TABLE IF EXISTS payment_events;
DROP TABLE IF EXISTS idempotency_keys;
DROP TABLE IF EXISTS order_events;
DROP TABLE IF EXISTS offers;
DROP TABLE IF EXISTS orders;
DROP TABLE IF EXISTS riders;
DROP TABLE IF EXISTS menu_items;
DROP TABLE IF EXISTS restaurants;
DROP TABLE IF EXISTS users;
-- +goose StatementEnd
