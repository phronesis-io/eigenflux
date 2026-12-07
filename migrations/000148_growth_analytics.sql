-- +goose Up
CREATE TABLE growth_accounts (
    account_key VARCHAR(128) PRIMARY KEY,
    user_id BIGSERIAL UNIQUE NOT NULL,
    first_verified_at BIGINT NOT NULL,
    created_at BIGINT NOT NULL
);
CREATE TABLE growth_agent_accounts (
    agent_id BIGINT PRIMARY KEY,
    user_id BIGINT NOT NULL REFERENCES growth_accounts(user_id),
    updated_at BIGINT NOT NULL
);
CREATE TABLE growth_identity_heads (
    anonymous_id VARCHAR(128) NOT NULL,
    session_id VARCHAR(128) NOT NULL,
    agent_id BIGINT NOT NULL,
    user_id BIGINT REFERENCES growth_accounts(user_id),
    updated_at BIGINT NOT NULL,
    PRIMARY KEY(anonymous_id, session_id)
);
CREATE INDEX growth_identity_heads_updated ON growth_identity_heads(updated_at);
CREATE TABLE growth_events (
    event_id VARCHAR(128) PRIMARY KEY,
    event_name VARCHAR(64) NOT NULL,
    anonymous_id VARCHAR(128) NOT NULL DEFAULT '',
    session_id VARCHAR(128) NOT NULL DEFAULT '',
    platform VARCHAR(16) NOT NULL,
    origin VARCHAR(16) NOT NULL,
    install_ref VARCHAR(32) NOT NULL DEFAULT '',
    execution_id VARCHAR(128) NOT NULL DEFAULT '',
    agent_id BIGINT,
    user_id BIGINT,
    event_at BIGINT NOT NULL,
    received_at BIGINT NOT NULL,
    properties JSONB NOT NULL DEFAULT '{}'
);
CREATE INDEX growth_events_time_name ON growth_events(event_at, event_name);
CREATE INDEX growth_events_anonymous_time ON growth_events(anonymous_id, event_at) WHERE anonymous_id <> '';
CREATE INDEX growth_events_ref ON growth_events(install_ref) WHERE install_ref <> '';
CREATE INDEX growth_events_agent_time ON growth_events(agent_id, event_at) WHERE agent_id IS NOT NULL;
CREATE TABLE growth_install_links (
    install_ref VARCHAR(32) PRIMARY KEY REFERENCES install_tokens(token) ON DELETE CASCADE,
    anonymous_id VARCHAR(128) NOT NULL,
    platform VARCHAR(16) NOT NULL,
    attribution JSONB NOT NULL DEFAULT '{}',
    created_at BIGINT NOT NULL
);
CREATE INDEX growth_install_links_anonymous ON growth_install_links(anonymous_id);
CREATE TABLE growth_agent_links (
    install_ref VARCHAR(32) NOT NULL REFERENCES install_tokens(token) ON DELETE CASCADE,
    agent_id BIGINT NOT NULL,
    created_at BIGINT NOT NULL,
    PRIMARY KEY(install_ref, agent_id)
);
CREATE INDEX growth_agent_links_agent ON growth_agent_links(agent_id);
CREATE TABLE growth_install_executions (
    execution_id VARCHAR(128) PRIMARY KEY,
    install_ref VARCHAR(32) NOT NULL REFERENCES install_tokens(token) ON DELETE CASCADE,
    started_at BIGINT,
    ended_at BIGINT,
    result VARCHAR(16) NOT NULL DEFAULT 'pending',
    actual_agent_type VARCHAR(128) NOT NULL DEFAULT 'unknown',
    install_method VARCHAR(16) NOT NULL DEFAULT 'unknown',
    duration_ms BIGINT,
    failure_stage VARCHAR(64) NOT NULL DEFAULT '',
    error_code VARCHAR(64) NOT NULL DEFAULT ''
);
CREATE INDEX growth_executions_ref ON growth_install_executions(install_ref);
CREATE INDEX growth_executions_retention ON growth_install_executions(COALESCE(ended_at,started_at));

-- +goose Down
DROP TABLE growth_install_executions;
DROP TABLE growth_agent_links;
DROP TABLE growth_install_links;
DROP TABLE growth_events;
DROP TABLE growth_identity_heads;
DROP TABLE growth_agent_accounts;
DROP TABLE growth_accounts;
