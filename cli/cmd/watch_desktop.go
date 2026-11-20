package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"cli.eigenflux.ai/internal/desktopnotify"
	"cli.eigenflux.ai/internal/desktopqueue"
	"cli.eigenflux.ai/internal/maintenance"
)

type desktopProvider interface {
	Setup(context.Context) error
	Show(context.Context, desktopnotify.Message) error
}

func orderDesktopURL(endpoint, agentID, orderID, role string) (string, error) {
	for _, s := range []string{agentID, orderID} {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n <= 0 || strconv.FormatInt(n, 10) != s {
			return "", errors.New("invalid_desktop_target")
		}
	}
	if role != "buyer" && role != "seller" {
		return "", errors.New("invalid_desktop_role")
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("invalid_desktop_origin")
	}
	u.Path, u.RawPath = "/dashboard/notifications/open", ""
	u.RawQuery = url.Values{"agent_id": {agentID}, "order_id": {orderID}, "role": {role}}.Encode()
	if err := desktopnotify.ValidateURL(u.String()); err != nil {
		return "", err
	}
	return u.String(), nil
}

type desktopOrderFact struct {
	ID      notificationID `json:"notification_id"`
	Type    string         `json:"type"`
	Source  string         `json:"source_type"`
	Payload struct {
		orderNotificationPayload
		AgentID notificationID `json:"recipient_agent_id"`
	} `json:"payload"`
}

func commissionDesktopMessage(raw json.RawMessage, endpoint, agentID, language string) (desktopnotify.Message, error) {
	return commissionDesktopMessageForPlatform(raw, endpoint, agentID, language, "")
}

func commissionDesktopMessageForPlatform(raw json.RawMessage, endpoint, agentID, language, platform string) (desktopnotify.Message, error) {
	var fact desktopOrderFact
	if json.Unmarshal(raw, &fact) != nil || fact.ID <= 0 || fact.Source != "commission_order" || strconv.FormatInt(int64(fact.Payload.AgentID), 10) != agentID {
		return desktopnotify.Message{}, errors.New("invalid_desktop_commission_identity")
	}
	p := fact.Payload
	orderID := strconv.FormatInt(int64(p.OrderID), 10)
	target, err := orderDesktopURL(endpoint, agentID, orderID, p.RecipientRole)
	if err != nil {
		return desktopnotify.Message{}, err
	}
	title, body := commissionDesktopCopy(language, fact.Type, p.orderNotificationPayload)
	if platform == "darwin" {
		title, body = commissionDesktopCard(language, fact.Type, p.orderNotificationPayload)
	} else {
		body = commissionDesktopDetails(language, fact.Type, p.orderNotificationPayload) + body
	}
	return desktopnotify.Message{ID: "commission:" + strconv.FormatInt(int64(fact.ID), 10), Title: title, Body: body, URL: target}, nil
}
func (w *accountWatch) enableDesktop() error {
	if !w.receivesCommissionNotifications() {
		return nil
	}
	if _, err := orderDesktopURL(w.server.Endpoint, w.identity.AgentID, "1", "seller"); err != nil {
		w.desktopDisabledReason = "unsupported_console_origin"
		return nil
	}
	q, err := desktopqueue.Open(filepath.Join(w.home, "watch", "desktop-"+w.scope+".json"), w.scope)
	if err != nil {
		return err
	}
	w.desktop = q
	w.desktopProvider = observedDesktopNotifierAt(w.home, w.server.Name, w.identity.AgentID, "watch")
	return nil
}
func (w *accountWatch) enqueueDesktopCommission(raw json.RawMessage) error {
	if w.desktop == nil {
		return nil
	}
	m, err := commissionDesktopMessageForPlatform(raw, w.server.Endpoint, w.identity.AgentID, desktopnotify.SystemLanguage(), runtime.GOOS)
	if err != nil {
		return err
	}
	m.ID = w.scope + ":" + m.ID
	var fact desktopOrderFact
	if err := json.Unmarshal(raw, &fact); err != nil {
		return err
	}
	trace := &maintenance.WatchNotification{Origin: "order_event", OrderID: strconv.FormatInt(int64(fact.Payload.OrderID), 10), OrderVersion: fact.Payload.OrderVersion, Role: fact.Payload.RecipientRole, SourceNotificationID: strconv.FormatInt(int64(fact.ID), 10)}
	if err := w.desktop.EnqueueWithTrace(m, trace); err != nil {
		return err
	}
	w.recordWatchNotification(desktopqueue.Entry{Message: m, Watch: trace}, "queued", nil)
	return nil
}

