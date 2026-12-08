package consolev2

import "strings"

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
