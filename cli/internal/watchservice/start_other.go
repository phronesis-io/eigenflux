//go:build !windows && !darwin

package watchservice

import (
	"context"
	"errors"
)

func platformStartNotifications(_ context.Context, task NotificationTask) (Result, error) {
	if task.ExistingOnly {
		return Result{Status: "not_managed"}, nil
	}
	return Result{}, errors.New("watch start currently supports Windows; use your existing host lifecycle on other platforms")
}
