package dal

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestSaveAndGetLatestSafetyEvaluation(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, gdb.AutoMigrate(&ItemSafetyEvaluation{}))

	legacySafe := true
	first := &ItemSafetyEvaluation{
		ItemID:             101,
		Mode:               "shadow_v3",
		RuleMode:           "escalate_only",
		ProtocolVersion:    "she_monitor_agent_json_labels_v1",
		BundleSHA256:       "bundle1",
		SystemPromptSHA256: "sys1",
		Model:              "deepseek-v4.1-flash",
		InputSHA256:        "in1",
		CleanedSHA256:      "clean1",
		LegacySafe:         &legacySafe,
		Passed:             false,
		Label:              2,
		JudgeStatus:        "completed",
		DecisionSource:     "llm_judge",
		RuleWouldHardBlock: true,
		RuleDecisions:      `[{"rule_id":"R_1"}]`,
		UnsafeEvidence:     `["bad"]`,
		EvaluatedAt:        1000,
	}
	require.NoError(t, SaveSafetyEvaluation(gdb, first))

	second := &ItemSafetyEvaluation{
		ItemID:             101,
		Mode:               "v3",
		RuleMode:           "escalate_only",
		ProtocolVersion:    "she_monitor_agent_json_labels_v1",
		BundleSHA256:       "bundle1",
		SystemPromptSHA256: "sys1",
		Model:              "deepseek-v4.1-flash",
		InputSHA256:        "in1",
		CleanedSHA256:      "clean1",
		Passed:             true,
		Label:              0,
		JudgeStatus:        "completed",
		DecisionSource:     "llm_judge",
		EvaluatedAt:        2000,
	}
	require.NoError(t, SaveSafetyEvaluation(gdb, second))

	shadowRow, err := GetLatestSafetyEvaluation(gdb, 101, "shadow_v3")
	require.NoError(t, err)
	require.NotNil(t, shadowRow)
	require.Equal(t, int16(2), shadowRow.Label)
	require.NotNil(t, shadowRow.LegacySafe)
	require.True(t, *shadowRow.LegacySafe)
	require.True(t, shadowRow.RuleWouldHardBlock)

	v3Row, err := GetLatestSafetyEvaluation(gdb, 101, "v3")
	require.NoError(t, err)
	require.NotNil(t, v3Row)
	require.Equal(t, int16(0), v3Row.Label)
	require.Equal(t, "[]", v3Row.RuleDecisions)
	require.Equal(t, "[]", v3Row.UnsafeEvidence)

	latestAny, err := GetLatestSafetyEvaluation(gdb, 101, "")
	require.NoError(t, err)
	require.Equal(t, "v3", latestAny.Mode)

	missing, err := GetLatestSafetyEvaluation(gdb, 999, "v3")
	require.NoError(t, err)
	require.Nil(t, missing)
}
