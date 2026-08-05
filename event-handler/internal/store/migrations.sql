-- webhook_events schema (event-handler, DB #2). Idempotent: safe to run on boot.

CREATE TABLE IF NOT EXISTS events (
    id          TEXT        PRIMARY KEY,           -- idempotency key (D-007)
    customer_id TEXT        NOT NULL,
    event_type  TEXT        NOT NULL,
    payload     JSONB       NOT NULL DEFAULT '{}'::jsonb,
    status      TEXT        NOT NULL DEFAULT 'pending',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS events_customer_created_idx
    ON events (customer_id, created_at DESC);

CREATE INDEX IF NOT EXISTS events_status_created_idx
    ON events (status, created_at);

CREATE TABLE IF NOT EXISTS attempts (
    id               BIGSERIAL   PRIMARY KEY,
    event_id         TEXT        NOT NULL REFERENCES events (id) ON DELETE CASCADE,
    attempt_no       INT         NOT NULL,
    success          BOOLEAN     NOT NULL DEFAULT false,
    status_code      INT         NOT NULL DEFAULT 0,
    response_snippet TEXT        NOT NULL DEFAULT '',
    error            TEXT        NOT NULL DEFAULT '',
    at               TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS attempts_event_idx ON attempts (event_id, attempt_no);
