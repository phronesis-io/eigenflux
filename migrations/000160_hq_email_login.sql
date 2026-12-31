-- +goose Up
-- Existing rows satisfy the narrower constraint. Enforce the new purpose on
-- writes without rescanning the challenge history under an exclusive lock.
ALTER TABLE v2_email_challenges
    DROP CONSTRAINT chk_v2_email_challenges_purpose,
    ADD CONSTRAINT chk_v2_email_challenges_purpose CHECK (
        purpose IN ('bind', 'login', 'recovery', 'add_device') OR
        (purpose = 'hq_login' AND subject_agent_id IS NULL AND console_session_id IS NULL)
    ) NOT VALID;

-- +goose Down
-- Refuse rollback while any HQ challenge history would become invalid.
ALTER TABLE v2_email_challenges
    DROP CONSTRAINT chk_v2_email_challenges_purpose,
    ADD CONSTRAINT chk_v2_email_challenges_purpose
        CHECK (purpose IN ('bind', 'login', 'recovery', 'add_device'));
