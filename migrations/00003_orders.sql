-- +goose Up
CREATE TABLE orders (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    customer_id uuid NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    restaurant_id uuid NOT NULL REFERENCES restaurants(id) ON DELETE RESTRICT,
    rider_id uuid REFERENCES riders(id) ON DELETE SET NULL,
    status text NOT NULL DEFAULT 'PLACED'
        CHECK (status IN ('PLACED', 'ACCEPTED', 'READY', 'PICKED_UP', 'DELIVERED', 'CANCELLED')),
    payment_status text NOT NULL DEFAULT 'PENDING'
        CHECK (payment_status IN ('PENDING', 'PAID', 'FAILED')),
    total_paise bigint NOT NULL CHECK (total_paise >= 0),
    delivery_fee_paise bigint NOT NULL DEFAULT 0 CHECK (delivery_fee_paise >= 0),
    prep_minutes integer NOT NULL DEFAULT 15 CHECK (prep_minutes > 0),
    pickup_lat double precision NOT NULL,
    pickup_lng double precision NOT NULL,
    drop_lat double precision NOT NULL,
    drop_lng double precision NOT NULL,
    dispatch_attempts integer NOT NULL DEFAULT 0 CHECK (dispatch_attempts >= 0),
    cancel_reason text,
    created_at timestamptz NOT NULL DEFAULT now(),
    accepted_at timestamptz,
    ready_at timestamptz,
    picked_up_at timestamptz,
    delivered_at timestamptz,
    cancelled_at timestamptz,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE order_items (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id uuid NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    name text NOT NULL,
    qty integer NOT NULL CHECK (qty > 0),
    price_paise bigint NOT NULL CHECK (price_paise >= 0)
);

CREATE TABLE order_events (
    id bigserial PRIMARY KEY,
    order_id uuid NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    type text NOT NULL,
    payload jsonb NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now()
);

-- Why: order workers and APIs commonly filter orders by their current status.
CREATE INDEX orders_status_idx ON orders(status);
-- Why: rider order lookups should avoid scanning orders assigned to other riders.
CREATE INDEX orders_rider_id_idx ON orders(rider_id) WHERE rider_id IS NOT NULL;
-- Why: customers browse their orders in reverse chronological order.
CREATE INDEX orders_customer_created_at_idx ON orders(customer_id, created_at DESC);
-- Why: restaurants need to find orders by lifecycle status.
CREATE INDEX orders_restaurant_status_idx ON orders(restaurant_id, status);
-- Why: tracking and support load an order's event timeline in timestamp order.
CREATE INDEX order_events_order_created_at_idx ON order_events(order_id, created_at);

-- +goose Down
DROP TABLE order_events;
DROP TABLE order_items;
DROP TABLE orders;