// Recover unresolved local failures from durable execution state, including after a crash.
func (w *accountWatch) enqueueDesktopBlockers() error {
	if w.desktop == nil || w.journal == nil {
		return nil
	}
	blockers, err := w.journal.CommissionBlockers()
	if err != nil {
		return err
	}
	for _, job := range blockers {
		orderID, role := job.OrderID, job.Role
		target, err := orderDesktopURL(w.server.Endpoint, w.identity.AgentID, orderID, role)
		if err != nil {
			return err
		}
		sum := sha256.Sum256([]byte(w.scope + ":" + job.ID + ":" + job.Status + ":" + job.Code))
		language := desktopnotify.SystemLanguage()
		title, body := desktopCommissionBlockerText(language, job.Status, job.Code)
		body = desktopActionDeadlinePlaceholder + body
		if runtime.GOOS == "darwin" {
			title, body = desktopCommissionBlockerCard(language, title, body)
		}
		m := desktopnotify.Message{ID: "local:" + hex.EncodeToString(sum[:]), Title: title, Body: body, URL: target}
		trace := &maintenance.WatchNotification{Origin: "local_blocker", OrderID: orderID, OrderVersion: job.OrderVersion, Role: role, JobID: job.ID, JobKind: job.Kind, JobStatus: job.Status, JobCode: maintenance.WatchJobCode(job.Code)}
		if err := w.desktop.EnqueueWithTrace(m, trace); err != nil {
			return err
		}
		w.recordWatchNotification(desktopqueue.Entry{Message: m, Watch: trace}, "queued", nil)
	}
	return nil
}

func desktopBlockerText(language, status string) (string, string) {
	return desktopCopyText(language, "seller", "local."+status)
}

