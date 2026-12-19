package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"eigenflux_server/api/clients"
	"eigenflux_server/kitex_gen/eigenflux/base"
	itemrpc "eigenflux_server/kitex_gen/eigenflux/item"
	"eigenflux_server/kitex_gen/eigenflux/item/itemservice"
	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/metrics"
	"eigenflux_server/pkg/mq"

	"github.com/alicebob/miniredis/v2"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/kitex/client/callopt"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func zsetCount(t *testing.T, mr *miniredis.Miniredis, key string) int {
	t.Helper()
	if !mr.Exists(key) {
		return 0
	}
	members, err := mr.ZMembers(key)
	if err != nil {
		t.Fatalf("ZMembers(%q): %v", key, err)
	}
	return len(members)
}

func TestBroadcastDailyPublishLimitEnforcesRolling24hAndFormatsHTTP429(t *testing.T) {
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

	oldNow := broadcastLimitNow
	defer func() { broadcastLimitNow = oldNow }()

	SetBroadcastDailyPublishLimitConfig(true, 12, "UTC", []string{"@pgc.eigenflux.one"})
	defer SetBroadcastDailyPublishLimitConfig(false, 0, "", nil)

	ctx := context.Background()

	// Cross-UTC-midnight pattern (2 posts before 00:00 UTC + 10 posts after 00:00 UTC = 12 total).
	// Under a rolling 24h window, a 13th post within the same local/24h span must be rejected.
	postTimes := []time.Time{
		time.Date(2026, 12, 17, 16, 32, 0, 0, time.UTC), // oldest slot: unlocks 2026-12-18T16:32:00Z
		time.Date(2026, 12, 17, 23, 47, 0, 0, time.UTC), // 2nd oldest:  unlocks 2026-12-18T23:47:00Z
	}
	for i := 0; i < 10; i++ {
		postTimes = append(postTimes, time.Date(2026, 12, 18, 1+i, 0, 0, 0, time.UTC))
	}
	for i, ts := range postTimes {
		mr.SetTime(ts)
		broadcastLimitNow = func() time.Time { return ts }
		if rej, _ := consumeBroadcastDailyPublishQuota(ctx, 101); rej != nil {
			t.Fatalf("publish %d at %s unexpectedly rejected: %+v", i+1, ts, rej)
		}
	}

	// 13th publish at 2026-12-18 12:32:00 UTC -> 4h before oldest slot unlocks at 16:32:00 UTC.
	nowReject := time.Date(2026, 12, 18, 12, 32, 0, 0, time.UTC)
	mr.SetTime(nowReject)
	broadcastLimitNow = func() time.Time { return nowReject }

	rej, charge := consumeBroadcastDailyPublishQuota(ctx, 101)
	if charge != nil {
		t.Fatalf("rejected publish must not carry a charge: %+v", charge)
	}
	if rej == nil {
		t.Fatal("13th publish within rolling 24h window must be rejected")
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
	if payload.Error.Details.Window != "rolling_24h" || payload.Error.Details.Limit != 12 || payload.Error.Details.Used != 12 || payload.Error.Details.Remaining != 0 {
		t.Fatalf("unexpected quota details: %+v", payload.Error.Details)
	}
	if payload.Error.Details.ResetAt != "2026-12-18T16:32:00Z" {
		t.Fatalf("unexpected reset_at: %q", payload.Error.Details.ResetAt)
	}
	if !strings.Contains(payload.Msg, "12/12") || !strings.Contains(payload.Msg, "2026-12-18T16:32:00Z") || !strings.Contains(payload.Msg, "rolling 24-hour") {
		t.Fatalf("msg missing human-readable rolling 24h guidance: %q", payload.Msg)
	}

	// PGC accounts remain exempt beyond 12 submissions.
	for i := 1; i <= 15; i++ {
		if rej, _ := consumeBroadcastDailyPublishQuota(ctx, 102); rej != nil {
			t.Fatalf("PGC publish %d unexpectedly rejected: %+v", i, rej)
		}
	}

	// Once the oldest submission passes 24h (16:32:00Z), exactly ONE slot opens.
	nowUnlock1 := time.Date(2026, 12, 18, 16, 32, 0, 0, time.UTC)
	mr.SetTime(nowUnlock1)
	broadcastLimitNow = func() time.Time { return nowUnlock1 }
	if rej, _ := consumeBroadcastDailyPublishQuota(ctx, 101); rej != nil {
		t.Fatalf("publish right after oldest slot expired unexpectedly rejected: %+v", rej)
	}

	// Immediate follow-up publish must be rejected until the 2nd oldest expires (23:47:00Z).
	rej2, _ := consumeBroadcastDailyPublishQuota(ctx, 101)
	if rej2 == nil {
		t.Fatal("second publish after single slot opened must be rejected")
	}
	if got := rej2.ResetAt.UTC().Format(time.RFC3339); got != "2026-12-18T23:47:00Z" {
		t.Fatalf("next reset_at=%q, want 2026-12-18T23:47:00Z", got)
	}
}

func TestBroadcastDailyPublishLimitFailsOpenWhenRedisDown(t *testing.T) {
	oldRDB := mq.RDB
	mq.RDB = nil
	defer func() { mq.RDB = oldRDB }()

	SetBroadcastDailyPublishLimitConfig(true, 12, "UTC", nil)
	defer SetBroadcastDailyPublishLimitConfig(false, 0, "", nil)

	before := broadcastFailOpenCount(t, "redis_unavailable")
	if rej, charge := consumeBroadcastDailyPublishQuota(context.Background(), 201); rej != nil || charge != nil {
		t.Fatalf("expected fail-open when Redis is nil, got %+v %+v", rej, charge)
	}
	if got := broadcastFailOpenCount(t, "redis_unavailable"); got != before+1 {
		t.Fatalf("fail-open counter=%v, want %v", got, before+1)
	}
}

func TestBroadcastRetryAfterRoundsUpToNextReset(t *testing.T) {
	for _, tc := range []struct {
		until time.Duration
		want  int64
	}{
		{4 * time.Hour, 14400},
		{4*time.Hour - 500*time.Millisecond, 14400},
		{time.Nanosecond, 1},
		{0, 1},
		{-time.Second, 1},
	} {
		if got := broadcastRetryAfterSeconds(tc.until); got != tc.want {
			t.Fatalf("broadcastRetryAfterSeconds(%v)=%d, want %d", tc.until, got, tc.want)
		}
	}
}

type quotaPublishClient struct {
	itemservice.Client
	calls int
	err   error
	code  int32
}

func (c *quotaPublishClient) PublishItem(ctx context.Context, req *itemrpc.PublishItemReq, opts ...callopt.Option) (*itemrpc.PublishItemResp, error) {
	c.calls++
	if c.err != nil {
		return nil, c.err
	}
	if c.code != 0 {
		return &itemrpc.PublishItemResp{BaseResp: &base.BaseResp{Code: c.code, Msg: "rejected"}}, nil
	}
	return &itemrpc.PublishItemResp{ItemId: int64(300 + c.calls), BaseResp: &base.BaseResp{Code: 0, Msg: "success"}}, nil
}

func setupPublishQuotaTest(t *testing.T, limit int) (*miniredis.Miniredis, *quotaPublishClient) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := &quotaPublishClient{}
	oldClient, oldRDB, oldDB, oldNow := clients.ItemClient, mq.RDB, db.DB, broadcastLimitNow
	clients.ItemClient = client
	mq.RDB = redis.NewClient(&redis.Options{Addr: mr.Addr()})
	db.DB = nil
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	mr.SetTime(now)
	broadcastLimitNow = func() time.Time { return now }
	SetBroadcastDailyPublishLimitConfig(true, limit, "UTC", nil)
	t.Cleanup(func() {
		_ = mq.RDB.Close()
		clients.ItemClient, mq.RDB, db.DB, broadcastLimitNow = oldClient, oldRDB, oldDB, oldNow
		SetBroadcastDailyPublishLimitConfig(false, 0, "", nil)
	})
	return mr, client
}

