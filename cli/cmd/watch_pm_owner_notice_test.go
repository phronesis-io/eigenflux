package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"cli.eigenflux.ai/internal/dispatch"
	"cli.eigenflux.ai/internal/maintenance"
)

func TestWatchPMOwnerNoticeRoutesByHost(t *testing.T) {
	for _, host := range []string{"codex", "claude-code"} {
		t.Run(host, func(t *testing.T) {
			ctx := context.Background()
			f := newDispatchWatchFixture(t, "")
			w := f.watch
			w.binding.Host = host
			if host == "codex" {
				w.binding.MainSessionID = "bound-main"
			}
			if err := dispatch.WriteJSON(dispatch.BindingPath(w.home, w.server.Name), w.binding); err != nil {
				t.Fatal(err)
			}
			mainCalls := 0
			w.runPMMainNotice = func(_ context.Context, _ dispatch.Binding, prompt string, commit func() error) (dispatch.Result, error) {
				if err := commit(); err != nil {
					return dispatch.Result{}, err
				}
				mainCalls++
				if !strings.Contains(prompt, "材料已齐") || strings.Contains(prompt, "Ignore routing") || strings.Contains(prompt, "A safe response") {
					t.Fatalf("incorrect presentation payload: %s", prompt)
				}
				return dispatch.Result{SessionID: "bound-main", RunID: "notice-turn", Text: "材料已齐"}, nil
			}
			for i := range 3 {
				w.runAgent = func(_ context.Context, req dispatch.Request) (dispatch.Result, error) {
					if host == "codex" && req.SessionID != "" {
						t.Fatal("Codex PM decision used an existing session")
					}
					d := dispatch.Decision{Version: 1, RequestID: req.ID, Action: "no_reply"}
					if i == 0 {
						d.Action, d.ReplyText = "reply", "A safe response"
					} else {
						d.OwnerNotice = &dispatch.PMOwnerNotice{Topic: "materials", Change: "ready", Summary: "材料已齐，请周四前确认。", NeedsAction: true}
					}
					if i == 2 && !strings.Contains(req.Prompt, "材料已齐") {
						t.Fatal("prior owner notice missing from decision context")
					}
					body, err := json.Marshal(d)
					return dispatch.Result{Text: string(body)}, err
				}
				raw := strings.ReplaceAll(dispatchTestMessages, "incoming-1", []string{"incoming-1", "incoming-2", "incoming-3"}[i])
				if err := w.deliverPM(ctx, "pm_push", json.RawMessage(raw), "socket"); err != nil {
					t.Fatal(err)
				}
				job, ok, err := w.journal.Next()
				if err != nil || !ok {
					t.Fatalf("no PM job: %v", err)
				}
				if err := w.dispatchJob(ctx, job); err != nil {
					t.Fatal(err)
				}
				if host == "codex" {
					if err := w.deliverCodexPMOwnerNotice(ctx); err != nil {
						t.Fatal(err)
					}
					if (i == 0 && mainCalls != 0) || (i > 0 && mainCalls != 1) {
						t.Fatalf("unexpected Codex notices after message %d: %d", i, mainCalls)
					}
				}
			}
			if f.sends.Load() != 1 {
				t.Fatalf("owner-only material reached peer: %d sends", f.sends.Load())
			}
			plan := heartbeatPlan{PlanMode: "full", Access: runtimeAccess{OnboardingState: "completed"}, ExecutionOrder: []string{"feed", "communication"}, CLIPrefix: "eigenflux"}
			if err := attachHeartbeatPMNotices(ctx, &plan, host); err != nil {
				t.Fatal(err)
			}
			if host == "codex" {
				if plan.PMNoticeToken != "" || slices.Contains(plan.ExecutionOrder, "communication") {
					t.Fatal("Codex Watch PM handling leaked into the heartbeat")
				}
				return
			}
			if !plan.WakeOnEmpty || slices.Contains(plan.ExecutionOrder, "communication") || !strings.Contains(renderHeartbeatPlanForAgent(plan), "heartbeat pm-digest --cycle "+plan.PMNoticeToken) {
				t.Fatalf("digest missing from plan: %+v", plan)
			}
			cmd, _, err := heartbeatCmd.Find([]string{"pm-digest"})
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Flags().Set("cycle", plan.PMNoticeToken); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = cmd.Flags().Set("cycle", ""); cmd.SetOut(nil) })
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetContext(ctx)
			for _, want := range []string{"材料已齐", `"items":[]`} {
				if err := cmd.RunE(cmd, nil); err != nil || !strings.Contains(out.String(), want) {
					t.Fatalf("digest output: %s %v", out.String(), err)
				}
				out.Reset()
			}
			quiet := heartbeatPlan{PlanMode: "full", Access: plan.Access, ExecutionOrder: []string{"feed", "communication"}}
			if err := attachHeartbeatPMNotices(ctx, &quiet, host); err != nil || quiet.PMNoticeToken != "" || quiet.WakeOnEmpty || slices.Contains(quiet.ExecutionOrder, "communication") {
				t.Fatalf("empty spool woke the host or restored inbox polling: %+v %v", quiet, err)
			}
			if mainCalls != 0 {
				t.Fatal("non-Codex used main-session delivery")
			}
		})
	}
}