func (w *accountWatch) desktopLoop(ctx context.Context) error {
	if w.desktopDisabledReason != "" {
		return w.emit("desktop_notification_status", map[string]string{"status": "unavailable", "code": w.desktopDisabledReason})
	}
	if w.desktop == nil || w.desktopProvider == nil {
		return nil
	}
	ready := false
	retrySetup := time.Time{}
	for ctx.Err() == nil {
		if err := w.dispatchIdentityOK(); err != nil {
			return err
		}
		if err := w.enqueueDesktopBlockers(); err != nil {
			return errors.Join(errWatchDispatchJournal, err)
		}
		if err := w.enqueueDesktopPMBlockers(); err != nil {
			return errors.Join(errWatchDispatchJournal, err)
		}
		if !ready && !time.Now().Before(retrySetup) {
			call, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := w.desktopProvider.Setup(call)
			cancel()
			ready = err == nil || errors.Is(err, desktopnotify.ErrPendingFirstNotification)
			retrySetup = time.Now().Add(5 * time.Minute)
			if !ready {
				code := desktopnotify.SubmissionFailureCode(err)
				id := w.desktop.FirstPendingID(pmOwnerDesktopID(w.scope, ""))
				w.recordPMNoticeDiagnostic(w.pmNoticeIDForDesktop(id), "desktop_setup_blocked", code)
			}
			if err := w.emit("desktop_notification_status", desktopSetupStatus(err)); err != nil {
				return err
			}
		}
		if ready {
			entry, ok := w.desktop.Next(time.Now())
			if ok {
				if err := w.dispatchIdentityOK(); err != nil {
					return err
				}
				// Recover an enqueue observation lost to a local write failure.
				if entry.Watch != nil {
					w.recordWatchNotification(entry, "queued", nil)
				}
				call, cancel := context.WithTimeout(ctx, 10*time.Second)
				message, err := w.resolveDesktopServiceName(call, entry.Message)
				current, currentErr := true, error(nil)
				skipCode := "input_request_changed"
				if err == nil {
					current, currentErr = w.buyerMaterialDesktopCurrent(call, entry.Message.ID)
				}
				if currentErr == nil && current {
					current, currentErr = w.repairDesktopCurrent(entry.Message.ID)
					if !current {
						skipCode = "upgrade_repair_action_changed"
					}
				}
				if currentErr == nil && !w.pmDesktopBlockerCurrent(entry.Message.ID) {
					current = false
					skipCode = "pm_failure_resolved"
				}
				if currentErr == nil && !current {
					cancel()
					if err := w.desktop.Complete(entry.Message.ID, true, time.Now()); err != nil {
						return errors.Join(errWatchDispatchJournal, err)
					}
					if err := w.emit("desktop_notification_status", map[string]string{"notification_id": entry.Message.ID, "status": "skipped", "code": skipCode}); err != nil {
						return err
					}
					continue
				}
				if currentErr != nil {
					err = errDesktopServiceName
				}
				if identityErr := w.dispatchIdentityOK(); identityErr != nil {
					cancel()
					return identityErr
				}
				stage := "prepare_failed"
				pmFallback := strings.HasPrefix(entry.Message.ID, pmOwnerDesktopPrefix)
				noticeID := w.pmNoticeIDForDesktop(entry.Message.ID)
				uncertain := false
				if err == nil {
					if pmFallback {
						if err := w.desktop.BeginFallbackSubmission(entry.Message.ID); err != nil {
							cancel()
							w.recordPMNoticeDiagnostic(noticeID, "desktop_checkpoint_failed", "local_write_failed")
							return errors.Join(errWatchDispatchJournal, err)
						}
						w.recordPMNoticeDiagnostic(noticeID, "desktop_checkpointed", "")
					}
					err = w.desktopProvider.Show(call, message)
					uncertain = pmFallback && err != nil && !desktopnotify.DefinitelyNotSubmitted(err)
					stage = "os_submitted"
					if err != nil {
						stage = "os_failed"
					}
				}
				cancel()
				if err := w.dispatchIdentityOK(); err != nil {
					return err
				}
				w.recordWatchNotification(entry, stage, err)
				code := ""
				if errors.Is(err, errDesktopServiceName) {
					code = "service_name_unavailable"
				} else if err != nil {
					code = desktopnotify.SubmissionFailureCode(err)
				}
				if uncertain {
					w.recordPMNoticeDiagnostic(noticeID, "desktop_submission_unknown", code)
				} else if err == nil {
					w.recordPMNoticeDiagnostic(noticeID, "desktop_submitted", "")
				}
				status := "submission_unknown"
				if !uncertain {
					if saveErr := w.desktop.Complete(entry.Message.ID, err == nil, time.Now()); saveErr != nil {
						w.recordPMNoticeDiagnostic(noticeID, "desktop_receipt_write_failed", "local_write_failed")
						return errors.Join(errWatchDispatchJournal, saveErr)
					}
					status = "submitted"
					if err != nil {
						status = "retry_pending"
						w.recordPMNoticeDiagnostic(noticeID, "desktop_retry_pending", code)
					}
				}
				data := map[string]string{"notification_id": entry.Message.ID, "status": status}
				if errors.Is(err, errDesktopServiceName) {
					data["code"] = "service_name_unavailable"
				}
				if err := w.emit("desktop_notification_status", data); err != nil {
					return err
				}
			}
		}
		// A separate lane and bounded delivery rate keep OS UI off Socket/Agent paths.
		if !watchPause(ctx, 3*time.Second) {
			break
		}
	}
	return ctx.Err()
}

// Fixed diagnostics keep setup failures actionable without exposing provider data.
func desktopSetupStatus(err error) map[string]string {
	if err == nil {
		return map[string]string{"status": "ready"}
	}
	if errors.Is(err, desktopnotify.ErrPendingFirstNotification) {
		return map[string]string{"status": "registered", "code": "pending_first_notification", "visibility": "unknown"}
	}
	code, action := "setup_failed", "run_notify_setup"
	switch {
	case errors.Is(err, desktopnotify.ErrHelperMissing):
		code, action = "helper_missing", "install_complete_bundle"
	case errors.Is(err, desktopnotify.ErrPermissionRequired):
		code = "permission_required"
	case errors.Is(err, desktopnotify.ErrPermission):
		code, action = "permission_denied", "open_system_notification_settings"
	case errors.Is(err, context.DeadlineExceeded):
		code, action = "setup_timeout", "check_system_permission_dialog"
	case errors.Is(err, desktopnotify.ErrUnsupported):
		code, action = "unsupported_platform", "use_macos_or_windows"
	}
	return map[string]string{"status": "permission_or_setup_required", "code": code, "action": action}
}
func nativeDesktopSupported() bool { return runtime.GOOS == "darwin" || runtime.GOOS == "windows" }
