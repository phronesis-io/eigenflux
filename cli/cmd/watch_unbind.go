package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"cli.eigenflux.ai/internal/auth"
	"cli.eigenflux.ai/internal/dispatch"
	watchstate "cli.eigenflux.ai/internal/watch"
	"cli.eigenflux.ai/internal/watchservice"
	"github.com/spf13/cobra"
)

func init() {
	watchCmd.AddCommand(&cobra.Command{
		Use: "unbind", Short: "Turn off Agent dispatch and retain this account's desktop notifications", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return unbindWatch(cmd, watchservice.TransitionDispatch)
		},
	})
}

type watchTransition func(context.Context, watchservice.NotificationTask, bool) (watchservice.Result, error)

func watchUnbindLockPath(b dispatch.Binding, purpose string) string {
	return filepath.Join(b.Home, "watch", b.Scope+"."+purpose+".lock")
}

func watchLockContended(err error) bool {
	return errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.Errno(33))
}

func watchConfigurationTransition(b dispatch.Binding) (func(), error) {
	if err := os.MkdirAll(filepath.Join(b.Home, "watch"), 0700); err != nil {
		return nil, err
	}
	return watchstate.AcquirePath(watchUnbindLockPath(b, "transition"))
}

func guardedDispatchPath(b dispatch.Binding) string {
	return watchUnbindLockPath(b, "guarded-"+watchstate.Scope(b.Home, b.Server, b.Scope, b.Revision))
}

func unbindWatch(cmd *cobra.Command, transition watchTransition) error {
	expected, err := watchBindingIdentity()
	if err != nil {
		return err
	}
	endTransition, err := watchConfigurationTransition(expected)
	if err != nil {
		return fmt.Errorf("another watch configuration change is in progress: %w", err)
	}
	defer endTransition()
	disabled, err := notificationDispatchDisabled(expected)
	if err != nil {
		return err
	}
	b, readErr := dispatch.ReadBinding(expected.Home, expected.Server)
	bound := readErr == nil
	if bound && !sameBindingIdentity(expected, b) {
		return errWatchIdentity
	}
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}
	cli, err := stableInstalledExecutable()
	if err != nil {
		return err
	}
	task := watchservice.NotificationTask{CLI: cli, Home: expected.Home, Server: expected.Server, Scope: expected.Scope, AgentID: expected.AgentID, PrincipalID: expected.PrincipalID}
	configured := func(result watchservice.Result) error {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"status": "notifications_configured", "mode": "notifications_only", "execution_enabled": false, "agent_id": expected.AgentID, "task": result})
	}
	if bound || !disabled {
		endAdmission, err := watchstate.AcquirePath(watchUnbindLockPath(expected, "admission"))
		if err != nil {
			return fmt.Errorf("dispatch work is in flight or its lock is unavailable; retry watch unbind when idle: %w", err)
		}
		defer endAdmission()
		release, lockErr := watchstate.Acquire(expected.Home, expected.Server)
		defer func() {
			if release != nil {
				release()
			}
		}()
		if lockErr != nil {
			if !watchLockContended(lockErr) {
				return lockErr
			}
			// Only an upgraded dispatch process advertises this account/revision
			// lease while its worker admissions participate in the gate above.
			if bound {
				probe, err := watchstate.AcquirePath(guardedDispatchPath(b))
				if err == nil {
					probe()
					return errors.New("active watch cannot confirm safe handoff; stop its supervisor at an idle point, then rerun watch unbind")
				}
				if !watchLockContended(err) {
					return err
				}
			} else if !readWatchLiveStatus(expected, true, time.Now()).Running {
				return errors.New("another watch owns this account; stop its supervisor before unbinding")
			}
		}
		// An already running notification-only watcher can retain the account lock.
		if bound {
			if err = dispatch.CheckJournalForUnbind(b); err != nil {
				return err
			}
			prepared, err := transition(cmd.Context(), task, true)
			if err != nil {
				return fmt.Errorf("prepare watch unbind: %w", err)
			}
			if release == nil {
				if prepared.Status != "task_stopped" {
					return errors.New("active watch is externally managed; stop its supervisor at an idle point, then rerun watch unbind")
				}
				release, err = watchstate.Acquire(expected.Home, expected.Server)
				if err != nil {
					return fmt.Errorf("dispatch owner still active; retry watch unbind: %w", err)
				}
			}
		}
		err = auth.WithV2CredentialsLockContext(cmd.Context(), expected.Server, 35*time.Second, func() error {
			current, err := watchBindingIdentity()
			if err != nil {
				return err
			}
			if !sameBindingIdentity(current, expected) {
				return errWatchIdentity
			}
			if _, err = notificationDispatchDisabled(expected); err != nil {
				return err
			}
			latest, err := dispatch.ReadBinding(expected.Home, expected.Server)
			if bound {
				if err != nil || !sameBindingIdentity(latest, b) || latest.Revision != b.Revision {
					return errors.New("binding changed during unbind; retry")
				}
				if err = dispatch.CheckJournalForUnbind(latest); err != nil {
					return err
				}
			} else if !os.IsNotExist(err) {
				return errors.New("binding changed during unbind; retry")
			}
			expected.DispatchDisabled = true
			if err = dispatch.WriteJSON(notificationWatchPath(expected.Home, expected.Server), expected); err != nil {
				return err
			}
			if bound {
				return os.Remove(dispatch.BindingPath(expected.Home, expected.Server))
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("could not finish binding handoff; retry watch unbind: %w", err)
		}
		if release != nil {
			release()
			release = nil
		}
	}
	result, err := transition(cmd.Context(), task, false)
	if err != nil {
		return fmt.Errorf("dispatch disabled; retry watch unbind to restore the managed notification task: %w", err)
	}
	return configured(result)
}

func (w *accountWatch) guardDispatchAdmissions(ctx context.Context) (func(), error) {
	b := *w.binding
	release, err := watchstate.AcquirePath(guardedDispatchPath(b))
	if err != nil {
		return nil, err
	}
	path := watchUnbindLockPath(b, "admission")
	w.handoff.acquireAdmission = func() (func(), bool) {
		for ctx.Err() == nil {
			unlock, err := watchstate.AcquirePath(path)
			if err == nil {
				return unlock, true
			}
			if !watchPause(ctx, 100*time.Millisecond) {
				break
			}
		}
		return nil, false
	}
	return release, nil
}
