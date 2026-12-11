package api

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"eigenflux_server/api/dal"
	"eigenflux_server/pkg/consolev2retention"
	"eigenflux_server/pkg/db"
	"github.com/cloudwego/hertz/pkg/app"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestPostgresActivityCalendarSurvivesCleanup(t *testing.T) {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN required")
	}
	conn, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := conn.DB()
	defer sqlDB.Close()
	tx := conn.Begin()
	defer tx.Rollback()
	prev := db.DB
	db.DB = tx
	defer func() { db.DB = prev }()
	exec := func(query string, args ...any) {
		t.Helper()
		if err := tx.Exec(query, args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	// Shadow the production tables in a disposable schema. Start with a
	// mixed day: proxies before the first surviving log, then authoritative logs.
	schema := fmt.Sprintf("calendar_%d", time.Now().UnixNano())
	exec("CREATE SCHEMA " + schema)
	exec("SET LOCAL search_path TO " + schema)
	exec("SET LOCAL TIME ZONE 'UTC'")
	exec(`CREATE TABLE agent_activity_log (log_id bigint PRIMARY KEY, agent_id bigint, created_at bigint);
		CREATE TABLE feedback_logs (agent_id bigint, feedback_at bigint);
		CREATE TABLE item_stats (author_agent_id bigint, created_at bigint);
		CREATE TABLE private_messages (sender_id bigint, created_at bigint)`)
	loc := time.FixedZone("UTC+8", 8*3600)
	old := time.Now().In(loc).AddDate(0, 0, -100)
	midnight := time.Date(old.Year(), old.Month(), old.Day(), 0, 0, 0, 0, loc)
	cut := midnight.UnixMilli() + 1
	exec("INSERT INTO feedback_logs VALUES (1,?),(1,?),(1,?),(2,?)", cut-2, cut-1, cut, cut-1)
	exec("INSERT INTO item_stats VALUES (1,?)", cut-1)
	exec("INSERT INTO private_messages VALUES (1,?)", cut-1)
	exec("INSERT INTO agent_activity_log VALUES (10,1,?)", cut)
	for _, file := range []string{"000149_activity_calendar.sql", "000150_activity_calendar_history.sql"} {
		raw, err := os.ReadFile("../../../../migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		up, _, _ := strings.Cut(string(raw), "-- +goose Down")
		exec(up)
	}
	exec("INSERT INTO agent_activity_log VALUES (11,1,?),(12,1,?) ON CONFLICT DO NOTHING", cut+1, cut+2)
	exec("INSERT INTO agent_activity_log VALUES (11,1,?) ON CONFLICT DO NOTHING", cut+1)
	exec("SAVEPOINT before_insert")
	exec("INSERT INTO agent_activity_log VALUES (13,1,?)", cut+3)
	exec("ROLLBACK TO SAVEPOINT before_insert")

	check := func() {
		t.Helper()
		c := app.NewContext(0)
		c.Set("agent_id", int64(1))
		c.Request.SetRequestURI("/api/v1/console/activity-calendar?days=365")
		ConsoleGetActivityCalendar(context.Background(), c)
		var body struct {
			Code int
			Data struct {
				Calendar []dal.DateCount
				Total    int64 `json:"total_pushes_month"`
			}
		}
		if err := json.Unmarshal(c.Response.Body(), &body); err != nil {
			t.Fatal(err)
		}
		rows := body.Data.Calendar
		if body.Code != 0 || body.Data.Total != 7 || len(rows) != 2 ||
			rows[0].Date != midnight.AddDate(0, 0, -1).Format("2006-01-02") || rows[0].Count != 1 ||
			rows[1].Date != midnight.Format("2006-01-02") || rows[1].Count != 6 {
			t.Fatalf("unexpected calendar: %s", c.Response.Body())
		}
	}
	check()
	for _, job := range consolev2retention.Jobs() {
		if job.Name == "activity" {
			exec(strings.ReplaceAll(job.SQL, "$1", "1"))
		}
	}
	n, err := dal.DeleteOldActivityLogs(tx, cut+4)
	if err != nil || n != 2 {
		t.Fatalf("remaining expired rows = %d, err = %v", n, err)
	}
	check()
}
