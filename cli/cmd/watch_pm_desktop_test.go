package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"cli.eigenflux.ai/internal/desktopnotify"
	"cli.eigenflux.ai/internal/desktopqueue"
	"cli.eigenflux.ai/internal/dispatch"
	"cli.eigenflux.ai/internal/maintenance"
)

func failPMPrompt(t *testing.T, f *dispatchWatchFixture, id string) dispatch.Job {
	t.Helper()
	f.historyFailures.Store(9)
	data := strings.ReplaceAll(dispatchTestMessages, "incoming-1", id)
	if err := f.watch.deliverPM(context.Background(), "pm_push", json.RawMessage(data), "socket"); err != nil {
		t.Fatal(err)
	}
	job, ok, err := f.watch.journal.Next()
	if err != nil || !ok {
		t.Fatalf("missing job: %v", err)
	}
	if err := f.watch.dispatchJob(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	return job
}

func TestPMDesktopBlockerDedupAndRecovery(t *testing.T) {
	f := newDispatchWatchFixture(t, "")
	path := filepath.Join(t.TempDir(), "desktop.json")
	q, err := desktopqueue.Open(path, f.watch.scope)
	if err != nil {
		t.Fatal(err)
	}
	f.watch.desktop = q
	a := failPMPrompt(t, f, "incoming-1")
	b := failPMPrompt(t, f, "incoming-2")
	for i := 0; i < 2; i++ {
		if err := f.watch.enqueueDesktopPMBlockers(); err != nil {
			t.Fatal(err)
		}
	}
	if pending, _ := q.Counts(); pending != 1 {
		t.Fatalf("same conversation/reason notified %d times", pending)
	}
	entry, ok := q.Next(time.Now())
	if !ok || !strings.HasSuffix(entry.Message.URL, "/dashboard/messages") || strings.Contains(entry.Message.Body, "private diagnostic") || strings.Contains(entry.Message.Body, "incoming") {
		t.Fatalf("private data in alert: %+v", entry)
	}
	if err := q.Complete(entry.Message.ID, true, time.Now()); err != nil {
		t.Fatal(err)
	}
	f.watch.desktop, err = desktopqueue.Open(path, f.watch.scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.watch.enqueueDesktopPMBlockers(); err != nil {
		t.Fatal(err)
	}
	if pending, delivered := f.watch.desktop.Counts(); pending != 0 || delivered != 1 {
		t.Fatalf("restart replay: %d %d", pending, delivered)
	}
	f.historyFailures.Store(0)
	f.watch.runAgent = func(_ context.Context, req dispatch.Request) (dispatch.Result, error) {
		return dispatchTestDecision(req, "reply"), nil
	}
	for _, job := range []dispatch.Job{a, b} {
		if err := f.watch.journal.Retry(job.ID); err != nil {
			t.Fatal(err)
		}
		next, ok, err := f.watch.journal.Next()
		if err != nil || !ok {
			t.Fatalf("retry claim: %v", err)
		}
		if err := f.watch.dispatchJob(context.Background(), next); err != nil {
			t.Fatal(err)
		}
	}
	if f.watch.pmDesktopBlockerCurrent(entry.Message.ID) {
		t.Fatal("resolved alert still current")
	}
	failPMPrompt(t, f, "incoming-3")
	if err := f.watch.enqueueDesktopPMBlockers(); err != nil {
		t.Fatal(err)
	}
	if pending, delivered := f.watch.desktop.Counts(); pending != 1 || delivered != 1 {
		t.Fatalf("new failure after recovery was suppressed: %d %d", pending, delivered)
	}
}

func TestPMDesktopSkipsResolvedFailureAfterPermissionWait(t *testing.T) {
	f := newDispatchWatchFixture(t, "")
	job := failPMPrompt(t, f, "incoming-1")
	var err error
	f.watch.desktop, err = desktopqueue.Open(filepath.Join(t.TempDir(), "desktop.json"), f.watch.scope)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	provider := &fakeDesktopProvider{setup: func() error {
		if err := f.watch.journal.Reconcile(job.ID, "no_reply", ""); err != nil {
			return err
		}
		cancel()
		return nil
	}}
	f.watch.desktopProvider = provider
	err = f.watch.desktopLoop(ctx)
	if !errors.Is(err, context.Canceled) || provider.calls != 0 {
		t.Fatalf("stale notification shown: %v calls=%d", err, provider.calls)
	}
	if pending, _ := f.watch.desktop.Counts(); pending != 0 {
		t.Fatal("resolved reminder remained pending")
	}
}

func TestPMDesktopCancelledPreparationIsSilent(t *testing.T) {
	f := newDispatchWatchFixture(t, "")
	job := dispatchTestNext(t, f.watch)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.watch.dispatchJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if state := dispatchTestStatus(t, f.watch, job.ID); state.Code != "prompt_cancelled" {
		t.Fatalf("wrong cancellation state: %+v", state)
	}
	if len(f.watch.pmDesktopBlockers()) != 0 {
		t.Fatal("normal cancellation produced an alert")
	}
}

type pmNativeDesktopProvider struct {
	notifier *desktopnotify.Notifier
	cancel   context.CancelFunc
	shown    int
}

func (p *pmNativeDesktopProvider) Setup(ctx context.Context) error { return p.notifier.Check(ctx) }
func (p *pmNativeDesktopProvider) Show(ctx context.Context, message desktopnotify.Message) error {
	err := p.notifier.Show(ctx, message)
	if err == nil {
		p.shown++
		p.cancel()
	}
	return err
}

// Sends one real OS notification using the installed helper and existing
// permission. Fixture APIs fail before any Agent invocation or real PM send.
func TestPMPromptNativeDesktopFailureNotice(t *testing.T) {
	if os.Getenv("EIGENFLUX_PM_DESKTOP_SMOKE") != "1" {
		t.Skip("set EIGENFLUX_PM_DESKTOP_SMOKE=1 for a real OS notification")
	}
	f := newDispatchWatchFixture(t, "")
	failPMPrompt(t, f, "incoming-1")
	var err error
	f.watch.desktop, err = desktopqueue.Open(filepath.Join(t.TempDir(), "desktop.json"), f.watch.scope)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	provider := &pmNativeDesktopProvider{notifier: desktopnotify.New(), cancel: cancel}
	if err := provider.Setup(ctx); err != nil {
		t.Fatal(err)
	}
	f.watch.desktopProvider = provider
	err = f.watch.desktopLoop(ctx)
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if provider.shown != 1 {
		t.Fatalf("OS submission count: %d", provider.shown)
	}
	if pending, delivered := f.watch.desktop.Counts(); pending != 0 || delivered != 1 {
		t.Fatalf("missing durable OS receipt: %d %d", pending, delivered)
	}
	t.Log("failed PM preparation -> durable alert -> installed native helper -> OS submitted once; banner visibility not asserted")
}

func capturePMNoticeDiagnostics(w *accountWatch) *[]map[string]string {
	var rows []map[string]string
	emit := w.emit
	w.emit = func(kind string, value interface{}) error {
		if kind == "pm_notice_diagnostic" {
			rows = append(rows, value.(map[string]string))
		}
		return emit(kind, value)
	}
	return &rows
}

func requirePMNoticeDiagnostic(t *testing.T, w *accountWatch, rows []map[string]string, noticeID, status, code string) {
	t.Helper()
	state, err := maintenance.Snapshot(w.maintenanceScope())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range state.Events {
		if e.Phase != "pm_notice_diagnostic" || e.AttemptID != noticeID || e.Result != status || e.ErrorCode != code {
			continue
		}
		for _, row := range rows {
			if row["notice_id"] == noticeID && row["status"] == status && row["code"] == code && row["event_at"] != "" {
				return
			}
		}
	}
	t.Fatalf("missing correlated local and upload diagnostics for %s/%s", status, code)
}

func TestCodexPMOwnerNoticeDesktopFallback(t *testing.T) {
	for _, scenario := range []string{"unbound", "missing", "archived", "busy", "not-submitted", "unconfirmed", "desktop-disabled",
		"terminal-before-write", "failed", "no_final", "delivered", "inconclusive", "confirmed-desktop-disabled"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			f := newDispatchWatchFixture(t, "")
			w := f.watch
			rows := capturePMNoticeDiagnostics(w)
			w.binding.Host = "codex"
			w.binding.MainSessionID = "bound-main"
			switch scenario {
			case "unbound", "desktop-disabled":
				w.binding.MainSessionID = ""
			case "missing":
				w.binding.Mode = "native"
				w.binding.MainSessionID = "12345678-1234-1234-1234-123456789abc"
				w.binding.Env = map[string]string{"CODEX_HOME": t.TempDir()}
			}
			if err := dispatch.WriteJSON(dispatch.BindingPath(w.home, w.server.Name), w.binding); err != nil {
				t.Fatal(err)
			}
			if scenario == "missing" {
				if err := w.enableDispatch(); err != nil {
					t.Fatalf("missing main thread prevented Watch from starting: %v", err)
				}
			}
			q, err := desktopqueue.Open(filepath.Join(t.TempDir(), "desktop.json"), w.scope)
			if err != nil {
				t.Fatal(err)
			}
			if scenario != "desktop-disabled" && scenario != "confirmed-desktop-disabled" {
				w.desktop = q
			}
			mainCalls := 0
			w.runPMMainNotice = func(_ context.Context, target dispatch.Binding, prompt string, commit func() error) (dispatch.Result, error) {
				rules, summary, ok := strings.Cut(prompt, dispatch.PMOwnerNoticeMarker)
				wantURL := w.binding.Endpoint + "/dashboard/messages?important=1"
				if !ok || !strings.HasSuffix(rules, wantURL) || !strings.Contains(rules, "exactly one Markdown link") ||
					strings.Contains(rules, "peer.example") || !strings.Contains(summary, "https://peer.example/link") ||
					strings.Contains(summary, wantURL) {
					t.Fatalf("configured Console link and peer data are not isolated: %q", prompt)
				}
				mainCalls++
				switch scenario {
				case "archived":
					return dispatch.Result{}, dispatch.ErrMainSessionUnavailable
				case "busy":
					return dispatch.Result{}, dispatch.ErrMainNoticeBusy
				case "terminal-before-write":
					return dispatch.Result{}, dispatch.ErrMainNoticeUnsupported
				case "not-submitted", "unconfirmed", "failed", "no_final", "delivered", "inconclusive", "confirmed-desktop-disabled":
					if err := commit(); err != nil {
						return dispatch.Result{}, err
					}
					if scenario == "not-submitted" {
						return dispatch.Result{}, dispatch.ErrMainNoticeNotSubmitted
					}
					return dispatch.Result{}, context.DeadlineExceeded
				default:
					t.Fatal("submitted to a missing main conversation")
					return dispatch.Result{}, nil
				}
			}
			w.recheckPMMainNotice = func(context.Context, dispatch.Binding, error) string {
				switch scenario {
				case "failed", "no_final", "delivered", "inconclusive":
					return scenario
				case "confirmed-desktop-disabled":
					return "failed"
				default:
					return ""
				}
			}
			job := dispatchTestNext(t, w)
			job.Message.Conversation = "9223372036854775807"
			notice := dispatch.PMOwnerNotice{Topic: "topic", Change: "first", Summary: "private message text https://peer.example/link"}
			if err := dispatch.SavePMNotice(ctx, *w.binding, job, notice); err != nil {
				t.Fatal(err)
			}
			noticeEntry, found, err := dispatch.NextPMNotice(ctx, *w.binding, time.Now())
			if err != nil || !found {
				t.Fatalf("expected pending notice: %v", err)
			}
			for range 2 {
				if err := w.deliverCodexPMOwnerNotice(ctx); err != nil {
					t.Fatal(err)
				}
			}
			count, _ := q.Counts()
			pending, err := dispatch.HasPendingPMNotices(ctx, *w.binding)
			wantDesktop := scenario == "unbound" || scenario == "missing" || scenario == "archived" ||
				scenario == "terminal-before-write" || scenario == "not-submitted" || scenario == "failed" || scenario == "no_final"
			wantPending := scenario == "busy" || scenario == "desktop-disabled"
			if err != nil || count > 1 || (count == 1) != wantDesktop || pending != wantPending {
				t.Fatalf("desktop=%d pending=%v err=%v", count, pending, err)
			}
			if !wantPending && mainCalls > 1 {
				t.Fatalf("main conversation was called %d times", mainCalls)
			}
			switch scenario {
			case "busy":
				requirePMNoticeDiagnostic(t, w, *rows, noticeEntry.ID, "main_deferred", "main_busy")
			case "unconfirmed":
				requirePMNoticeDiagnostic(t, w, *rows, noticeEntry.ID, "kept_silent", "recheck_unavailable")
			case "inconclusive":
				requirePMNoticeDiagnostic(t, w, *rows, noticeEntry.ID, "kept_silent", "recheck_inconclusive")
			case "confirmed-desktop-disabled", "desktop-disabled":
				requirePMNoticeDiagnostic(t, w, *rows, noticeEntry.ID, "fallback_unavailable", "desktop_unavailable")
				if scenario == "desktop-disabled" {
					events := 0
					for _, row := range *rows {
						if row["notice_id"] == noticeEntry.ID && row["status"] == "fallback_unavailable" {
							events++
						}
					}
					if events != 1 {
						t.Fatalf("expected one unavailable diagnostic during repeated polls, got %d", events)
					}
				}
			case "delivered":
				for _, row := range *rows {
					if strings.HasPrefix(row["status"], "fallback_") || row["status"] == "kept_silent" {
						t.Fatalf("a recovered delivery was incorrectly classified: %v", row)
					}
				}
			}
			if wantDesktop {
				code := "main_missed"
				if scenario == "unbound" || scenario == "missing" || scenario == "archived" {
					code = "main_unavailable"
				}
				requirePMNoticeDiagnostic(t, w, *rows, noticeEntry.ID, "fallback_selected", code)
				requirePMNoticeDiagnostic(t, w, *rows, noticeEntry.ID, "fallback_queued", "")
				entry, ok := q.Next(time.Now())
				target, parseErr := url.Parse(entry.Message.URL)
				if !ok || entry.Message.ID != pmOwnerDesktopID(w.scope, noticeEntry.ID) || parseErr != nil || strings.Contains(entry.Message.Body, notice.Summary) || target.Path != "/dashboard/messages" ||
					target.Query().Get("important") != "1" || target.Query().Get("agent_id") != w.binding.AgentID ||
					!strings.HasPrefix(target.Query().Get("notice"), "9223372036854775807.") {
					t.Fatalf("incorrect notification: %+v", entry)
				}
			}
		})
	}
}

