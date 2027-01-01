-- Opted-in workspace activity by UTC day. Startup is reported separately.
-- Omit startup when computing engaged accounts and deduplicate across groups.
WITH observed AS (
    SELECT (to_timestamp(event_at / 1000.0) AT TIME ZONE 'UTC')::date AS day,
           properties->>'actor_id' AS actor_id, properties->>'session_id' AS session_id,
           properties->>'app_version' AS app_version, event_type, properties->>'route' AS route
    FROM telemetry_events_v2
    WHERE event_type IN ('hq_workspace_opened', 'hq_chat_created', 'hq_chat_submitted',
                         'hq_tab_changed', 'hq_network_tab_changed')
      AND properties->>'purpose' = 'analytics'
      AND properties->>'schema_version' = '1'
      AND expires_at > (EXTRACT(EPOCH FROM now()) * 1000)::bigint
)
SELECT day, app_version, event_type, route, count(*) AS occurrences,
       count(DISTINCT actor_id) AS accounts, count(DISTINCT (actor_id, session_id)) AS sessions
FROM observed
GROUP BY day, app_version, event_type, route
ORDER BY day DESC, app_version, event_type, route;
