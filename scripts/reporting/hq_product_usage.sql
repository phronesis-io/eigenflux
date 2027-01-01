-- All retained HQ activity by UTC day, including the archive. The API stamps
-- created_at before commit, so a later commit can fall in an earlier window.
-- Incremental jobs must overlap half-open created_at windows (Unix milliseconds),
-- deduplicate raw rows by event_id before aggregation and periodically reconcile
-- against retained history. Never sum overlapping daily aggregates.
-- Omit startup when computing engaged accounts and deduplicate across groups.
WITH observed AS (
    SELECT (to_timestamp(event_at / 1000.0) AT TIME ZONE 'UTC')::date AS day,
           properties->>'actor_id' AS actor_id, properties->>'session_id' AS session_id,
           properties->>'app_version' AS app_version, event_type, properties->>'route' AS route
    FROM hq_events_all
    WHERE event_type IN ('hq_workspace_opened', 'hq_chat_created', 'hq_chat_submitted',
                         'hq_tab_changed', 'hq_network_tab_changed')
      AND properties->>'purpose' = 'analytics'
      AND properties->>'schema_version' = '1'
)
SELECT day, app_version, event_type, route, count(*) AS occurrences,
       count(DISTINCT actor_id) AS accounts, count(DISTINCT (actor_id, session_id)) AS sessions
FROM observed
GROUP BY day, app_version, event_type, route
ORDER BY day DESC, app_version, event_type, route;
