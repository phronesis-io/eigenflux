package cmd

import (
	"encoding/hex"
	"runtime"
	"strconv"
	"strings"

	"cli.eigenflux.ai/internal/maintenance"
)

func (w *accountWatch) recordPMNoticeDiagnostic(noticeID, result, code string) {
	if noticeID == "" {
		return
	}
	event := maintenance.NewEvent(noticeID, "watch", "auto", "pm_notice_diagnostic", result+":"+code)
	event.Result = result
	event.Source, event.Platform, event.FromVersion, event.ErrorCode = "codex", runtime.GOOS, version, code
	if maintenance.Validate(event) != nil {
		return
	}
	if err := maintenance.Record(w.maintenanceScope(), event); err != nil && w.emit != nil {
		w.emitWatchNotificationTelemetryFailure()
	}
	if w.emit != nil {
		_ = w.emit(event.Phase, map[string]string{
			"notice_id": noticeID, "status": result, "code": code,
			"event_at": strconv.FormatInt(event.EventAt, 10),
		})
	}
}

func (w *accountWatch) pmNoticeIDForDesktop(id string) string {
	noticeID, ok := strings.CutPrefix(id, pmOwnerDesktopID(w.scope, ""))
	if !ok || len(noticeID) != 64 {
		return ""
	}
	if _, err := hex.DecodeString(noticeID); err != nil {
		return ""
	}
	return noticeID
}