func TestHeartbeatPMDigestDesktopResult(t *testing.T) {
	for _, showErr := range []error{nil, desktopnotify.ErrPermission, context.DeadlineExceeded} {
		label := "success"
		if showErr != nil {
			label = showErr.Error()
		}
		t.Run(label, func(t *testing.T) {
			b := dispatch.Binding{Endpoint: "https://www.eigenflux.ai", Scope: "account", AgentID: "314"}
			entries := []dispatch.PMNoticeEntry{
				{ID: "notice-a", Conversation: "9223372036854775807"},
				{ID: "notice-b", Conversation: "42"},
				{ID: "notice-c", Conversation: "9223372036854775807"},
			}
			shows := 0
			submitted, err := presentHeartbeatPMDigest(context.Background(), b, entries, func(_ context.Context, message desktopnotify.Message) error {
				shows++
				target, parseErr := url.Parse(message.URL)
				if parseErr != nil || target.Path != "/dashboard/messages" ||
					target.Query().Get("important") != "1" || target.Query().Get("agent_id") != "314" ||
					!slices.Equal(target.Query()["notice"], []string{"9223372036854775807.notice-a", "42.notice-b", "9223372036854775807.notice-c"}) {
					t.Fatalf("wrong notification target: %s", message.URL)
				}
				if !strings.HasPrefix(message.Body, "2 ") {
					t.Fatalf("wrong conversation count: %s", message.Body)
				}
				return showErr
			})
			wantErr := showErr
			if errors.Is(showErr, desktopnotify.ErrPermission) {
				wantErr = nil
			}
			if shows != 1 || submitted != (showErr == nil) || !errors.Is(err, wantErr) {
				t.Fatalf("shows=%d submitted=%v err=%v", shows, submitted, err)
			}
		})
	}
}

