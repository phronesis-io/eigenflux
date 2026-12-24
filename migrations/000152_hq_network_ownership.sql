-- +goose Up
SET LOCAL lock_timeout = '5s';
CREATE TABLE agent_ownerships (
    agent_id BIGINT PRIMARY KEY REFERENCES agents(agent_id),
    issuer TEXT NOT NULL,
    hq_user_id UUID NOT NULL,
    identity_key TEXT NOT NULL CHECK (identity_key = 'main' OR
        identity_key ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'),
    status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','disabled')),
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    UNIQUE (issuer,hq_user_id,identity_key)
);
ALTER TABLE agent_principals ADD COLUMN hq_session_id UUID,
    ADD COLUMN hq_expires_at BIGINT,
    ADD CONSTRAINT hq_session_expiry CHECK ((hq_session_id IS NULL) = (hq_expires_at IS NULL)) NOT VALID;
CREATE INDEX agent_principals_hq_session ON agent_principals(hq_session_id) WHERE hq_session_id IS NOT NULL;
ALTER TABLE agent_bootstrap_grants ADD COLUMN hq_context JSONB;
CREATE INDEX agent_grants_hq_user ON agent_bootstrap_grants((hq_context->>'hq_user_id'))
    WHERE hq_context IS NOT NULL AND status='issued';

-- Provision only the columns required by the guard for existing erasers.
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT FROM pg_roles WHERE rolname='eigenflux_account_eraser') THEN
        GRANT SELECT (agent_id, issuer, hq_user_id, identity_key, status)
            ON agent_ownerships TO eigenflux_account_eraser;
    END IF;
END $$;
-- +goose StatementEnd

-- Keep the account's durable owner even after a local disconnect.
-- +goose StatementBegin
CREATE FUNCTION guard_hq_identity() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT FROM agent_ownerships o
        WHERE o.agent_id = OLD.agent_id AND (o.identity_key <> 'main' OR EXISTS (
            SELECT FROM agent_ownerships child WHERE child.issuer = o.issuer
            AND child.hq_user_id = o.hq_user_id AND child.identity_key <> 'main'
            AND child.status='active'))) THEN
        RAISE EXCEPTION 'HQ identity still managed';
    END IF;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER guard_hq_identity BEFORE UPDATE OF identity_state ON agents
    FOR EACH ROW WHEN (OLD.identity_state = 'active' AND NEW.identity_state <> 'active')
    EXECUTE FUNCTION guard_hq_identity();

-- Existing bearer tokens and key-only gateway access must stop together.
-- Leave independent CLI devices on the main identity untouched.
-- +goose StatementBegin
CREATE FUNCTION expire_hq_devices() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    WITH expired AS (
        UPDATE agent_principals p SET hq_expires_at = 0
        FROM agent_ownerships device JOIN agent_ownerships owner
          ON device.issuer = owner.issuer AND device.hq_user_id = owner.hq_user_id
        WHERE owner.agent_id = NEW.agent_id AND (owner.identity_key = 'main' OR device.agent_id = owner.agent_id)
          AND p.agent_id = device.agent_id AND p.hq_expires_at > 0
        RETURNING p.principal_id
    ) UPDATE agent_credential_sessions SET revoked_at = (extract(epoch FROM clock_timestamp())*1000)::bigint
        WHERE principal_id IN (SELECT principal_id FROM expired) AND revoked_at IS NULL;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER expire_hq_ownership AFTER UPDATE OF status ON agent_ownerships
    FOR EACH ROW WHEN (NEW.status='disabled' AND OLD.status <> NEW.status) EXECUTE FUNCTION expire_hq_devices();
CREATE TRIGGER expire_hq_suspension AFTER UPDATE OF status ON agent_principals
    FOR EACH ROW WHEN (NEW.status='suspended' AND OLD.status <> NEW.status) EXECUTE FUNCTION expire_hq_devices();

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS (SELECT FROM agent_ownerships) THEN
        RAISE EXCEPTION 'HQ ownership records must be preserved';
    END IF;
END $$;
-- +goose StatementEnd
DROP TRIGGER expire_hq_suspension ON agent_principals;
DROP TRIGGER expire_hq_ownership ON agent_ownerships;
DROP FUNCTION expire_hq_devices();
DROP TRIGGER guard_hq_identity ON agents;
DROP FUNCTION guard_hq_identity();
DROP INDEX agent_grants_hq_user;
ALTER TABLE agent_bootstrap_grants DROP COLUMN hq_context;
ALTER TABLE agent_principals DROP COLUMN hq_session_id, DROP COLUMN hq_expires_at;
DROP TABLE agent_ownerships;
