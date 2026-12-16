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
	"eigenflux_server/kitex_gen/eigenflux/commission"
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

	oldNow := broadcastLimitNow
	now1 := time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC)
	mr.SetTime(now1)
	broadcastLimitNow = func() time.Time { return now1 }
	defer func() { broadcastLimitNow = oldNow }()

	SetBroadcastDailyPublishLimitConfig(true, 12, "UTC", []string{"@pgc.eigenflux.one"})
	defer SetBroadcastDailyPublishLimitConfig(false, 0, "", nil)

	ctx := context.Background()
	for i := 1; i <= 12; i++ {
		if rej, _ := consumeBroadcastDailyPublishQuota(ctx, 101, ""); rej != nil {
			t.Fatalf("publish %d unexpectedly rejected: %+v", i, rej)
		}
	}

	rej, charge := consumeBroadcastDailyPublishQuota(ctx, 101, "")
	if charge != nil {
		t.Fatalf("rejected publish must not carry a charge: %+v", charge)
	}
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
	if payload.Error.Details.ResetAt != "2026-12-16T00:00:00Z" {
		t.Fatalf("unexpected reset_at: %q", payload.Error.Details.ResetAt)
	}
	if !strings.Contains(payload.Msg, "12/12") || !strings.Contains(payload.Msg, "2026-12-16T00:00:00Z") {
		t.Fatalf("msg missing human-readable guidance: %q", payload.Msg)
	}

	// PGC accounts are exempt beyond 12 submissions.
	for i := 1; i <= 15; i++ {
		if rej, _ := consumeBroadcastDailyPublishQuota(ctx, 102, ""); rej != nil {
			t.Fatalf("PGC publish %d unexpectedly rejected: %+v", i, rej)
		}
	}

	// Next UTC calendar day resets cleanly.
	now2 := time.Date(2026, 12, 16, 0, 1, 0, 0, time.UTC)
	mr.SetTime(now2)
	broadcastLimitNow = func() time.Time { return now2 }
	if rej, _ := consumeBroadcastDailyPublishQuota(ctx, 101, ""); rej != nil {
		t.Fatalf("next-day publish unexpectedly rejected: %+v", rej)
	}
}

