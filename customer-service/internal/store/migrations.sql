-- webhook_customers schema (customer-service, DB #1). Idempotent: safe on boot.

CREATE TABLE IF NOT EXISTS customers (
    id            TEXT        PRIMARY KEY,
    password_hash TEXT        NOT NULL DEFAULT '',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- One-hot event→URL matrix: one row per (customer, event_type) (D-013).
CREATE TABLE IF NOT EXISTS endpoints (
    customer_id     TEXT        NOT NULL REFERENCES customers (id) ON DELETE CASCADE,
    event_type      TEXT        NOT NULL,
    subscribed      BOOLEAN     NOT NULL DEFAULT false,
    url             TEXT        NOT NULL DEFAULT '',
    deliver         BOOLEAN     NOT NULL DEFAULT true,
    disabled_reason TEXT        NOT NULL DEFAULT '',
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (customer_id, event_type)
);

CREATE INDEX IF NOT EXISTS endpoints_customer_idx ON endpoints (customer_id);
