package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"eigenflux_server/pkg/consolev2retention"
	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/logger"

	"github.com/redis/go-redis/v9"
)

const (
	lockKeyConsoleV2Cleanup = "lock:cron:console_v2_cleanup"
	consoleV2CleanupBatch   = 5000
	consoleV2CleanupMaxRuns = 100
)

// StartConsoleV2Cleanup keeps high-volume Feed snapshots bounded. One leader
// deletes small indexed batches; requests never perform retention work.
func StartConsoleV2Cleanup(ctx context.Context, rdb *redis.Client) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	cleanupConsoleV2WithLock(ctx, rdb, false)
	logger.Default().Info("Console V2 cleanup cron started", "interval", "10m", "batch_size", consoleV2CleanupBatch)
	for {
		select {
		case <-ctx.Done():
			logger.Default().Info("Console V2 cleanup cron stopped")
			return
		case <-ticker.C:
			cleanupConsoleV2WithLock(ctx, rdb, true)
		}
	}
}

func cleanupConsoleV2WithLock(ctx context.Context, rdb *redis.Client, scheduled bool) {
	token, acquired, err := acquireLock(ctx, rdb, lockKeyConsoleV2Cleanup, 5*time.Minute)
	if err != nil || !acquired {
		if err != nil {
			logger.Default().Warn("Console V2 cleanup lock failed", "err", err)
		}
		return
	}
	defer releaseLock(rdb, lockKeyConsoleV2Cleanup, token)

	cleanupConsoleV2Data(ctx)
	err = maintainHQEventPartitions(ctx, scheduled, func(ctx context.Context, query string) error {
		return db.DB.WithContext(ctx).Exec(query).Error
	})
	if err != nil {
		logger.Default().Error("HQ event partition maintenance failed", "err", err)
	}
}

// Only scheduled ticks may change partitions. Commit prepared days independently
// so a failed monthly consolidation cannot undo the next week's partitions.
func maintainHQEventPartitions(ctx context.Context, scheduled bool, exec func(context.Context, string) error) error {
	if !scheduled {
		return nil
	}
	var failures error
	for _, step := range []struct {
		query   string
		timeout time.Duration
	}{
		{"SELECT hq_prepare_event_partitions()", 15 * time.Second},
		{"SELECT hq_prepare_event_partitions(repair_default => true)", 45 * time.Second},
		{"SELECT hq_archive_event_month()", 90 * time.Second},
	} {
		if err := ctx.Err(); err != nil {
			return err
		}
		stepCtx, cancel := context.WithTimeout(ctx, step.timeout)
		err := exec(stepCtx, step.query)
		cancel()
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("%s: %w", step.query, err))
		}
	}
	return failures
}

func cleanupConsoleV2Data(ctx context.Context) {
	deadline := time.Now().Add(2 * time.Minute)
	jobs := consolev2retention.Jobs()
	totals := make(map[string]int64, len(jobs))
	completed := make(map[string]bool, len(jobs))
	for run := 0; run < consoleV2CleanupMaxRuns && time.Now().Before(deadline); run++ {
		progress := false
		for _, job := range jobs {
			if completed[job.Name] || time.Now().After(deadline) {
				continue
			}
			statementCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			result := db.DB.WithContext(statementCtx).Exec(job.SQL, consoleV2CleanupBatch)
			cancel()
			if result.Error != nil {
				logger.Default().Error("Console V2 cleanup job failed", "job", job.Name, "err", result.Error)
				return
			}
			totals[job.Name] += result.RowsAffected
			completed[job.Name] = result.RowsAffected < consoleV2CleanupBatch
			progress = progress || result.RowsAffected > 0
		}
		if !progress {
			break
		}
	}
	for _, job := range jobs {
		if totals[job.Name] > 0 {
			logger.Default().Info("Console V2 cleanup completed", "job", job.Name, "rows", totals[job.Name])
		}
	}
}