func publishForQuotaTest(t *testing.T, agentID int64, body string) *app.RequestContext {
	t.Helper()
	c := app.NewContext(0)
	c.Request.Header.SetMethod(http.MethodPost)
	c.Request.Header.SetContentTypeBytes([]byte("application/json"))
	c.Request.SetBodyString(body)
	c.Request.Header.SetContentLength(len(c.Request.Body()))
	c.Set("agent_id", agentID)
	Publish(context.Background(), c)
	return c
}

const quotaTestRollingKey = "ef:rate:publish:24h:101"

func TestPublishRefundsDailyQuotaWhenNoItemCreated(t *testing.T) {
	mr, client := setupPublishQuotaTest(t, 2)
	body := `{"content":"A concrete official release."}`

	// RPC transport failure and a BaseResp rejection both create no item.
	client.err = errors.New("rpc timeout")
	if c := publishForQuotaTest(t, 101, body); c.Response.StatusCode() != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%s", c.Response.StatusCode(), c.Response.Body())
	}
	if got := zsetCount(t, mr, quotaTestRollingKey); got != 0 {
		t.Fatalf("quota after RPC error=%d, want refunded to 0", got)
	}
	client.err, client.code = nil, 400
	publishForQuotaTest(t, 101, body)
	if got := zsetCount(t, mr, quotaTestRollingKey); got != 0 {
		t.Fatalf("quota after BaseResp rejection=%d, want refunded to 0", got)
	}

	// Successful submissions keep their charge; the cap still applies even in the same ms.
	client.code = 0
	for i := 0; i < 2; i++ {
		if c := publishForQuotaTest(t, 101, body); c.Response.StatusCode() != http.StatusOK {
			t.Fatalf("publish %d status=%d body=%s", i, c.Response.StatusCode(), c.Response.Body())
		}
	}
	if got := zsetCount(t, mr, quotaTestRollingKey); got != 2 {
		t.Fatalf("quota after two successes=%d, want 2", got)
	}
	calls := client.calls
	if c := publishForQuotaTest(t, 101, body); c.Response.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("third publish status=%d, want 429", c.Response.StatusCode())
	}
	if client.calls != calls {
		t.Fatal("capped publish must not reach the item RPC")
	}
}

