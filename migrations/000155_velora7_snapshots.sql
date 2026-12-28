-- +goose Up
-- One committed cut per period, shared by all API replicas. No names, invitation
-- codes, post bodies or viewer-specific projections are stored here.
CREATE TABLE velora7_snapshots (
    period_number INTEGER PRIMARY KEY CHECK (period_number > 0),
    start_ms BIGINT NOT NULL CHECK (start_ms > 0),
    end_ms BIGINT NOT NULL CHECK (end_ms > start_ms),
    taken_ms BIGINT NOT NULL CHECK (taken_ms >= end_ms AND taken_ms < end_ms + 1000),
    results JSONB NOT NULL CHECK (jsonb_typeof(results) = 'object' AND results <> '{}'::jsonb),
    EXCLUDE USING gist (int8range(start_ms, end_ms, '[)') WITH &&)
);

-- +goose Down
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT FROM velora7_snapshots) THEN
        RAISE EXCEPTION 'cannot discard archived Velora7 standings';
    END IF;
END $$;
-- +goose StatementEnd
DROP TABLE velora7_snapshots;
