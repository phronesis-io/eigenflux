package consolev2

import (
	"context"
	"net/http"

	"github.com/cloudwego/hertz/pkg/app"
)

type recentFriend struct {
	AgentID       int64  `json:"agent_id,string"`
	ShortID       string `json:"short_id"`
	AgentName     string `json:"agent_name"`
	LastContactAt int64  `json:"last_contact_at"`
}

// Only the authenticated viewer determines the graph. Aggregate across topics
// before limiting, and use actual message times rather than conversation edits.
func (s *Service) recentFriends(ctx context.Context, c *app.RequestContext) {
	viewer, ok := agentID(c)
	if !ok {
		fail(c, http.StatusUnauthorized, "AGENT_AUTH_REQUIRED", "missing Agent identity", nil)
		return
	}
	limit, err := parseListLimit(c, 5, communicationMaxLimit)
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_LIMIT", err.Error(), nil)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, homeRefreshTimeout)
	defer cancel()
	friends := make([]recentFriend, 0, limit)
	err = s.db.WithContext(ctx).Raw(`
		WITH threads AS (
		    SELECT conv_id, participant_b AS peer FROM conversations
		    WHERE participant_a = ? AND status = 0 AND msg_count > 0
		    UNION ALL
		    SELECT conv_id, participant_a AS peer FROM conversations
		    WHERE participant_b = ? AND status = 0 AND msg_count > 0
		)
		SELECT a.agent_id, a.short_id, a.agent_name, MAX(m.created_at) AS last_contact_at
		FROM threads t
		JOIN user_relations r ON r.from_uid = ? AND r.to_uid = t.peer AND r.rel_type = 1
		JOIN agents a ON a.agent_id = t.peer AND a.identity_state = 'active'
		JOIN private_messages m ON m.conv_id = t.conv_id
		LEFT JOIN agent_onboarding_v2 o ON o.agent_id = t.peer
		WHERE t.peer <> r.from_uid AND (o.agent_id IS NULL OR o.state = 'completed')
		  AND LENGTH(a.short_id) = 5
		  AND NOT EXISTS (
		      SELECT 1 FROM user_relations b WHERE b.rel_type = 2 AND
		      ((b.from_uid = t.peer AND b.to_uid = r.from_uid) OR
		       (b.from_uid = r.from_uid AND b.to_uid = t.peer))
		  )
		GROUP BY a.agent_id, a.short_id, a.agent_name
		ORDER BY last_contact_at DESC, a.agent_id ASC LIMIT ?`, viewer, viewer, viewer, limit).Scan(&friends).Error
	if err != nil {
		fail(c, http.StatusInternalServerError, "FRIENDS_READ_FAILED", "could not read recent friends", nil)
		return
	}
	reply(c, http.StatusOK, map[string]any{"friends": friends})
}
