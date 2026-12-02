package discovery

import (
	"context"
	"sort"
	"strconv"

	"github.com/bytedance/gopkg/cloud/metainfo"
)

// Feed supplies the actual refresh limit separately from the Sort prefetch size.
const ratingAgePageLimitKey = "rating_age_page_limit"

// WithRatingAgePageLimit carries the requested legacy page size to Sort.
func WithRatingAgePageLimit(ctx context.Context, limit int) context.Context {
	return metainfo.WithPersistentValue(ctx, ratingAgePageLimitKey, strconv.Itoa(limit))
}

func shadowPageLimit(ctx context.Context, r Request) int {
	if !r.Prefetch {
		return r.Limit
	}
	raw, _ := metainfo.GetPersistentValue(ctx, ratingAgePageLimitKey)
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 100 {
		return 0
	}
	return n
}

// Each slice is ordered by position. Ages are milliseconds at the request clock.
// Unknown and future FreshAt values keep their slot with a null age.
type AgeRanks struct {
	LR        []*int64 `json:"lr_age_ms"`
	DCNv2     []*int64 `json:"dcn_age_ms"`
	Overlap3  int      `json:"overlap_at_3"`
	Overlap10 int      `json:"overlap_at_10"`
}

type RatingAgeShadow struct {
	AgentID      int64    `json:"agent_id,string"`
	ImpressionID string   `json:"impression_id,omitempty"`
	DeliveredDCN []*int64 `json:"delivered_dcn_age_ms"`
	RequestTime  int64    `json:"request_time_ms"`
	Limit        int      `json:"page_limit"`
	ContextRows  int      `json:"context_item_rows"`
	UniqueItems  int      `json:"unique_items"`
	LRVersion    string   `json:"lr_version"`
	DCNVersion   string   `json:"dcn_version"`
	Model        AgeRanks `json:"model"`
	Page         AgeRanks `json:"sort_page"`
}

// PairedRatingResult keeps the raw context/item rows accepted by pre-rank
// policies even when post-rank policies change their score or position.
type PairedRatingResult struct {
	Serving, Baseline, Survivors []Candidate
}

func fullyPaired(in []Candidate) bool {
	if len(in) == 0 {
		return false
	}
	for _, c := range in {
		if !c.Score.Eligible || c.Document.Ref.Type != Broadcast || c.Feedback == nil || c.Feedback.Baseline == nil {
			return false
		}
	}
	return true
}

func ratingAgeStages(in, lrPage, dcnPage []Candidate, now int64, limit int) RatingAgeShadow {
	k := min(limit, 10)
	// A broadcast can be recalled for several Needs. Use its strongest raw
	// score independently in each arm, before context arbitration and quotas.
	raw := func(lr bool) ([]Candidate, int) {
		scores := map[int64]float64{}
		winners := map[int64]int{}
		for idx, c := range in {
			score := c.RankingScore()
			if lr {
				score = c.Feedback.Baseline.Probability
			}
			id := c.Document.Ref.ID
			if old, ok := scores[id]; !ok || score > old {
				scores[id], winners[id] = score, idx
			}
		}
		ids := make([]int64, 0, len(winners))
		for id := range winners {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool {
			if scores[ids[i]] != scores[ids[j]] {
				return scores[ids[i]] > scores[ids[j]]
			}
			return ids[i] < ids[j]
		})
		top := make([]Candidate, 0, min(k, len(ids)))
		for _, id := range ids[:min(k, len(ids))] {
			top = append(top, in[winners[id]])
		}
		return top, len(ids)
	}
	lr, unique := raw(true)
	dcn, _ := raw(false)
	return RatingAgeShadow{RequestTime: now, Limit: limit, ContextRows: len(in), UniqueItems: unique,
		Model: ageRanks(lr, dcn, now), Page: ageRanks(lrPage[:min(k, len(lrPage))], dcnPage[:min(k, len(dcnPage))], now)}
}

func ageRanks(lr, dcn []Candidate, now int64) AgeRanks {

	overlap := func(k int) int {
		seen := map[int64]bool{}
		for _, c := range lr[:min(k, len(lr))] {
			seen[c.Document.Ref.ID] = true
		}
		n := 0
		for _, c := range dcn[:min(k, len(dcn))] {
			if seen[c.Document.Ref.ID] {
				n++
			}
		}
		return n
	}
	return AgeRanks{LR: PositionAges(lr, now), DCNv2: PositionAges(dcn, now), Overlap3: overlap(3), Overlap10: overlap(10)}
}

// PositionAges preserves unknown ages as null in their original positions.
func PositionAges(cs []Candidate, now int64) []*int64 {
	out := make([]*int64, len(cs))
	for i, c := range cs {
		if fresh := c.Document.FreshAt; fresh > 0 && fresh <= now {
			age := now - fresh
			out[i] = &age
		}
	}
	return out
}
