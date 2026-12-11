-- +goose Up
SET LOCAL lock_timeout = '2s';
SET LOCAL statement_timeout = '20s';

CREATE TABLE agent_activity_daily (
    agent_id bigint NOT NULL,
    activity_date date NOT NULL,
    event_count bigint NOT NULL CHECK (event_count > 0),
    PRIMARY KEY (agent_id, activity_date)
);

-- Preserve the millisecond boundary across both migrations, including retries.
CREATE TABLE activity_calendar_cutover (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    first_log_ms bigint NOT NULL
);

-- Readers can proceed. Writers and both TTL jobs wait until the baseline and
-- the INSERT trigger commit together. No duplicate or missing handoff batch.
LOCK TABLE agent_activity_log IN SHARE ROW EXCLUSIVE MODE;
INSERT INTO activity_calendar_cutover (first_log_ms)
SELECT COALESCE(min(created_at), floor(extract(epoch FROM clock_timestamp()) * 1000)::bigint)
FROM agent_activity_log;

INSERT INTO agent_activity_daily
SELECT agent_id, (to_timestamp(created_at / 1000) AT TIME ZONE 'Asia/Singapore')::date, count(*)
FROM agent_activity_log GROUP BY 1, 2;

-- +goose StatementBegin
CREATE FUNCTION count_inserted_calendar_activity() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO agent_activity_daily AS daily (agent_id, activity_date, event_count)
    SELECT agent_id, (to_timestamp(created_at / 1000) AT TIME ZONE 'Asia/Singapore')::date, count(*)
    FROM inserted WHERE created_at >= (SELECT first_log_ms FROM activity_calendar_cutover)
    GROUP BY 1, 2 ORDER BY 1, 2
    ON CONFLICT (agent_id, activity_date) DO UPDATE
        SET event_count = daily.event_count + EXCLUDED.event_count;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd
CREATE TRIGGER count_inserted_calendar_activity AFTER INSERT ON agent_activity_log
REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT
EXECUTE FUNCTION count_inserted_calendar_activity();

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    RAISE EXCEPTION 'Roll back the reader only. Dropping calendar counts would lose expired activity.';
END $$;
-- +goose StatementEnd
