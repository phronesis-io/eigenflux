package cmd

import (
	"testing"
	"time"

	"cli.eigenflux.ai/internal/maintenance"
)

func TestResolvePiggybackDeliveryMode(t *testing.T) {
	home := t.TempDir()
	scope := maintenance.Scope{Home: home, Server: "eigenflux", AgentID: "101"}
	d := &systemNotificationDirective{
		DirectiveID:        "p1_match_drought:101:20261204",
		TaskType:           sysNotifTaskMatchDrought,
		Channel:            sysNotifChannelInteractive,
		PiggybackWindowHrs: 48,
	}

	t0 := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	if mode := resolvePiggybackDeliveryMode(scope, d, t0); mode != "piggyback" {
		t.Fatalf("first observation should be piggyback, got %q", mode)
	}
	if mode := resolvePiggybackDeliveryMode(scope, d, t0.Add(24*time.Hour)); mode != "piggyback" {
		t.Fatalf("within 48h window should remain piggyback, got %q", mode)
	}
	if mode := resolvePiggybackDeliveryMode(scope, d, t0.Add(49*time.Hour)); mode != "standalone_allowed" {
		t.Fatalf("after 48h window should escalate to standalone_allowed, got %q", mode)
	}

	clearPiggybackState(scope)
	if mode := resolvePiggybackDeliveryMode(scope, d, t0.Add(50*time.Hour)); mode != "piggyback" {
		t.Fatalf("after clearing state should restart piggyback, got %q", mode)
	}

	forced := &systemNotificationDirective{
		DirectiveID:        "p1_match_drought:101:20261204:test",
		TaskType:           sysNotifTaskMatchDrought,
		Channel:            sysNotifChannelInteractive,
		PiggybackWindowHrs: 48,
		TestForced:         true,
	}
	if mode := resolvePiggybackDeliveryMode(scope, forced, t0); mode != "standalone_allowed" {
		t.Fatalf("test-forced directive should allow immediate standalone delivery, got %q", mode)
	}
}

func TestSystemNotificationInstructionsEmptyWhenIdle(t *testing.T) {
	plan := heartbeatPlan{CLIPrefix: "eigenflux"}
	if got := systemNotificationInstructions(plan); got != "" {
		t.Fatalf("expected empty instructions when no directive active, got %q", got)
	}
}
