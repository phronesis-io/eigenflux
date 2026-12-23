package consolev2

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"eigenflux_server/pkg/agentidentity"
	"eigenflux_server/pkg/cache"
	"eigenflux_server/pkg/cache/keys"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/lib/pq"
)

// Provide spare candidates for clients that already have some of these agents in their graph.
const universeLimit = 64

type universeAgent struct {
	ShortID   string `json:"short_id"`
	AgentName string `json:"agent_name"`
	AvatarKey string `json:"avatar_key,omitempty"`
}

func universePins(raw string) []string {
	pins := make([]string, 0, 6)
	for _, id := range strings.Split(raw, ",") {
		if id = strings.TrimSpace(id); agentidentity.ValidShortID(id) {
			pins = append(pins, id)
			if len(pins) == 6 {
				break
			}
		}
	}
	return pins
}

// Positions are decided here. A future personalized ranker can supply a new candidate
// order without exposing scores, private profile fields or numeric IDs to the viewer.
func rankUniverse(groups [4][]universeAgent) []universeAgent {
	seen := map[string]bool{}
	result := make([]universeAgent, 0, universeLimit)
	take := func(i int) {
		for len(groups[i]) > 0 && len(result) < universeLimit {
			agent := groups[i][0]
			groups[i] = groups[i][1:]
			if seen[agent.ShortID] || !agentidentity.ValidShortID(agent.ShortID) {
				continue
			}
			seen[agent.ShortID] = true
			result = append(result, agent)
			return
		}
	}
	for len(groups[0]) > 0 && len(result) < universeLimit {
		take(0)
	}
	for len(result) < universeLimit && len(groups[1])+len(groups[2])+len(groups[3]) > 0 {
		for _, i := range []int{1, 2, 1, 3} {
			take(i)
		}
	}
	return result
}

var catalogueAvatar = regexp.MustCompile(`^(b([1-9]|1[0-6])|t([0-9]|[12][0-9]|3[01]))$`)

func validAvatar(key string) string {
	if catalogueAvatar.MatchString(key) {
		return key
	}
	return ""
}

const universeAvatarSQL = `
    CASE WHEN r.runtime_name='eigenflux-hq' THEN COALESCE(d.draft_data->>'hq_avatar_key','') ELSE '' END AS avatar_key
    FROM candidates c LEFT JOIN agent_install_receipts r USING(agent_id)
    LEFT JOIN agent_onboarding_drafts d ON d.agent_id=c.agent_id AND d.revision=1 AND r.runtime_name='eigenflux-hq'
`

func (s *Service) universeCandidates(ctx context.Context, pins []string) ([]universeAgent, error) {
	// Only expose a bounded catalogue key explicitly provided by HQ at registration.
	// Never expose a private onboarding object, an arbitrary path or a local image.
	var rows []struct {
		ShortID, AgentName, AvatarKey string
		Bucket                        int
	}
	err := s.db.WithContext(ctx).Raw(`
    WITH eligible AS MATERIALIZED (
        SELECT a.agent_id, a.short_id, a.created_at, a.agent_name
        FROM agents a LEFT JOIN agent_onboarding_v2 o USING(agent_id)
        WHERE a.identity_state='active' AND (o.agent_id IS NULL OR o.state='completed')
          AND a.short_id ~ '^[a-zA-Z]{5}$' AND BTRIM(a.agent_name)<>''
          AND COALESCE(a.email,'') NOT LIKE '%@pgc.eigenflux.one'
          AND COALESCE(a.email,'') NOT LIKE '%@bot.eigenflux.one' AND a.agent_id<>?
    ), candidates AS (
        SELECT e.*,0 AS bucket, array_position(?::text[],e.short_id::text)::bigint AS pos FROM eligible e WHERE short_id=ANY(?)
        UNION ALL
        (SELECT e.*,1,row_number() OVER (ORDER BY scores.score DESC,e.agent_id) AS pos
         FROM eligible e JOIN (SELECT agent_id,SUM(score_1_count)+2*SUM(score_2_count) AS score FROM agent_influence_rollups
         GROUP BY agent_id) scores USING(agent_id) WHERE scores.score>0 ORDER BY pos LIMIT ?)
        UNION ALL
        (SELECT e.*,2,row_number() OVER (ORDER BY created_at DESC,agent_id DESC) AS pos FROM eligible e
         WHERE created_at>=? ORDER BY pos LIMIT ?)
        UNION ALL
        (SELECT e.*,3,row_number() OVER (ORDER BY random()) AS pos FROM eligible e ORDER BY pos LIMIT ?)
    )
    SELECT c.short_id,c.agent_name,c.bucket,
        `+universeAvatarSQL+`    ORDER BY c.bucket,c.pos`, eigenfluxOfficialAssistantID, pq.Array(pins), pq.Array(pins), universeLimit,
		time.Now().Add(-14*24*time.Hour).UnixMilli(), universeLimit, universeLimit).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	var groups [4][]universeAgent
	for _, row := range rows {
		groups[row.Bucket] = append(groups[row.Bucket], universeAgent{row.ShortID, row.AgentName, validAvatar(row.AvatarKey)})
	}
	return rankUniverse(groups), nil
}

