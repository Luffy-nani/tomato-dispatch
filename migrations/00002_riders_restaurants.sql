-- +goose Up
CREATE TABLE restaurants (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
    name text NOT NULL,
    lat double precision NOT NULL,
    lng double precision NOT NULL
);

CREATE TABLE riders (
    id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id uuid NOT NULL UNIQUE REFERENCES users(id) ON DELETE CASCADE,
    capacity integer NOT NULL DEFAULT 2 CHECK (capacity > 0),
    load integer NOT NULL DEFAULT 0,
    status text NOT NULL DEFAULT 'offline' CHECK (status IN ('online', 'offline', 'busy')),
    last_seen_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT load_within_capacity CHECK (load >= 0 AND load <= capacity)
);

COMMENT ON TABLE riders IS 'Live rider locations are stored in Redis; riders have no location columns.';

-- Why: dispatch and rider discovery filter available riders by status.
CREATE INDEX riders_status_idx ON riders(status);

-- +goose Down
DROP TABLE riders;
DROP TABLE restaurants;
