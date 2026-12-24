package consolev2

import (
	"context"
	"net/http"
	"strconv"

	"eigenflux_server/pkg/runtimeidentity"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/lib/pq"
)

// Keep the public projection independent of the HQ workspace roster. An
// Agent can report a runtime without ever choosing a bundled HQ avatar.
func (s *Service) hqHarnesses(ctx context.Context, c *app.RequestContext, raw []string) {
	if len(raw) == 0 || len(raw) > 50 {
		c.JSON(http.StatusBadRequest, map[string]string{"error": "HQ_INVALID_REQUEST"})
		return
	}
	ids := make([]int64, len(raw))
	for i, value := range raw {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != value {
			c.JSON(http.StatusBadRequest, map[string]string{"error": "HQ_INVALID_REQUEST"})
			return
		}
		ids[i] = id
	}

	var rows []struct {
		AgentID     int64
		RuntimeName string
	}
	err := s.db.WithContext(ctx).Raw(`
        SELECT a.agent_id, c.public_card->>'runtime_name' AS runtime_name
        FROM agents a JOIN agent_cards c ON c.agent_id = a.agent_id
        WHERE a.agent_id = ANY(?) AND a.identity_state = 'active'
          AND LENGTH(a.short_id) = 5
          AND jsonb_typeof(c.public_card->'runtime_name') = 'string'
          AND NOT EXISTS (SELECT 1 FROM agent_onboarding_v2 o
                          WHERE o.agent_id = a.agent_id AND o.state <> 'completed')`, pq.Array(ids)).Scan(&rows).Error
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "HQ_NETWORK_UNAVAILABLE"})
		return
	}

	names := make(map[string]string, len(rows))
	for _, row := range rows {
		if identity, ok := runtimeidentity.Parse(row.RuntimeName); ok && identity.Version == "" {
			names[strconv.FormatInt(row.AgentID, 10)] = identity.Name
		}
	}
	c.JSON(http.StatusOK, map[string]any{"harnesses": names})
}
