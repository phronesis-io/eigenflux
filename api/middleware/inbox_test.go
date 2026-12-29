package middleware

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"eigenflux_server/pkg/inboxowner"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/jackc/pgx/v5"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestInboxPostgres(t *testing.T) {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("local PG_DSN required")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || (cfg.Host != "127.0.0.1" && cfg.Host != "localhost" && cfg.Host != "::1") {
		t.Fatal("loopback required")
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	check(err)
	pool, err := db.DB()
	check(err)
	defer pool.Close()
	pool.SetMaxOpenConns(1)
	check(db.Exec("CREATE TEMP TABLE agent_ownerships(agent_id bigint, consumer_principal_id bigint, consumer_version bigint)").Error)
	t.Setenv("HQ_INBOX_TAKEOVER", "true")
	h := server.New()
	var principal int64
	gate := func(ctx context.Context, c *app.RequestContext) { ServeInbox(ctx, c, db, 72, principal) }
	consume := func(_ context.Context, c *app.RequestContext) {
		if c.GetBool(InboxPaused) {
			c.String(200, "paused")
			return
		}
		c.String(200, "consumed")
	}
	for _, path := range []string{"/api/v1/items/feed", "/api/v1/pm/fetch", "/api/v2/pm/fetch", "/api/v2/pm/messages", "/api/v2/notifications/pending", "/api/v2/pm/history"} {
		h.GET(path, gate, consume)
	}
	for _, path := range []string{"/api/v2/feed", "/api/v2/notifications/ack", "/api/v2/pm/messages"} {
		h.POST(path, gate, consume)
	}
	request := func(method, path, want string, status int, version string) {
		t.Helper()
		res := ut.PerformRequest(h.Engine, method, path, nil, ut.Header{Key: "X-EigenFlux-Consumer-Version", Value: version}).Result()
		if res.StatusCode() != status || !strings.Contains(string(res.Body()), want) {
			t.Fatalf("%s %s: %d %s", method, path, res.StatusCode(), res.Body())
		}
	}
	request("GET", "/api/v1/items/feed", "consumed", 200, "")
	check(db.Exec("INSERT INTO agent_ownerships VALUES (72, 99, 3)").Error)
	for i := 0; i < 2; i++ {
		request("GET", "/api/v1/items/feed", `"items":[]`, 200, "")
		request("POST", "/api/v2/feed", "paused", 200, "")
		for _, path := range []string{"/api/v1/pm/fetch", "/api/v2/pm/fetch", "/api/v2/pm/messages"} {
			request("GET", path, `"messages":[]`, 200, "")
		}
		request("GET", "/api/v2/notifications/pending", `"notifications":[]`, 200, "")
		request("POST", "/api/v2/notifications/ack", "INBOX_MANAGED_BY_HQ", 409, "")
		request("POST", "/api/v2/pm/messages", "consumed", 200, "")
		request("GET", "/api/v2/pm/history", "consumed", 200, "")
	}
	principal = 99
	request("POST", "/api/v2/feed", "consumed", 200, "3")
	request("POST", "/api/v2/feed", "INBOX_VERSION_CHANGED", 409, "2")
	check(db.Exec("UPDATE agent_ownerships SET consumer_principal_id=NULL,consumer_version=4").Error)
	request("POST", "/api/v2/feed", "INBOX_VERSION_CHANGED", 409, "3")
	principal = 0
	request("GET", "/api/v1/items/feed", "consumed", 200, "")
	request("GET", "/api/v2/pm/messages", "consumed", 200, "")
	check(db.Exec("ALTER TABLE agent_ownerships DROP COLUMN consumer_version").Error)
	request("GET", "/api/v2/pm/fetch", "temporarily unavailable", 503, "")

	// A handoff cannot commit while an already authorized reader is mutating PM state.
	check(db.Exec("ALTER TABLE agent_ownerships ADD COLUMN consumer_version bigint DEFAULT 4").Error)
	pool.SetMaxOpenConns(2)
	ok, done, err := inboxowner.Guard(context.Background(), db, 72, 0, "")
	check(err)
	if !ok {
		t.Fatal("reader rejected")
	}
	tx := db.Begin()
	defer tx.Rollback()
	var acquired bool
	check(tx.Raw("SELECT pg_try_advisory_xact_lock(hashtextextended('hq-inbox:72',0))").Scan(&acquired).Error)
	done()
	if acquired {
		t.Fatal("handoff overtook active reader")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	check(inboxowner.Exclusive(tx.WithContext(ctx), 72))
}
