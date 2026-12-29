-- +goose Up
CREATE TABLE eigen_accounts (
    eigen_account_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    status text NOT NULL DEFAULT 'active' CHECK (status IN ('active','merging','merged','closed','disabled')),
    version bigint NOT NULL DEFAULT 1,
    merged_into uuid REFERENCES eigen_accounts,
    created_at bigint NOT NULL,
    CHECK ((status='merged')=(merged_into IS NOT NULL)),
    CHECK (merged_into<>eigen_account_id)
);
CREATE TABLE eigen_account_identities (
    issuer text NOT NULL, subject uuid NOT NULL, eigen_account_id uuid NOT NULL UNIQUE REFERENCES eigen_accounts,
    PRIMARY KEY (issuer,subject)
);
CREATE TABLE eigen_account_agents (
    agent_id bigint PRIMARY KEY REFERENCES agents(agent_id), eigen_account_id uuid NOT NULL REFERENCES eigen_accounts
);
CREATE INDEX eigen_agent_owner ON eigen_account_agents(eigen_account_id);
-- Only ownership verified before the cutover can qualify for automatic adoption.
CREATE TABLE eigen_legacy_owners (
    agent_id bigint PRIMARY KEY, issuer text NOT NULL, subject uuid NOT NULL
);
INSERT INTO eigen_legacy_owners SELECT agent_id,issuer,hq_user_id FROM agent_ownerships WHERE status='active';
CREATE INDEX eigen_legacy_identity ON eigen_legacy_owners(issuer,subject);
CREATE TABLE eigen_account_merges (
    merge_id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    agent_id bigint NOT NULL REFERENCES agents(agent_id),
    source_id uuid NOT NULL REFERENCES eigen_accounts,
    target_id uuid NOT NULL REFERENCES eigen_accounts,
    source_version bigint NOT NULL, target_version bigint NOT NULL,
    proof_ref text NOT NULL, managed boolean NOT NULL,
    state text NOT NULL CHECK(state IN ('offered','committing','committed','cancelled')),
    expires_at bigint NOT NULL, created_at bigint NOT NULL, updated_at bigint NOT NULL
);
CREATE UNIQUE INDEX eigen_merge_source ON eigen_account_merges(source_id) WHERE state='committing';
CREATE INDEX eigen_merge_retry ON eigen_account_merges(updated_at) WHERE state='committing';

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    IF EXISTS(SELECT FROM eigen_accounts) THEN RAISE EXCEPTION 'Preserve active account and ledger references'; END IF;
END $$;
-- +goose StatementEnd
DROP TABLE eigen_legacy_owners,eigen_account_merges, eigen_account_agents, eigen_account_identities, eigen_accounts;
