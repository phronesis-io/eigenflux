package discovery

import (
	"context"
	"eigenflux_server/rpc/sort/discoverylr"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestRatingAgeStagesCompareFullPoolAndPreserveUnknownSlots(t *testing.T) {
	const now int64 = 100000
	row := func(id, fresh int64, lr, dcn float64) Candidate {
		return Candidate{Score: Score{Eligible: true}, Document: Document{Ref: SourceRef{Type: Broadcast, ID: id}, FreshAt: fresh},
			Feedback: &FeedbackEvidence{Score: dcn, Baseline: &discoverylr.Result{Probability: lr}}}
	}
	young := row(1, now-1, .9, -.7)
	old := row(2, 1, .1, 1.6)
	unknown := row(3, 0, .2, .2)
	anotherNeed := young
	anotherNeed.Context.ID = 77
	anotherNeed.Feedback = &FeedbackEvidence{Score: 0, Baseline: &discoverylr.Result{Probability: 1}}
	pool := []Candidate{old, young, unknown, anotherNeed}
	event := ratingAgeStages(pool, []Candidate{young, unknown}, []Candidate{old, unknown}, now, 2)
	require.Equal(t, 4, event.ContextRows)
	require.Equal(t, 3, event.UniqueItems)
	require.EqualValues(t, 1, *event.Model.LR[0])
	require.EqualValues(t, now-1, *event.Model.DCNv2[0])
	require.Nil(t, event.Page.LR[1])
	require.Equal(t, 1, event.Page.Overlap3)
	empty := ratingAgeStages(nil, nil, nil, now, 2)
	require.Zero(t, empty.ContextRows)
	require.Zero(t, empty.UniqueItems)
	require.Empty(t, empty.Model.DCNv2)
	require.Empty(t, empty.Model.LR)
	require.True(t, fullyPaired(pool))
	pool[1].Feedback = nil
	require.False(t, fullyPaired(pool))
	require.Equal(t, 0, shadowPageLimit(context.Background(), Request{Prefetch: true, Limit: 20}))
	require.Equal(t, 7, shadowPageLimit(WithRatingAgePageLimit(context.Background(), 7), Request{Prefetch: true, Limit: 20}))
}
