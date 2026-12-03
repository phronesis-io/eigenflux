package sysnotify

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestHumanAndSilentBudgets(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer rdb.Close()

	ctx := context.Background()
	const agentID int64 = 42

	ok, err := HasHumanBudget(ctx, rdb, agentID)
	if err != nil || !ok {
		t.Fatalf("expected human budget available, got ok=%v err=%v", ok, err)
	}

	claimed, err := ConsumeHumanBudget(ctx, rdb, agentID, "official:trending", HumanBudgetTTL)
	if err != nil || !claimed {
		t.Fatalf("expected first consume to succeed, got claimed=%v err=%v", claimed, err)
	}

	// Second consume by interactive system notification must be blocked by the same shared lock.
	claimedAgain, err := ConsumeHumanBudget(ctx, rdb, agentID, "sysnotif:p1_match_drought", HumanBudgetTTL)
	if err != nil || claimedAgain {
		t.Fatalf("expected second consume to be blocked, got claimed=%v err=%v", claimedAgain, err)
	}

	ok, err = HasHumanBudget(ctx, rdb, agentID)
	if err != nil || ok {
		t.Fatalf("expected human budget spent, got ok=%v err=%v", ok, err)
	}

	// Release restores budget.
	ReleaseHumanBudget(ctx, rdb, agentID)
	ok, err = HasHumanBudget(ctx, rdb, agentID)
	if err != nil || !ok {
		t.Fatalf("expected human budget restored after release, got ok=%v err=%v", ok, err)
	}

	// Silent budget & ClearAgentState.
	if err := ConsumeSilentBudget(ctx, rdb, agentID, "s2_runtime_report", time.Hour); err != nil {
		t.Fatalf("ConsumeSilentBudget: %v", err)
	}
	if err := SetCooldown(ctx, rdb, DismissedKey("p1_match_drought", agentID), "dismissed", time.Hour); err != nil {
		t.Fatalf("SetCooldown: %v", err)
	}
	silentOK, _ := HasSilentBudget(ctx, rdb, agentID)
	if silentOK {
		t.Fatalf("expected silent budget consumed")
	}
	if err := ClearAgentState(ctx, rdb, agentID, []string{"p1_match_drought"}); err != nil {
		t.Fatalf("ClearAgentState: %v", err)
	}
	silentOK, _ = HasSilentBudget(ctx, rdb, agentID)
	dismissed, _ := IsKeyActive(ctx, rdb, DismissedKey("p1_match_drought", agentID))
	if !silentOK || dismissed {
		t.Fatalf("expected state cleared, got silentOK=%v dismissed=%v", silentOK, dismissed)
	}
}
