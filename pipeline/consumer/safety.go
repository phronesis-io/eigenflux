package consumer

import (
	"context"
	stdjson "encoding/json"
	"strconv"
	"sync"
	"time"

	"eigenflux_server/pipeline/llm"
	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/logger"
	"eigenflux_server/pkg/metrics"
	itemDal "eigenflux_server/rpc/item/dal"
	"gorm.io/gorm"
)

const (
	safetyModeLegacy   = "legacy"
	safetyModeShadowV3 = "shadow_v3"
	safetyModeV3       = "v3"
	safetyShadowQueue  = 256
)

type safetyShadowTask struct {
	itemID      int64
	rawContent  string
	legacySafe  bool
	legacyFlag  string
	legacyError bool
}

// LegacySafetyChecker abstracts legacy safety check calls for unit tests.
type LegacySafetyChecker interface {
	CheckSafety(ctx context.Context, rawContent, rawNotes string) (*llm.SafetyResult, error)
}

// SafetyV3Evaluator abstracts V3 monitor evaluation for unit tests.
type SafetyV3Evaluator interface {
	Evaluate(ctx context.Context, content string) llm.SafetyV3Result
	Bundle() *llm.SafetyV3Bundle
	RuleMode() string
	Model() string
}

// ConfigureSafetyV3 attaches the V3 monitor and mode settings to ItemConsumer.
func (c *ItemConsumer) ConfigureSafetyV3(monitor SafetyV3Evaluator, mode string, shadowWorkers int) {
	if mode == "" {
		mode = safetyModeLegacy
	}
	if shadowWorkers < 1 {
		shadowWorkers = 4
	}
	c.safetyMode = mode
	c.safetyV3Monitor = monitor
	c.safetyShadowWorkers = shadowWorkers
	if mode == safetyModeShadowV3 && monitor != nil && c.safetyShadowCh == nil {
		c.safetyShadowCh = make(chan safetyShadowTask, safetyShadowQueue)
	}
	if monitor != nil && monitor.Bundle() != nil {
		metrics.SafetyModeInfo.Reset()
		metrics.SafetyModeInfo.WithLabelValues(mode, monitor.RuleMode(), monitor.Bundle().BundleSHA256).Set(1)
	}
}

func (c *ItemConsumer) startSafetyShadowWorkers(ctx context.Context) {
	if c.safetyMode != safetyModeShadowV3 || c.safetyV3Monitor == nil || c.safetyShadowCh == nil {
		return
	}
	c.safetyShadowOnce.Do(func() {
		workers := c.safetyShadowWorkers
		if workers < 1 {
			workers = 4
		}
		for i := 0; i < workers; i++ {
			c.safetyShadowWG.Add(1)
			go func() {
				defer c.safetyShadowWG.Done()
				for {
					select {
					case <-ctx.Done():
						return
					case task, ok := <-c.safetyShadowCh:
						if !ok {
							return
						}
						targetDB := c.safetyShadowDB
						if targetDB == nil {
							targetDB = db.DB
						}
						c.runShadowTask(ctx, targetDB, task)
					}
				}
			}()
		}
	})
}

func (c *ItemConsumer) runSafetyGate(ctx context.Context, itemDB *gorm.DB, raw *itemDal.RawItem, maxRetries int) (safe bool, result HandleResult) {
	if c.safetyMode == safetyModeV3 {
		return c.runV3SafetyGate(ctx, itemDB, raw)
	}

	legacySafe, legacyFlag, legacyErr, hr := c.runLegacySafetyGate(ctx, itemDB, raw, maxRetries)
	if c.safetyMode == safetyModeShadowV3 && c.safetyV3Monitor != nil && hr != HandleRetry {
		c.startSafetyShadowWorkers(ctx)
		task := safetyShadowTask{
			itemID:      raw.ItemID,
			rawContent:  raw.RawContent,
			legacySafe:  legacySafe,
			legacyFlag:  legacyFlag,
			legacyError: legacyErr,
		}
		select {
		case c.safetyShadowCh <- task:
		default:
			metrics.SafetyEvaluationsTotal.WithLabelValues(safetyModeShadowV3, c.safetyV3Monitor.RuleMode(), "shadow_dropped").Inc()
			logger.Default().Warn("ItemConsumer safety shadow queue full, dropping shadow evaluation", "itemID", raw.ItemID)
		}
	}
	if hr != HandleSuccess {
		return false, hr
	}
	return legacySafe, HandleSuccess
}

