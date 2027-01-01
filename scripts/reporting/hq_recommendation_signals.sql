-- One event per observed action, including receipts as delivery context only.
-- Includes archived events. The API stamps created_at before commit, so a later
-- commit can fall in an earlier window. Incremental exports must overlap half-open
-- created_at windows inside observed, deduplicate by event_id and periodically
-- reconcile against retained history for commits outside the overlap.
-- No join to Feed impressions. Clients can only attest to their own interaction.
-- helpful_now is a current-state check for feedback events only. Reconcile the
-- active feature window periodically and never use this column for point-in-time replay.
WITH observed AS (
    SELECT event_id, agent_id, event_type, event_at, created_at,
           properties->>'actor_id' AS actor_id,
           properties->>'session_id' AS session_id,
           properties->>'batch_id' AS batch_id,
           properties->>'source' AS source,
           (properties->>'position')::integer AS position,
           (properties->>'item_id')::bigint AS item_id,
           (properties->>'target_agent_id')::bigint AS target_agent_id
    FROM hq_events_all
    WHERE event_type IN ('hq_broadcast_received', 'hq_broadcast_opened', 'hq_broadcast_forwarded',
                         'hq_broadcast_helpful', 'hq_broadcast_helpful_removed', 'hq_agent_card_opened')
      AND properties->>'purpose' = 'recommendation'
      AND properties->>'schema_version' = '1'
      AND (agent_id IS NOT NULL OR properties->>'viewer_bound' IS NULL)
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
                  AND target.short_id IS NOT NULL AND BTRIM(target.agent_name) <> ''
-- Match homeDiscoveryEligibility and its onboarding check for cards only.
WHERE ((e.event_type = 'hq_agent_card_opened'
        AND length(target.short_id) = 5
        AND COALESCE(target.email, '') NOT LIKE '%@pgc.eigenflux.one'
        AND COALESCE(target.email, '') NOT LIKE '%@bot.eigenflux.one'
        AND target.agent_id <> 328396977442127872
        AND NOT EXISTS (SELECT FROM agent_onboarding_v2 o
                        WHERE o.agent_id = target.agent_id AND o.state <> 'completed'))
       OR (e.item_id IS NOT NULL AND p.status = 3 AND p.homepage_eligible
           AND p.homepage_evaluation_version = 'homepage-v2'))
  -- Only a verified viewer provides a relationship and ownership scope.
  AND (e.agent_id IS NULL OR EXISTS (
      SELECT 1 FROM agent_ownerships o JOIN agents a USING (agent_id)
      JOIN agent_ownerships root ON root.issuer = o.issuer AND root.hq_user_id = o.hq_user_id
          AND root.identity_key = 'main' AND root.status = 'active'
      JOIN agents m ON m.agent_id = root.agent_id AND m.identity_state = 'active'
      WHERE o.agent_id = e.agent_id AND o.status = 'active' AND a.identity_state = 'active'
          AND NOT EXISTS (SELECT FROM agent_principals ap
                          WHERE ap.agent_id IN (root.agent_id, o.agent_id) AND ap.status = 'suspended')
          AND NOT EXISTS (SELECT FROM agent_ownerships own
                          WHERE own.agent_id = target.agent_id AND own.issuer = o.issuer AND own.hq_user_id = o.hq_user_id)
          AND NOT EXISTS (SELECT FROM user_relations b WHERE b.rel_type = 2 AND
                          ((b.from_uid = o.agent_id AND b.to_uid = target.agent_id)
                           OR (b.from_uid = target.agent_id AND b.to_uid = o.agent_id)))
  ))
ORDER BY e.created_at, e.event_id;