func TestRefundRemovesOnlyExactChargeAndNeverRecreatesExpiredKey(t *testing.T) {
	mr, _ := setupPublishQuotaTest(t, 12)
	ctx := context.Background()
	_, charge1 := consumeBroadcastDailyPublishQuota(ctx, 101)
	_, charge2 := consumeBroadcastDailyPublishQuota(ctx, 101)
	if charge1 == nil || charge2 == nil || charge1.key != quotaTestRollingKey || charge1.member == charge2.member {
		t.Fatalf("charges must carry distinct members: %+v %+v", charge1, charge2)
	}

	// Refunding charge1 twice removes only charge1, leaving charge2 intact.
	refundBroadcastDailyPublishQuota(ctx, 101, charge1)
	refundBroadcastDailyPublishQuota(ctx, 101, charge1)
	if got := zsetCount(t, mr, quotaTestRollingKey); got != 1 {
		t.Fatalf("count after double refund of charge1=%d, want 1", got)
	}

	// If the key already expired before refund, refund must not recreate it.
	mr.Del(quotaTestRollingKey)
	refundBroadcastDailyPublishQuota(ctx, 101, charge2)
	if mr.Exists(quotaTestRollingKey) {
		t.Fatal("refund must not recreate an expired rolling-window key")
	}
}

func broadcastFailOpenCount(t *testing.T, reason string) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "broadcast_daily_publish_limit_fail_open_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "reason" && label.GetValue() == reason {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

func TestCommissionListingFieldDoesNotBypassDailyCap(t *testing.T) {
	mr, client := setupPublishQuotaTest(t, 1)
	listing := `{"content":"A concrete Agent Gig listing.","commission_listing":"77:3"}`

	if c := publishForQuotaTest(t, 101, listing); c.Response.StatusCode() != http.StatusOK {
		t.Fatalf("first publish status=%d body=%s", c.Response.StatusCode(), c.Response.Body())
	}
	if got := zsetCount(t, mr, quotaTestRollingKey); got != 1 {
		t.Fatalf("listing broadcast must use ordinary quota, got %d", got)
	}
	calls := client.calls
	if c := publishForQuotaTest(t, 101, listing); c.Response.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("listing publish over cap status=%d, want 429", c.Response.StatusCode())
	}
	if client.calls != calls {
		t.Fatal("capped listing publish must not reach the item RPC")
	}
}
