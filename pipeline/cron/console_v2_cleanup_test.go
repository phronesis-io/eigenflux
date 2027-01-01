package main

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func TestHQEventPartitionMaintenance(t *testing.T) {
	const prepare = "SELECT hq_prepare_event_partitions()"
	const repair = "SELECT hq_prepare_event_partitions(repair_default => true)"
	const archive = "SELECT hq_archive_event_month()"
	failure := errors.New("statement failed")
	for _, tc := range []struct {
		name      string
		scheduled bool
		failAt    string
		want      []string
	}{
		{"startup", false, "", nil},
		{"scheduled", true, "", []string{prepare, repair, archive}},
		{"prepare failed", true, prepare, []string{prepare, repair, archive}},
		{"repair failed", true, repair, []string{prepare, repair, archive}},
		{"archive failed", true, archive, []string{prepare, repair, archive}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			err := maintainHQEventPartitions(context.Background(), tc.scheduled, func(ctx context.Context, query string) error {
				calls = append(calls, query)
				deadline, ok := ctx.Deadline()
				budget := map[string]time.Duration{prepare: 15 * time.Second, repair: 45 * time.Second, archive: 90 * time.Second}[query]
				if !ok || time.Until(deadline) > budget || ctx.Err() != nil {
					t.Fatalf("invalid statement deadline for %s: %v", query, deadline)
				}
				if query == tc.failAt {
					return failure
				}
				return nil
			})
			if !slices.Equal(calls, tc.want) || (tc.failAt == "" && err != nil) || (tc.failAt != "" && !errors.Is(err, failure)) {
				t.Fatalf("calls = %v, error = %v", calls, err)
			}
		})
	}
}

func TestHQEventPartitionMaintenanceStopsOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	err := maintainHQEventPartitions(ctx, true, func(context.Context, string) error {
		calls++
		cancel()
		return nil
	})
	if calls != 1 || !errors.Is(err, context.Canceled) {
		t.Fatalf("calls = %d, error = %v", calls, err)
	}
}
