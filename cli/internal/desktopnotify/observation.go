package desktopnotify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"runtime"
	"strings"
	"time"

	"cli.eigenflux.ai/internal/maintenance"
)

// Observation records submission, never banner visibility or human attention.
// It excludes notification text, URLs, credentials and raw provider errors.
type Observation struct {
	PMOwnerNotice      bool                           `json:"pm_owner_notice,omitempty"`
	Watch              *maintenance.WatchNotification `json:"watch,omitempty"`
	DeviceID           string                         `json:"device_id,omitempty"`
	DeviceName         string                         `json:"device_name,omitempty"`
	EventID            string                         `json:"event_id,omitempty"`
	AgentID            string                         `json:"agent_id,omitempty"`
	Source             string                         `json:"source,omitempty"`
	Queued             bool                           `json:"queued,omitempty"`
	Rejected           bool                           `json:"rejected,omitempty"`
	RejectionCode      string                         `json:"rejection_code,omitempty"`
	CLIVersion         string                         `json:"cli_version,omitempty"`
	CLICommit          string                         `json:"cli_commit,omitempty"`
	At                 time.Time                      `json:"at"`
	Platform           string                         `json:"platform"`
	Action             string                         `json:"action"`
	Result             string                         `json:"result"`
	Visibility         string                         `json:"visibility"`
	NotificationIDHash string                         `json:"notification_id_hash,omitempty"`
	DurationMS         int64                          `json:"duration_ms"`
	Code               string                         `json:"code,omitempty"`
	Stage              string                         `json:"stage,omitempty"`
	HResult            string                         `json:"hresult,omitempty"`
}

func (n *Notifier) request(ctx context.Context, action string, message Message) error {
	start := time.Now()
	err := platformRequest(ctx, action, message)
	if n.observe != nil {
		n.observe(observeResult(action, message, err, start))
	}
	return err
}

func observeResult(action string, message Message, err error, start time.Time) Observation {
	a := map[string]string{"enable": "setup", "prepare": "setup", "check": "status", "show": "send"}[action]
	e := Observation{At: time.Now().UTC(), Platform: runtime.GOOS, Action: a, Result: "ready", Visibility: "unknown", DurationMS: time.Since(start).Milliseconds()}
	if action == "show" {
		e.Result = "submitted"
		e.PMOwnerNotice = strings.HasPrefix(message.ID, "pm-owner:")
		digest := sha256.Sum256([]byte(message.ID))
		e.NotificationIDHash = hex.EncodeToString(digest[:])
	}
	if err != nil {
		e.Result, e.Code, e.Stage, e.HResult = notificationFailure(err)
	}
	return e
}

// SubmissionFailureCode returns a fixed code for Watch routing diagnostics.
func SubmissionFailureCode(err error) string {
	_, code, stage, _ := notificationFailure(err)
	switch stage {
	case "registration", "winrt_load", "notifier_create", "setting_read", "toast_xml", "toast_create", "toast_show":
		return stage
	}
	return code
}

func notificationFailure(err error) (result, code, stage, hresult string) {
	result = "failed"
	switch {
	case errors.Is(err, ErrPendingFirstNotification):
		return "registered", "pending_first_notification", "", ""
	case errors.Is(err, ErrPermission):
		return "disabled", "permission_denied", "", ""
	case errors.Is(err, ErrPermissionRequired):
		code = "permission_required"
	case errors.Is(err, ErrHelperMissing):
		code = "helper_missing"
	case errors.Is(err, ErrUnsupported):
		code = "unsupported_platform"
	case errors.Is(err, context.DeadlineExceeded):
		code = "timeout"
	case errors.Is(err, context.Canceled):
		code = "cancelled"
	case errors.Is(err, errWindowsSettingUnavailable):
		code = "setting_unavailable"
	case errors.Is(err, errWindowsSetupRequired):
		code = "setup_required"
	default:
		code = "provider_failed"
		var helper *WindowsHelperError
		if errors.As(err, &helper) {
			stage, hresult = helper.Stage, helper.HResult
		}
	}
	return result, code, stage, hresult
}
