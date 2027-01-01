-- All retained HQ activity by UTC event day. To prune partitions for a daily
-- rebuild, filter dt directly inside observed (e.g. dt = DATE '2027-01-01').
-- Refresh days affected by late arrivals. The API stamps
-- created_at before commit, so a later commit can fall in an earlier window.
-- Incremental jobs must overlap half-open created_at windows (Unix milliseconds),
-- deduplicate raw rows by event_id before aggregation and periodically reconcile
-- against retained history. Never sum overlapping daily aggregates.
-- Omit startup when computing engaged accounts and deduplicate across groups.
WITH observed AS (
    SELECT dt AS day, actor_id, session_id, app_version, event_type, properties->>'route' AS route
    FROM dwd_hq_event_di
    WHERE event_type IN ('hq_workspace_opened', 'hq_chat_created', 'hq_chat_submitted',
                         'hq_tab_changed', 'hq_network_tab_changed')
      AND purpose = 'analytics'
      AND properties->>'schema_version' = '1'
)
SELECT day, app_version, event_type, route, count(*) AS occurrences,
       count(DISTINCT actor_id) AS accounts, count(DISTINCT (actor_id, session_id)) AS sessions
FROM observed
GROUP BY day, app_version, event_type, route
ORDER BY day DESC, app_version, event_type, route;
