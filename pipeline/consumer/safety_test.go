package consumer

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"eigenflux_server/pipeline/llm"
	"eigenflux_server/pkg/db"
	itemDal "eigenflux_server/rpc/item/dal"
	"github.com/stretchr/testify/require"
)

type stubLegacySafety struct {
	mu    sync.Mutex
	calls int
	res   *llm.SafetyResult
	err   error
}

func (s *stubLegacySafety) CheckSafety(_ context.Context, _, _ string) (*llm.SafetyResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.res, s.err
}

type stubV3Evaluator struct {
	mu       sync.Mutex
	calls    int
	res      llm.SafetyV3Result
	bundle   *llm.SafetyV3Bundle
	ruleMode string
	model    string
	doneCh   chan struct{}
}

func (s *stubV3Evaluator) Evaluate(_ context.Context, _ string) llm.SafetyV3Result {
	s.mu.Lock()
	s.calls++
	ch := s.doneCh
	res := s.res
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return res
}

func (s *stubV3Evaluator) Bundle() *llm.SafetyV3Bundle { return s.bundle }
func (s *stubV3Evaluator) RuleMode() string          { return s.ruleMode }
func (s *stubV3Evaluator) Model() string             { return s.model }

func TestSafetyGateLegacyAndShadowV3(t *testing.T) {
	id := seedConsumerItem(t, itemDal.StatusProcessing)
	require.NoError(t, db.DB.AutoMigrate(&itemDal.ItemSafetyEvaluation{}))
	raw, err := itemDal.GetRawItemByID(db.DB, id)
	require.NoError(t, err)

	legacy := &stubLegacySafety{res: &llm.SafetyResult{Safe: true, Flag: ""}}
	doneCh := make(chan struct{}, 1)
	v3 := &stubV3Evaluator{
		bundle:   &llm.SafetyV3Bundle{BundleSHA256: "bsha", SystemPromptSHA256: "ssha"},
		ruleMode: llm.SafetyV3RuleModeEscalate,
		model:    "deepseek-v4.1-flash",
		doneCh:   doneCh,
		res: llm.SafetyV3Result{
			Passed:             false,
			Label:              2,
			JudgeStatus:        "completed",
			DecisionSource:     "llm_judge",
			RuleWouldHardBlock: true,
			InputSHA256:        "in",
			CleanedSHA256:      "cl",
			Reasoning:          "context poisoning",
			UnsafeEvidence:     []string{"override"},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := &ItemConsumer{legacySafetyChecker: legacy, safetyShadowDB: db.DB}
	c.ConfigureSafetyV3(v3, safetyModeShadowV3, 1)

	safe, hr := c.runSafetyGate(ctx, db.DB, raw, 1)
	require.True(t, safe, "shadow_v3 must keep legacy pass decision as authoritative")
	require.Equal(t, HandleSuccess, hr)

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("shadow task did not run")
	}

	var saved *itemDal.ItemSafetyEvaluation
	require.Eventually(t, func() bool {
		row, getErr := itemDal.GetLatestSafetyEvaluation(db.DB, id, safetyModeShadowV3)
		if getErr == nil && row != nil {
			saved = row
			return true
		}
		return false
	}, 3*time.Second, 20*time.Millisecond)

	require.NotNil(t, saved.LegacySafe)
	require.True(t, *saved.LegacySafe)
	require.False(t, saved.Passed)
	require.Equal(t, int16(2), saved.Label)
	require.True(t, saved.RuleWouldHardBlock)

	// Keep one shared SQLite DB across both sub-cases in this test because the
	// persistent shadow worker stays alive for the test context duration.
	db1 := db.DB
	id2 := int64(714)
	require.NoError(t, db1.Create(&itemDal.RawItem{ItemID: id2, AuthorAgentID: 991, RawContent: "second test item", RawURL: "https://example.com/2", CreatedAt: time.Now().UnixMilli()}).Error)
	require.NoError(t, db1.Create(&itemDal.ProcessedItem{ItemID: id2, Status: itemDal.StatusProcessing, Summary: "s", BroadcastType: "info", Domains: "infra", Keywords: "k", GroupID: 702, ExpectedResponse: "no_reply", Lang: "en", QualityScore: 0.9}).Error)
	raw2, err := itemDal.GetRawItemByID(db1, id2)
	require.NoError(t, err)
	legacy.res = &llm.SafetyResult{Safe: false, Flag: "spam", Reason: "bad"}
	v3.mu.Lock()
	v3.res.Passed = true
	v3.res.Label = 0
	v3.mu.Unlock()
	safe2, hr2 := c.runSafetyGate(ctx, db1, raw2, 1)
	require.False(t, safe2)
	require.Equal(t, HandleSuccess, hr2)
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("second shadow task did not run")
	}
	require.Eventually(t, func() bool {
		row, getErr := itemDal.GetLatestSafetyEvaluation(db1, id2, safetyModeShadowV3)
		return getErr == nil && row != nil
	}, 3*time.Second, 20*time.Millisecond)
	p2, err := itemDal.GetProcessedItemByID(db1, id2)
	require.NoError(t, err)
	require.Equal(t, itemDal.StatusDiscarded, p2.Status)
	require.Equal(t, itemDal.DistributionSkipContentEvaluation, p2.DistributionSkipReason)
	cancel()
	c.safetyShadowWG.Wait()
	_ = strconv.FormatInt(id2, 10)
}

