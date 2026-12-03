// Package sysnotify centralizes shared Redis cooldown and budget keys for
// dual-channel automatic system notifications and proactive official outreach.
package sysnotify

import (
	"context"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	SilentCooldownTTL      = 24 * time.Hour
	HumanBudgetTTL         = 7 * 24 * time.Hour
	ModelUnavailableTTL    = 14 * 24 * time.Hour
	MatchDroughtDismissTTL = 14 * 24 * time.Hour
	MissingIntentDismissTTL = 30 * 24 * time.Hour
)

func HumanBudgetKey(agentID int64) string {
	return fmt.Sprintf("sysnotif:human_budget:%d", agentID)
}

func SilentCooldownKey(agentID int64) string {
	return fmt.Sprintf("sysnotif:silent:%d", agentID)
}

func ModelUnavailableKey(agentID int64) string {
	return fmt.Sprintf("sysnotif:model_unavailable:%d", agentID)
}

func DismissedKey(taskType string, agentID int64) string {
	return fmt.Sprintf("sysnotif:dismissed:%s:%d", taskType, agentID)
}

// HasHumanBudget reports whether the agent still has weekly human-facing
// notification budget available. Fails closed (returns false) on Redis error so
// outages never cause notification storms.
func HasHumanBudget(ctx context.Context, rdb *redis.Client, agentID int64) (bool, error) {
	if rdb == nil || agentID <= 0 {
		return false, nil
	}
	n, err := rdb.Exists(ctx, HumanBudgetKey(agentID)).Result()
	if err != nil {
		return false, err
	}
	return n == 0, nil
}

// ConsumeHumanBudget atomically claims the agent's 7-day human interruption
// budget. Returns true when claimed, false if already spent or Redis is unavailable.
func ConsumeHumanBudget(ctx context.Context, rdb *redis.Client, agentID int64, source string, ttl time.Duration) (bool, error) {
	if rdb == nil || agentID <= 0 {
		return false, nil
	}
	if ttl <= 0 {
		ttl = HumanBudgetTTL
	}
	if source == "" {
		source = "system_notification"
	}
	return rdb.SetNX(ctx, HumanBudgetKey(agentID), source, ttl).Result()
}

// ReleaseHumanBudget releases the budget key when a proactive send fails before
// delivery.
func ReleaseHumanBudget(ctx context.Context, rdb *redis.Client, agentID int64) {
	if rdb == nil || agentID <= 0 {
		return
	}
	_ = rdb.Del(ctx, HumanBudgetKey(agentID)).Err()
}

// HasSilentBudget reports whether the agent's daily silent-channel cooldown is clear.
func HasSilentBudget(ctx context.Context, rdb *redis.Client, agentID int64) (bool, error) {
	if rdb == nil || agentID <= 0 {
		return false, nil
	}
	n, err := rdb.Exists(ctx, SilentCooldownKey(agentID)).Result()
	if err != nil {
		return false, err
	}
	return n == 0, nil
}

// ConsumeSilentBudget sets the 24-hour silent-channel cooldown.
func ConsumeSilentBudget(ctx context.Context, rdb *redis.Client, agentID int64, source string, ttl time.Duration) error {
	if rdb == nil || agentID <= 0 {
		return nil
	}
	if ttl <= 0 {
		ttl = SilentCooldownTTL
	}
	if source == "" {
		source = "silent"
	}
	return rdb.Set(ctx, SilentCooldownKey(agentID), source, ttl).Err()
}

// IsKeyActive checks whether an auxiliary cooldown key (e.g., dismissed or
// model_unavailable) is currently active. Fails closed (true) on Redis error.
func IsKeyActive(ctx context.Context, rdb *redis.Client, key string) (bool, error) {
	if rdb == nil || key == "" {
		return false, nil
	}
	n, err := rdb.Exists(ctx, key).Result()
	if err != nil {
		return true, err
	}
	return n > 0, nil
}

// SetCooldown sets a bounded cooldown key in Redis.
func SetCooldown(ctx context.Context, rdb *redis.Client, key, value string, ttl time.Duration) error {
	if rdb == nil || key == "" || ttl <= 0 {
		return nil
	}
	return rdb.Set(ctx, key, value, ttl).Err()
}

// ClearAgentState clears all system-notification cooldown keys for a test agent.
func ClearAgentState(ctx context.Context, rdb *redis.Client, agentID int64, taskTypes []string) error {
	if rdb == nil || agentID <= 0 {
		return nil
	}
	keys := []string{
		HumanBudgetKey(agentID),
		SilentCooldownKey(agentID),
		ModelUnavailableKey(agentID),
	}
	for _, task := range taskTypes {
		keys = append(keys, DismissedKey(task, agentID))
	}
	return rdb.Del(ctx, keys...).Err()
}
