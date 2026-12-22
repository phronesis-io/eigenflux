package consolev2

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"eigenflux_server/api/dal"

	"github.com/cloudwego/hertz/pkg/app"
	"gorm.io/gorm"
)

func (s *Service) getDashboardWorthWatching(ctx context.Context, c *app.RequestContext) {
	ctx, cancel := context.WithTimeout(ctx, homeRefreshTimeout)
	defer cancel()
	viewer, _ := agentID(c)
	now := time.Now()
	location, zone, err := s.homeLocation(ctx, viewer)
	if err != nil {
		fail(c, 500, "HOME_WORTH_WATCHING_FAILED", "failed to load timezone", nil)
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
	states, err := dal.BroadcastHelpfulStates(s.db.WithContext(ctx), viewer, ids, homepageEvaluationVersion)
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
		item.IsHelpedByMe = &state.IsHelpedByMe
		if item.Metric.Key == "helpful_count" {
			item.Metric.Value = state.HelpfulCount
		}
		items = append(items, item)
	}
	result.Items = items
	result.WindowTimezone = zone
	reply(c, http.StatusOK, result)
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
