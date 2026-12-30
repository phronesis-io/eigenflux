-- +goose Up
-- Only the trusted HQ bridge can enroll a mailbox. A change of provider
-- address must never move an existing payment identity.
ALTER TABLE eigen_account_identities
    ADD COLUMN verified_mailbox_hmac text UNIQUE
        CHECK (verified_mailbox_hmac ~ '^[0-9a-f]{64}$');

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS(SELECT FROM eigen_account_identities WHERE verified_mailbox_hmac IS NOT NULL)
    THEN RAISE EXCEPTION 'Preserve verified mailbox ownership'; END IF;
END $$;
-- +goose StatementEnd
ALTER TABLE eigen_account_identities DROP COLUMN verified_mailbox_hmac;
