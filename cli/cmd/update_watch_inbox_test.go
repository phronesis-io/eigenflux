package cmd

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"cli.eigenflux.ai/internal/dispatch"
	watchstate "cli.eigenflux.ai/internal/watch"
	"cli.eigenflux.ai/internal/watchservice"
)

// Exercise recovery with a fresh Watch and a persisted account. Substitute the
// OS task launcher and Codex host so the test cannot touch a user's inbox.
func TestUpdatedWatchResumesSelectedInbox(t *testing.T) {
	f := newDispatchWatchFixture(t, "")
	old := f.watch
	b := *old.binding
	b.Host, b.Mode = "codex", "native"
	b.MainSessionID = "01a21b86-28e8-7310-9850-65b106d67f3f"
	home := t.TempDir()
	b.Env = map[string]string{"CODEX_HOME": home}
	dir := filepath.Join(home, "sessions")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rollout-"+b.MainSessionID+".jsonl"), []byte(`{"type":"session_meta","payload":{"id":"`+b.MainSessionID+`"}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	path := dispatch.BindingPath(b.Home, b.Server)
	if err := dispatch.WriteJSON(path, b); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	ready := make(chan struct{})
	submitted := make(chan string, 2)
	done := make(chan error, 1)
	var calls atomic.Int32
	var restored *accountWatch
	deps := updateRecoveryDeps{
		verify: old.dispatchIdentityOK,
		sync: func(binding dispatch.Binding) error {
			_, err := localHeartbeatSkillsAt(binding.SkillsDir, binding.Host)
			return err
		},
		live: func(binding dispatch.Binding, notifications bool) watchLiveStatus {
			return readWatchLiveStatus(binding, notifications, time.Now())
		},
		probe: func(_ context.Context, binding dispatch.Binding) dispatch.MainNoticeProbe {
			ok := binding.MainSessionID == b.MainSessionID && binding.ValidateMainSession() == nil
			return dispatch.MainNoticeProbe{TargetMatched: ok, TransportAvailable: true, Enabled: true}
		},
		start: func(_ context.Context, task watchservice.NotificationTask) (watchservice.Result, error) {
			if !task.Dispatch || task.Home != b.Home || task.AgentID != b.AgentID {
				t.Fatalf("wrong recovery task: %+v", task)
			}
			restored = &accountWatch{home: task.Home, scope: task.Scope, server: old.server, identity: old.identity, wake: make(chan struct{}, 1)}
			if err := restored.enableDispatch(); err != nil {
				return watchservice.Result{}, err
			}
			restored.runAgent = func(ctx context.Context, req dispatch.Request) (dispatch.Result, error) {
				select {
				case <-ready:
				case <-ctx.Done():
					return dispatch.Result{}, ctx.Err()
				}
				data, err := json.Marshal(dispatch.Decision{Version: 1, RequestID: req.ID, Action: "no_reply", OwnerNotice: &dispatch.PMOwnerNotice{Topic: "materials", Change: "ready", Summary: "Materials available", NeedsAction: true}})
				return dispatch.Result{Text: string(data), SessionID: "background"}, err
			}
			restored.runPMMainNotice = func(_ context.Context, target dispatch.Binding, _ string, commit func() error) (dispatch.Result, error) {
				if err := commit(); err != nil {
					return dispatch.Result{}, err
				}
				calls.Add(1)
				submitted <- target.MainSessionID
				return dispatch.Result{SessionID: target.MainSessionID, RunID: "turn", Text: "Materials available"}, nil
			}
			release, err := watchstate.Acquire(task.Home, task.Server)
			if err != nil {
				return watchservice.Result{}, err
			}
			go func() {
				err := restored.run(ctx, io.Discard)
				release()
				done <- err
			}()
			t.Cleanup(func() {
				cancel()
				if err := <-done; err != nil {
					t.Errorf("watch shutdown: %v", err)
				}
			})
			return watchservice.Result{Status: "process_started"}, nil
		},
	}
	old.binding = &b
	recovery := recoverUpdatedWatch(ctx, b, &b, "test-cli", deps)

	if recovery.Status != "ready" || !recovery.VersionVerified {
		t.Fatalf("watch recovery: %+v", recovery)
	}
	close(ready)
	select {
	case target := <-submitted:
		if target != b.MainSessionID {
			t.Fatalf("wrong inbox %s", target)
		}
	case <-ctx.Done():
		t.Fatal("no important PM after recovery")
	}
	if err := restored.deliverCodexPMOwnerNotice(ctx); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(before) != string(after) || calls.Load() != 1 {
		t.Fatalf("binding preserved=%v deliveries=%d err=%v", string(before) == string(after), calls.Load(), err)
	}
}
