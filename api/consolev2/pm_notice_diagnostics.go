package consolev2

import (
	"fmt"
	"strings"
)

const pmNoticeDetailsHeader = "X-EigenFlux-Pm-Notice-Details"

// Keep the receipt body compatible with older gateways. Only a valid PM
// unconfirmed row can be enriched, and no host text or IDs enter telemetry.
func addPMNoticeDetails(properties map[string]interface{}, event maintenanceEvent, detail string) {
	if event.Phase != "pm_owner_notice" || event.Component != "watch" ||
		event.Source != "codex" || event.Result != "unconfirmed" {
		return
	}
	fields := strings.Split(detail, ":")
	if len(fields) != 3 {
		return
	}
	stage, code, recheck := fields[0], fields[1], fields[2]
	if !maintenanceOneOf(stage, "pre_submit", "submit", "readback") || code == "" ||
		(commissionBridgeCode(code) != code && !maintenanceOneOf(code, "invalid_receipt", "turn_failed", "empty_final")) ||
		(recheck != "" && (stage != "readback" || !maintenanceOneOf(recheck, "delivered", "failed", "no_final", "inconclusive"))) {
		return
	}
	properties["reason_category"] = stage
	properties["error_code"] = code
	if recheck != "" {
		properties["pm_notice_recheck"] = recheck
	}
}

func validatePMNoticeDiagnostic(e maintenanceEvent) error {
	if e.Component != "watch" || e.Trigger != "auto" || e.Source != "codex" ||
		!maintenanceOneOf(e.Platform, "darwin", "windows", "linux") || !maintenanceValue.MatchString(e.FromVersion) ||
		e.Host != "" || e.Mode != "" || e.ToVersion != "" || e.RunningVersion != "" ||
		e.ReasonCategory != "" || e.DurationMS != 0 || !validPMNoticeDiagnostic(e.Result, e.ErrorCode) {
		return fmt.Errorf("invalid PM notice diagnostic")
	}
	return nil
}

func validPMNoticeDiagnostic(result, code string) bool {
	switch result {
	case "main_deferred":
		return code == "main_busy"
	case "kept_silent":
		return code == "recheck_unavailable" || code == "recheck_inconclusive"
	case "fallback_selected":
		return code == "main_unavailable" || code == "main_missed"
	case "fallback_unavailable":
		return code == "desktop_unavailable"
	case "summary_synced", "main_checkpointed", "fallback_queued", "desktop_checkpointed", "desktop_submitted":
		return code == ""
	case "fallback_stage_failed", "fallback_enqueue_failed":
		return code == "local_write_failed" || code == "queue_full" || code == "invalid_desktop_target"
	case "fallback_release_failed",
		"desktop_checkpoint_failed", "desktop_receipt_write_failed":
		return code == "local_write_failed"
	case "desktop_setup_blocked", "desktop_retry_pending", "desktop_submission_unknown":
		return maintenanceOneOf(code, "timeout", "cancelled", "permission_denied", "permission_required",
			"helper_missing", "unsupported_platform", "provider_failed", "setting_unavailable", "setup_required",
			"registration", "winrt_load", "notifier_create", "setting_read", "toast_xml", "toast_create",
			"toast_show", "service_name_unavailable")
	default:
		return false
	}
}
