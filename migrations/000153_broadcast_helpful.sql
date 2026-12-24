-- +goose Up
-- An explicit mark is independent of the append-only feedback event history.
CREATE TABLE broadcast_helpful (
    item_id BIGINT NOT NULL REFERENCES raw_items(item_id) ON DELETE CASCADE,
    agent_id BIGINT NOT NULL REFERENCES agents(agent_id) ON DELETE CASCADE,
    created_at BIGINT NOT NULL,
    PRIMARY KEY (item_id, agent_id)
);
CREATE INDEX idx_broadcast_helpful_agent ON broadcast_helpful (agent_id);

-- +goose Down
DROP TABLE broadcast_helpful;
