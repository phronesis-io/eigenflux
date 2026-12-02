package legacy

import (
	"context"
	"eigenflux_server/pkg/config"
	sortdal "eigenflux_server/rpc/sort/dal"
	"eigenflux_server/rpc/sort/discovery"
	"eigenflux_server/rpc/sort/rank"
	"eigenflux_server/rpc/sort/rerank"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// Existing broadcast policies apply only within one context and source kind,
// after hard constraints and the independent relevance/score gates.
func (s *Service) DiscoveryPolicies(ctx context.Context, in []discovery.Candidate, mode discovery.Mode, limit int) ([]discovery.Candidate, error) {
	result, err := s.discoveryPolicies(ctx, in, mode, false)
	return result.Serving, err
}

// PairedRatingPolicies also applies the LR baseline's policy to the same
// freshness survivors, source classes and claim reads as the serving arm.
func (s *Service) PairedRatingPolicies(ctx context.Context, in []discovery.Candidate, mode discovery.Mode, limit int) (discovery.PairedRatingResult, error) {
	return s.discoveryPolicies(ctx, in, mode, true)
}

func (s *Service) discoveryPolicies(ctx context.Context, in []discovery.Candidate, mode discovery.Mode, paired bool) (discovery.PairedRatingResult, error) {
	buckets := map[string][]discovery.Candidate{}
	order := []string{}
	for _, c := range in {
		k := fmt.Sprintf("%d:%s", c.Context.ID, c.Document.Ref.Type)
		if _, ok := buckets[k]; !ok {
			order = append(order, k)
		}
		buckets[k] = append(buckets[k], c)
	}
	out := []discovery.Candidate{}
	var baseline, survivors []discovery.Candidate
	for _, key := range order {
		pool := buckets[key]
		if pool[0].Document.Ref.Type != discovery.Broadcast || s.itemRerankPolicies == nil {
			out = append(out, pool...)
			if paired {
				survivors = append(survivors, pool...)
				for _, c := range pool {
					baseline = append(baseline, lrCandidate(c))
				}
			}
			continue
		}
		sort.SliceStable(pool, func(i, j int) bool {
			if pool[i].RankingScore() != pool[j].RankingScore() {
				return pool[i].RankingScore() > pool[j].RankingScore()
			}
			return pool[i].Document.Ref.ID < pool[j].Document.Ref.ID
		})
		sourceItems := []sortdal.Item{}
		for _, c := range pool {
			sourceItems = append(sourceItems, sortdal.Item{ID: c.Document.Ref.ID, AuthorAgentID: c.Document.AuthorID})
		}
		classes := s.resolveContentClasses(ctx, sourceItems)
		cs := []rank.Candidate{}
		byID := map[int64]discovery.Candidate{}
		ids := []int64{}
		for _, c := range pool {
			d := c.Document
			updated := d.SourceUpdatedAt
			source := itemRerankSource{
				item:         sortdal.Item{ID: d.Ref.ID, Type: d.ContentType, SourceType: d.SourceType, UpdatedAt: time.UnixMilli(updated)},
				contentClass: classes[d.Ref.ID],
				feedbackDCN:  c.Feedback != nil,
			}
			cs = append(cs, rank.NewCandidate(d.Ref.ID, rank.CandidateItem, c.RankingScore(), c.Score.Features, source))
			byID[d.Ref.ID] = c
			ids = append(ids, d.Ref.ID)
		}
		for _, p := range s.itemRerankPolicies.PreRankPolicies() {
			cs = p.Apply(cs)
		}
		var lrPool []rank.Candidate
		if paired {
			// Pre-rank freshness is score-independent. Copy only survivors
			// and restore the baseline tie order before boost and injection.
			for _, c := range cs {
				survivors = append(survivors, byID[c.ID()])
				src := c.Source().(itemRerankSource)
				src.feedbackDCN = false
				lrPool = append(lrPool, rank.NewCandidate(c.ID(), c.Type(), byID[c.ID()].Feedback.Baseline.Probability, c.Features(), src))
			}
			sort.SliceStable(lrPool, func(i, j int) bool {
				if lrPool[i].Score() != lrPool[j].Score() {
					return lrPool[i].Score() > lrPool[j].Score()
				}
				return lrPool[i].ID() < lrPool[j].ID()
			})
		}
		claimed := s.replayInjectClaims
		finish := func(cs []rank.Candidate, result []discovery.Candidate, lr bool) ([]discovery.Candidate, error) {
			for _, p := range s.itemRerankPolicies.PostRankPolicies() {
				cs = p.Apply(cs)
			}
			ttl := time.Duration(0)
			if mode == discovery.Recommendation {
				if claimed == nil {
					claimed = fetchInjectClaims(ctx, s.redis, ids)
				}
				for _, rule := range s.itemRerankPolicies.InjectRules() {
					rule := rule
					t, err := rule.ParsedClaimTTL()
					if err != nil {
						return nil, err
					}
					if t > ttl {
						ttl = t
					}
					cs = (&rerank.InjectPolicy{Match: func(c rank.Candidate) bool {
						return !claimed[c.ID()] && slices.Contains(byID[c.ID()].Document.Channels, rule.Source)
					}, Count: rule.Count, Positions: rule.Positions}).Apply(cs)
				}
			}

			for i, c := range cs {
				v := byID[c.ID()]
				if lr {
					v = lrCandidate(v)
				}
				v.Order = i + 1
				v.FinalScore = c.Score()
				if b, ok := c.(*rank.BasicCandidate); ok {
					v.Reasons = b.Reasons()
					for _, reason := range v.Reasons {
						if strings.HasPrefix(reason, "inject:") {
							v.ClaimTTLSeconds = int64(ttl / time.Second)
						}
					}
				}
				result = append(result, v)
			}
			return result, nil
		}
		var err error
		out, err = finish(cs, out, false)
		if err != nil {
			return discovery.PairedRatingResult{}, err
		}
		if paired {
			baseline, err = finish(lrPool, baseline, true)
			if err != nil {
				return discovery.PairedRatingResult{}, err
			}
		}
	}
	return discovery.PairedRatingResult{Serving: out, Baseline: baseline, Survivors: survivors}, nil
}

func lrCandidate(c discovery.Candidate) discovery.Candidate {
	c.LR, c.Feedback = c.Feedback.Baseline, nil
	c.FinalScore = c.LR.Probability
	return c
}

// DiscoverySourceLimits are applied after cross-context merge and again when a
// legacy Feed page is assembled, using that page's requested size.
func (s *Service) DiscoverySourceLimits() []discovery.SourceLimit {
	var out []discovery.SourceLimit
	for _, rule := range s.itemRerankPolicies.SourceLimits() {
		numerator, denominator := rule.Ratio()
		out = append(out, discovery.SourceLimit{Source: rule.Source, Numerator: numerator, Denominator: denominator})
	}
	return out
}

// DiscoveryNeedMix is applied by Merge to equal-priority Needs in the relative attribution bucket.
func (s *Service) DiscoveryNeedMix() *discovery.NeedMix {
	m := s.itemRerankPolicies.NeedMix()
	if m == nil {
		return nil
	}
	numerator, denominator := m.Ratio()
	return &discovery.NeedMix{Numerator: numerator, Denominator: denominator, MinNeedCosine: m.MinNeedCosine}
}

// NewDiscoveryReplayPolicies pins time, classification and injection claims from
// an offline snapshot. It does not initialize network clients or reload models.
func NewDiscoveryReplayPolicies(cfg *config.Config, path string, now time.Time, classes map[int64]string, claims map[int64]bool) *Service {
	if classes == nil || claims == nil {
		panic("replay policy facts must be explicit")
	}
	return &Service{cfg: cfg, replayContentClasses: classes, replayInjectClaims: claims,
		itemRerankPolicies: loadRerankPolicySet(context.Background(), path, func() time.Time { return now })}
}
