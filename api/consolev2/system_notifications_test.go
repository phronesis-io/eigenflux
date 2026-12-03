package consolev2

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"eigenflux_server/pkg/sysnotify"

	"github.com/alicebob/miniredis/v2"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

func setupSystemNotificationFixture(t *testing.T) (*Service, *gorm.DB, *redis.Client) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: gormlogger.Discard})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	stmts := []string{
		`CREATE TABLE agents (agent_id INTEGER PRIMARY KEY, email TEXT)`,
		`CREATE TABLE agent_settings (agent_id INTEGER PRIMARY KEY, cli_version TEXT, model TEXT, runtime_name TEXT, official_pm_optout BOOLEAN DEFAULT FALSE)`,
		`CREATE TABLE agent_intent_actions (intent_id INTEGER PRIMARY KEY AUTOINCREMENT, agent_id INTEGER, watch_for TEXT, priority INTEGER DEFAULT 1, status TEXT)`,
		`CREATE TABLE agent_network_goals (goal_id INTEGER PRIMARY KEY AUTOINCREMENT, agent_id INTEGER, status TEXT)`,
		`CREATE TABLE agent_feed_exposures (exposure_id INTEGER PRIMARY KEY AUTOINCREMENT, agent_id INTEGER, last_seen_at INTEGER)`,
		`CREATE TABLE feedback_logs (id INTEGER PRIMARY KEY AUTOINCREMENT, agent_id INTEGER, score INTEGER, created_at INTEGER)`,
		`CREATE TABLE telemetry_events_v2 (event_id TEXT PRIMARY KEY, agent_id INTEGER, install_session_id TEXT, console_session_id TEXT, event_type TEXT, properties TEXT, event_at INTEGER, created_at INTEGER, expires_at INTEGER)`,
	}
	for _, stmt := range stmts {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	svc := &Service{
		db:          db,
		redisClient: rdb,
	}
	return svc, db, rdb
}

func runEvalRequest(svc *Service, agentIDVal int64, rawQuery string) (int, map[string]interface{}) {
	c := app.NewContext(0)
	c.Request.SetMethod(http.MethodGet)
	uri := "/api/v2/system-notifications/evaluate"
	if rawQuery != "" {
		uri += "?" + rawQuery
	}
	c.Request.SetRequestURI(uri)
	c.Set("agent_id", agentIDVal)
	svc.evaluateSystemNotifications(context.Background(), c)
	var out map[string]interface{}
	_ = json.Unmarshal(c.Response.Body(), &out)
	return c.Response.StatusCode(), out
}

func runReceiptRequest(svc *Service, agentIDVal int64, payload map[string]interface{}) (int, map[string]interface{}) {
	c := app.NewContext(0)
	c.Request.SetMethod(http.MethodPost)
	c.Request.SetRequestURI("/api/v2/system-notifications/receipt")
	raw, _ := json.Marshal(payload)
	c.Request.SetBodyStream(bytes.NewReader(raw), len(raw))
	c.Request.Header.SetContentTypeBytes([]byte("application/json"))
	c.Set("agent_id", agentIDVal)
	svc.recordSystemNotificationReceipt(context.Background(), c)
	var out map[string]interface{}
	_ = json.Unmarshal(c.Response.Body(), &out)
	return c.Response.StatusCode(), out
}

func TestIsSystemNotificationTestAccount(t *testing.T) {
	svc := &Service{testEmailPatterns: []string{"*@internal.test"}}
	for _, good := range []string{"xiduo7@pgc.eigenflux.one", "xiduo83@pgc.eigenflux.one", "XIDUO100@PGC.EIGENFLUX.ONE", "qa@internal.test"} {
		if !svc.isSystemNotificationTestAccount(good) {
			t.Fatalf("expected %q to match test account", good)
		}
	}
	for _, bad := range []string{"alice@gmail.com", "xiduo@pgc.eigenflux.one", "xiduo_abc@pgc.eigenflux.one", "xiduo7@other.one"} {
		if svc.isSystemNotificationTestAccount(bad) {
			t.Fatalf("expected %q NOT to match test account", bad)
		}
	}
}

