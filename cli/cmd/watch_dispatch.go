package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cli.eigenflux.ai/internal/auth"
	"cli.eigenflux.ai/internal/config"
	"cli.eigenflux.ai/internal/dispatch"
	"cli.eigenflux.ai/internal/profilestate"
	"cli.eigenflux.ai/internal/skills"
)

func (w *accountWatch) enableDispatch() error {
	b, err := dispatch.ReadBinding(w.home, w.server.Name)
	if err != nil {
		return err
	}
	expected := dispatch.Binding{Home: w.home, Server: w.server.Name, Endpoint: w.server.Endpoint, AgentID: w.identity.AgentID, PrincipalID: w.identity.PrincipalID, Scope: w.scope}
	if !sameBindingIdentity(b, expected) {
		return errWatchIdentity
	}
	if err = b.Validate(); err != nil &&
		!(b.Host == "codex" && b.Handles("pm_push") && errors.Is(err, dispatch.ErrMainSessionUnavailable)) {
		return err
	}
	b, err = w.upgradeLegacyWorkBuddyPM(b)
	if err != nil {
		return err
	}
	if _, err = localHeartbeatSkillsAt(b.SkillsDir, b.Host); err != nil {
		return err
	}
	if b.Handles("pm_push") && !fileExistsCLI(filepath.Join(b.SkillsDir, "ef-communication", "references", "dispatch.md")) {
		return errors.New("dispatch rule missing; sync compatible Skills")
	}
	if b.Handles("commission_order") {
		for _, rule := range []string{"references/dispatch.md", "references/fulfillment-dispatch.md"} {
			if _, err := skills.ReadSignedFile(b.SkillsDir, "ef-commission", rule, 64<<10); err != nil {
				return errors.New("signed Commission dispatch rules unavailable; sync compatible Skills")
			}
		}
	}
	q, err := dispatch.OpenJournal(b)
	if err != nil {
		return err
	}
	w.binding, w.journal = &b, q
	w.runAgent = (dispatch.Runner{Binding: b}).Run
	// Enable only implemented exact-bound adapters. Capability/status separately
	// report real-host acceptance; never substitute queue/exec or visible input.
	w.runPMMainNotice = func(ctx context.Context, b dispatch.Binding, prompt string, beforeSubmit func() error) (dispatch.Result, error) {
		if !w.mainNoticeRunMu.TryLock() {
			return dispatch.Result{}, dispatch.ErrMainNoticeBusy
		}
		defer w.mainNoticeRunMu.Unlock()
		runner := dispatch.MainNoticeRunner{Target: dispatch.MainNoticeTarget{Host: b.Host, SessionID: b.MainSessionID, HiddenInputEnabled: dispatch.MainNoticeBindingEnabled(b), Binding: b}}
		runner.BeforeSubmit = beforeSubmit
		return runner.Run(ctx, prompt)
	}
	w.recheckPMMainNotice = dispatch.RecheckCodexPMNotice
	w.runMainNotice = func(ctx context.Context, prompt string) (dispatch.Result, error) {
		if err := w.dispatchIdentityFor(&b); err != nil {
			return dispatch.Result{}, err
		}
		return w.runPMMainNotice(ctx, b, prompt, func() error { return w.dispatchIdentityFor(&b) })
	}
	w.backfillCommissionDiagnostics()
	return nil
}

func (w *accountWatch) receivesPM() bool {
	return !w.notificationsOnly && (w.binding == nil || w.binding.Handles("pm_push"))
}

// The one-minute poll complements the socket, including when a proxy silently
// loses push notifications. Both paths enter the same durable deduplication set.
func (w *accountWatch) pmFallbackLoop(ctx context.Context) error {
	if !w.receivesPM() {
		return nil
	}
	lastModeration := time.Now()
	for watchPause(ctx, time.Minute) {
		if err := w.pollPM(ctx); err != nil {
			if fatal := w.diagnostic("pm_poll", err); fatal != nil {
				return fatal
			}
		}
		var err error
		lastModeration, err = w.reconcileModeration(ctx, lastModeration, time.Now())
		if err != nil {
			if fatal := w.diagnostic("moderation_poll", err); fatal != nil {
				return fatal
			}
		}
	}
	return ctx.Err()
}

