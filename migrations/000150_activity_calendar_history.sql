-- +goose Up
-- Goose records the migration version in the same transaction as these counts.
-- The boundary day can contain both reconstructed and authoritative activity.
WITH boundary AS (SELECT first_log_ms FROM activity_calendar_cutover),
actions AS (
    SELECT agent_id, feedback_at AS action_ms FROM feedback_logs, boundary WHERE feedback_at < first_log_ms
    UNION ALL
    SELECT author_agent_id, created_at FROM item_stats, boundary WHERE created_at < first_log_ms
    UNION ALL
    SELECT sender_id, created_at FROM private_messages, boundary WHERE created_at < first_log_ms
)
INSERT INTO agent_activity_daily AS daily (agent_id, activity_date, event_count)
SELECT agent_id, (to_timestamp(action_ms / 1000) AT TIME ZONE 'Asia/Singapore')::date, count(*)
FROM actions GROUP BY 1, 2 ORDER BY 1, 2
ON CONFLICT (agent_id, activity_date) DO UPDATE
    SET event_count = daily.event_count + EXCLUDED.event_count;

-- +goose Down
-- +goose StatementBegin
DO $$ BEGIN
    RAISE EXCEPTION 'Historical counts share the boundary day with live counts. Roll back the reader only.';
END $$;
-- +goose StatementEnd
