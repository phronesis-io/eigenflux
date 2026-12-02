-- +goose Up
ALTER TABLE install_tokens
    ADD COLUMN provisioned_at BIGINT NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE install_tokens
    DROP COLUMN provisioned_at;
