-- +goose Up
ALTER TABLE eigen_account_identities
    ADD COLUMN claim_required boolean NOT NULL DEFAULT false,
    ADD COLUMN matched_agent_id bigint UNIQUE REFERENCES agents(agent_id),
    ADD CONSTRAINT eigen_confirmed_match CHECK (NOT claim_required OR matched_agent_id IS NULL);

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS(SELECT FROM eigen_account_identities WHERE claim_required OR matched_agent_id IS NOT NULL)
    THEN RAISE EXCEPTION 'Preserve active payment matches and unresolved claims'; END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE eigen_account_identities DROP COLUMN matched_agent_id, DROP COLUMN claim_required;