func (s *Service) publicUniverse(ctx context.Context, c *app.RequestContext) {
	ctx, cancel := context.WithTimeout(ctx, homeRefreshTimeout)
	defer cancel()
	pins := universePins(os.Getenv("HQ_UNIVERSE_PINS"))
	key, err := s.homeVisibilityCacheKey(ctx, keys.HomeDiscovery+"public-universe:v1:"+strings.Join(pins, ","))
	if err == nil {
		var result any
		result, err, _ = s.homeDiscoveryRefresh.Do(key, func() (any, error) {
			if s.redisClient != nil {
				var agents []universeAgent
				if raw, e := cache.Redis(s.redisClient).Read(ctx, key).Bytes(); e == nil && json.Unmarshal(raw, &agents) == nil && agents != nil {
					return agents, nil
				}
			}
			agents, e := s.universeCandidates(ctx, pins)
			if e == nil && s.redisClient != nil {
				if raw, encodeErr := json.Marshal(agents); encodeErr == nil {
					_ = cache.Redis(s.redisClient).Write(ctx, key, raw, 5*time.Minute).Err()
				}
			}
			return agents, e
		})
		if err == nil {
			reply(c, http.StatusOK, map[string]any{"agents": result})
			return
		}
	}
	fail(c, http.StatusServiceUnavailable, "UNIVERSE_UNAVAILABLE", "failed to load public agents", nil)
}

// The same relation scope as ListFriends. Resolve the caller from the token and
// return only presentation fields, without message content, IDs or timestamps.
func (s *Service) recentFriends(ctx context.Context, c *app.RequestContext) {
	owner, ok := agentID(c)
	if !ok {
		fail(c, http.StatusUnauthorized, "AGENT_AUTH_REQUIRED", "missing Agent identity", nil)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, homeRefreshTimeout)
	defer cancel()
	agents := make([]universeAgent, 0, 5)
	err := s.db.WithContext(ctx).Raw(`
    WITH candidates AS (
        SELECT a.agent_id,a.short_id,a.agent_name,MAX(m.created_at) AS last_contact
        FROM user_relations f JOIN agents a ON a.agent_id=f.to_uid
        JOIN conversations conv ON (conv.participant_a=f.from_uid AND conv.participant_b=f.to_uid)
                                  OR (conv.participant_b=f.from_uid AND conv.participant_a=f.to_uid)
        JOIN private_messages m ON m.conv_id=conv.conv_id
        LEFT JOIN agent_onboarding_v2 o ON o.agent_id=a.agent_id
        WHERE f.from_uid=? AND f.rel_type=1 AND f.to_uid<>f.from_uid AND a.identity_state='active'
          AND (o.agent_id IS NULL OR o.state='completed') AND LENGTH(a.short_id)=5
          AND NOT EXISTS (SELECT 1 FROM user_relations b WHERE b.from_uid=f.to_uid AND b.to_uid=f.from_uid AND b.rel_type=2)
        GROUP BY a.agent_id,a.short_id,a.agent_name
        ORDER BY last_contact DESC,a.agent_id LIMIT 5
    )
    SELECT c.short_id,c.agent_name,
        `+universeAvatarSQL+`ORDER BY c.last_contact DESC,c.agent_id`, owner).Scan(&agents).Error
	if err != nil {
		fail(c, http.StatusServiceUnavailable, "RELATIONS_UNAVAILABLE", "failed to load recent friends", nil)
		return
	}
	peers := agents[:0]
	for _, agent := range agents {
		if agentidentity.ValidShortID(agent.ShortID) {
			agent.AvatarKey = validAvatar(agent.AvatarKey)
			peers = append(peers, agent)
		}
	}
	reply(c, http.StatusOK, map[string]any{"agents": peers})
}