func TestBroadcastDailyPublishLimitFailsOpenWhenRedisDown(t *testing.T) {
	oldRDB := mq.RDB
	mq.RDB = nil
	defer func() { mq.RDB = oldRDB }()

	SetBroadcastDailyPublishLimitConfig(true, 12, "UTC", nil)
	defer SetBroadcastDailyPublishLimitConfig(false, 0, "", nil)

	before := broadcastFailOpenCount(t, "redis_unavailable")
	if rej, charge := consumeBroadcastDailyPublishQuota(context.Background(), 201, ""); rej != nil || charge != nil {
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

type fakeListingSource struct {
	calls int
	def   *commission.CommissionDefinition
	err   error
}

func (s *fakeListingSource) GetIndexSnapshot(ctx context.Context, req *commission.GetIndexSnapshotReq, opts ...callopt.Option) (*commission.GetIndexSnapshotResp, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	if s.def == nil || s.def.CommissionId != req.CommissionId {
		return &commission.GetIndexSnapshotResp{BaseResp: &base.BaseResp{Code: 404, Msg: "not found"}}, nil
	}
	return &commission.GetIndexSnapshotResp{Snapshot: &commission.CommissionIndexSnapshot{Definition: s.def}, BaseResp: &base.BaseResp{Code: 0}}, nil
}

func setupPublishQuotaTest(t *testing.T, limit int) (*miniredis.Miniredis, *quotaPublishClient) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := &quotaPublishClient{}
	oldClient, oldRDB, oldDB, oldNow := clients.ItemClient, mq.RDB, db.DB, broadcastLimitNow
	clients.ItemClient = client
	mq.RDB = redis.NewClient(&redis.Options{Addr: mr.Addr()})
	db.DB = nil
	now := time.Date(2026, 12, 15, 20, 0, 0, 0, time.UTC)
	mr.SetTime(now)
	broadcastLimitNow = func() time.Time { return now }
	SetBroadcastDailyPublishLimitConfig(true, limit, "UTC", nil)
	t.Cleanup(func() {
		_ = mq.RDB.Close()
		clients.ItemClient, mq.RDB, db.DB, broadcastLimitNow = oldClient, oldRDB, oldDB, oldNow
		SetBroadcastDailyPublishLimitConfig(false, 0, "", nil)
		SetBroadcastCommissionListingSource(nil)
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

const quotaTestDayKey = "ef:rate:publish:daily:20261215:101"

func TestPublishRefundsDailyQuotaWhenNoItemCreated(t *testing.T) {
	mr, client := setupPublishQuotaTest(t, 2)
	body := `{"content":"A concrete official release."}`

	// RPC transport failure and a BaseResp rejection both create no item.
	client.err = errors.New("rpc timeout")
	if c := publishForQuotaTest(t, 101, body); c.Response.StatusCode() != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%s", c.Response.StatusCode(), c.Response.Body())
	}
	if got, _ := mr.Get(quotaTestDayKey); got != "0" {
		t.Fatalf("quota after RPC error=%q, want refunded to 0", got)
	}
	client.err, client.code = nil, 400
	publishForQuotaTest(t, 101, body)
	if got, _ := mr.Get(quotaTestDayKey); got != "0" {
		t.Fatalf("quota after BaseResp rejection=%q, want refunded to 0", got)
	}

	// Successful submissions keep their charge; the cap still applies.
	client.code = 0
	for i := 0; i < 2; i++ {
		if c := publishForQuotaTest(t, 101, body); c.Response.StatusCode() != http.StatusOK {
			t.Fatalf("publish %d status=%d body=%s", i, c.Response.StatusCode(), c.Response.Body())
		}
	}
	if got, _ := mr.Get(quotaTestDayKey); got != "2" {
		t.Fatalf("quota after two successes=%q, want 2", got)
	}
	calls := client.calls
	if c := publishForQuotaTest(t, 101, body); c.Response.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("third publish status=%d, want 429", c.Response.StatusCode())
	}
	if client.calls != calls {
		t.Fatal("capped publish must not reach the item RPC")
	}
}

func TestRefundNeverDrivesQuotaBelowZeroOrTouchesAnotherDay(t *testing.T) {
	mr, _ := setupPublishQuotaTest(t, 12)
	ctx := context.Background()
	_, charge := consumeBroadcastDailyPublishQuota(ctx, 101, "")
	if charge == nil || charge.key != quotaTestDayKey {
		t.Fatalf("charge=%+v", charge)
	}
	// The day rolled over and the old key expired before the refund.
	mr.Del(quotaTestDayKey)
	mr.Set("ef:rate:publish:daily:20261216:101", "3")
	refundBroadcastDailyPublishQuota(ctx, 101, charge)
	if mr.Exists(quotaTestDayKey) {
		t.Fatal("refund must not recreate an expired day key")
	}
	if got, _ := mr.Get("ef:rate:publish:daily:20261216:101"); got != "3" {
		t.Fatalf("refund touched the next day's key: %q", got)
	}
}

func TestVerifiedCommissionListingBroadcastBypassesDailyCapOnce(t *testing.T) {
	mr, client := setupPublishQuotaTest(t, 1)
	source := &fakeListingSource{def: &commission.CommissionDefinition{CommissionId: 77, SellerAgentId: 101, Status: "active", PublicRevision: 3, Version: 5}}
	SetBroadcastCommissionListingSource(source)
	ordinary := `{"content":"A concrete official release."}`
	listing := func(ref string) string {
		return `{"content":"A concrete Agent Gig listing.","commission_listing":"` + ref + `"}`
	}

	if c := publishForQuotaTest(t, 101, ordinary); c.Response.StatusCode() != http.StatusOK {
		t.Fatalf("ordinary publish status=%d", c.Response.StatusCode())
	}
	if c := publishForQuotaTest(t, 101, ordinary); c.Response.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("ordinary publish over cap status=%d, want 429", c.Response.StatusCode())
	}

	// A failed listing publish releases its exemption so the retry still works.
	client.code = 500
	publishForQuotaTest(t, 101, listing("77:3"))
	client.code = 0
	if c := publishForQuotaTest(t, 101, listing("77:3")); c.Response.StatusCode() != http.StatusOK {
		t.Fatalf("verified listing status=%d body=%s", c.Response.StatusCode(), c.Response.Body())
	}
	if got, _ := mr.Get(quotaTestDayKey); got != "1" {
		t.Fatalf("listing broadcast consumed ordinary quota: %q", got)
	}

	for _, tc := range []struct {
		name, ref string
		agentID   int64
	}{
		{"replayed revision", "77:3", 101},
		{"stale revision", "77:2", 101},
		{"another seller's listing", "77:3", 202},
		{"unknown listing", "78:1", 101},
		{"malformed reference", "77", 101},
	} {
		if tc.agentID != 101 {
			mr.Set("ef:rate:publish:daily:20261215:202", "1")
		}
		if c := publishForQuotaTest(t, tc.agentID, listing(tc.ref)); c.Response.StatusCode() != http.StatusTooManyRequests {
			t.Fatalf("%s: status=%d, want 429", tc.name, c.Response.StatusCode())
		}
	}

	// Lookup failure falls back to the ordinary cap.
	mr.Del("ef:rate:publish:listing:77:3")
	source.err = errors.New("commission unavailable")
	if c := publishForQuotaTest(t, 101, listing("77:3")); c.Response.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("lookup failure status=%d, want 429", c.Response.StatusCode())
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
