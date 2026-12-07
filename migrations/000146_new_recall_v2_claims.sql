-- +goose Up
CREATE TABLE new_recall_v2_claims (
    item_id bigint NOT NULL,
    slot smallint NOT NULL CHECK (slot IN (1, 2)),
    impression_id text NOT NULL,
    PRIMARY KEY (item_id, slot),
    UNIQUE (item_id, impression_id)
);

-- +goose Down
DROP TABLE new_recall_v2_claims;
