-- +goose Up
CREATE TABLE idempotency_keys (
    key text NOT NULL,
    user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    request_hash text NOT NULL,
    response_status integer,
    response_body jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (key, user_id)
);

CREATE TABLE payment_events (
    event_id text PRIMARY KEY,
    order_id uuid NOT NULL REFERENCES orders(id) ON DELETE RESTRICT,
    amount_paise bigint NOT NULL CHECK (amount_paise >= 0),
    received_at timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE payment_events;
DROP TABLE idempotency_keys;
