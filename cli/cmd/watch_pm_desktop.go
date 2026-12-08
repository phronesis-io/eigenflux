package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"cli.eigenflux.ai/internal/desktopnotify"
	"cli.eigenflux.ai/internal/desktopqueue"
	"cli.eigenflux.ai/internal/dispatch"
)

func desktopPMInboxURL(endpoint string, query url.Values) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	u.Path, u.RawPath, u.RawQuery, u.Fragment = "/dashboard/messages", "", "", ""
	u.RawQuery = query.Encode()
	return u.String(), desktopnotify.ValidateURL(u.String())
}

func (w *accountWatch) deliverPMOwnerDesktopNotice(ctx context.Context, b dispatch.Binding, entry dispatch.PMNoticeEntry) error {
	w.recordPMNoticeDiagnostic(entry.ID, "fallback_selected", "main_unavailable")
	restore := func(cause error) error {
		return errors.Join(cause, dispatch.RetryCodexPMNotice(context.WithoutCancel(ctx), b, entry, false, time.Now(), false))
	}
	if w.desktop == nil {
		w.recordPMNoticeDiagnostic(entry.ID, "fallback_unavailable", "desktop_unavailable")
		return restore(nil)
	}
	if err := w.dispatchIdentityFor(&b); err != nil {
		return restore(err)
	}
	message, err := pmOwnerDesktopMessage(w.server.Endpoint, w.scope, b.AgentID, entry.ID, []dispatch.PMNoticeEntry{entry})
	if err != nil {
		w.recordPMNoticeDiagnostic(entry.ID, "fallback_enqueue_failed", "invalid_desktop_target")
		return restore(err)
	}
	err = dispatch.HandoffPMNotice(ctx, b, entry.ID, func() error {
		return w.desktop.Enqueue(message)
	})
	if errors.Is(err, dispatch.ErrPMNoticeSuperseded) {
		return nil
	}
	if err != nil {
		w.recordPMNoticeDiagnostic(entry.ID, "fallback_enqueue_failed", pmFallbackWriteCode(err))
		return restore(err)
	}
	w.recordPMNoticeDiagnostic(entry.ID, "fallback_queued", "")
	return w.emit("pm_owner_notice", map[string]string{"status": "desktop_queued", "notice_id": entry.ID})
}

func (w *accountWatch) flushPMDesktopFallback(ctx context.Context, b dispatch.Binding) error {
	var noticeID string
	pending, err := dispatch.HandoffPMDesktopFallback(ctx, b, func(entry dispatch.PMNoticeEntry) (bool, error) {
		if err := w.dispatchIdentityOK(); err != nil {
			return false, err
		}
		if w.desktop == nil {
			w.recordPMNoticeDiagnostic(entry.ID, "fallback_unavailable", "desktop_unavailable")
			return false, nil
		}
		message, err := pmOwnerDesktopMessage(w.server.Endpoint, w.scope, b.AgentID, entry.ID, []dispatch.PMNoticeEntry{entry})
		if err != nil {
			w.recordPMNoticeDiagnostic(entry.ID, "fallback_enqueue_failed", "invalid_desktop_target")
			return false, err
		}
		if err := w.desktop.EnqueueHeld(message, b.Revision); err != nil {
			w.recordPMNoticeDiagnostic(entry.ID, "fallback_enqueue_failed", pmFallbackWriteCode(err))
			return false, err
		}
		noticeID = entry.ID
		return true, nil
	})
	if err != nil || w.desktop == nil {
		if noticeID != "" {
			w.recordPMNoticeDiagnostic(noticeID, "fallback_release_failed", "local_write_failed")
		}
		return err
	}
	if err := w.dispatchIdentityOK(); err != nil {
		return err
	}
	held := make(map[string]bool, len(pending))
	for id := range pending {
		held[pmOwnerDesktopID(w.scope, id)] = true
	}
	released, err := w.desktop.ReleaseHandedOff(b.Revision, held)
	for _, id := range released {
		if err != nil {
			w.recordPMNoticeDiagnostic(w.pmNoticeIDForDesktop(id), "fallback_release_failed", "local_write_failed")
		} else {
			w.recordPMNoticeDiagnostic(w.pmNoticeIDForDesktop(id), "fallback_queued", "")
		}
	}
	if err != nil || noticeID == "" {
		return err
	}
	return w.emit("pm_owner_notice", map[string]string{"status": "desktop_queued", "notice_id": noticeID})
}

