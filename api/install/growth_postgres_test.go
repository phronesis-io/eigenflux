package install

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/growth"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestGrowthPostgresBatch(t *testing.T) {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN required")
	}
	g, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := g.DB()
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	t.Cleanup(func() { pool.Close() })
	if err := g.Exec(`CREATE TEMP TABLE growth_events(event_id text PRIMARY KEY,event_name text,anonymous_id text,session_id text,platform text,origin text,install_ref text,execution_id text,agent_id bigint,user_id bigint,event_at bigint,received_at bigint,properties jsonb)`).Error; err != nil {
		t.Fatal(err)
	}
	old := db.DB
	db.DB = g
	t.Cleanup(func() { db.DB = old })
	h := server.New()
	h.POST("/api/v1/growth/events:batch", growthBatch)
	call := func(body string) int {
		return ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/growth/events:batch", &ut.Body{Body: strings.NewReader(body), Len: len(body)}).Result().StatusCode()
	}
	body := fmt.Sprintf(`{"events":[{"event_id":"event-123456","event_name":"page_view","anonymous_id":"anonymous-123","session_id":"session-123","platform":"web","event_at":%d,"agent_id":42,"properties":{"page_name":"install"}}]}`, time.Now().UnixMilli())
	if call(body) != 202 || call(body) != 202 {
		t.Fatal("upload or idempotent retry failed")
	}
	var rows []growth.Event
	if err := g.Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].AgentID != nil || rows[0].Origin != "client" {
		t.Fatalf("unexpected persisted events: %+v", rows)
	}
	var props map[string]string
	if json.Unmarshal(rows[0].Properties, &props) != nil || props["page_name"] != "install" {
		t.Fatal("JSON properties did not persist")
	}
	if call(strings.Replace(body, "page_view", "agent_connect_result", 1)) != 400 {
		t.Fatal("public endpoint accepted authoritative business result")
	}
	if call(`{"events":[]}`) != 400 {
		t.Fatal("empty batch accepted")
	}
	preview := strings.Replace(body, "event-123456", "preview-123456", 1)
	resp := ut.PerformRequest(h.Engine, http.MethodPost, "/api/v1/growth/events:batch", &ut.Body{Body: strings.NewReader(preview), Len: len(preview)}, ut.Header{Key: "User-Agent", Value: "LarkUrl"}).Result()
	if resp.StatusCode() != 202 {
		t.Fatal("preview was not safely acknowledged")
	}
	var count int64
	g.Model(&growth.Event{}).Count(&count)
	if count != 1 {
		t.Fatal("rejected batch changed storage")
	}
}

func TestGrowthMigrationAndExecution(t *testing.T) {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN required")
	}
	g, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := g.DB()
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { pool.Close() })
	tx := g.Begin()
	t.Cleanup(func() { tx.Rollback() })
	exec := func(sql string, args ...interface{}) {
		t.Helper()
		if err := tx.Exec(sql, args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE SCHEMA growth_migration_fixture`)
	exec(`SET LOCAL search_path TO growth_migration_fixture`)
	exec(`CREATE TABLE install_tokens(token varchar(32) PRIMARY KEY)`)
	migration, err := os.ReadFile("../../migrations/000148_growth_analytics.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, down, _ := strings.Cut(string(migration), "-- +goose Down")
	exec(up)
	exec(`INSERT INTO install_tokens VALUES ('EF-Abcd1234'),('EF-Abcd5678')`)
	old := db.DB
	db.DB = tx
	t.Cleanup(func() { db.DB = old })
	h := server.New()
	h.POST("/execution", reportGrowthExecution)
	call := func(body string) int {
		return ut.PerformRequest(h.Engine, "POST", "/execution", &ut.Body{Body: strings.NewReader(body), Len: len(body)}).Result().StatusCode()
	}
	start := `{"ref":"EF-Abcd1234","execution_id":"execution-123","phase":"start","actual_agent_type":"codex"}`
	end := `{"ref":"EF-Abcd1234","execution_id":"execution-123","phase":"result","result":"success","duration_ms":3000}`
	for _, body := range []string{start, start, end, end, start} {
		if call(body) != 202 {
			t.Fatalf("execution failed: %s", body)
		}
	}
	if call(strings.Replace(end, "success", "failure", 1)) != 409 {
		t.Fatal("contradictory terminal result accepted")
	}
	if call(strings.Replace(start, "EF-Abcd1234", "EF-Abcd5678", 1)) != 409 {
		t.Fatal("execution rebound to another referral")
	}
	rememberGrowthSource(tx, "EF-Abcd1234", "anonymous-123", "ios", time.Now().UnixMilli())
	RecordGrowthProvision(tx, "EF-Abcd1234", 42, "codex", time.Now().UnixMilli())
	RecordGrowthProvision(tx, "EF-Abcd1234", 42, "codex", time.Now().UnixMilli())
	var count int64
	if err := tx.Table("growth_events").Count(&count).Error; err != nil || count != 3 {
		t.Fatalf("dedup count=%d err=%v", count, err)
	}
	if err := tx.Raw(`SELECT count(*) FROM growth_install_links i JOIN growth_agent_links a USING(install_ref) WHERE anonymous_id='anonymous-123' AND agent_id=42`).Scan(&count).Error; err != nil || count != 1 {
		t.Fatalf("cross-device association missing: %d %v", count, err)
	}
	exec(down)
}
