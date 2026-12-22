-- +goose Up
CREATE TABLE offers (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id uuid NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    rider_id uuid NOT NULL REFERENCES riders(id) ON DELETE RESTRICT,
    status text NOT NULL DEFAULT 'PENDING'
        CHECK (status IN ('PENDING', 'ACCEPTED', 'EXPIRED', 'REJECTED', 'CANCELLED')),
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    responded_at timestamptz
);

-- Why: an order may have only one pending or accepted offer at a time.
CREATE UNIQUE INDEX one_live_offer_per_order ON offers(order_id)
    WHERE status IN ('PENDING', 'ACCEPTED');
-- Why: the expiry sweeper finds pending offers whose deadlines have passed.
CREATE INDEX offers_pending_expires_at_idx ON offers(expires_at)
    WHERE status = 'PENDING';
-- Why: riders need to list their offers by response state.
CREATE INDEX offers_rider_status_idx ON offers(rider_id, status);

-- +goose Down
DROP TABLE offers;
