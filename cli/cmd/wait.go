package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const (
	defaultWaitTimeout = 15 * time.Minute
	waitInterval       = 5 * time.Second
)

func addWaitForFlag(cmd *cobra.Command, targets ...string) {
	choices := strings.Join(targets, ", ")
	cmd.Flags().String("wait-for", "", "Check every 5s for up to 15m, returning on the next action or target: "+choices)
	cmd.Args = cobra.MatchAll(cmd.Args, func(cmd *cobra.Command, _ []string) error {
		target, _ := cmd.Flags().GetString("wait-for")
		if cmd.Flags().Changed("wait-for") && !slices.Contains(targets, target) {
			return fmt.Errorf("--wait-for must be one of: %s", choices)
		}
		return nil
	})
}

// Only the command knows which results are safe to retry. Without a target,
// run once with the original context and preserve the normal output.
func waitFor[T any](ctx context.Context, target string, timeout time.Duration, check func(context.Context) (value T, pending bool, err error)) (T, error) {
	if target != "" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	for {
		value, pending, err := check(ctx)
		if err != nil || !pending || target == "" {
			return value, err
		}
		// Do not race the deadline with a final poll at the same instant.
		var next <-chan time.Time
		if deadline, _ := ctx.Deadline(); time.Until(deadline) > waitInterval {
			next = time.After(waitInterval)
		}
		select {
		case <-ctx.Done():
			return value, fmt.Errorf("waiting for %s stopped (resume with the same request): %w", target, ctx.Err())
		case <-next:
		}
	}
}