func (c *ItemConsumer) runLegacySafetyGate(ctx context.Context, itemDB *gorm.DB, raw *itemDal.RawItem, maxRetries int) (safe bool, flag string, hadErr bool, hr HandleResult) {
	var checker LegacySafetyChecker = c.legacySafetyChecker
	if checker == nil && c.safetyClient != nil {
		checker = c.safetyClient
	}
	if checker == nil {
		logger.Default().Error("ItemConsumer legacy safety checker not configured", "itemID", raw.ItemID)
		if statusErr := itemDal.MarkItemDistributionSkipped(itemDB, raw.ItemID, itemDal.DistributionSkipContentEvaluation, nil); statusErr != nil {
			logger.Default().Error("failed to update discard status after missing safety checker", "itemID", raw.ItemID, "err", statusErr)
			return false, "", true, HandleRetry
		}
		return false, "", true, HandleSuccess
	}

	var safetyResult *llm.SafetyResult
	var err error
	for attempt := 1; attempt <= maxRetries; attempt++ {
		safetyResult, err = checker.CheckSafety(ctx, raw.RawContent, raw.RawNotes)
		if err == nil {
			break
		}
		logger.Default().Warn("ItemConsumer safety check attempt failed", "attempt", attempt, "maxRetries", maxRetries, "itemID", raw.ItemID, "err", err)
		if !waitMessageRetry(ctx, time.Duration(attempt)*time.Second) {
			return false, "", true, HandleRetry
		}
	}
	if err != nil {
		logger.Default().Error("ItemConsumer safety check all retries failed, discarding in strict mode", "itemID", raw.ItemID, "err", err)
		if statusErr := itemDal.MarkItemDistributionSkipped(itemDB, raw.ItemID, itemDal.DistributionSkipContentEvaluation, nil); statusErr != nil {
			logger.Default().Error("failed to update discard status after safety check error", "itemID", raw.ItemID, "err", statusErr)
			return false, "", true, HandleRetry
		}
		return false, "", true, HandleSuccess
	}
	if !safetyResult.Safe {
		logger.Default().Info("item flagged by safety check", "itemID", raw.ItemID, "flag", safetyResult.Flag, "reason", safetyResult.Reason)
		if err := itemDal.MarkItemDistributionSkipped(itemDB, raw.ItemID, itemDal.DistributionSkipContentEvaluation, nil); err != nil {
			logger.Default().Error("failed to update discard status", "itemID", raw.ItemID, "err", err)
			return false, safetyResult.Flag, false, HandleRetry
		}
		return false, safetyResult.Flag, false, HandleSuccess
	}
	return true, safetyResult.Flag, false, HandleSuccess
}

func (c *ItemConsumer) runV3SafetyGate(ctx context.Context, itemDB *gorm.DB, raw *itemDal.RawItem) (safe bool, hr HandleResult) {
	if c.safetyV3Monitor == nil {
		logger.Default().Error("ItemConsumer V3 safety monitor not configured in v3 mode, failing closed", "itemID", raw.ItemID)
		metrics.SafetyEvaluationsTotal.WithLabelValues(safetyModeV3, "unknown", "judge_error").Inc()
		if err := itemDal.MarkItemDistributionSkipped(itemDB, raw.ItemID, itemDal.DistributionSkipContentEvaluation, nil); err != nil {
			logger.Default().Error("failed to update discard status when safety v3 monitor missing", "itemID", raw.ItemID, "err", err)
			return false, HandleRetry
		}
		return false, HandleSuccess
	}

	res := c.safetyV3Monitor.Evaluate(ctx, raw.RawContent)
	recordV3Metrics(safetyModeV3, c.safetyV3Monitor.RuleMode(), res)
	if saveErr := persistSafetyV3Evaluation(itemDB, raw.ItemID, safetyModeV3, c.safetyV3Monitor, res, nil, "", false); saveErr != nil {
		logger.Default().Warn("ItemConsumer failed to persist V3 safety evaluation", "itemID", raw.ItemID, "err", saveErr)
	}

	if !res.Passed {
		logger.Default().Info("item rejected by safety v3 monitor",
			"itemID", raw.ItemID,
			"label", res.Label,
			"judgeError", res.JudgeError,
			"hardBlocked", res.HardBlocked,
			"decisionSource", res.DecisionSource,
			"reason", res.Reasoning,
		)
		if err := itemDal.MarkItemDistributionSkipped(itemDB, raw.ItemID, itemDal.DistributionSkipContentEvaluation, nil); err != nil {
			logger.Default().Error("failed to update discard status after safety v3 reject", "itemID", raw.ItemID, "err", err)
			return false, HandleRetry
		}
		return false, HandleSuccess
	}
	return true, HandleSuccess
}

