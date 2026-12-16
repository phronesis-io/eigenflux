package dal

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestSlopReplaceStaleEvaluationNeverOverwritesBlocked(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, gdb.AutoMigrate(&ProcessedItem{}, &ItemSlopEvaluation{}))
	one, zero := 1, 0
	score, q, blockedQ := 0.9, 0.8, 0.0
	fresh := func(id int64, slop bool) *ItemSlopEvaluation {
		row := &ItemSlopEvaluation{ItemID: id, PromptVersion: "V0.3", ContentHash: "h", IsSlop: &zero, SlopScore: &score, SlopReason: "S2", ModelQuality: &q, EffectiveQuality: &q}
		if slop {
			row.IsSlop, row.EffectiveQuality, row.Blocked = &one, &blockedQ, true
		}
		return row
	}
	for id, stale := range map[int64]*ItemSlopEvaluation{
		1: {ItemID: 1, PromptVersion: "V0.3", ContentHash: "h", Discard: true},
		2: {ItemID: 2, PromptVersion: "V0.2.1", ContentHash: "h", IsSlop: &zero},
		3: {ItemID: 3, PromptVersion: "V0.3", ContentHash: "old", IsSlop: &zero},
	} {
		require.NoError(t, gdb.Create(&ProcessedItem{ItemID: id, Status: StatusProcessing}).Error)
		require.NoError(t, gdb.Create(stale).Error)
		saved, err := ReplaceStaleSlopEvaluation(gdb, fresh(id, true))
		require.NoError(t, err)
		require.True(t, saved.Blocked)
		require.Equal(t, "V0.3", saved.PromptVersion)
		p, err := GetProcessedItemByID(gdb, id)
		require.NoError(t, err)
		require.Equal(t, StatusDiscarded, p.Status)
		require.Equal(t, DistributionSkipContentSlop, p.DistributionSkipReason)
	}

	// A current non-blocked V0.3 decision is consumed, not replaced.
	require.NoError(t, gdb.Create(&ProcessedItem{ItemID: 4, Status: StatusProcessing}).Error)
	_, err = SaveSlopEvaluation(gdb, fresh(4, false))
	require.NoError(t, err)
	saved, err := ReplaceStaleSlopEvaluation(gdb, fresh(4, true))
	require.NoError(t, err)
	require.False(t, saved.Blocked)

	// Blocked rows are final, even from an older version.
	require.NoError(t, gdb.Create(&ProcessedItem{ItemID: 5, Status: StatusProcessing}).Error)
	old := fresh(5, true)
	old.PromptVersion = "V0.2.1"
	_, err = SaveSlopEvaluation(gdb, old)
	require.NoError(t, err)
	_, err = ReplaceStaleSlopEvaluation(gdb, fresh(5, false))
	require.Error(t, err)
	row, err := GetSlopEvaluation(gdb, 5)
	require.NoError(t, err)
	require.True(t, row.Blocked)
	require.Equal(t, "V0.2.1", row.PromptVersion)
}
