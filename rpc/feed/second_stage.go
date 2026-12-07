package main

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/feedcache"
	"eigenflux_server/pkg/logger"
	"eigenflux_server/pkg/metrics"
	"eigenflux_server/pkg/recallsource"
	"eigenflux_server/rpc/feed/delivery"
)

func (s *FeedServiceImpl) claimSecondStage(ctx context.Context, impression string, ids []int64) (map[int64]bool, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	claimCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	granted, err := delivery.ClaimSecondStage(claimCtx, db.DB, impression, ids)
	if err != nil {
		metrics.DiscoveryRecordingFailures.WithLabelValues("new_recall_v2_claim").Inc()
		logger.Ctx(ctx).Warn("second-stage claim unavailable", "err", err)
		return nil, nil
	}
	return granted, nil
}

// Legacy Feed freezes Sort's item_features alongside each candidate. Check
// the same durable slots as Discovery only for hydrated items on this page.
func legacyBudgetPage(ctx context.Context, impression string, entries []feedcache.Entry, limit int, claim delivery.SecondStageClaim) (page, rest []feedcache.Entry, err error) {
	for len(entries) > 0 && len(page) < limit {
		n := min(limit-len(page), len(entries))
		batch := entries[:n]
		entries = entries[n:]
		sources := make(map[int64]recallsource.Source)
		var ids []int64
		for _, entry := range batch {
			if !strings.Contains(entry.ItemFeatures, `"new_recall_v2"`) {
				continue
			}
			var data struct {
				Source recallsource.Source `json:"recall_source"`
			}
			if err := json.Unmarshal([]byte(entry.ItemFeatures), &data); err != nil {
				return nil, nil, err
			}
			if data.Source.Has(recallsource.NewRecallV2) {
				sources[entry.ItemID] = data.Source
				ids = append(ids, entry.ItemID)
			}
		}
		allowed, err := claim(ctx, impression, ids)
		if err != nil {
			return nil, nil, err
		}
		for _, entry := range batch {
			flags := sources[entry.ItemID]
			if flags.Has(recallsource.NewRecallV2) {
				if allowed[entry.ItemID] {
					metrics.ObserveNewRecallV2Impression(recallsource.Names(flags))
					metrics.RecallImpressionTotal.WithLabelValues("new_recall_v2").Inc()
				} else {
					flags &^= recallsource.NewRecallV2
					if flags == 0 {
						continue
					}
					var features map[string]json.RawMessage
					if err := json.Unmarshal([]byte(entry.ItemFeatures), &features); err != nil {
						return nil, nil, err
					}
					features["recall_source"], _ = json.Marshal(flags)
					features["recall_source_names"], _ = json.Marshal(recallsource.Names(flags))
					raw, err := json.Marshal(features)
					if err != nil {
						return nil, nil, err
					}
					entry.ItemFeatures = string(raw)
				}
			}
			page = append(page, entry)
		}
	}
	return page, entries, nil
}
