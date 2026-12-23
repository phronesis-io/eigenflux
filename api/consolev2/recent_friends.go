package consolev2

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"eigenflux_server/pkg/cache"
	"eigenflux_server/pkg/metrics"

	"github.com/cloudwego/hertz/pkg/app"
)

type recentFriend struct {
	AgentID       int64  `json:"agent_id,string"`
	ShortID       string `json:"short_id"`
	AgentName     string `json:"agent_name"`
	LastContactAt int64  `json:"last_contact_at"`
}

type recentFriendRow struct {
	cache.RecentFriendRef
	ShortID   string
	AgentName string
}

// Both routes reach this handler only after Agent authentication and onboarding.
func (s *Service) recentFriends(ctx context.Context, c *app.RequestContext) {
	viewer, ok := agentID(c)
	if !ok {
		fail(c, http.StatusUnauthorized, "AGENT_AUTH_REQUIRED", "missing Agent identity", nil)
		return
	}
	limit, err := parseListLimit(c, 5, cache.RecentFriendsLimit)
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_LIMIT", err.Error(), nil)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, homeRefreshTimeout)
	defer cancel()
	rows, err := s.loadRecentFriends(ctx, viewer)
	if err != nil {
		fail(c, http.StatusInternalServerError, "FRIENDS_READ_FAILED", "could not read recent friends", nil)
		return
	}
	friends := make([]recentFriend, min(limit, len(rows)))
	for i := range friends {
		row := rows[i]
		friends[i] = recentFriend{AgentID: row.AgentID, ShortID: row.ShortID, AgentName: row.AgentName, LastContactAt: row.LastContactAt}
	}
	reply(c, http.StatusOK, map[string]any{"friends": friends})
}

func (s *Service) loadRecentFriends(ctx context.Context, viewer int64) ([]recentFriendRow, error) {
	gen, refs := cache.ReadRecentFriends(ctx, s.redisClient, viewer)
	if gen == "" {
		metrics.RecentFriendsCacheTotal.WithLabelValues("bypass").Inc()
		return s.queryRecentFriends(ctx, viewer, nil)
	}
	if refs != nil {
		rows, err := s.queryRecentFriends(ctx, viewer, refs)
		if err != nil {
			return nil, err
		}
		if matchesRecentRanking(rows, refs) {
			metrics.RecentFriendsCacheTotal.WithLabelValues("hit").Inc()
			return rows, nil
		}
		metrics.RecentFriendsCacheTotal.WithLabelValues("rejected").Inc()
	}
	metrics.RecentFriendsCacheTotal.WithLabelValues("miss").Inc()
	// A request after a committed change cannot join an earlier refresh.
	result := s.recentFriendsRefresh.DoChan(fmt.Sprintf("%d:%s", viewer, gen), func() (any, error) {
		shared, cancel := context.WithTimeout(context.WithoutCancel(ctx), homeRefreshTimeout)
		defer cancel()
		started := time.Now()
		rows, err := s.queryRecentFriends(shared, viewer, nil)
		if err != nil {
			return nil, err
		}
		refs := make([]cache.RecentFriendRef, len(rows))
		for i := range rows {
			refs[i] = rows[i].RecentFriendRef
		}
		if !cache.StoreRecentFriends(shared, s.redisClient, viewer, gen, started, refs) {
			metrics.RecentFriendsCacheTotal.WithLabelValues("fenced").Inc()
			return s.queryRecentFriends(shared, viewer, nil)
		}
		return rows, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-result:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.([]recentFriendRow), nil
	}
}

func matchesRecentRanking(rows []recentFriendRow, refs []cache.RecentFriendRef) bool {
	if len(rows) != len(refs) {
		return false
	}
	for i, row := range rows {
		if row.RecentFriendRef != refs[i] {
			return false
		}
	}
	return true
}

// A cold read finds the newest message per conversation before ranking peers.
// A warm read looks up only the winning message IDs. Both paths apply exactly
// the same live ownership, visibility and relationship predicates.
func (s *Service) queryRecentFriends(ctx context.Context, viewer int64, refs []cache.RecentFriendRef) ([]recentFriendRow, error) {
	// Bound the sort to one conversation. A global ORDER BY ... LIMIT 1
	// can otherwise scan the homepage activity index once per conversation.
	selection := `SELECT c.conv_id, c.msg_count, r.id AS relation_id, a.agent_id, a.short_id, a.agent_name,
		(WITH messages AS MATERIALIZED (
			SELECT msg_id, created_at FROM private_messages WHERE conv_id = c.conv_id
		 ) SELECT msg_id FROM messages ORDER BY created_at DESC, msg_id DESC LIMIT 1) AS msg_id
		FROM conversations c`
	args := []any{viewer, viewer, viewer, viewer}
	if refs != nil {
		if len(refs) == 0 {
			return nil, nil
		}
		ids := make([]int64, len(refs))
		for i := range refs {
			ids[i] = refs[i].MsgID
		}
		selection = `WITH selected AS MATERIALIZED (
			SELECT msg_id, conv_id FROM private_messages WHERE msg_id IN ?
		)
		SELECT c.conv_id, c.msg_count, r.id AS relation_id, a.agent_id, a.short_id, a.agent_name, p.msg_id
		FROM selected p JOIN conversations c ON c.conv_id = p.conv_id`
		args = append([]any{ids}, args...)
	}
	args = append(args, cache.RecentFriendsLimit)
	var rows []recentFriendRow
	err := s.db.WithContext(ctx).Raw(`
		WITH eligible AS MATERIALIZED (
		    `+selection+`
		    JOIN user_relations r ON r.from_uid = ? AND r.rel_type = 1
		        AND r.to_uid = CASE WHEN c.participant_a = ? THEN c.participant_b ELSE c.participant_a END
		    JOIN agents a ON a.agent_id = r.to_uid AND a.identity_state = 'active'
		    LEFT JOIN agent_onboarding_v2 o ON o.agent_id = a.agent_id
		    WHERE (c.participant_a = ? OR c.participant_b = ?) AND c.status = 0 AND c.msg_count > 0
		      AND r.to_uid <> r.from_uid AND (o.agent_id IS NULL OR o.state = 'completed')
		      AND LENGTH(a.short_id) = 5
		      AND NOT EXISTS (
		          SELECT 1 FROM user_relations b WHERE b.rel_type = 2 AND
		          ((b.from_uid = r.to_uid AND b.to_uid = r.from_uid) OR
		           (b.from_uid = r.from_uid AND b.to_uid = r.to_uid))
		      )
		), ranked AS (
		    SELECT e.agent_id, e.short_id, e.agent_name, e.relation_id, e.conv_id, e.msg_count,
		           e.msg_id, m.created_at AS last_contact_at,
		           ROW_NUMBER() OVER (PARTITION BY e.agent_id ORDER BY m.created_at DESC, m.msg_id DESC) AS position
		    FROM eligible e JOIN private_messages m ON m.msg_id = e.msg_id
		)
		SELECT * FROM ranked WHERE position = 1
		ORDER BY last_contact_at DESC, agent_id ASC LIMIT ?`, args...).Scan(&rows).Error
	return rows, err
}
