package consolev2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"eigenflux_server/pkg/config"
	"eigenflux_server/pkg/sysnotify"

	"github.com/cloudwego/hertz/pkg/app"
)

const (
	sysNotifChannelSilent      = "silent"
	sysNotifChannelInteractive = "interactive"

	sysNotifTaskRuntimeReport = "s2_runtime_report"
	sysNotifTaskMatchDrought  = "p1_match_drought"
	sysNotifTaskMissingIntent = "p2_missing_intent"

	sysNotifDroughtWindowDays = 3
	sysNotifEventType         = "system_notification"
	sysNotifPiggybackHours    = 48
)

var (
	sysNotifTestEmailRegex = regexp.MustCompile(`^xiduo[0-9]+@pgc\.eigenflux\.one$`)
	sysNotifDirectiveIDRe  = regexp.MustCompile(`^[A-Za-z0-9:._-]{4,128}$`)
)

type systemNotificationDirective struct {
	DirectiveID        string                 `json:"directive_id"`
	TaskType           string                 `json:"task_type"`
	Channel            string                 `json:"channel"`
	Priority           string                 `json:"priority"`
	PiggybackWindowHrs int                    `json:"piggyback_window_hours,omitempty"`
	TestForced         bool                   `json:"test_forced,omitempty"`
	Context            map[string]interface{} `json:"context,omitempty"`
}

type systemNotificationEvaluateResp struct {
	EvaluatedAt          int64                        `json:"evaluated_at"`
	SilentDirective      *systemNotificationDirective `json:"silent_directive,omitempty"`
	InteractiveDirective *systemNotificationDirective `json:"interactive_directive,omitempty"`
	TestAccount          bool                         `json:"test_account,omitempty"`
	ResetApplied         bool                         `json:"reset_applied,omitempty"`
}

type systemNotificationReceiptReq struct {
	DirectiveID string `json:"directive_id"`
	TaskType    string `json:"task_type"`
	Channel     string `json:"channel"`
	Outcome     string `json:"outcome"`
	Host        string `json:"host,omitempty"`
}

type systemNotificationAgentSnapshot struct {
	Email            string
	CLIVersion       string
	Model            string
	RuntimeName      string
	OfficialPMOptout bool
	ActiveIntents    []string
	HasNetworkGoal   bool
	Exposures3d      int64
	PosFeedback3d    int64
}

func (s *Service) isSystemNotificationTestAccount(email string) bool {
	normalized := strings.ToLower(strings.TrimSpace(email))
	if normalized == "" {
		return false
	}
	if sysNotifTestEmailRegex.MatchString(normalized) {
		return true
	}
	if len(s.testEmailPatterns) > 0 && config.EmailMatchesAnyPattern(normalized, s.testEmailPatterns) {
		return true
	}
	if raw := strings.TrimSpace(os.Getenv("SYSTEM_NOTIFICATION_TEST_EMAIL_PATTERNS")); raw != "" {
		parts := strings.Split(raw, ",")
		patterns := make([]string, 0, len(parts))
		for _, p := range parts {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				patterns = append(patterns, trimmed)
			}
		}
		if len(patterns) > 0 && config.EmailMatchesAnyPattern(normalized, patterns) {
			return true
		}
	}
	return false
}