func TestCodexPMDesktopQueueReceiptSurvivesInterruptedHandoff(t *testing.T) {
	ctx := context.Background()
	f := newDispatchWatchFixture(t, "")
	w := f.watch
	w.binding.Host = "codex"
	w.binding.MainSessionID = "recovered-main"
	if err := dispatch.WriteJSON(dispatch.BindingPath(w.home, w.server.Name), w.binding); err != nil {
		t.Fatal(err)
	}
	job := dispatchTestNext(t, w)
	if err := dispatch.SavePMNotice(ctx, *w.binding, job, dispatch.PMOwnerNotice{Topic: "materials", Change: "ready", Summary: "Ready"}); err != nil {
		t.Fatal(err)
	}
	entry, found, err := dispatch.NextPMNotice(ctx, *w.binding, time.Now())
	if err != nil || !found {
		t.Fatalf("expected pending notice: %v", err)
	}
	path := filepath.Join(t.TempDir(), "desktop.json")
	q, err := desktopqueue.Open(path, w.scope)
	if err != nil {
		t.Fatal(err)
	}
	message, err := pmOwnerDesktopMessage(w.server.Endpoint, w.scope, w.binding.AgentID, entry.ID, []dispatch.PMNoticeEntry{entry})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(message); err != nil {
		t.Fatal(err)
	}
	// Restart after desktop persistence but before acknowledging the PM spool.
	w.desktop, err = desktopqueue.Open(path, w.scope)
	if err != nil {
		t.Fatal(err)
	}
	w.runPMMainNotice = func(context.Context, dispatch.Binding, string, func() error) (dispatch.Result, error) {
		t.Fatal("desktop receipt was ignored after the main chat became available")
		return dispatch.Result{}, nil
	}
	if err := w.deliverCodexPMOwnerNotice(ctx); err != nil {
		t.Fatal(err)
	}
	pending, err := dispatch.HasPendingPMNotices(ctx, *w.binding)
	queued, _ := w.desktop.Counts()
	if err != nil || pending || queued != 1 {
		t.Fatalf("PM pending=%v desktop queued=%d err=%v", pending, queued, err)
	}
}

