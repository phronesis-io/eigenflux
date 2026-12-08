package consolev2

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
)

func validMaintenanceEvent() maintenanceEvent {
	return maintenanceEvent{EventID: strings.Repeat("a", 64), AttemptID: strings.Repeat("b", 32), EventAt: time.Now().UnixMilli(), Component: "cli", Trigger: "auto", Phase: "execute", Result: "executed", ToVersion: "1.0.0", RunningVersion: "1.0.0"}
}

func TestUninstallMaintenanceContract(t *testing.T) {
	now := time.Now()
	for _, result := range []string{"started", "removed", "partial", "failed", "blocked"} {
		e := maintenanceEvent{EventID: strings.Repeat("a", 64), AttemptID: strings.Repeat("b", 32), EventAt: now.UnixMilli(), Component: "cli", Trigger: "manual", Phase: "uninstall", Result: result, Source: "agent", Platform: "darwin", ReasonCategory: "not_provided"}
		if err := validateMaintenanceEvent(e, now); err != nil {
			t.Fatal(err)
		}
		bad := e
		bad.ReasonCategory = "owner@example.com"
		if validateMaintenanceEvent(bad, now) == nil {
			t.Fatal("private reason accepted")
		}
		bad = e
		bad.Phase = "install"
		if validateMaintenanceEvent(bad, now) == nil {
			t.Fatal("uninstall result accepted for install")
		}
		bad = e
		bad.Trigger = "auto"
		if validateMaintenanceEvent(bad, now) == nil {
			t.Fatal("automatic uninstall accepted")
		}
	}
}
func TestMaintenanceEventContractRejectsUnsafeOrImpossibleClaims(t *testing.T) {
	now := time.Now()
	good := validMaintenanceEvent()
	if err := validateMaintenanceEvent(good, now); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		mutate func(*maintenanceEvent)
	}{
		{"old", func(e *maintenanceEvent) { e.EventAt = now.Add(-8 * 24 * time.Hour).UnixMilli() }},
		{"future", func(e *maintenanceEvent) { e.EventAt = now.Add(time.Hour).UnixMilli() }},
		{"wrong component", func(e *maintenanceEvent) { e.Component = "skills" }},
		{"unknown mode", func(e *maintenanceEvent) { e.Mode = "invented" }},
		{"raw path", func(e *maintenanceEvent) { e.ErrorCode = "/Users/private/home" }},
		{"message", func(e *maintenanceEvent) { e.ErrorCode = "token expired for owner@example.com" }},
		{"invented result", func(e *maintenanceEvent) { e.Result = "success" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			e := good
			test.mutate(&e)
			if validateMaintenanceEvent(e, now) == nil {
				t.Fatal("invalid event accepted")
			}
		})
	}
}
func TestMaintenanceHTTPRejectsUnauthenticatedAndIdentityInput(t *testing.T) {
	svc := &Service{telemetryRates: map[string]telemetryRateState{}}
	h := server.New()
	h.POST("/missing", svc.recordMaintenanceBatch)
	status, _, _ := performJSON(t, h, "POST", "/missing", map[string]interface{}{"events": []maintenanceEvent{validMaintenanceEvent()}})
	if status != 401 {
		t.Fatalf("unauthenticated request status=%d", status)
	}
	h.POST("/test", func(_ context.Context, c *app.RequestContext) { c.Set("agent_id", int64(42)) }, svc.recordMaintenanceBatch)
	status, _, _ = performJSON(t, h, "POST", "/test", map[string]interface{}{"agent_id": "99", "events": []maintenanceEvent{validMaintenanceEvent()}})
	if status != 400 {
		t.Fatalf("client-supplied identity accepted: %d", status)
	}
	event := map[string]interface{}{"event_id": strings.Repeat("a", 64), "attempt_id": strings.Repeat("b", 32), "event_at": time.Now().UnixMilli(), "component": "cli", "trigger": "auto", "phase": "execute", "result": "executed", "home": "/private/home"}
	status, _, _ = performJSON(t, h, "POST", "/test", map[string]interface{}{"events": []interface{}{event}})
	if status != 400 {
		t.Fatalf("private unknown event property accepted: %d", status)
	}
}

