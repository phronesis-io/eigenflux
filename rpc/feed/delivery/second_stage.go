package delivery

import (
	"context"
	"slices"

	"eigenflux_server/rpc/sort/discovery"
	"gorm.io/gorm"
)

type SecondStageClaim func(context.Context, string, []int64) (map[int64]bool, error)

// ClaimSecondStage grants at most one slot per confirmed surface and two per
// item, across all agents, serving paths and index versions. The primary key
// arbitrates concurrent deliveries even while consumed_count is catching up.
func ClaimSecondStage(ctx context.Context, db *gorm.DB, impression string, ids []int64) (map[int64]bool, error) {
	granted := map[int64]bool{}
	if len(ids) == 0 {
		return granted, nil
	}
	const claim = `
WITH eligible AS MATERIALIZED (
 SELECT p.item_id,
        s.consumed_count - CASE WHEN p.quality_score >= 0.75 OR p.broadcast_type='alert' THEN 2 ELSE 1 END AS used,
        (SELECT count(*) FROM (
          SELECT 1 FROM followup_labels f WHERE f.item_id=p.item_id AND f.kind='surface'
          AND f.reported_at BETWEEN extract(epoch FROM now()-interval '7 days')*1000
                                AND extract(epoch FROM now())*1000 LIMIT 2
        ) surfaces) AS budget
 FROM processed_items p JOIN item_stats s USING (item_id)
 WHERE p.item_id IN ? AND p.status=3 AND p.updated_at >= extract(epoch FROM now()-interval '48 hours')*1000
 AND (nullif(btrim(p.expire_time),'') IS NULL OR nullif(btrim(p.expire_time),'')::timestamptz >= now())
), first_slot AS (
 INSERT INTO new_recall_v2_claims(item_id,slot,impression_id)
 SELECT item_id,1,? FROM eligible WHERE used=0 AND budget>=1 ORDER BY item_id
 ON CONFLICT DO NOTHING RETURNING item_id
)
INSERT INTO new_recall_v2_claims(item_id,slot,impression_id)
SELECT item_id,2,? FROM eligible
WHERE used BETWEEN 0 AND 1 AND budget=2 AND item_id NOT IN (SELECT item_id FROM first_slot)
ORDER BY item_id ON CONFLICT DO NOTHING`
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(claim, ids, impression, impression).Error; err != nil {
			return err
		}
		// A fresh statement also sees a concurrent, committed retry of this impression.
		var matches []int64
		if err := tx.Table("new_recall_v2_claims").Where("item_id IN ? AND impression_id = ?", ids, impression).Pluck("item_id", &matches).Error; err != nil {
			return err
		}
		for _, id := range matches {
			granted[id] = true
		}
		return nil
	})
	return granted, err
}

func (s Service) applySecondStage(ctx context.Context, impression string, candidates []discovery.Candidate) ([]discovery.Candidate, error) {
	var ids []int64
	for _, c := range candidates {
		if c.Document.Ref.Type == discovery.Broadcast && slices.Contains(c.Document.Channels, "new_recall_v2") {
			ids = append(ids, c.Document.Ref.ID)
		}
	}
	if len(ids) == 0 {
		return candidates, nil
	}
	allowed, err := s.ClaimSecondStage(ctx, impression, ids)
	if err != nil {
		return nil, err
	}
	kept := make([]discovery.Candidate, 0, len(candidates))
	for _, c := range candidates {
		if c.Document.Ref.Type == discovery.Broadcast && !allowed[c.Document.Ref.ID] && slices.Contains(c.Document.Channels, "new_recall_v2") {
			c.Document.Channels = slices.DeleteFunc(slices.Clone(c.Document.Channels), func(ch string) bool { return ch == "new_recall_v2" })
			if len(c.Document.Channels) == 0 {
				continue
			}
		}
		kept = append(kept, c)
	}
	return kept, nil
}
