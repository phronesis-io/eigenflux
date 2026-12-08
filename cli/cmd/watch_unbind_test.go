package cmd

import (
	"context"
	"errors"
	"os"
	"testing"

	"cli.eigenflux.ai/internal/dispatch"
	watchstate "cli.eigenflux.ai/internal/watch"
	"cli.eigenflux.ai/internal/watchservice"
)

func TestWatchUnbindManagedAndResume(t *testing.T) {
	f := newDispatchWatchFixture(t, "")
	w := f.watch
	b := *w.binding
	cmd, _ := bindingTestCommand()
	owner, err := watchstate.Acquire(b.Home, b.Server)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if owner != nil {
			owner()
		}
	})
	w.handoff = newWatchHandoff()
	guard, err := w.guardDispatchAdmissions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer guard()
	var calls []bool
	first := true
	transition := func(_ context.Context, task watchservice.NotificationTask, prepare bool) (watchservice.Result, error) {
		calls = append(calls, prepare)
		if task.Dispatch || task.Scope != b.Scope || task.AgentID != b.AgentID || task.Home != b.Home {
			t.Fatalf("wrong task: %+v", task)
		}
		if prepare {
			if unlock, err := watchstate.AcquirePath(watchUnbindLockPath(b, "admission")); err == nil {
				unlock()
				t.Fatal("stopped dispatch without fencing admissions")
			}
			owner()
			owner = nil
			return watchservice.Result{Status: "task_stopped"}, nil
		}
		if _, err := dispatch.ReadBinding(b.Home, b.Server); !os.IsNotExist(err) {
			t.Fatalf("binding still present: %v", err)
		}
		stored, err := readNotificationWatch(b.Home, b.Server)
		if err != nil || !stored.DispatchDisabled || !sameBindingIdentity(stored, b) {
			t.Fatalf("notification intent: %+v %v", stored, err)
		}
		if first {
			first = false
			return watchservice.Result{}, errors.New("test startup failure")
		}
		return watchservice.Result{Status: "process_started"}, nil
	}
	if err := unbindWatch(cmd, transition); err == nil {
		t.Fatal("failed start reported success")
	}
	if err := unbindWatch(cmd, transition); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 3 || !calls[0] || calls[1] || calls[2] {
		t.Fatalf("unsafe retries: %v", calls)
	}
}

func TestWatchUnbindPreservesDispatchWhenUnsafe(t *testing.T) {
	for _, scenario := range []string{"older_owner", "in_flight", "unresolved_job", "foreign_notification", "external_owner"} {
		t.Run(scenario, func(t *testing.T) {
			w := newDispatchWatchFixture(t, "").watch
			b := *w.binding
			allowedPrepare := false
			switch scenario {
			case "older_owner", "external_owner":
				owner, err := watchstate.Acquire(b.Home, b.Server)
				if err != nil {
					t.Fatal(err)
				}
				defer owner()
				if scenario == "external_owner" {
					w.handoff = newWatchHandoff()
					guard, err := w.guardDispatchAdmissions(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					defer guard()
					allowedPrepare = true
				}
			case "in_flight":
				w.handoff = newWatchHandoff()
				guard, err := w.guardDispatchAdmissions(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				defer guard()
				if !w.handoff.begin() {
					t.Fatal("admission failed")
				}
				defer w.handoff.end()
			case "unresolved_job":
				_ = dispatchTestNext(t, w)
			case "foreign_notification":
				foreign := b
				foreign.AgentID = "foreign"
				if err := dispatch.WriteJSON(notificationWatchPath(b.Home, b.Server), foreign); err != nil {
					t.Fatal(err)
				}
			}
			cmd, _ := bindingTestCommand()
			err := unbindWatch(cmd, func(_ context.Context, _ watchservice.NotificationTask, prepare bool) (watchservice.Result, error) {
				if !allowedPrepare || !prepare {
					t.Fatalf("unexpected service transition %v", prepare)
				}
				return watchservice.Result{Status: "not_managed"}, nil
			})
			if err == nil {
				t.Fatal("unsafe unbind succeeded")
			}
			got, err := dispatch.ReadBinding(b.Home, b.Server)
			if err != nil || got.Revision != b.Revision {
				t.Fatalf("binding lost: %v", err)
			}
		})
	}
}

func TestWatchUnbindUnmanagedIdle(t *testing.T) {
	b := *newDispatchWatchFixture(t, "").watch.binding
	cmd, _ := bindingTestCommand()
	err := unbindWatch(cmd, func(context.Context, watchservice.NotificationTask, bool) (watchservice.Result, error) {
		return watchservice.Result{Status: "not_managed"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := readNotificationWatch(b.Home, b.Server)
	if err != nil || !stored.DispatchDisabled || !sameBindingIdentity(stored, b) {
		t.Fatalf("unmanaged: %+v %v", stored, err)
	}
}