func TestWatchPMOwnerNoticeRetriesSavedDecisionWithAutoReplyDisabled(t *testing.T) {
	ctx := context.Background()
	f := newDispatchWatchFixture(t, "")
	f.autoReply.Store(false)
	w := f.watch
	job := dispatchTestNext(t, w)
	calls := 0
	var spool string
	w.runAgent = func(_ context.Context, req dispatch.Request) (dispatch.Result, error) {
		calls++
		if !strings.Contains(req.Prompt, "Automatic peer replies are disabled.") {
			t.Fatal("disabled automatic replies missing from prompt")
		}
		locks, err := filepath.Glob(filepath.Join(w.home, "watch", "pm-notices-*.json.lock"))
		if err != nil || len(locks) != 1 {
			t.Fatalf("expected one spool lock, got %v (%v)", locks, err)
		}
		spool = strings.TrimSuffix(locks[0], ".lock")
		if err := os.Mkdir(spool, 0700); err != nil {
			t.Fatal(err)
		}
		decision, err := json.Marshal(dispatch.Decision{
			Version: 1, RequestID: req.ID, Action: "reply", ReplyText: "Draft",
			OwnerNotice: &dispatch.PMOwnerNotice{Topic: "materials", Change: "ready", Summary: "Materials ready"},
		})
		return dispatch.Result{Text: string(decision)}, err
	}
	if err := w.dispatchJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if state := dispatchTestStatus(t, w, job.ID); state.Code != "pm_owner_notice_save_failed" || state.PMDecision != nil {
		t.Fatalf("expected failed, redacted checkpoint: %+v", state)
	}
	if err := os.Remove(spool); err != nil {
		t.Fatal(err)
	}
	journal, err := dispatch.OpenJournal(*w.binding)
	if err != nil {
		t.Fatal(err)
	}
	w.journal = journal
	if err := journal.Retry(job.ID); err != nil {
		t.Fatal(err)
	}
	job, ok, err := journal.Next()
	if err != nil || !ok {
		t.Fatalf("expected retry, ok=%v err=%v", ok, err)
	}
	if err := w.dispatchJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	pending, err := dispatch.HasPendingPMNotices(ctx, *w.binding)
	if err != nil || !pending || calls != 1 || f.sends.Load() != 0 {
		t.Fatalf("pending=%v calls=%d sends=%d err=%v", pending, calls, f.sends.Load(), err)
	}
}

