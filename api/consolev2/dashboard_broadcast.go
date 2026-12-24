package consolev2

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"eigenflux_server/api/dal"

	"github.com/cloudwego/hertz/pkg/app"
	"gorm.io/gorm"
)

func (s *Service) getDashboardWorthWatching(ctx context.Context, c *app.RequestContext) {
	ctx, cancel := context.WithTimeout(ctx, homeRefreshTimeout)
	defer cancel()
	viewer, hasAgent := agentID(c)
	now := time.Now()
	var location *time.Location
	var zone string
	var err error
	if hasAgent {
		location, zone, err = s.homeLocation(ctx, viewer)
		if err != nil {
			fail(c, 500, "HOME_WORTH_WATCHING_FAILED", "failed to load timezone", nil)
			return
		}
	} else if _, ok := c.Get(discoveryHQUser); ok {
		location, zone = hqReadLocation(c)
	} else {
		fail(c, http.StatusUnauthorized, "AGENT_AUTH_REQUIRED", "missing dashboard identity", nil)
		return
	}
	start := homeDiscoveryDayStart(now, location)
	result, err := s.cachedWorthWatching(ctx, start, now.UnixMilli(), true)
	if err != nil {
		fail(c, 500, "HOME_WORTH_WATCHING_FAILED", "failed to load dashboard content", nil)
		return
	}
	ids := make([]int64, 0, len(result.Items))
	for _, item := range result.Items {
		id, err := strconv.ParseInt(item.ItemID, 10, 64)
		if err == nil && item.CreatedAt >= start && item.CreatedAt <= now.UnixMilli() {
			ids = append(ids, id)
		}
	}
	var states map[string]dal.BroadcastHelpful
	if hasAgent {
		states, err = dal.BroadcastHelpfulStates(s.db.WithContext(ctx), viewer, ids, homepageEvaluationVersion)
	} else {
		states, err = dal.CuratedBroadcastCounts(s.db.WithContext(ctx), ids, homepageEvaluationVersion)
	}
	if err != nil {
		fail(c, 500, "HOME_WORTH_WATCHING_FAILED", "failed to load broadcast state", nil)
		return
	}
	// Never mutate the slice shared by singleflight, or cache any viewer state.
	items := make([]homeWorthWatchingItem, 0, len(states))
	for _, item := range result.Items {
		state, visible := states[item.ItemID]
		if !visible {
			continue
		}
		item.HelpfulCount = state.HelpfulCount
		item.IsHelpedByMe = nil
		if hasAgent {
			item.IsHelpedByMe = &state.IsHelpedByMe
		}
		if item.Metric.Key == "helpful_count" {
			item.Metric.Value = state.HelpfulCount
		}
		items = append(items, item)
	}
	result.Items = items
	result.WindowTimezone = zone
	reply(c, http.StatusOK, result)
}

func cardBroadcastAuthor(c *app.RequestContext) (int64, bool) {
	raw := c.Param("agent_id")
	id, err := strconv.ParseInt(raw, 10, 64)
	return id, err == nil && id > 0 && strconv.FormatInt(id, 10) == raw
}

func (s *Service) getAgentCardBroadcastCount(ctx context.Context, c *app.RequestContext) {
	viewer, _ := agentID(c)
	author, ok := cardBroadcastAuthor(c)
	if !ok {
		fail(c, 400, "INVALID_BROADCAST_PAGE", "invalid agent ID or limit", nil)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, homeRefreshTimeout)
	defer cancel()
	count, err := dal.AgentCardBroadcastCount(s.db.WithContext(ctx), viewer, author)
	if err != nil {
		fail(c, 500, "CARD_BROADCASTS_FAILED", "failed to load broadcasts", nil)
		return
	}
	reply(c, http.StatusOK, map[string]any{"broadcast_count": count})
}

func (s *Service) getAgentCardBroadcasts(ctx context.Context, c *app.RequestContext) {
	viewer, _ := agentID(c)
	author, ok := cardBroadcastAuthor(c)
	limit, err := parseCommunicationLimit(c)
	if !ok || err != nil {
		fail(c, 400, "INVALID_BROADCAST_PAGE", "invalid agent ID or limit", nil)
		return
	}
	var before, itemID int64
	if cursor := c.Query("cursor"); cursor != "" {
		ms, id, _ := strings.Cut(cursor, ".")
		before, err = strconv.ParseInt(ms, 10, 64)
		var idErr error
		itemID, idErr = strconv.ParseInt(id, 10, 64)
		if err != nil || idErr != nil || before <= 0 || itemID <= 0 {
			fail(c, 400, "INVALID_BROADCAST_PAGE", "invalid cursor", nil)
			return
		}
	}
	ctx, cancel := context.WithTimeout(ctx, homeRefreshTimeout)
	defer cancel()
	items, err := dal.AgentCardBroadcasts(s.db.WithContext(ctx), viewer, author, before, itemID, limit+1)
	if err != nil {
		fail(c, 500, "CARD_BROADCASTS_FAILED", "failed to load broadcasts", nil)
		return
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next = strconv.FormatInt(last.PublishedAt, 10) + "." + strconv.FormatInt(last.ItemID, 10)
	}
	reply(c, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
}

func (s *Service) setBroadcastHelpful(ctx context.Context, c *app.RequestContext) {
	viewer, _ := agentID(c)
	id, err := strconv.ParseInt(c.Param("item_id"), 10, 64)
	var body struct {
		Helpful *bool `json:"helpful"`
	}
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != c.Param("item_id") || decodeBody(c, &body) != nil || body.Helpful == nil {
		fail(c, http.StatusBadRequest, "INVALID_HELPFUL", "a broadcast ID and boolean helpful state are required", nil)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, homeRefreshTimeout)
	defer cancel()
	state, err := dal.SetBroadcastHelpful(s.db.WithContext(ctx), viewer, id, *body.Helpful, homepageEvaluationVersion)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		fail(c, http.StatusNotFound, "BROADCAST_NOT_FOUND", "broadcast not found", nil)
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, "BROADCAST_HELPFUL_FAILED", "failed to save broadcast state", nil)
		return
	}
	reply(c, http.StatusOK, state)
}
