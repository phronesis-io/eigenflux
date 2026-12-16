-- +goose NO TRANSACTION
-- +goose Up
-- Swap the CHECK in one brief ALTER (NOT VALID skips the scan), then validate
-- in its own statement under SHARE UPDATE EXCLUSIVE so writes continue.
SET lock_timeout = '5s';
SET statement_timeout = '30min';

ALTER TABLE processed_items
    DROP CONSTRAINT IF EXISTS chk_processed_items_distribution_skip_reason,
    ADD CONSTRAINT chk_processed_items_distribution_skip_reason
    CHECK (distribution_skip_reason IN ('', 'content_evaluation', 'content_slop', 'duplicate')) NOT VALID;

ALTER TABLE processed_items
    VALIDATE CONSTRAINT chk_processed_items_distribution_skip_reason;

-- +goose Down
SET lock_timeout = '5s';
SET statement_timeout = '30min';

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM processed_items WHERE distribution_skip_reason = 'content_slop') THEN
        RAISE EXCEPTION 'cannot downgrade while content_slop distribution skip history exists';
    END IF;
END $$;
-- +goose StatementEnd

ALTER TABLE processed_items
    DROP CONSTRAINT IF EXISTS chk_processed_items_distribution_skip_reason,
    ADD CONSTRAINT chk_processed_items_distribution_skip_reason
    CHECK (distribution_skip_reason IN ('', 'content_evaluation', 'duplicate')) NOT VALID;

ALTER TABLE processed_items
    VALIDATE CONSTRAINT chk_processed_items_distribution_skip_reason;