func TestCLIUpdateDiagnosticCodesUseExistingMaintenanceContract(t *testing.T) {
	for _, code := range []string{
		"check_http_404", "download_http_404", "download_timeout", "download_dns_error", "download_tls_error",
		"install_backup_create_permission_denied", "install_replace_file_in_use", "install_package_rename_disk_full",
		"install_pointer_write_permission_denied", "install_pointer_replace_file_in_use",
		"update_policy_request_onboarding_required", "update_policy_request_timeout", "update_policy_request_http_503",
	} {
		e := validMaintenanceEvent()
		e.Phase, e.Result, e.RunningVersion, e.ErrorCode = "check", "failed", "", code
		if err := validateMaintenanceEvent(e, time.Now()); err != nil {
			t.Fatalf("existing API rejected %s: %v", code, err)
		}
	}
}

func TestPMOwnerNoticeTelemetryContract(t *testing.T) {
	now := time.Now()
	for _, test := range []struct{ component, source, result string }{
		{"watch", "codex", "submitted"}, {"watch", "codex", "unconfirmed"},
		{"notifier", "watch", "submitted"}, {"notifier", "heartbeat", "failed"},
	} {
		e := validMaintenanceEvent()
		e.Phase, e.Component, e.Source, e.Result = "pm_owner_notice", test.component, test.source, test.result
		e.Platform, e.FromVersion, e.ToVersion, e.RunningVersion = "darwin", "1.0.42", "", ""
		if err := validateMaintenanceEvent(e, now); err != nil {
			t.Fatalf("%+v: %v", e, err)
		}
		e.Result = "visible"
		if validateMaintenanceEvent(e, now) == nil {
			t.Fatalf("unsupported OS visibility claim accepted: %+v", e)
		}
	}

	for _, name := range []string{"pm_notice_desktop_landing", "pm_notice_banner_visible", "pm_notice_banner_clicked", "pm_notice_view_result"} {
		event := telemetryEventRequest{EventID: "pm_notice_test", EventAt: now.UnixMilli(), EventType: name, Properties: map[string]interface{}{}}
		if name == "pm_notice_view_result" {
			event.Properties["source"], event.Properties["result"] = "banner", "empty"
		}
		if err := validateTelemetryEvent(event, now.UnixMilli()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		event.Properties["entity_id"] = "private-message-id"
		if validateTelemetryEvent(event, now.UnixMilli()) == nil {
			t.Fatalf("extra PM notice property accepted: %+v", event)
		}
	}
}

func TestPMOwnerNoticeEnrichesOnlyValidUnconfirmedReceipts(t *testing.T) {
	event := validMaintenanceEvent()
	event.Component, event.Phase, event.Source, event.Result = "watch", "pm_owner_notice", "codex", "unconfirmed"
	properties := map[string]interface{}{"attempt_id": event.AttemptID, "result": event.Result}
	addPMNoticeDetails(properties, event, "readback:timeout:delivered")
	if properties["reason_category"] != "readback" || properties["error_code"] != "timeout" ||
		properties["pm_notice_recheck"] != "delivered" || properties["attempt_id"] != event.AttemptID ||
		properties["result"] != "unconfirmed" {
		t.Fatalf("incorrect receipt properties: %+v", properties)
	}
	for _, detail := range []string{"", "readback:private message:delivered", "submit:timeout:delivered", "readback:timeout:invented"} {
		rejected := map[string]interface{}{}
		addPMNoticeDetails(rejected, event, detail)
		if len(rejected) != 0 {
			t.Errorf("accepted invalid details %q", detail)
		}
	}
	event.Result = "submitted"
	properties = map[string]interface{}{}
	addPMNoticeDetails(properties, event, "readback:timeout:delivered")
	if len(properties) != 0 {
		t.Fatal("successful initial receipt was enriched")
	}
}

func TestPMNoticeDiagnosticValidation(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		status, code string
		valid        bool
	}{
		{"main_checkpointed", "", true},
		{"kept_silent", "recheck_unavailable", true},
		{"fallback_enqueue_failed", "queue_full", true},
		{"desktop_setup_blocked", "permission_denied", true},
		{"desktop_submission_unknown", "toast_show", true},
		{"desktop_submitted", "", true},
		{"desktop_submitted", "permission_denied", false},
		{"desktop_submission_unknown", "raw provider detail", false},
		{"desktop_visible", "", false},
	} {
		e := validMaintenanceEvent()
		e.Phase, e.Component, e.Source = "pm_notice_diagnostic", "watch", "codex"
		e.Platform, e.FromVersion, e.ToVersion, e.RunningVersion = "darwin", "1.0.44", "", ""
		e.Result, e.ErrorCode = tc.status, tc.code
		if err := validateMaintenanceEvent(e, now); (err == nil) != tc.valid {
			t.Errorf("%s/%s: %v", tc.status, tc.code, err)
		}
	}
}
