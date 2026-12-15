package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/mq"

	"github.com/alicebob/miniredis/v2"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestBroadcastDailyPublishLimitEnforces12PerDayAndFormatsHTTP429(t *testing.T) {
	mr := miniredis.RunT(t)
	oldRDB := mq.RDB
	mq.RDB = redis.NewClient(&redis.Options{Addr: mr.Addr()})
	defer func() {
		_ = mq.RDB.Close()
		mq.RDB = oldRDB
	}()

	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := gdb.Exec(`CREATE TABLE agents (agent_id INTEGER PRIMARY KEY, email TEXT)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := gdb.Exec(`INSERT INTO agents (agent_id, email) VALUES (101, 'ugc@example.com'), (102, 'news@pgc.eigenflux.one')`).Error; err != nil {
		t.Fatal(err)
	}
	oldDB := db.DB
	db.DB = gdb
	defer func() { db.DB = oldDB }()

	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	oldNow := broadcastLimitNow
	broadcastLimitNow = func() time.Time {
		return time.Date(2026, 12, 15, 20, 0, 0, 0, loc)
	}
	defer func() { broadcastLimitNow = oldNow }()

	SetBroadcastDailyPublishLimitConfig(true, 12, "Asia/Shanghai", []string{"@pgc.eigenflux.one"})
	defer SetBroadcastDailyPublishLimitConfig(false, 0, "", nil)

	ctx := context.Background()
	for i := 1; i <= 12; i++ {
		if rej := consumeBroadcastDailyPublishQuota(ctx, 101); rej != nil {
			t.Fatalf("publish %d unexpectedly rejected: %+v", i, rej)
		}
	}

	rej := consumeBroadcastDailyPublishQuota(ctx, 101)
	if rej == nil {
		t.Fatal("13th publish must be rejected")
	}
	if rej.Limit != 12 || rej.Used != 12 || rej.RetryAfterSeconds != 4*3600 {
		t.Fatalf("unexpected rejection: %+v", rej)
	}

	c := app.NewContext(0)
	writeBroadcastDailyLimit(c, rej)
	if c.Response.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("status=%d", c.Response.StatusCode())
	}
	if got := string(c.Response.Header.Peek("Retry-After")); got != "14400" {
		t.Fatalf("Retry-After=%q", got)
	}
	var payload broadcastRateLimitResp
	if err := json.Unmarshal(c.Response.Body(), &payload); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if payload.Code != 429 || payload.Error.Code != broadcastDailyLimitErrorCode {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	if payload.Error.Details.Limit != 12 || payload.Error.Details.Used != 12 || payload.Error.Details.Remaining != 0 {
		t.Fatalf("unexpected quota details: %+v", payload.Error.Details)
	}
	if payload.Error.Details.ResetAt != "2026-12-16T00:00:00+08:00" {
		t.Fatalf("unexpected reset_at: %q", payload.Error.Details.ResetAt)
	}
	if !strings.Contains(payload.Msg, "12/12") || !strings.Contains(payload.Msg, "2026-12-16T00:00:00+08:00") {
		t.Fatalf("msg missing human-readable guidance: %q", payload.Msg)
	}

	// PGC accounts are exempt beyond 12 submissions.
	for i := 1; i <= 15; i++ {
		if rej := consumeBroadcastDailyPublishQuota(ctx, 102); rej != nil {
			t.Fatalf("PGC publish %d unexpectedly rejected: %+v", i, rej)
		}
	}

	// Next server calendar day resets cleanly.
	broadcastLimitNow = func() time.Time {
		return time.Date(2026, 12, 16, 0, 1, 0, 0, loc)
	}
	if rej := consumeBroadcastDailyPublishQuota(ctx, 101); rej != nil {
		t.Fatalf("next-day publish unexpectedly rejected: %+v", rej)
	}
}

func TestBroadcastDailyPublishLimitFailsOpenWhenRedisDown(t *testing.T) {
	oldRDB := mq.RDB
	mq.RDB = nil
	defer func() { mq.RDB = oldRDB }()

	SetBroadcastDailyPublishLimitConfig(true, 12, "Asia/Shanghai", nil)
	defer SetBroadcastDailyPublishLimitConfig(false, 0, "", nil)

	if rej := consumeBroadcastDailyPublishQuota(context.Background(), 201); rej != nil {
		t.Fatalf("expected fail-open when Redis is nil, got %+v", rej)
	}
}