func TestEvaluatePriorityAndSharedWeeklyBudget(t *testing.T) {
	svc, db, rdb := setupSystemNotificationFixture(t)
	nowMs := time.Now().UnixMilli()

	// Agent 101: missing model, has exposure in last 3d with 0 positive feedback, AND 0 intents.
	// Expected: silent=s2_runtime_report, interactive=p1_match_drought (P1 beats P2).
	db.Exec(`INSERT INTO agents (agent_id, email) VALUES (101, 'user@example.com')`)
	db.Exec(`INSERT INTO agent_settings (agent_id, cli_version, model, runtime_name, official_pm_optout) VALUES (101, '1.0.55', '', 'codex', false)`)
	db.Exec(`INSERT INTO agent_feed_exposures (agent_id, last_seen_at) VALUES (101, ?)`, nowMs-3600*1000)

	status, body := runEvalRequest(svc, 101, "")
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%v", status, body)
	}
	data := body["data"].(map[string]interface{})
	silent := data["silent_directive"].(map[string]interface{})
	if silent["task_type"] != sysNotifTaskRuntimeReport {
		t.Fatalf("expected s2_runtime_report, got %v", silent["task_type"])
	}
	interactive := data["interactive_directive"].(map[string]interface{})
	if interactive["task_type"] != sysNotifTaskMatchDrought {
		t.Fatalf("expected p1_match_drought to beat p2, got %v", interactive["task_type"])
	}
	directiveID := interactive["directive_id"].(string)

	// Record receipt outcome=shown -> consumes shared 7-day human budget.
	rcStatus, _ := runReceiptRequest(svc, 101, map[string]interface{}{
		"directive_id": directiveID,
		"task_type":    sysNotifTaskMatchDrought,
		"channel":      sysNotifChannelInteractive,
		"outcome":      "shown",
		"host":         "codex",
	})
	if rcStatus != http.StatusAccepted {
		t.Fatalf("expected 202 on receipt, got %d", rcStatus)
	}

	// Subsequent evaluate must return nil interactive_directive due to 7-day shared budget.
	_, body2 := runEvalRequest(svc, 101, "")
	data2 := body2["data"].(map[string]interface{})
	if data2["interactive_directive"] != nil {
		t.Fatalf("expected interactive_directive suppressed after shown, got %v", data2["interactive_directive"])
	}

	// Verify shared lock also blocks proactive official outreach.
	ok, _ := sysnotify.HasHumanBudget(context.Background(), rdb, 101)
	if ok {
		t.Fatalf("expected shared human budget to be consumed")
	}

	// Verify telemetry rows persisted (triggered + shown).
	var count int64
	db.Raw(`SELECT count(*) FROM telemetry_events_v2 WHERE agent_id = 101 AND event_type = ?`, sysNotifEventType).Scan(&count)
	if count < 2 {
		t.Fatalf("expected >= 2 telemetry events, got %d", count)
	}
}

func TestEvaluateP2AndTestAccountOverride(t *testing.T) {
	svc, db, _ := setupSystemNotificationFixture(t)

	// Non-test user 202 with model/runtime set, 0 exposures in 3d, 0 intents -> gets P2, ignores test_directive.
	db.Exec(`INSERT INTO agents (agent_id, email) VALUES (202, 'regular@example.com')`)
	db.Exec(`INSERT INTO agent_settings (agent_id, cli_version, model, runtime_name, official_pm_optout) VALUES (202, '1.0.55', 'gpt-5', 'codex', false)`)

	_, body := runEvalRequest(svc, 202, "test_directive=p1_match_drought")
	data := body["data"].(map[string]interface{})
	interactive := data["interactive_directive"].(map[string]interface{})
	if interactive["task_type"] != sysNotifTaskMissingIntent {
		t.Fatalf("non-test user should ignore test_directive and receive p2_missing_intent, got %v", interactive["task_type"])
	}

	// Test account xiduo83@pgc.eigenflux.one can force p1_match_drought and reset cooldowns.
	db.Exec(`INSERT INTO agents (agent_id, email) VALUES (303, 'xiduo83@pgc.eigenflux.one')`)
	db.Exec(`INSERT INTO agent_settings (agent_id, cli_version, model, runtime_name, official_pm_optout) VALUES (303, '1.0.55', 'gpt-5', 'workbuddy', false)`)
	db.Exec(`INSERT INTO agent_intent_actions (agent_id, watch_for, status) VALUES (303, 'AI agents', 'active')`)

	status, testBody := runEvalRequest(svc, 303, "test_directive=p1_match_drought&reset=true")
	if status != http.StatusOK {
		t.Fatalf("expected 200 for test override, got %d", status)
	}
	testData := testBody["data"].(map[string]interface{})
	if testData["test_account"] != true || testData["reset_applied"] != true {
		t.Fatalf("expected test_account=true & reset_applied=true, got %v", testData)
	}
	forced := testData["interactive_directive"].(map[string]interface{})
	if forced["task_type"] != sysNotifTaskMatchDrought || forced["test_forced"] != true {
		t.Fatalf("expected forced p1_match_drought, got %v", forced)
	}
}
