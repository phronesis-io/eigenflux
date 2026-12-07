-- +goose NO TRANSACTION
-- +goose Up
CREATE INDEX CONCURRENTLY idx_followup_labels_item_surface_time
    ON followup_labels(item_id, reported_at) WHERE kind = 'surface';

-- +goose Down
DROP INDEX CONCURRENTLY idx_followup_labels_item_surface_time;
