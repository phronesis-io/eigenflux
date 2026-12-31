package consolev2

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"time"

	"eigenflux_server/pkg/agentcard"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/lib/pq"
)

// Only the authenticated participant can see these events. Never include them
// in the shared home activity cache, even for the same Console session.
type botActivityEvent struct {
	ID                     string `json:"id"`
	Type                   string `json:"type"`
	CreatedAt              int64  `json:"created_at"`
	CounterpartID          int64  `json:"counterpart_id,string,omitempty"`
	CounterpartShortID     string `json:"counterpart_short_id,omitempty"`
	CounterpartName        string `json:"counterpart_name,omitempty"`
	CounterpartDescription string `json:"counterpart_description,omitempty"`
	BroadcastID            int64  `json:"broadcast_id,string,omitempty"`
	BroadcastContent       string `json:"broadcast_content,omitempty"`
	ReceivedCount          int    `json:"received_count,omitempty"`
}

type botActivityPage struct {
	AgentID    int64              `json:"agent_id,string"`
	ShortID    string             `json:"short_id"`
	DayStart   int64              `json:"day_start"`
	TodayCount int64              `json:"today_count"`
	Events     []botActivityEvent `json:"events"`
	HasMore    bool               `json:"has_more"`
	NextCursor string             `json:"next_cursor,omitempty"`
}

func (s *Service) getBotActivity(ctx context.Context, c *app.RequestContext) {
	viewer, _ := agentID(c) // requireCompleted checked the Console identity.
	limit, err := parseListLimit(c, homeActivityLimit, 100)
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_LIMIT", err.Error(), nil)
		return
	}
	instant := time.Now()
	now := instant.UnixMilli()
	location, _ := hqReadLocation(c)
	dayStart := homeDiscoveryDayStart(instant, location)
	before, beforeID := now+1, ""
	if raw := c.Query("cursor"); raw != "" {
		var at string
		at, beforeID, _ = strings.Cut(raw, "/")
		before, err = strconv.ParseInt(at, 10, 64)
		if err != nil || before <= 0 || before > now || !validBotActivityID(beforeID, viewer) {
			fail(c, http.StatusBadRequest, "INVALID_CURSOR", "invalid Bot activity cursor", nil)
			return
		}
	}
	ctx, cancel := context.WithTimeout(ctx, homeRefreshTimeout)
	defer cancel()
	page, err := s.loadBotActivity(ctx, viewer, now, dayStart, before, beforeID, limit)
	if err != nil {
		fail(c, http.StatusInternalServerError, "BOT_ACTIVITY_FAILED", "could not load Bot activity", nil)
		return
	}
	if page.ShortID == "" {
		fail(c, http.StatusUnauthorized, "CONSOLE_SESSION_INVALID", "Bot identity is unavailable", nil)
		return
	}
	reply(c, http.StatusOK, page)
}

func validBotActivityID(id string, viewer int64) bool {
	kind, tail, _ := strings.Cut(id, ":")
	owner, source, _ := strings.Cut(tail, ":")
	switch kind {
	case "encounter", "friend", "broadcast", "reply", "received", "profile":
		n, err := strconv.ParseInt(source, 10, 64)
		return owner == strconv.FormatInt(viewer, 10) && err == nil && n > 0 && strconv.FormatInt(n, 10) == source
	}
	return false
}

