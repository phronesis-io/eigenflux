-- +goose Up
SET LOCAL lock_timeout = '5s';
ALTER TABLE agent_ownerships
    ADD COLUMN consumer_principal_id BIGINT,
    ADD COLUMN consumer_request_id UUID,
    ADD COLUMN consumer_version BIGINT NOT NULL DEFAULT 0,
    ADD CONSTRAINT consumer_version_valid CHECK (consumer_version >= 0 AND
        (consumer_principal_id IS NULL OR consumer_version > 0)) NOT VALID;

ALTER TABLE private_messages ADD COLUMN hq_processed_at BIGINT;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT FROM agent_ownerships WHERE consumer_version > 0) THEN
        RAISE EXCEPTION 'Do not discard HQ inbox ownership or version fences';
    END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE agent_ownerships DROP COLUMN consumer_request_id, DROP COLUMN consumer_principal_id, DROP COLUMN consumer_version;
ALTER TABLE private_messages DROP COLUMN hq_processed_at;
