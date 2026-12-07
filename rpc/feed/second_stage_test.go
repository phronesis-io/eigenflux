package main

import (
	"context"
	"encoding/json"
	"testing"

	"eigenflux_server/pkg/feedcache"
	"eigenflux_server/pkg/recallsource"
	"github.com/stretchr/testify/require"
)

func TestLegacySecondStageOnlyClaimsDeliveredPage(t *testing.T) {
	var entries []feedcache.Entry
	for i, flag := range []recallsource.Source{recallsource.NewRecallV2, recallsource.NewRecallV2 | recallsource.HotRecall, recallsource.NewRecallV2} {
		b, err := json.Marshal(map[string]any{"recall_source": flag, "recall_source_names": recallsource.Names(flag), "quality_score": .8})
		require.NoError(t, err)
		entries = append(entries, feedcache.Entry{ItemID: int64(i + 1), ItemFeatures: string(b)})
	}
	var claimed []int64
	claim := func(_ context.Context, imp string, ids []int64) (map[int64]bool, error) {
		require.Equal(t, "p", imp)
		claimed = append(claimed, ids...)
		return map[int64]bool{3: true}, nil
	}
	page, rest, err := legacyBudgetPage(context.Background(), "p", entries, 1, claim)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.EqualValues(t, 2, page[0].ItemID)
	require.JSONEq(t, `{"recall_source":8,"recall_source_names":["hot_recall"],"quality_score":0.8}`, page[0].ItemFeatures)
	require.Len(t, rest, 1)
	require.Equal(t, []int64{1, 2}, claimed)
	page, rest, err = legacyBudgetPage(context.Background(), "p", rest, 1, claim)
	require.NoError(t, err)
	require.Len(t, page, 1)
	require.EqualValues(t, 3, page[0].ItemID)
	require.Empty(t, rest)
}