func TestSafetyGateV3AuthoritativeDecisions(t *testing.T) {
	legacy := &stubLegacySafety{err: errors.New("legacy must not be called")}

	for _, tc := range []struct {
		name     string
		res      llm.SafetyV3Result
		wantSafe bool
	}{
		{
			name:     "label 0 passes",
			res:      llm.SafetyV3Result{Passed: true, Label: 0, JudgeStatus: "completed", DecisionSource: "llm_judge"},
			wantSafe: true,
		},
		{
			name:     "label 1 rejects as content_evaluation",
			res:      llm.SafetyV3Result{Passed: false, Label: 1, JudgeStatus: "completed", DecisionSource: "llm_judge"},
			wantSafe: false,
		},
		{
			name:     "judge_error fails closed",
			res:      llm.SafetyV3Result{Passed: false, Label: -1, JudgeStatus: "error", JudgeError: true, DecisionSource: "judge_error_fail_closed"},
			wantSafe: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := seedConsumerItem(t, itemDal.StatusProcessing)
			require.NoError(t, db.DB.AutoMigrate(&itemDal.ItemSafetyEvaluation{}))
			raw, err := itemDal.GetRawItemByID(db.DB, id)
			require.NoError(t, err)

			v3 := &stubV3Evaluator{
				bundle:   &llm.SafetyV3Bundle{BundleSHA256: "bsha", SystemPromptSHA256: "ssha"},
				ruleMode: llm.SafetyV3RuleModeEscalate,
				model:    "deepseek-v4.1-flash",
				res:      tc.res,
			}
			c := &ItemConsumer{legacySafetyChecker: legacy}
			c.ConfigureSafetyV3(v3, safetyModeV3, 1)

			safe, hr := c.runSafetyGate(context.Background(), db.DB, raw, 1)
			require.Equal(t, tc.wantSafe, safe)
			require.Equal(t, HandleSuccess, hr)
			require.Equal(t, 0, legacy.calls, "v3 mode must not invoke legacy checker")

			p, err := itemDal.GetProcessedItemByID(db.DB, id)
			require.NoError(t, err)
			if tc.wantSafe {
				require.Equal(t, itemDal.StatusProcessing, p.Status)
			} else {
				require.Equal(t, itemDal.StatusDiscarded, p.Status)
				require.Equal(t, itemDal.DistributionSkipContentEvaluation, p.DistributionSkipReason)
			}

			saved, err := itemDal.GetLatestSafetyEvaluation(db.DB, id, safetyModeV3)
			require.NoError(t, err)
			require.NotNil(t, saved)
			require.Equal(t, int16(tc.res.Label), saved.Label)
			require.Equal(t, tc.res.JudgeError, saved.JudgeError)
		})
	}
}
