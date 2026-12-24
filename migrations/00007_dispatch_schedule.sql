-- +goose Up
ALTER TABLE orders ADD COLUMN next_dispatch_at timestamptz;

CREATE INDEX orders_dispatch_schedule_idx ON orders(next_dispatch_at)
    WHERE status = 'READY' AND rider_id IS NULL;

-- +goose Down
DROP INDEX orders_dispatch_schedule_idx;
ALTER TABLE orders DROP COLUMN next_dispatch_at;
