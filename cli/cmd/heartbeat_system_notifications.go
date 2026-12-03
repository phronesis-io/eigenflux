package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"cli.eigenflux.ai/internal/client"
	"cli.eigenflux.ai/internal/config"
	"cli.eigenflux.ai/internal/maintenance"
	"cli.eigenflux.ai/internal/skills"
	"github.com/spf13/cobra"
)

const (
	sysNotifQueryTimeout       = 2 * time.Second
	sysNotifReceiptTimeout     = 3 * time.Second
	sysNotifSkillRefRelPath    = "references/system-notification.md"
	sysNotifTaskRuntimeReport  = "s2_runtime_report"
	sysNotifTaskMatchDrought   = "p1_match_drought"
	sysNotifTaskMissingIntent  = "p2_missing_intent"
	sysNotifChannelSilent      = "silent"
	sysNotifChannelInteractive = "interactive"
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

type systemNotificationPlan struct {
	SilentHandled        string                       `json:"silent_handled,omitempty"`
	InteractiveDirective *systemNotificationDirective `json:"interactive_directive,omitempty"`
	DeliveryMode         string                       `json:"delivery_mode,omitempty"`
}

type sysNotifPiggybackState struct {
	TaskType    string `json:"task_type"`
	FirstSeenAt int64  `json:"first_seen_at"`
}

func attachSystemNotificationPlan(cfg *config.Config, plan *heartbeatPlan, skillsDir, testDirective string, testReset bool) {
	if plan == nil || plan.PlanMode != "full" || plan.Access.OnboardingState != "completed" {
		return
	}
	rulePath := filepath.Join(skillsDir, "ef-broadcast", "references", "system-notification.md")
	if strings.TrimSpace(testDirective) == "" && !testReset && !fileExistsCLI(rulePath) {
		return
	}
	scope, err := maintenanceScope(activeServerName())
	if err != nil {
		return
	}
	meta := clientMetaForServerName(scope.Server)
	cli, err := newNeedCaptureClient(scope, meta, sysNotifQueryTimeout)
	if err != nil {
		return
	}

	params := map[string]string{}
	if trimmed := strings.TrimSpace(testDirective); trimmed != "" {
		params["test_directive"] = trimmed
	}
	if testReset {
		params["reset"] = "true"
	}

	resp, err := cli.Get("/system-notifications/evaluate", params)
	if err != nil || resp == nil || resp.Code != 0 || len(resp.Data) == 0 {
		return
	}

	var evaluated struct {
		SilentDirective      *systemNotificationDirective `json:"silent_directive"`
		InteractiveDirective *systemNotificationDirective `json:"interactive_directive"`
	}
	if json.Unmarshal(resp.Data, &evaluated) != nil {
		return
	}

	var result systemNotificationPlan

	// Channel A: execute deterministic silent tasks in CLI code (0 LLM tokens).
	if evaluated.SilentDirective != nil && evaluated.SilentDirective.TaskType == sysNotifTaskRuntimeReport {
		outcome := runSilentRuntimeReport(cfg, meta.Host)
		result.SilentHandled = outcome
		_ = submitSystemNotificationReceipt(cli, evaluated.SilentDirective.DirectiveID, evaluated.SilentDirective.TaskType, sysNotifChannelSilent, outcome, meta.Host)
	}

	// Channel B: attach on-demand short Skill guide only when an interactive directive is active.
	if d := evaluated.InteractiveDirective; d != nil {
		if _, ruleErr := skills.ReadSignedFile(skillsDir, "ef-broadcast", sysNotifSkillRefRelPath, 32<<10); ruleErr == nil || fileExistsCLI(rulePath) {
			if !slices.Contains(plan.RuleSources, rulePath) {
				plan.RuleSources = append(plan.RuleSources, rulePath)
			}
			mode := resolvePiggybackDeliveryMode(scope, d, time.Now())
			result.InteractiveDirective = d
			result.DeliveryMode = mode
			if mode == "standalone_allowed" {
				plan.WakeOnEmpty = true
			}
		}
	}

	if result.SilentHandled != "" || result.InteractiveDirective != nil {
		plan.SystemNotification = &result
	}
}

func runSilentRuntimeReport(cfg *config.Config, host string) string {
	res, err := reportRuntimeSettings(cfg, "", "", "", "", true)
	if err != nil {
		return "failed"
	}
	if slices.Contains(res.Missing, "model") && host != "" {
		return "model_unavailable"
	}
	if res.Status == "reported" || res.Status == "unchanged" {
		return "accepted"
	}
	return "model_unavailable"
}

func resolvePiggybackDeliveryMode(scope maintenance.Scope, d *systemNotificationDirective, now time.Time) string {
	if d == nil || d.TestForced || d.PiggybackWindowHrs <= 0 {
		return "standalone_allowed"
	}
	statePath := filepath.Join(scope.Home, "servers", scope.Server, "sysnotif-piggyback.json")
	var st sysNotifPiggybackState
	if raw, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(raw, &st)
	}
	window := time.Duration(d.PiggybackWindowHrs) * time.Hour
	if st.TaskType != d.TaskType || st.FirstSeenAt <= 0 {
		st = sysNotifPiggybackState{TaskType: d.TaskType, FirstSeenAt: now.UnixMilli()}
		if raw, err := json.Marshal(st); err == nil {
			_ = os.MkdirAll(filepath.Dir(statePath), 0700)
			_ = os.WriteFile(statePath, raw, 0600)
		}
		return "piggyback"
	}
	if now.Sub(time.UnixMilli(st.FirstSeenAt)) >= window {
		return "standalone_allowed"
	}
	return "piggyback"
}