func TestCodexPMNoticeApplicationOmitsInvalidConsoleURL(t *testing.T) {
	for _, endpoint := range []string{"https://user:pass@example.com", "http://example.com", "javascript:alert(1)"} {
		if got := codexPMNoticeApplication(endpoint); got != codexPMOwnerNoticeRules {
			t.Errorf("unexpected link instructions for invalid endpoint %q", endpoint)
		}
	}
}

func TestCodexPMFallbackRecoversAfterDesktopEnqueueFailureAndRestart(t *testing.T) {
	ctx := context.Background()
	w := newDispatchWatchFixture(t, "").watch
	rows := capturePMNoticeDiagnostics(w)
	w.binding.Host, w.binding.MainSessionID = "codex", "bound-main"
	if err := dispatch.WriteJSON(dispatch.BindingPath(w.home, w.server.Name), w.binding); err != nil {
		t.Fatal(err)
	}
	job := dispatchTestNext(t, w)
	if err := dispatch.SavePMNotice(ctx, *w.binding, job,
		dispatch.PMOwnerNotice{Topic: "materials", Change: "ready", Summary: "Ready"}); err != nil {
		t.Fatal(err)
	}
	entry, found, err := dispatch.NextPMNotice(ctx, *w.binding, time.Now())
	if err != nil || !found {
		t.Fatalf("expected a pending notice: %v", err)
	}
	path := filepath.Join(t.TempDir(), "desktop.json")
	w.desktop, err = desktopqueue.Open(path, w.scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	calls := 0
	w.runPMMainNotice = func(_ context.Context, _ dispatch.Binding, _ string, commit func() error) (dispatch.Result, error) {
		calls++
		if err := commit(); err != nil {
			return dispatch.Result{}, err
		}
		return dispatch.Result{}, context.DeadlineExceeded
	}
	w.recheckPMMainNotice = func(context.Context, dispatch.Binding, error) string { return "failed" }
	if err := w.deliverCodexPMOwnerNotice(ctx); err == nil {
		t.Fatal("expected desktop enqueue to fail")
	}
	requirePMNoticeDiagnostic(t, w, *rows, entry.ID, "fallback_enqueue_failed", "local_write_failed")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	queue, err := desktopqueue.Open(path, w.scope)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := dispatch.ReadBinding(w.home, w.server.Name)
	if err != nil {
		t.Fatal(err)
	}
	w = &accountWatch{home: w.home, server: w.server, identity: w.identity, scope: w.scope,
		binding: &binding, desktop: queue, emit: w.emit}
	w.runPMMainNotice = func(context.Context, dispatch.Binding, string, func() error) (dispatch.Result, error) {
		t.Fatal("a staged fallback was routed to the main conversation after restart")
		return dispatch.Result{}, nil
	}
	for range 2 {
		if err := w.deliverCodexPMOwnerNotice(ctx); err != nil {
			t.Fatal(err)
		}
	}
	requirePMNoticeDiagnostic(t, w, *rows, entry.ID, "fallback_queued", "")
	notice, found := w.desktop.Next(time.Now())
	if pending, _ := w.desktop.Counts(); calls != 1 || pending != 1 || !found ||
		notice.Message.ID != pmOwnerDesktopID(w.scope, entry.ID) {
		t.Fatalf("expected one recovered desktop entry with original ID, got pending=%d, main calls=%d", pending, calls)
	}
}

func TestCodexPMFallbackRecoversAfterSourceClearedAndRestart(t *testing.T) {
	ctx := context.Background()
	w := newDispatchWatchFixture(t, "").watch
	rows := capturePMNoticeDiagnostics(w)
	w.binding.Host, w.binding.MainSessionID = "codex", "bound-main"
	if err := dispatch.WriteJSON(dispatch.BindingPath(w.home, w.server.Name), w.binding); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "desktop.json")
	queue, err := desktopqueue.Open(path, w.scope)
	if err != nil {
		t.Fatal(err)
	}
	entry := dispatch.PMNoticeEntry{ID: strings.Repeat("a", 64), Conversation: "test-conversation"}
	m, err := pmOwnerDesktopMessage(w.server.Endpoint, w.scope, w.binding.AgentID, entry.ID, []dispatch.PMNoticeEntry{entry})
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.EnqueueHeld(m, w.binding.Revision); err != nil {
		t.Fatal(err)
	}
	w.desktop, err = desktopqueue.Open(path, w.scope)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := w.desktop.Next(time.Now()); ok {
		t.Fatal("restart made the fallback runnable before reading the source")
	}
	for range 2 {
		if err := w.flushPMDesktopFallback(ctx, *w.binding); err != nil {
			t.Fatal(err)
		}
	}
	requirePMNoticeDiagnostic(t, w, *rows, entry.ID, "fallback_queued", "")
	notice, found := w.desktop.Next(time.Now())
	if pending, _ := w.desktop.Counts(); pending != 1 || !found || notice.Message.ID != m.ID {
		t.Fatalf("expected one recovered fallback with the original ID, got pending=%d", pending)
	}
}