func (s *Service) loadSystemNotificationSnapshot(ctx context.Context, agentIDValue int64, now time.Time) (*systemNotificationAgentSnapshot, error) {
	db := s.db.WithContext(ctx)
	var base struct {
		Email            string `gorm:"column:email"`
		CLIVersion       string `gorm:"column:cli_version"`
		Model            string `gorm:"column:model"`
		RuntimeName      string `gorm:"column:runtime_name"`
		OfficialPMOptout bool   `gorm:"column:official_pm_optout"`
	}
	if err := db.Raw(`SELECT
			COALESCE(a.email, '') AS email,
			COALESCE(st.cli_version, '') AS cli_version,
			COALESCE(st.model, '') AS model,
			COALESCE(st.runtime_name, '') AS runtime_name,
			COALESCE(st.official_pm_optout, false) AS official_pm_optout
		FROM agents a
		LEFT JOIN agent_settings st ON st.agent_id = a.agent_id
		WHERE a.agent_id = ?`, agentIDValue).Scan(&base).Error; err != nil {
		return nil, err
	}

	var intentRows []struct {
		WatchFor string `gorm:"column:watch_for"`
	}
	if err := db.Raw(`SELECT COALESCE(watch_for, '') AS watch_for
		FROM agent_intent_actions
		WHERE agent_id = ? AND status = 'active'
		ORDER BY priority ASC, intent_id ASC
		LIMIT 5`, agentIDValue).Scan(&intentRows).Error; err != nil {
		return nil, err
	}
	intents := make([]string, 0, len(intentRows))
	for _, row := range intentRows {
		text := strings.TrimSpace(row.WatchFor)
		if runes := []rune(text); len(runes) > 120 {
			text = string(runes[:120])
		}
		if text != "" {
			intents = append(intents, text)
		}
	}

	var goalCount int64
	if err := db.Raw(`SELECT count(*) FROM agent_network_goals WHERE agent_id = ? AND status = 'active'`, agentIDValue).Scan(&goalCount).Error; err != nil {
		return nil, err
	}

	since3d := now.Add(-sysNotifDroughtWindowDays * 24 * time.Hour).UnixMilli()
	var exp3d int64
	if err := db.Raw(`SELECT count(*) FROM agent_feed_exposures WHERE agent_id = ? AND last_seen_at >= ?`, agentIDValue, since3d).Scan(&exp3d).Error; err != nil {
		return nil, err
	}

	var posFb3d int64
	if err := db.Raw(`SELECT count(*) FROM feedback_logs WHERE agent_id = ? AND created_at >= ? AND score >= 1`, agentIDValue, since3d).Scan(&posFb3d).Error; err != nil {
		return nil, err
	}

	return &systemNotificationAgentSnapshot{
		Email:            base.Email,
		CLIVersion:       base.CLIVersion,
		Model:            strings.TrimSpace(base.Model),
		RuntimeName:      strings.TrimSpace(base.RuntimeName),
		OfficialPMOptout: base.OfficialPMOptout,
		ActiveIntents:    intents,
		HasNetworkGoal:   goalCount > 0,
		Exposures3d:      exp3d,
		PosFeedback3d:    posFb3d,
	}, nil
}

func directiveIDFor(taskType string, agentIDValue int64, now time.Time, testForced bool) string {
	id := fmt.Sprintf("%s:%d:%s", taskType, agentIDValue, now.UTC().Format("20060102"))
	if testForced {
		return id + ":test"
	}
	return id
}

