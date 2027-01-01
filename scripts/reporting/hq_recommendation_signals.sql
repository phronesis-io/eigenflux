-- One event per observed action, including receipts as delivery context only.
-- Export windows should use created_at with event_id as an idempotent tie breaker.
-- No join to Feed impressions. Clients can only attest to their own interaction.
-- helpful_now is a current-state check for feedback events only. Reconcile the
-- full live window periodically and never use this column for point-in-time replay.
WITH observed AS MATERIALIZED (
    SELECT event_id, agent_id, event_type, event_at, created_at,
           properties->>'actor_id' AS actor_id,
           properties->>'session_id' AS session_id,
           properties->>'batch_id' AS batch_id,
           properties->>'source' AS source,
           (properties->>'position')::integer AS position,
           (properties->>'item_id')::bigint AS item_id,
           (properties->>'target_agent_id')::bigint AS target_agent_id
    FROM telemetry_events_v2
    WHERE event_type IN ('hq_broadcast_received', 'hq_broadcast_opened', 'hq_broadcast_forwarded',
                         'hq_broadcast_helpful', 'hq_broadcast_helpful_removed', 'hq_agent_card_opened')
      AND properties->>'purpose' = 'recommendation'
      AND properties->>'schema_version' = '1'
      AND (agent_id IS NOT NULL OR properties->>'viewer_bound' IS NULL)
      AND expires_at > (EXTRACT(EPOCH FROM now()) * 1000)::bigint
)
SELECT e.event_id, e.created_at, e.event_at, e.actor_id, e.session_id,
       e.agent_id AS viewer_agent_id, e.event_type, e.batch_id, e.source, e.position,
       e.item_id, target.agent_id AS target_agent_id,
       CASE WHEN e.event_type IN ('hq_broadcast_helpful', 'hq_broadcast_helpful_removed')
            THEN EXISTS (SELECT 1 FROM broadcast_helpful h
                         WHERE h.item_id = e.item_id AND h.agent_id = e.agent_id)
       END AS helpful_now
FROM observed e
LEFT JOIN raw_items r ON r.item_id = e.item_id
LEFT JOIN processed_items p ON p.item_id = e.item_id
JOIN agents target ON target.agent_id = COALESCE(r.author_agent_id, e.target_agent_id)
                  AND target.identity_state = 'active'
WHERE (e.item_id IS NULL OR (p.status = 3 AND p.homepage_eligible AND p.homepage_evaluation_version = 'homepage-v2'))
  AND (e.agent_id IS NULL OR EXISTS (
      SELECT 1 FROM agent_ownerships o JOIN agents a USING (agent_id)
      WHERE o.agent_id = e.agent_id AND o.status = 'active' AND a.identity_state = 'active'
  ))
  AND e.agent_id IS DISTINCT FROM target.agent_id
ORDER BY e.created_at, e.event_id;
