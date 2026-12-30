package consolev2

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/lib/pq"
)

// Restore only existing HQ links. The new device has no Agent principal yet,
// so verify the HQ session and the durable owner independently of the old device.
func (s *Service) hqBotIdentities(ctx context.Context, c *app.RequestContext, p hqProof, ids []int64) {
	email, err := s.hq.check(ctx, p)
	if errors.Is(err, errUnauthorized) {
		c.JSON(http.StatusForbidden, map[string]string{"error": "HQ_VERIFICATION_REQUIRED"})
		return
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "HQ_NETWORK_UNAVAILABLE"})
		return
	}
	var rows []struct {
		AgentID                int64
		IdentityKey, AgentName string
	}
	err = s.authenticationDB(ctx).Raw(`
        SELECT o.agent_id, o.identity_key, a.agent_name
        FROM agent_ownerships o
        JOIN agents a ON a.agent_id=o.agent_id AND a.identity_state='active'
        JOIN agent_ownerships root ON root.issuer=o.issuer AND root.hq_user_id=o.hq_user_id
            AND root.identity_key='main' AND root.status='active'
        JOIN agents m ON m.agent_id=root.agent_id AND m.identity_state='active'
        LEFT JOIN agent_email_bindings b ON b.agent_id=root.agent_id AND b.status='active'
            AND b.verification_state='verified' AND b.normalized_email=?
        WHERE o.issuer=? AND o.hq_user_id=? AND o.agent_id=ANY(?) AND o.status='active'
            AND (b.agent_id IS NOT NULL OR (`+hqAliasMainSQL+`))
            AND (o.identity_key='main' OR a.email_kind='internal_alias')
            AND NOT EXISTS (SELECT FROM agent_principals ap
                WHERE ap.agent_id IN (root.agent_id,o.agent_id) AND ap.status='suspended')`,
		email, p.Issuer, p.User, pq.Array(ids)).Scan(&rows).Error
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "HQ_NETWORK_UNAVAILABLE"})
		return
	}
	identities := make(map[string]map[string]string, len(rows))
	for _, row := range rows {
		identities[strconv.FormatInt(row.AgentID, 10)] = map[string]string{
			"identity_key": row.IdentityKey, "agent_name": row.AgentName,
		}
	}
	c.JSON(http.StatusOK, map[string]any{"identities": identities})
}