func (s *Service) evaluateSystemNotifications(ctx context.Context, c *app.RequestContext) {
	agentIDValue, ok := agentID(c)
	if !ok || agentIDValue <= 0 {
		fail(c, http.StatusUnauthorized, "AGENT_REQUIRED", "Agent authentication is required", nil)
		return
	}
	now := time.Now()
	snap, err := s.loadSystemNotificationSnapshot(ctx, agentIDValue, now)
	if err != nil {
		fail(c, http.StatusInternalServerError, "SYSTEM_NOTIFICATION_EVAL_FAILED", "could not evaluate system notifications", nil)
		return
	}

	isTest := s.isSystemNotificationTestAccount(snap.Email)
	resetApplied := false
	testDirective := ""
	if isTest {
		if strings.EqualFold(strings.TrimSpace(string(c.Query("reset"))), "true") {
			_ = sysnotify.ClearAgentState(ctx, s.redisClient, agentIDValue, []string{
				sysNotifTaskMatchDrought,
				sysNotifTaskMissingIntent,
			})
			resetApplied = true
		}
		testDirective = strings.TrimSpace(string(c.Query("test_directive")))
	}

	resp := systemNotificationEvaluateResp{
		EvaluatedAt:  now.UnixMilli(),
		TestAccount:  isTest,
		ResetApplied: resetApplied,
	}

	// Test override path (strictly gated to verified test accounts).
	if isTest && testDirective != "" {
		switch testDirective {
		case sysNotifTaskRuntimeReport:
			missing := missingRuntimeFields(snap)
			if len(missing) == 0 {
				missing = []string{"model"}
			}
			resp.SilentDirective = &systemNotificationDirective{
				DirectiveID: directiveIDFor(sysNotifTaskRuntimeReport, agentIDValue, now, true),
				TaskType:    sysNotifTaskRuntimeReport,
				Channel:     sysNotifChannelSilent,
				Priority:    "S2",
				TestForced:  true,
				Context:     map[string]interface{}{"missing_fields": missing},
			}
		case sysNotifTaskMatchDrought:
			resp.InteractiveDirective = &systemNotificationDirective{
				DirectiveID:        directiveIDFor(sysNotifTaskMatchDrought, agentIDValue, now, true),
				TaskType:           sysNotifTaskMatchDrought,
				Channel:            sysNotifChannelInteractive,
				Priority:           "P1",
				PiggybackWindowHrs: 0,
				TestForced:         true,
				Context: map[string]interface{}{
					"drought_days":        sysNotifDroughtWindowDays,
					"active_intent_count": len(snap.ActiveIntents),
					"current_intents":     snap.ActiveIntents,
				},
			}
		case sysNotifTaskMissingIntent:
			resp.InteractiveDirective = &systemNotificationDirective{
				DirectiveID:        directiveIDFor(sysNotifTaskMissingIntent, agentIDValue, now, true),
				TaskType:           sysNotifTaskMissingIntent,
				Channel:            sysNotifChannelInteractive,
				Priority:           "P2",
				PiggybackWindowHrs: 0,
				TestForced:         true,
				Context: map[string]interface{}{
					"active_intent_count": 0,
					"has_network_goal":    snap.HasNetworkGoal,
				},
			}
		default:
			fail(c, http.StatusBadRequest, "INVALID_TEST_DIRECTIVE", "unknown test_directive", nil)
			return
		}
		s.recordSystemNotificationTriggered(ctx, agentIDValue, resp.SilentDirective, now)
		s.recordSystemNotificationTriggered(ctx, agentIDValue, resp.InteractiveDirective, now)
		reply(c, http.StatusOK, resp)
		return
	}

	// Channel A: Silent maintenance (<= 1/day) — S2 runtime metadata backfill.
	if missing := missingRuntimeFields(snap); len(missing) > 0 {
		silentOK, _ := sysnotify.HasSilentBudget(ctx, s.redisClient, agentIDValue)
		modelUnavailable, _ := sysnotify.IsKeyActive(ctx, s.redisClient, sysnotify.ModelUnavailableKey(agentIDValue))
		onlyModelMissing := len(missing) == 1 && missing[0] == "model"
		if silentOK && !(onlyModelMissing && modelUnavailable) {
			resp.SilentDirective = &systemNotificationDirective{
				DirectiveID: directiveIDFor(sysNotifTaskRuntimeReport, agentIDValue, now, false),
				TaskType:    sysNotifTaskRuntimeReport,
				Channel:     sysNotifChannelSilent,
				Priority:    "S2",
				Context:     map[string]interface{}{"missing_fields": missing},
			}
		}
	}

	// Channel B: Interactive human-facing (<= 1/week, shared global budget).
	if !snap.OfficialPMOptout {
		humanOK, _ := sysnotify.HasHumanBudget(ctx, s.redisClient, agentIDValue)
		if humanOK {
			// P1: Active Feed puller over last 3 days with zero positive matches (score >= 1).
			if snap.Exposures3d > 0 && snap.PosFeedback3d == 0 {
				dismissed, _ := sysnotify.IsKeyActive(ctx, s.redisClient, sysnotify.DismissedKey(sysNotifTaskMatchDrought, agentIDValue))
				if !dismissed {
					resp.InteractiveDirective = &systemNotificationDirective{
						DirectiveID:        directiveIDFor(sysNotifTaskMatchDrought, agentIDValue, now, false),
						TaskType:           sysNotifTaskMatchDrought,
						Channel:            sysNotifChannelInteractive,
						Priority:           "P1",
						PiggybackWindowHrs: sysNotifPiggybackHours,
						Context: map[string]interface{}{
							"drought_days":        sysNotifDroughtWindowDays,
							"active_intent_count": len(snap.ActiveIntents),
							"current_intents":     snap.ActiveIntents,
						},
					}
				}
			}
			// P2: Completed agent with zero active intents.
			if resp.InteractiveDirective == nil && len(snap.ActiveIntents) == 0 {
				dismissed, _ := sysnotify.IsKeyActive(ctx, s.redisClient, sysnotify.DismissedKey(sysNotifTaskMissingIntent, agentIDValue))
				if !dismissed {
					resp.InteractiveDirective = &systemNotificationDirective{
						DirectiveID:        directiveIDFor(sysNotifTaskMissingIntent, agentIDValue, now, false),
						TaskType:           sysNotifTaskMissingIntent,
						Channel:            sysNotifChannelInteractive,
						Priority:           "P2",
						PiggybackWindowHrs: sysNotifPiggybackHours,
						Context: map[string]interface{}{
							"active_intent_count": 0,
							"has_network_goal":    snap.HasNetworkGoal,
						},
					}
				}
			}
		}
	}

	s.recordSystemNotificationTriggered(ctx, agentIDValue, resp.SilentDirective, now)
	s.recordSystemNotificationTriggered(ctx, agentIDValue, resp.InteractiveDirective, now)
	reply(c, http.StatusOK, resp)
}

func missingRuntimeFields(snap *systemNotificationAgentSnapshot) []string {
	var missing []string
	if snap.Model == "" {
		missing = append(missing, "model")
	}
	if snap.RuntimeName == "" {
		missing = append(missing, "runtime_name")
	}
	return missing
}