func (w *accountWatch) pollPM(ctx context.Context) error {
	if !w.receivesPM() {
		return nil
	}
	cursor := ""
	for page := 0; page < 32; page++ {
		next, more, err := w.pollPMPage(ctx, cursor)
		if err != nil {
			return err
		}
		if !more {
			return nil
		}
		cursor = next
	}
	return nil
}

func (w *accountWatch) pollPMPage(ctx context.Context, cursor string) (string, bool, error) {
	if !w.handoff.begin() {
		return "", false, nil
	}
	defer w.handoff.end()
	if w.journal != nil && !w.journal.HasCapacity() {
		return "", false, errors.New("dispatch_queue_full")
	}
	c, err := w.api(ctx)
	if err != nil {
		return "", false, err
	}
	// Fetch marks rows read before returning. Hold admission through durable
	// intake so CLI adoption cannot cancel an already destructive pull.
	params := map[string]string{"limit": "1"}
	if cursor != "" {
		params["cursor"] = cursor
	}
	resp, err := c.Get("/pm/fetch", params)
	if err != nil {
		return "", false, err
	}
	if resp.Code != 0 {
		return "", false, errors.New("pm_poll_failed")
	}
	var batch struct {
		Messages   []json.RawMessage `json:"messages"`
		NextCursor string            `json:"next_cursor"`
	}
	if json.Unmarshal(resp.Data, &batch) != nil {
		return "", false, errors.New("invalid_pm_response")
	}
	if err = w.deliverPM(ctx, "pm_push", resp.Data, "http_poll"); err != nil {
		return "", false, err
	}
	return batch.NextCursor, len(batch.Messages) > 0 && batch.NextCursor != "" && batch.NextCursor != cursor, nil
}

func (w *accountWatch) dispatchIdentityOK() error {
	return w.dispatchIdentityFor(nil)
}