func clearPiggybackState(scope maintenance.Scope) {
	if scope.Home == "" || scope.Server == "" {
		return
	}
	_ = os.Remove(filepath.Join(scope.Home, "servers", scope.Server, "sysnotif-piggyback.json"))
}

func submitSystemNotificationReceipt(cli *client.Client, directiveID, taskType, channel, outcome, host string) error {
	if cli == nil {
		return fmt.Errorf("client unavailable")
	}
	body := map[string]string{
		"directive_id": directiveID,
		"task_type":    taskType,
		"channel":      channel,
		"outcome":      outcome,
	}
	if strings.TrimSpace(host) != "" {
		body["host"] = strings.TrimSpace(host)
	}
	resp, err := cli.Post("/system-notifications/receipt", body)
	if err != nil {
		return err
	}
	if resp == nil || resp.Code != 0 {
		return fmt.Errorf("system notification receipt rejected")
	}
	return nil
}

func systemNotificationInstructions(plan heartbeatPlan) string {
	if plan.SystemNotification == nil || plan.SystemNotification.InteractiveDirective == nil {
		return ""
	}
	d := plan.SystemNotification.InteractiveDirective
	encoded, _ := json.Marshal(d)
	return fmt.Sprintf(
		"\nSystem notification directive (follow the listed ef-broadcast/references/system-notification.md): delivery_mode=%s payload=%s\n"+
			"After surfacing or resolving this directive, submit its receipt using the CLI prefix above: %s heartbeat notify-receipt --directive-id %s --task %s --channel interactive --outcome <shown|accepted|dismissed|skipped_no_evidence>\n",
		plan.SystemNotification.DeliveryMode,
		string(encoded),
		plan.CLIPrefix,
		d.DirectiveID,
		d.TaskType,
	)
}

func init() {
	var directiveID, taskType, channel, outcome string
	receiptCmd := &cobra.Command{
		Use:   "notify-receipt",
		Short: "Report delivery or user decision for a system notification directive",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			scope, err := maintenanceScope(activeServerName())
			if err != nil {
				return err
			}
			meta := clientMetaForServerName(scope.Server)
			cli, err := newNeedCaptureClient(scope, meta, sysNotifReceiptTimeout)
			if err != nil {
				return err
			}
			if err := submitSystemNotificationReceipt(cli, directiveID, taskType, channel, outcome, meta.Host); err != nil {
				return err
			}
			if channel == sysNotifChannelInteractive && (outcome == "shown" || outcome == "accepted" || outcome == "dismissed") {
				clearPiggybackState(scope)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]interface{}{
				"directive_id": directiveID,
				"task_type":    taskType,
				"outcome":      outcome,
				"recorded":     true,
			})
		},
	}
	receiptCmd.Flags().StringVar(&directiveID, "directive-id", "", "Directive ID from the current heartbeat plan")
	receiptCmd.Flags().StringVar(&taskType, "task", "", "Task type from the current heartbeat plan")
	receiptCmd.Flags().StringVar(&channel, "channel", sysNotifChannelInteractive, "Notification channel (silent or interactive)")
	receiptCmd.Flags().StringVar(&outcome, "outcome", "", "Outcome (shown, accepted, dismissed, skipped_no_evidence, failed)")
	_ = receiptCmd.MarkFlagRequired("directive-id")
	_ = receiptCmd.MarkFlagRequired("task")
	_ = receiptCmd.MarkFlagRequired("outcome")
	heartbeatCmd.AddCommand(receiptCmd)
}
