-- +goose Up
ALTER TABLE order_items ADD COLUMN position integer NOT NULL DEFAULT 0;
WITH ranked_items AS (
    SELECT id, (row_number() OVER (PARTITION BY order_id ORDER BY id) - 1)::integer AS position
    FROM order_items
)
UPDATE order_items
SET position = ranked_items.position
FROM ranked_items
WHERE order_items.id = ranked_items.id;
CREATE UNIQUE INDEX order_items_order_position_idx ON order_items(order_id, position);

-- +goose Down
DROP INDEX order_items_order_position_idx;
ALTER TABLE order_items DROP COLUMN position;