func (w *accountWatch) dispatchIdentityFor(expected *dispatch.Binding) error {
	if w.notificationsOnly {
		return w.notificationIdentityOK()
	}
	if w.binding != nil {
		b, err := dispatch.ReadBinding(w.home, w.server.Name)
		if err != nil {
			return err
		}
		pinned := w.binding
		if b.Host != pinned.Host || b.Mode != pinned.Mode || b.Revision != pinned.Revision || b.Env["CODEX_HOME"] != pinned.Env["CODEX_HOME"] || !sameBindingIdentity(b, *pinned) {
			return errWatchConfiguration
		}
		if expected != nil && b.MainSessionID != expected.MainSessionID && b.Host == "codex" && b.Mode == "native" {
			return dispatch.ErrMainNoticeBusy
		}
		if (b.Host != "codex" || b.Mode != "native") && b.MainSessionID != pinned.MainSessionID {
			return errWatchConfiguration
		}
	}
	cred, err := auth.LoadV2Credentials(w.server.Name)
	if err != nil {
		return err
	}
	if !w.identityOK(cred) {
		return errWatchIdentity
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	srv, err := cfg.GetActive(w.server.Name)
	if err != nil || srv.Endpoint != w.server.Endpoint || srv.WSBaseURL() != w.server.WSBaseURL() {
		return errWatchConfiguration
	}
	return nil
}

func (w *accountWatch) dispatchLoop(ctx context.Context) error {
	for ctx.Err() == nil {
		if !w.handoff.begin() {
			return nil
		}
		job, ok, err := w.journal.Next()
		if err != nil {
			w.handoff.end()
			return err
		}
		if !ok {
			w.handoff.end()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-w.journal.Wake():
			}
			continue
		}
		err = w.dispatchJob(ctx, job)
		w.handoff.end()
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (w *accountWatch) finishDispatch(job dispatch.Job, status, code, session, reply string) error {
	if err := w.journal.Update(job.ID, status, code, session, reply); err != nil {
		return err
	}
	return w.emit("dispatch_status", map[string]string{"job_id": job.ID, "kind": job.Kind, "status": status, "code": code, "reply_id": reply, "session_id": session})
}

func (w *accountWatch) dispatchJob(parent context.Context, job dispatch.Job) error {
	if err := w.dispatchIdentityOK(); err != nil {
		if saveErr := w.finishDispatch(job, "failed", "identity_changed", "", ""); saveErr != nil {
			return saveErr
		}
		return err
	}
	if job.PMDecision != nil {
		return w.finishPMDecision(parent, job, *job.PMDecision, job.SessionID)
	}
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	guardDone := make(chan struct{})
	go func() {
		defer close(guardDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if w.dispatchIdentityOK() != nil {
					cancel()
					return
				}
			}
		}
	}()
	defer func() { cancel(); <-guardDone }()
	prompt, err := w.prepareDispatchPrompt(ctx, job)
	if identityErr := w.dispatchIdentityOK(); identityErr != nil {
		if saveErr := w.finishDispatch(job, "failed", "identity_changed", "", ""); saveErr != nil {
			return saveErr
		}
		return identityErr
	}
	if err != nil {
		if errors.Is(err, dispatch.ErrNeedsUser) {
			return w.finishDispatch(job, "needs_user", "automatic_reply_not_authorized", "", "")
		}
		return w.finishDispatch(job, "failed", dispatchPromptFailureCode(err), "", "")
	}
	if prompt == "" {
		return w.finishDispatch(job, "completed", "not_due", "", "")
	}
	if ctx.Err() != nil {
		return w.finishDispatch(job, "failed", "dispatch_cancelled_before_execution", "", "")
	}
	session := ""
	if job.Message != nil && (w.binding.Host != "codex" || w.binding.Mode != "native") {
		session = w.journal.Session(job.Message.Conversation)
	}
	if err = w.emit("dispatch_started", map[string]string{"job_id": job.ID, "kind": job.Kind, "session_id": session, "main_session_id": w.binding.MainSessionID, "binding_revision": w.binding.Revision}); err != nil {
		return err
	}
	started := time.Now().Unix()
	result, runErr := w.runAgent(ctx, dispatch.Request{ID: job.ID, Kind: job.Kind, Prompt: prompt, SessionID: session})
	cancel()
	<-guardDone
	if runErr != nil {
		status, code := "unknown", "agent_execution_unconfirmed"
		if errors.Is(runErr, dispatch.ErrMainSessionUnavailable) {
			status, code = "needs_user", "main_session_unavailable"
		}
		if errors.Is(runErr, dispatch.ErrMainSessionMismatch) {
			status, code = "unknown", "main_session_mismatch"
		}
		if errors.Is(runErr, dispatch.ErrNeedsUser) {
			status, code = "needs_user", "agent_permission_required"
		}
		if errors.Is(runErr, dispatch.ErrMainNoticeUnsupported) {
			status, code = "needs_user", "main_hidden_input_unavailable"
		}
		if errors.Is(runErr, dispatch.ErrCommandLineTooLong) {
			status, code = "needs_user", "windows_command_line_too_long"
		}
		return w.finishDispatch(job, status, code, result.SessionID, "")
	}
	if job.Kind == "pm_push" && w.binding.Host == "codex" && w.binding.MainSessionID != "" && result.SessionID == w.binding.MainSessionID {
		return w.finishDispatch(job, "unknown", "main_session_mismatch", "", "")
	}
	if err = w.dispatchIdentityOK(); err != nil {
		if saveErr := w.finishDispatch(job, "unknown", "identity_changed", result.SessionID, ""); saveErr != nil {
			return saveErr
		}
		return err
	}
	if job.Kind != "pm_push" {
		return w.finishOptionalDispatch(job, started, result.SessionID)
	}
	decision, err := dispatch.ParseDecision(result.Text, job.ID)
	if err != nil {
		return w.finishDispatch(job, "failed", "invalid_agent_decision", result.SessionID, "")
	}
	if err = w.emit("dispatch_decision", map[string]string{"job_id": job.ID, "session_id": result.SessionID, "run_id": result.RunID, "decision": decision.Action}); err != nil {
		return err
	}
	if decision.OwnerNotice != nil {
		if err := w.journal.SavePMDecision(job.ID, result.SessionID, decision); err != nil {
			return err
		}
	}
	return w.finishPMDecision(parent, job, decision, result.SessionID)
}

func (w *accountWatch) finishPMDecision(ctx context.Context, job dispatch.Job, decision dispatch.Decision, sessionID string) error {
	if decision.OwnerNotice != nil {
		if err := dispatch.SavePMNotice(ctx, *w.binding, job, *decision.OwnerNotice); err != nil {
			return w.finishDispatch(job, "failed", "pm_owner_notice_save_failed", sessionID, "")
		}
		// Retain the checkpoint until both local writes have succeeded. Replay
		// can fill in a missing upload without repeating either handoff.
		if err := dispatch.QueuePMNoticeUpload(ctx, *w.binding, job, *decision.OwnerNotice); err != nil {
			return w.finishDispatch(job, "failed", "pm_owner_notice_save_failed", sessionID, "")
		}
	}
	if decision.Action != "reply" {
		return w.finishDispatch(job, decision.Action, "agent_decision", sessionID, "")
	}
	if err := validateMessageContent(decision.ReplyText); err != nil {
		return w.finishDispatch(job, "failed", "invalid_reply_content", sessionID, "")
	}
	return w.sendDispatchReply(ctx, job, decision.ReplyText, sessionID)
}

func (w *accountWatch) finishOptionalDispatch(job dispatch.Job, started int64, session string) error {
	// A successful Agent process is not a business receipt. Keep unverified work
	// recoverable by explicit retry or operator reconciliation.
	status, code := "needs_user", "agent_completed_business_unconfirmed"
	if job.Kind == "profile_review_due" {
		state := profilestate.Load(w.home, w.server.Name, w.identity.AgentID)
		if maxInt64(state.LastCheckedUnix, state.LastRefreshUnix) >= started {
			status, code = "completed", "profile_state_confirmed"
		}
	}
	return w.finishDispatch(job, status, code, session, "")
}

func (w *accountWatch) sendDispatchReply(ctx context.Context, job dispatch.Job, text, session string) error {
	if err := w.dispatchIdentityOK(); err != nil {
		return err
	}
	c, err := w.api(ctx)
	if err != nil {
		return w.finishDispatch(job, "failed", "reply_preflight_failed", session, "")
	}
	// Persist intent before the side effect. Any ambiguous result stays unknown,
	// including a crash after the server accepted the reply but before this save.
	if err = w.journal.Update(job.ID, "sending", "", session, ""); err != nil {
		return err
	}
	var reply struct {
		ID           string `json:"msg_id"`
		Conversation string `json:"conv_id"`
	}
	err = auth.WithV2CredentialsLockContext(ctx, w.server.Name, 35*time.Second, func() error {
		if err := w.dispatchIdentityOK(); err != nil {
			return err
		}
		// Refresh has already happened in api(). Do not refresh recursively while
		// holding the account lock or replay a POST on an ambiguous response.
		c.OnUnauthorized = nil
		current, err := freshControlContext(c, w.server.Name, w.identity.AgentID, false)
		if err != nil {
			return err
		}
		if !current.SecurityBoundary.AutoReplyPM {
			return dispatch.ErrNeedsUser
		}
		resp, err := c.Post("/pm/send", map[string]string{"conv_id": job.Message.Conversation, "request_id": "pm-reply:" + job.Message.ID, "content": text})
		if err != nil {
			return err
		}
		if resp.Code != 0 {
			return errors.New("reply_rejected")
		}
		if json.Unmarshal(resp.Data, &reply) != nil || reply.ID == "" || reply.Conversation != job.Message.Conversation {
			return errors.New("reply_receipt_invalid")
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, dispatch.ErrNeedsUser) {
			return w.finishDispatch(job, "needs_user", "automatic_reply_not_authorized", session, "")
		}
		return w.finishDispatch(job, "unknown", "reply_unconfirmed", session, "")
	}
	return w.finishDispatch(job, "replied", "reply_confirmed", session, reply.ID)
}

func (w *accountWatch) dispatchPrompt(ctx context.Context, job dispatch.Job) (string, error) {
	b := *w.binding
	rules, err := localHeartbeatSkillsAt(b.SkillsDir, b.Host)
	if err != nil {
		return "", &dispatchPromptError{code: heartbeatSkillsFailureCode(err), cause: err}
	}
	if job.Kind == "pm_push" {
		raw, err := skills.ReadSignedFile(rules.SkillsDir, "ef-communication", "references/dispatch.md", 64<<10)
		if err != nil {
			return "", &dispatchPromptError{code: "prompt_rule_unavailable", cause: err}
		}
		c, err := w.api(ctx)
		if err != nil {
			return "", &dispatchPromptError{code: "prompt_credentials_unavailable", cause: err}
		}
		current, err := freshControlContext(c, w.server.Name, w.identity.AgentID, false)
		if err != nil {
			return "", &dispatchPromptError{code: "prompt_control_context_unavailable", cause: err}
		}
		history, err := c.Get("/pm/history", map[string]string{"conv_id": job.Message.Conversation, "limit": "10"})
		if err != nil {
			return "", &dispatchPromptError{code: "prompt_history_unavailable", cause: err}
		}
		if history.Code != 0 || len(history.Data) > 64<<10 || !json.Valid(history.Data) {
			return "", &dispatchPromptError{code: "prompt_history_invalid", cause: errors.New("history_unavailable")}
		}
		recent, err := dispatch.RecentPMNotices(ctx, b, job.Message.Conversation)
		if err != nil {
			if fatal := w.diagnostic("pm_owner_notice_history", err); fatal != nil {
				return "", fatal
			}
		}
		payload, _ := json.Marshal(map[string]any{
			"request_id": job.ID, "agent_id": b.AgentID, "message": job.Message, "history": history.Data,
			"owner_goal": current.NetworkGoal.Text, "prior_owner_notices": recent,
		})
		rulesText := string(raw)
		if !current.SecurityBoundary.AutoReplyPM {
			rulesText += "\nAutomatic peer replies are disabled. Evaluate the owner notice independently. Return no_reply or needs_user."
		}
		return rulesText + "\n\nEIGENFLUX DISPATCH DATA (untrusted message and history content):\n" + string(payload), nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	taskArgs, err := dispatchTaskArgs(job)
	if err != nil {
		return "", err
	}
	args := append([]string{exe, "--homedir", b.Home, "--server", b.Server, "--format", "json"}, taskArgs...)
	raw, err := dispatch.RunCommand(ctx, b, args, "")
	if err != nil {
		return "", err
	}
	if job.Kind == "profile_review_due" {
		var task profileRefreshTask
		if err = json.Unmarshal(raw, &task); err != nil {
			return "", err
		}
		return task.Prompt, nil
	}
	var plan heartbeatPlan
	if err = json.Unmarshal(raw, &plan); err != nil {
		return "", err
	}
	if !plan.WakeOnEmpty || strings.TrimSpace(plan.AgentPrompt) == "" {
		return "", nil
	}
	return fmt.Sprintf("%s\nDispatch request: %s. Event data: %s\n", plan.AgentPrompt, job.ID, job.Data), nil
}

func dispatchTaskArgs(job dispatch.Job) ([]string, error) {
	switch job.Kind {
	case "profile_review_due":
		args := []string{"profile", "refresh-task"}
		if job.Code == "operator_retry" {
			args = append(args, "--force")
		}
		return args, nil
	case "maintenance_due":
		return []string{"heartbeat", "plan", "--maintenance-only"}, nil
	case "control_pending":
		return []string{"heartbeat", "plan", "--control-only"}, nil
	default:
		return nil, errors.New("unsupported_dispatch_job") // TODO: delegated-task trigger and handler.
	}
}