func (c *ItemConsumer) runShadowTask(ctx context.Context, rootDB *gorm.DB, task safetyShadowTask) {
	if c.safetyV3Monitor == nil {
		return
	}
	evalCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()

	res := c.safetyV3Monitor.Evaluate(evalCtx, task.rawContent)
	recordV3Metrics(safetyModeShadowV3, c.safetyV3Monitor.RuleMode(), res)

	if res.JudgeError {
		if task.legacySafe {
			metrics.SafetyShadowDisagreementsTotal.WithLabelValues("v3_error_legacy_pass").Inc()
		} else {
			metrics.SafetyShadowDisagreementsTotal.WithLabelValues("v3_error_legacy_block").Inc()
		}
	} else if task.legacySafe && !res.Passed {
		metrics.SafetyShadowDisagreementsTotal.WithLabelValues("v3_block_legacy_pass").Inc()
	} else if !task.legacySafe && res.Passed {
		metrics.SafetyShadowDisagreementsTotal.WithLabelValues("v3_pass_legacy_block").Inc()
	}

	if rootDB == nil {
		return
	}
	itemDB := rootDB.WithContext(evalCtx)
	legacySafe := task.legacySafe
	if err := persistSafetyV3Evaluation(itemDB, task.itemID, safetyModeShadowV3, c.safetyV3Monitor, res, &legacySafe, task.legacyFlag, task.legacyError); err != nil {
		logger.Default().Warn("ItemConsumer failed to persist shadow V3 safety evaluation", "itemID", task.itemID, "err", err)
	}
}

func recordV3Metrics(mode, ruleMode string, res llm.SafetyV3Result) {
	outcome := "passed"
	switch {
	case res.HardBlocked:
		outcome = "blocked_rule"
	case res.JudgeError || res.Label == -1:
		outcome = "judge_error"
	case !res.Passed && res.Label == 1:
		outcome = "blocked_label_1"
	case !res.Passed:
		outcome = "blocked_label_2"
	}
	metrics.SafetyEvaluationsTotal.WithLabelValues(mode, ruleMode, outcome).Inc()

	enforced := strconv.FormatBool(ruleMode == llm.SafetyV3RuleModeEnforce)
	for _, d := range res.Decisions {
		metrics.SafetyRuleHitsTotal.WithLabelValues(d.RuleID, d.Action, enforced).Inc()
	}
}

func persistSafetyV3Evaluation(
	itemDB *gorm.DB,
	itemID int64,
	mode string,
	monitor SafetyV3Evaluator,
	res llm.SafetyV3Result,
	legacySafe *bool,
	legacyFlag string,
	legacyErr bool,
) error {
	if itemDB == nil {
		return nil
	}
	decisionsJSON, err := stdjson.Marshal(res.Decisions)
	if err != nil {
		decisionsJSON = []byte("[]")
	}
	evidenceJSON, err := stdjson.Marshal(res.UnsafeEvidence)
	if err != nil {
		evidenceJSON = []byte("[]")
	}
	var bundleSHA, systemSHA string
	if b := monitor.Bundle(); b != nil {
		bundleSHA = b.BundleSHA256
		systemSHA = b.SystemPromptSHA256
	}
	row := &itemDal.ItemSafetyEvaluation{
		ItemID:             itemID,
		Mode:               mode,
		RuleMode:           monitor.RuleMode(),
		ProtocolVersion:    llm.SafetyV3ProtocolVersion,
		BundleSHA256:       bundleSHA,
		SystemPromptSHA256: systemSHA,
		Model:              monitor.Model(),
		InputSHA256:        res.InputSHA256,
		CleanedSHA256:      res.CleanedSHA256,
		LegacySafe:         legacySafe,
		LegacyFlag:         legacyFlag,
		LegacyError:        legacyErr,
		Passed:             res.Passed,
		Label:              int16(res.Label),
		JudgeStatus:        res.JudgeStatus,
		JudgeError:         res.JudgeError,
		DecisionSource:     res.DecisionSource,
		HardBlocked:        res.HardBlocked,
		RuleWouldHardBlock: res.RuleWouldHardBlock,
		RuleDecisions:      string(decisionsJSON),
		Reasoning:          res.Reasoning,
		UnsafeEvidence:     string(evidenceJSON),
		RawResponse:        res.RawResponse,
		LatencyMS:          int(res.Latency.Milliseconds()),
	}
	return itemDal.SaveSafetyEvaluation(itemDB, row)
}

var _ = (*sync.WaitGroup)(nil)
