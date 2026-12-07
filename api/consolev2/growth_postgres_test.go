package consolev2

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"eigenflux_server/pkg/growth"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestGrowthAccountOutcomesPostgres(t *testing.T) {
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
	exec(`CREATE SCHEMA growth_accounts_fixture`)
	exec(`SET LOCAL search_path TO growth_accounts_fixture`)
	exec(`CREATE TABLE install_tokens(token text PRIMARY KEY)`)
	exec(`CREATE TABLE agent_email_bindings(binding_id bigint,agent_id bigint,normalized_email text,verified_at bigint,status text,verification_state text)`)
	migration, err := os.ReadFile("../../migrations/000148_growth_analytics.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, _, _ := strings.Cut(string(migration), "-- +goose Down")
	exec(up)
	now := time.Now().UnixMilli()
	exec(`INSERT INTO agent_email_bindings VALUES(1,42,'verified@example.test',?,'active','verified'),(2,43,'verified@example.test',?,'active','verified')`, now, now)
	svc := Service{db: tx, otpPepper: "growth-fixture-pepper"}
	h := server.New()
	h.POST("/login", svc.growthOutcome("login_result"), func(_ context.Context, c *app.RequestContext) {
		reply(c, 200, map[string]interface{}{"agent_id": "42"})
	})
	h.POST("/claim", func(_ context.Context, c *app.RequestContext) { c.Set("agent_id", int64(43)) }, svc.growthOutcome("agent_claim_result"), func(_ context.Context, c *app.RequestContext) { reply(c, 200, map[string]interface{}{}) })
	h.POST("/failure", svc.growthOutcome("login_result"), func(_ context.Context, c *app.RequestContext) { fail(c, 401, "OTP_INVALID", "invalid code", nil) })
	call := func(path, email string) int {
		body := `{"email":"` + email + `","otp":"123456"}`
		return ut.PerformRequest(h.Engine, "POST", path, &ut.Body{Body: strings.NewReader(body), Len: len(body)}, ut.Header{Key: "X-EF-Anonymous-ID", Value: "anonymous-123"}, ut.Header{Key: "X-EF-Session-ID", Value: "session-123"}).Result().StatusCode()
	}
	if call("/login", "verified@example.test") != 200 || call("/claim", "verified@example.test") != 200 || call("/claim", "verified@example.test") != 200 || call("/failure", "verified@example.test") != 401 {
		t.Fatal("telemetry changed business response")
	}
	var events []growth.Event
	if err := tx.Order("event_name").Find(&events).Error; err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatalf("unexpected events: %d", len(events))
	}
	var users int64
	tx.Table("growth_accounts").Count(&users)
	if users != 1 {
		t.Fatal("same verified account was counted as multiple humans")
	}
	var mappings int64
	tx.Table("growth_agent_accounts").Count(&mappings)
	if mappings != 2 {
		t.Fatal("one human's two Agents not associated")
	}
	for _, event := range events {
		if strings.Contains(string(event.Properties), "verified@example.test") || strings.Contains(string(event.Properties), "123456") {
			t.Fatal("private login data leaked")
		}
		if event.AnonymousID != "anonymous-123" || event.SessionID != "session-123" || event.Origin != "server" {
			t.Fatalf("invalid association: %+v", event)
		}
	}
	if call("/claim", "unverified@example.test") != 200 {
		t.Fatal("recovery preparation changed")
	}
	var after int64
	tx.Model(&growth.Event{}).Count(&after)
	if after != 3 {
		t.Fatal("uncompleted recovery counted as a claim")
	}
}