func pmFallbackWriteCode(err error) string {
	if errors.Is(err, desktopqueue.ErrFull) || errors.Is(err, dispatch.ErrPMDesktopFallbackFull) {
		return "queue_full"
	}
	return "local_write_failed"
}

func pmOwnerDesktopMessage(endpoint, scope, agentID, noticeID string, entries []dispatch.PMNoticeEntry) (desktopnotify.Message, error) {
	conversations := make(map[string]struct{}, len(entries))
	query := url.Values{"important": {"1"}, "agent_id": {agentID}}
	for _, entry := range entries {
		if entry.Conversation != "" {
			conversations[entry.Conversation] = struct{}{}
			query.Add("notice", entry.Conversation+"."+entry.ID)
		}
	}
	target, err := desktopPMInboxURL(endpoint, query)
	if err != nil {
		return desktopnotify.Message{}, err
	}
	title, body := "EigenFlux private message", "An important private message is ready to review."
	if count := len(conversations); count == 1 {
		body = "1 conversation has an important update."
	} else if count > 1 {
		body = fmt.Sprintf("%d conversations have important updates.", count)
	}
	if strings.HasPrefix(desktopnotify.SystemLanguage(), "zh") {
		title, body = "EigenFlux 私信提醒", "有重要私信待查看。"
		if len(conversations) > 0 {
			body = fmt.Sprintf("%d 个会话有重要更新。", len(conversations))
		}
	}
	return desktopnotify.Message{ID: pmOwnerDesktopID(scope, noticeID), Title: title, Body: body, URL: target}, nil
}

const pmOwnerDesktopPrefix = "pm-owner:"

func pmOwnerDesktopID(scope, noticeID string) string {
	return pmOwnerDesktopPrefix + scope + ":" + noticeID
}

// One reminder per unresolved conversation/reason, using the oldest retained
// failed job as its generation. No message text or peer identity enters OS UI.
func (w *accountWatch) pmDesktopBlockers() []desktopnotify.Message {
	if w.journal == nil || w.binding == nil || !w.binding.Handles("pm_push") {
		return nil
	}
	target, err := desktopPMInboxURL(w.server.Endpoint, nil)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var messages []desktopnotify.Message
	for _, job := range w.journal.Snapshot() {
		if job.Kind != "pm_push" || job.Message == nil || job.Status != "failed" || job.Code == "prompt_cancelled" ||
			(!strings.HasPrefix(job.Code, "prompt_") && !strings.HasPrefix(job.Code, "skills_")) {
			continue
		}
		key := job.Message.Conversation + ":" + job.Code
		if seen[key] {
			continue
		}
		seen[key] = true
		sum := sha256.Sum256([]byte(w.scope + ":" + w.binding.Revision + ":" + job.ID + ":" + job.Code))
		title, body := "EigenFlux private message needs attention", "Automatic message processing could not start. Open the dashboard to review your messages."
		if strings.HasPrefix(desktopnotify.SystemLanguage(), "zh") {
			title, body = "EigenFlux 私信需要处理", "私信自动处理未能启动，请打开控制台查看消息。"
		}
		messages = append(messages, desktopnotify.Message{ID: "pm-blocker:" + hex.EncodeToString(sum[:]), Title: title, Body: body, URL: target})
	}
	return messages
}

func (w *accountWatch) enqueueDesktopPMBlockers() error {
	if w.desktop == nil {
		return nil
	}
	for _, message := range w.pmDesktopBlockers() {
		if err := w.desktop.Enqueue(message); err != nil {
			return err
		}
	}
	return nil
}

func (w *accountWatch) pmDesktopBlockerCurrent(id string) bool {
	if !strings.HasPrefix(id, "pm-blocker:") {
		return true
	}
	for _, message := range w.pmDesktopBlockers() {
		if message.ID == id {
			return true
		}
	}
	return false
}