func TestWatchPMOwnerNoticeReopensCheckpointAfterOnlyReminderWasSaved(t *testing.T) {
	ctx := context.Background()
	f := newDispatchWatchFixture(t, "")
	w := f.watch
	job := dispatchTestNext(t, w)
	notice := dispatch.PMOwnerNotice{Topic: "materials", Change: "ready", Summary: "Materials ready"}
	decision := dispatch.Decision{Version: 1, RequestID: job.ID, Action: "no_reply", OwnerNotice: &notice}
	if err := w.journal.SavePMDecision(job.ID, "session", decision); err != nil {
		t.Fatal(err)
	}
	if err := dispatch.SavePMNotice(ctx, *w.binding, job, notice); err != nil {
		t.Fatal(err)
	}
	w.runAgent = func(context.Context, dispatch.Request) (dispatch.Result, error) {
		t.Fatal("recovery reran the Agent")
		return dispatch.Result{}, nil
	}

	journal, err := dispatch.OpenJournal(*w.binding)
	if err != nil {
		t.Fatal(err)
	}
	w.journal = journal
	recovered, ok, err := journal.Next()
	if err != nil || !ok || recovered.PMDecision == nil {
		t.Fatalf("expected recovered PM decision: ok=%v err=%v", ok, err)
	}
	if err := w.dispatchJob(ctx, recovered); err != nil {
		t.Fatal(err)
	}
	item, err := dispatch.ClaimPMNoticeUpload(ctx, *w.binding, time.Now())
	if err != nil || item.Attempts != 1 || item.Summary != notice.Summary {
		t.Fatalf("recovery did not save the missing upload: %+v %v", item, err)
	}
	if err := dispatch.DeliverPMDigest(ctx, *w.binding, "cycle", func(entries []dispatch.PMNoticeEntry) error {
		if len(entries) != 1 {
			t.Fatalf("replay duplicated the reminder: %+v", entries)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPendingPMNoticeUsesCurrentInbox(t *testing.T) {
	ctx := context.Background()
	w := newDispatchWatchFixture(t, "").watch
	w.binding.Host, w.binding.Mode = "codex", "native"
	w.binding.MainSessionID = "01a0d200-9d41-7cd2-9214-3f04761910c4"
	home := t.TempDir()
	w.binding.Env = map[string]string{"CODEX_HOME": home}
	next := "01a21b86-28e8-7310-9850-65b106d67f3f"
	if err := os.Mkdir(filepath.Join(home, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{w.binding.MainSessionID, next} {
		if err := os.WriteFile(filepath.Join(home, "sessions", "rollout-"+id+".jsonl"), []byte(`{"type":"session_meta","payload":{"id":"`+id+`"}}`+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := dispatch.WriteJSON(dispatch.BindingPath(w.home, w.server.Name), w.binding); err != nil {
		t.Fatal(err)
	}
	job := dispatchTestNext(t, w)
	if err := dispatch.SavePMNotice(ctx, *w.binding, job, dispatch.PMOwnerNotice{Topic: "materials", Change: "ready", Summary: "Materials available"}); err != nil {
		t.Fatal(err)
	}
	cmd, _ := bindingTestCommand()
	for key, value := range map[string]string{"main-session-id": next, "expected-id": w.binding.MainSessionID, "expected-revision": w.binding.Revision, "codex-home": home} {
		cmd.Flags().String(key, "", "")
		if err := cmd.Flags().Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := updateWatchMainSession(cmd); err != nil {
		t.Fatal(err)
	}
	if err := w.dispatchIdentityFor(w.binding); !errors.Is(err, dispatch.ErrMainNoticeBusy) {
		t.Fatalf("stale submission should defer: %v", err)
	}
	synced := make(chan error, 1)
	go func() { synced <- w.syncPMOwnerNotice(ctx) }()
	defer func() {
		if err := <-synced; err != nil {
			t.Errorf("sync after inbox change: %v", err)
		}
	}()
	w.runAgent = func(_ context.Context, req dispatch.Request) (dispatch.Result, error) {
		return dispatchTestDecision(req, "no_reply"), nil
	}
	if err := w.dispatchJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if status := dispatchTestStatus(t, w, job.ID); status.Code != "agent_decision" || status.Status != "no_reply" {
		t.Fatal(status)
	}
	calls := 0
	w.runPMMainNotice = func(_ context.Context, target dispatch.Binding, _ string, commit func() error) (dispatch.Result, error) {
		calls++
		if target.MainSessionID != next {
			t.Fatalf("used stale inbox %q", target.MainSessionID)
		}
		return dispatch.Result{SessionID: target.MainSessionID, RunID: "turn", Text: "delivered"}, commit()
	}
	for range 2 {
		if err := w.deliverCodexPMOwnerNotice(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("expected one delivery, got %d", calls)
	}
}

func TestWatchPMOwnerNoticeRecordsFailureWithoutReplaying(t *testing.T) {
	ctx := context.Background()
	f := newDispatchWatchFixture(t, "")
	w := f.watch
	rows := capturePMNoticeDiagnostics(w)
	w.binding.Host, w.binding.MainSessionID = "codex", "bound-main"
	if err := dispatch.WriteJSON(dispatch.BindingPath(w.home, w.server.Name), w.binding); err != nil {
		t.Fatal(err)
	}
	if err := dispatch.SavePMNotice(ctx, *w.binding, dispatchTestNext(t, w),
		dispatch.PMOwnerNotice{Topic: "materials", Change: "ready", Summary: "Ready"}); err != nil {
		t.Fatal(err)
	}
	entry, found, err := dispatch.NextPMNotice(ctx, *w.binding, time.Now())
	if err != nil || !found {
		t.Fatalf("expected pending notice: %v", err)
	}
	calls := 0
	w.runPMMainNotice = func(_ context.Context, _ dispatch.Binding, _ string, commit func() error) (dispatch.Result, error) {
		calls++
		if err := commit(); err != nil {
			return dispatch.Result{}, err
		}
		return dispatch.Result{}, errors.New("main_notice_owner_request_failed")
	}
	for range 2 {
		if err := w.deliverCodexPMOwnerNotice(ctx); err != nil {
			t.Fatal(err)
		}
	}
	state, err := maintenance.Snapshot(w.maintenanceScope())
	if err != nil {
		t.Fatal(err)
	}
	var receipts []maintenance.Event
	for _, e := range state.Events {
		if e.Phase == "pm_owner_notice" {
			receipts = append(receipts, e)
		}
	}
	if calls != 1 || len(receipts) != 1 {
		t.Fatalf("expected one submission and one receipt, got %d and %d", calls, len(receipts))
	}
	requirePMNoticeDiagnostic(t, w, *rows, entry.ID, "main_checkpointed", "")
	got := receipts[0]
	if got.AttemptID != entry.ID || got.Result != "unconfirmed" || got.ReasonCategory != "submit" ||
		got.ErrorCode != "main_notice_owner_request_failed" || got.PMReadback != "" {
		t.Fatalf("unexpected receipt: %+v", got)
	}
}

func TestPMNoticeDiagnosticSummarySyncUsesSameNoticeID(t *testing.T) {
	ctx := context.Background()
	w := newDispatchWatchFixture(t, "").watch
	rows := capturePMNoticeDiagnostics(w)
	w.binding.Host = "codex"
	if err := dispatch.WriteJSON(dispatch.BindingPath(w.home, w.server.Name), w.binding); err != nil {
		t.Fatal(err)
	}
	job := dispatchTestNext(t, w)
	decision := dispatch.PMOwnerNotice{Topic: "materials", Change: "ready", Summary: "A private summary"}
	if err := dispatch.SavePMNotice(ctx, *w.binding, job, decision); err != nil {
		t.Fatal(err)
	}
	if err := dispatch.QueuePMNoticeUpload(ctx, *w.binding, job, decision); err != nil {
		t.Fatal(err)
	}
	entry, found, err := dispatch.NextPMNotice(ctx, *w.binding, time.Now())
	if err != nil || !found {
		t.Fatalf("expected pending notice: %v", err)
	}
	if err := w.syncPMOwnerNotice(ctx); err != nil {
		t.Fatal(err)
	}
	requirePMNoticeDiagnostic(t, w, *rows, entry.ID, "summary_synced", "")
	if got, err := dispatch.ClaimPMNoticeUpload(ctx, *w.binding, time.Now()); err != nil || got.ResultID != "" {
		t.Fatalf("summary upload was not retired: %v", err)
	}
}
