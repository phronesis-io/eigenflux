package delivery

import (
	"context"
	"eigenflux_server/pkg/metrics"
	"eigenflux_server/rpc/sort/discovery"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
	"testing"
)

func impressionCount() float64 {
	m := &dto.Metric{}
	_ = metrics.RecallImpressionTotal.WithLabelValues("keyword").Write(m)
	return m.GetCounter().GetValue()
}

func TestRecommendationRetainsImpressionMetrics(t *testing.T) {
	s, e, _ := setup(t)
	for i := range e.x.Candidates {
		e.x.Candidates[i].Document.Channels = []string{"lexical", "lexical"}
	}
	before := impressionCount()
	for i := 0; i < 2; i++ {
		if _, err := s.Serve(context.Background(), 1, discovery.Request{}, discovery.Recommendation, "same"); err != nil {
			t.Fatal(err)
		}
	}
	if got := impressionCount() - before; got != 1 {
		t.Fatalf("impressions = %v, want 1 broadcast without counting retries", got)
	}
	if _, err := s.Serve(context.Background(), 1, discovery.Request{Query: "design"}, discovery.Search, ""); err != nil {
		t.Fatal(err)
	}
	if got := impressionCount() - before; got != 1 {
		t.Fatalf("search changed feed impressions: %v", got)
	}
}

func TestLegacyPagesCountOnlyDeliveredRecallImpressions(t *testing.T) {
	s, e, _ := setup(t)
	base := e.x.Candidates[0]
	base.Document.Channels = []string{"lexical"}
	e.x.Candidates = nil
	for i := int64(0); i < 3; i++ {
		c := base
		c.Document.Ref.ID += i
		e.x.Candidates = append(e.x.Candidates, c)
	}
	before := impressionCount()
	prepare := func(_ context.Context, x *discovery.Execution) error {
		if x.Candidates[0].Document.Ref.ID == base.Document.Ref.ID {
			x.Candidates = nil
		}
		return nil
	}
	for i, action := range []string{"refresh", "load_more", "load_more"} {
		_, _, err := s.ServePage(context.Background(), 1, action, 1, prepare)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := impressionCount()-before, float64(min(i+1, 2)); got != want {
			t.Fatalf("%s impressions = %v, want %v", action, got, want)
		}
	}
}

func TestSecondStageImpressionsByOverlap(t *testing.T) {
	for _, tc := range []struct {
		label    string
		channels []string
	}{
		{"v2_only", []string{"new_recall_v2", "new_recall_v2"}},
		{"with_other", []string{"new_recall_v2", "lexical_recent"}},
		{"with_v1", []string{"hot_recall", "new_recall", "new_recall_v2"}},
	} {
		t.Run(tc.label, func(t *testing.T) {
			s, e, _ := setup(t)
			for i := range e.x.Candidates {
				e.x.Candidates[i].Document.Channels = tc.channels
			}
			count := func() float64 {
				m := &dto.Metric{}
				metrics.NewRecallV2Impressions.WithLabelValues(tc.label).Write(m)
				return m.GetCounter().GetValue()
			}
			before := count()
			for i := 0; i < 2; i++ {
				if _, err := s.Serve(context.Background(), 1, discovery.Request{}, discovery.Recommendation, "retry"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.Serve(context.Background(), 1, discovery.Request{Query: "design"}, discovery.Search, ""); err != nil {
				t.Fatal(err)
			}
			if got := count() - before; got != 1 {
				t.Fatalf("got %v for %s, want one delivered broadcast", got, tc.label)
			}
		})
	}
}

func TestExhaustedSecondStageFallsThroughOnFrozenPage(t *testing.T) {
	s, e, _ := setup(t)
	base := e.x.Candidates[0]
	base.Document.Ref.Type = discovery.Broadcast
	e.x.Candidates = nil
	for i, channels := range [][]string{{"new_recall_v2"}, {"new_recall_v2", "hot_recall"}, {"new_recall_v2"}} {
		c := base
		c.Document.Ref.ID = int64(i + 1)
		c.Document.GroupID = int64(i + 1)
		c.Document.Channels = channels
		e.x.Candidates = append(e.x.Candidates, c)
	}
	var checked []int64
	s.ClaimSecondStage = func(_ context.Context, _ string, ids []int64) (map[int64]bool, error) {
		checked = append(checked, ids...)
		return map[int64]bool{3: true}, nil
	}
	ctx := context.Background()
	first, more, err := s.ServePage(ctx, 1, "refresh", 1, nil)
	require.NoError(t, err)
	require.True(t, more)
	require.Len(t, first.Items, 1)
	require.EqualValues(t, 2, first.Items[0].Ref.ID)
	require.Equal(t, []int64{1, 2}, checked)
	next, more, err := s.ServePage(ctx, 1, "load_more", 1, nil)
	require.NoError(t, err)
	require.False(t, more)
	require.Len(t, next.Items, 1)
	require.EqualValues(t, 3, next.Items[0].Ref.ID)
	require.Equal(t, []int64{1, 2, 3}, checked)
}
