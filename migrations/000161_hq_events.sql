-- +goose Up
SET LOCAL lock_timeout = '5s';

-- A single unique key survives moves between tiers. A retry cannot race an
-- archive transaction and create another hot copy of an existing event.
CREATE TABLE hq_event_keys (
    event_id VARCHAR(68) PRIMARY KEY
);

CREATE TABLE hq_events (
    event_id VARCHAR(68) PRIMARY KEY REFERENCES hq_event_keys(event_id),
    agent_id BIGINT REFERENCES agents(agent_id) ON DELETE SET NULL,
    event_type VARCHAR(64) NOT NULL,
    properties JSONB NOT NULL CHECK (jsonb_typeof(properties) = 'object'),
    event_at BIGINT NOT NULL,
    created_at BIGINT NOT NULL
);
CREATE INDEX hq_events_ingestion ON hq_events (created_at, event_id);
CREATE INDEX hq_events_viewer ON hq_events (agent_id, event_at) WHERE agent_id IS NOT NULL;

-- LIKE does not copy foreign keys. Keep the same identity deletion behavior
-- in both tiers. Only hot data needs an ordered index for the archive cursor.
CREATE TABLE hq_events_archive (
    LIKE hq_events INCLUDING CONSTRAINTS,
    PRIMARY KEY (event_id),
    FOREIGN KEY (event_id) REFERENCES hq_event_keys(event_id),
    FOREIGN KEY (agent_id) REFERENCES agents(agent_id) ON DELETE SET NULL
);
CREATE INDEX hq_events_archive_ingestion ON hq_events_archive USING BRIN (created_at);
CREATE INDEX hq_events_archive_viewer ON hq_events_archive (agent_id, event_at) WHERE agent_id IS NOT NULL;

CREATE VIEW hq_events_all AS
    SELECT event_id, agent_id, event_type, properties, event_at, created_at FROM hq_events
    UNION ALL
    SELECT event_id, agent_id, event_type, properties, event_at, created_at FROM hq_events_archive;

-- +goose Down
-- Stop concurrent ingestion before testing for retained history.
LOCK TABLE hq_event_keys, hq_events, hq_events_archive IN ACCESS EXCLUSIVE MODE;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT FROM hq_event_keys) THEN
        RAISE EXCEPTION 'cannot discard permanent HQ event history';
    END IF;
END $$;
-- +goose StatementEnd
DROP VIEW hq_events_all;
DROP TABLE hq_events_archive, hq_events;
DROP TABLE hq_event_keys;