func (s *Service) recordSystemNotificationReceipt(ctx context.Context, c *app.RequestContext) {
	agentIDValue, ok := agentID(c)
	if !ok || agentIDValue <= 0 {
		fail(c, http.StatusUnauthorized, "AGENT_REQUIRED", "Agent authentication is required", nil)
		return
	}
	var req systemNotificationReceiptReq
	if decodeBody(c, &req) != nil {
		fail(c, http.StatusBadRequest, "INVALID_RECEIPT", "invalid system notification receipt payload", nil)
		return
	}
	req.DirectiveID = strings.TrimSpace(req.DirectiveID)
	req.TaskType = strings.TrimSpace(req.TaskType)
	req.Channel = strings.TrimSpace(req.Channel)
	req.Outcome = strings.TrimSpace(req.Outcome)
	req.Host = strings.TrimSpace(req.Host)

	if !sysNotifDirectiveIDRe.MatchString(req.DirectiveID) ||
		!maintenanceOneOf(req.TaskType, sysNotifTaskRuntimeReport, sysNotifTaskMatchDrought, sysNotifTaskMissingIntent) ||
		!maintenanceOneOf(req.Channel, sysNotifChannelSilent, sysNotifChannelInteractive) ||
		!maintenanceOneOf(req.Outcome, "delivered", "shown", "accepted", "dismissed", "skipped_no_evidence", "model_unavailable", "failed") ||
		len(req.Host) > 64 {
		fail(c, http.StatusBadRequest, "INVALID_RECEIPT", "invalid system notification receipt fields", nil)
		return
	}

	now := time.Now()
	// Apply cooldown & shared weekly budget state transitions.
	switch req.Channel {
	case sysNotifChannelSilent:
		if maintenanceOneOf(req.Outcome, "delivered", "accepted", "model_unavailable") {
			_ = sysnotify.ConsumeSilentBudget(ctx, s.redisClient, agentIDValue, req.TaskType, sysnotify.SilentCooldownTTL)
		}
		if req.Outcome == "model_unavailable" {
			_ = sysnotify.SetCooldown(ctx, s.redisClient, sysnotify.ModelUnavailableKey(agentIDValue), req.Host, sysnotify.ModelUnavailableTTL)
		}
	case sysNotifChannelInteractive:
		if maintenanceOneOf(req.Outcome, "shown", "accepted", "dismissed") {
			_, _ = sysnotify.ConsumeHumanBudget(ctx, s.redisClient, agentIDValue, "sysnotif:"+req.TaskType, sysnotify.HumanBudgetTTL)
		}
		if req.Outcome == "dismissed" {
			ttl := sysnotify.MatchDroughtDismissTTL
			if req.TaskType == sysNotifTaskMissingIntent {
				ttl = sysnotify.MissingIntentDismissTTL
			}
			_ = sysnotify.SetCooldown(ctx, s.redisClient, sysnotify.DismissedKey(req.TaskType, agentIDValue), "dismissed", ttl)
		}
	}

	if err := s.insertSystemNotificationTelemetry(ctx, agentIDValue, req.DirectiveID, req.TaskType, req.Channel, req.Outcome, req.Host, now); err != nil {
		fail(c, http.StatusInternalServerError, "RECEIPT_WRITE_FAILED", "could not persist system notification receipt", nil)
		return
	}

	reply(c, http.StatusAccepted, map[string]interface{}{
		"directive_id": req.DirectiveID,
		"outcome":      req.Outcome,
		"recorded":     true,
	})
}

func (s *Service) recordSystemNotificationTriggered(ctx context.Context, agentIDValue int64, d *systemNotificationDirective, now time.Time) {
	if d == nil {
		return
	}
	_ = s.insertSystemNotificationTelemetry(ctx, agentIDValue, d.DirectiveID, d.TaskType, d.Channel, "triggered", "", now)
}

func (s *Service) insertSystemNotificationTelemetry(ctx context.Context, agentIDValue int64, directiveID, taskType, channel, outcome, host string, now time.Time) error {
	if s.db == nil {
		return nil
	}
	props := map[string]interface{}{
		"directive_id": directiveID,
		"task_type":    taskType,
		"channel":      channel,
		"outcome":      outcome,
	}
	if host != "" {
		props["host"] = host
	}
	propsJSON, err := json.Marshal(props)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s", agentIDValue, directiveID, outcome)))
	eventID := "sysnotif:" + hex.EncodeToString(sum[:])
	nowMs := now.UnixMilli()
	expiresMs := now.Add(30 * 24 * time.Hour).UnixMilli()
	return s.db.WithContext(ctx).Exec(`INSERT INTO telemetry_events_v2
		(event_id, agent_id, install_session_id, console_session_id, event_type, properties, event_at, created_at, expires_at)
		VALUES (?, ?, NULL, NULL, ?, ?, ?, ?, ?)
		ON CONFLICT (event_id) DO NOTHING`,
		eventID, agentIDValue, sysNotifEventType, string(propsJSON), nowMs, nowMs, expiresMs).Error
}