func (s *Service) loadBotActivity(ctx context.Context, viewer, now, dayStart, before int64, beforeID string, limit int) (botActivityPage, error) {
	// Match Today encounters, keeping the latest touch per peer BEFORE applying
	// the cursor. Exposure rows are updated in place, so only a successful
	// feed_pull supplies a delivered count. Never read PM bodies or audit values.
	// Topic status changes can advance a conversation's updated_at without a
	// new message. Only the message timestamp establishes an interaction.
	const query = `WITH messages AS (
		SELECT m.msg_id, m.created_at, m.sender_id, m.receiver_id, c.origin_type, c.origin_id
		FROM conversations c JOIN private_messages m ON m.conv_id = c.conv_id
		WHERE @communication AND (c.participant_a = @viewer OR c.participant_b = @viewer)
		  AND c.status = 0 AND c.msg_count > 0 AND c.updated_at >= @start
		  AND m.created_at BETWEEN @start AND @now
		  AND ((c.participant_a = m.sender_id AND c.participant_b = m.receiver_id)
		    OR (c.participant_b = m.sender_id AND c.participant_a = m.receiver_id))
	), touches AS (
		SELECT CASE WHEN sender_id = @viewer THEN receiver_id ELSE sender_id END AS peer_id,
		       created_at AS seen_at FROM messages
		UNION ALL
		SELECT author_agent_id, last_seen_at FROM agent_feed_exposures
		WHERE agent_id = @viewer AND last_seen_at BETWEEN @start AND @now
		  AND author_agent_id IS NOT NULL
	), events (kind, source_id, created_at, peer_id, item_id, received_count) AS (
		SELECT 'encounter', peer_id, MAX(seen_at), peer_id, NULL::bigint, NULL::int
		FROM touches GROUP BY peer_id
		UNION ALL
		SELECT 'friend', id, created_at, to_uid, NULL, NULL
		FROM user_relations
		WHERE @communication AND from_uid = @viewer AND rel_type = 1 AND created_at BETWEEN @start AND @now
		UNION ALL
		SELECT 'broadcast', r.item_id, r.created_at, NULL, r.item_id, NULL
		FROM raw_items r JOIN processed_items p ON p.item_id = r.item_id AND p.status = 3
		WHERE r.author_agent_id = @viewer AND r.created_at BETWEEN @start AND @now
		UNION ALL
		SELECT 'reply', m.msg_id, m.created_at, m.receiver_id, r.item_id, NULL
		FROM messages m
		JOIN raw_items r ON r.item_id = m.origin_id AND r.author_agent_id = m.receiver_id
		JOIN processed_items p ON p.item_id = r.item_id AND p.status = 3
		WHERE m.origin_type = 'broadcast' AND m.sender_id = @viewer
		UNION ALL
		SELECT 'received', log_id, created_at, NULL, NULL, (detail->>'count')::int
		FROM agent_activity_log
		WHERE agent_id = @viewer AND event_type = 'feed_pull' AND created_at BETWEEN @start AND @now
		  AND jsonb_typeof(detail->'count') = 'number' AND detail->>'count' ~ '^[1-9][0-9]{0,8}$'
		UNION ALL
		SELECT 'profile', id, created_at, NULL, NULL, NULL
		FROM agent_profile_change_events WHERE agent_id = @viewer AND created_at BETWEEN @start AND @now
		  AND jsonb_exists_any(changed_paths, @public_fields)
	), identified AS (
		SELECT *, (kind || ':' || CAST(@viewer AS bigint) || ':' || source_id) COLLATE "C" AS id
		FROM events
	), visible AS (
		SELECT e.id, e.kind AS type, e.created_at, e.received_count, e.item_id AS broadcast_id,
		       a.agent_id AS counterpart_id, a.short_id AS counterpart_short_id, a.agent_name AS counterpart_name
		FROM identified e
		LEFT JOIN agents a ON a.agent_id = e.peer_id
		LEFT JOIN agent_onboarding_v2 o ON o.agent_id = a.agent_id
		WHERE e.peer_id IS NULL OR (e.peer_id <> @viewer AND a.identity_state = 'active'
		      AND LENGTH(a.short_id) = 5 AND (o.agent_id IS NULL OR o.state = 'completed')
		      AND NOT EXISTS (SELECT 1 FROM user_relations b WHERE b.rel_type = 2 AND
		          ((b.from_uid = @viewer AND b.to_uid = e.peer_id) OR
		           (b.from_uid = e.peer_id AND b.to_uid = @viewer))))
	), page AS (
		SELECT * FROM visible
		WHERE (created_at, id) < (@before, @before_id)
		ORDER BY created_at DESC, id DESC LIMIT @size
	)
	SELECT owner.short_id AS owner_short_id, page.*,
	       (SELECT COUNT(*) FROM visible WHERE created_at >= @day_start) AS today_count,
	       card.public_card->>'agent_description' AS counterpart_description,
	       r.raw_content AS broadcast_content
	FROM agents owner LEFT JOIN page ON TRUE
	LEFT JOIN agent_cards card ON card.agent_id = page.counterpart_id
	LEFT JOIN raw_items r ON r.item_id = page.broadcast_id
	WHERE owner.agent_id = @viewer AND owner.identity_state = 'active'
	ORDER BY page.created_at DESC, page.id DESC`

	var rows []struct {
		OwnerShortID string
		TodayCount   int64
		Event        botActivityEvent `gorm:"embedded"`
	}
	var publicFields []string
	for _, field := range agentcard.EditableFields {
		if field.Public {
			publicFields = append(publicFields, field.Name)
		}
	}
	err := s.db.WithContext(ctx).Raw(query, sql.Named("viewer", viewer),
		sql.Named("public_fields", pq.Array(publicFields)),
		sql.Named("communication", s.enableCommunication),
		// Include local midnight on a daylight saving day longer than 24 hours.
		sql.Named("start", min(homeActivityWindowStart(now), dayStart)), sql.Named("now", now),
		sql.Named("day_start", dayStart),
		sql.Named("before", before), sql.Named("before_id", beforeID), sql.Named("size", limit+1)).Scan(&rows).Error
	if err != nil {
		return botActivityPage{}, err
	}
	page := botActivityPage{AgentID: viewer, DayStart: dayStart, Events: make([]botActivityEvent, 0, min(len(rows), limit))}
	for _, row := range rows {
		page.ShortID = row.OwnerShortID
		page.TodayCount = row.TodayCount
		if row.Event.ID == "" { // The owner can have an empty page.
			continue
		}
		if len(page.Events) == limit {
			last := page.Events[limit-1]
			page.HasMore = true
			page.NextCursor = strconv.FormatInt(last.CreatedAt, 10) + "/" + last.ID
			break
		}
		page.Events = append(page.Events, row.Event)
	}
	return page, nil
}
