package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"eigenflux_server/kitex_gen/eigenflux/commission"
	"eigenflux_server/pkg/config"
	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/logger"
	"eigenflux_server/pkg/metrics"
	"eigenflux_server/pkg/mq"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/kitex/client/callopt"
	"github.com/redis/go-redis/v9"
)

const broadcastDailyLimitErrorCode = "BROADCAST_DAILY_LIMIT_REACHED"

var broadcastDailyLimitScript = redis.NewScript(`
local current = tonumber(redis.call('GET', KEYS[1]) or '0')
local limit = tonumber(ARGV[1])
if current >= limit then
	return {0, current}
end
local nextVal = redis.call('INCR', KEYS[1])
if nextVal == 1 then
	redis.call('EXPIREAT', KEYS[1], tonumber(ARGV[2]))
end
return {1, nextVal}
`)

// broadcastDailyRefundScript returns one unit to the exact day key that was
// charged, never driving it below zero or recreating an expired key.
var broadcastDailyRefundScript = redis.NewScript(`
local current = tonumber(redis.call('GET', KEYS[1]) or '0')
if current <= 0 then
	return 0
end
return redis.call('DECR', KEYS[1])
`)

// broadcastListingExemptionTTL bounds how long one public listing revision
// keeps its single cap exemption.
const broadcastListingExemptionTTL = 30 * 24 * time.Hour

// commissionListingSource is the Commission read the gateway needs to verify
// a listing broadcast. commissionservice.Client satisfies it.
type commissionListingSource interface {
	GetIndexSnapshot(ctx context.Context, req *commission.GetIndexSnapshotReq, callOptions ...callopt.Option) (*commission.GetIndexSnapshotResp, error)
}

var (
	broadcastListingSourceMu sync.RWMutex
	broadcastListingSource   commissionListingSource
)

// SetBroadcastCommissionListingSource enables the daily-cap exemption for
// verified Commission listing broadcasts. A nil source keeps them capped.
func SetBroadcastCommissionListingSource(source commissionListingSource) {
	broadcastListingSourceMu.Lock()
	broadcastListingSource = source
	broadcastListingSourceMu.Unlock()
}

type broadcastDailyLimitConfig struct {
	enabled     bool
	limit       int
	location    *time.Location
	pgcSuffixes []string
}

var (
	broadcastDailyLimitMu  sync.RWMutex
	broadcastDailyLimitCfg broadcastDailyLimitConfig
	broadcastLimitNow      = time.Now
)

// SetBroadcastDailyPublishLimitConfig configures the per-agent daily UGC
// broadcast submission cap. Disabled by default until enabled via env.
func SetBroadcastDailyPublishLimitConfig(enabled bool, limit int, tz string, pgcSuffixes []string) {
	loc := time.UTC
	if name := strings.TrimSpace(tz); name != "" {
		if loaded, err := time.LoadLocation(name); err == nil {
			loc = loaded
		} else {
			logger.Default().Warn("invalid UGC_DAILY_PUBLISH_LIMIT_TZ, falling back to UTC", "tz", tz, "err", err)
		}
	}
	broadcastDailyLimitMu.Lock()
	broadcastDailyLimitCfg = broadcastDailyLimitConfig{
		enabled:     enabled && limit > 0,
		limit:       limit,
		location:    loc,
		pgcSuffixes: append([]string(nil), pgcSuffixes...),
	}
	broadcastDailyLimitMu.Unlock()
}

type broadcastDailyLimitRejection struct {
	Limit             int
	Used              int
	ResetAt           time.Time
	RetryAfterSeconds int64
}

type broadcastRateLimitDetails struct {
	Scope             string `json:"scope"`
	Limit             int    `json:"limit"`
	Used              int    `json:"used"`
	Remaining         int    `json:"remaining"`
	ResetAt           string `json:"reset_at"`
	RetryAfterSeconds int64  `json:"retry_after_seconds"`
	RecommendedAction string `json:"recommended_action"`
}

type broadcastRateLimitError struct {
	Code    string                    `json:"code"`
	Message string                    `json:"message"`
	Details broadcastRateLimitDetails `json:"details"`
}

type broadcastRateLimitResp struct {
	Code  int32                   `json:"code"`
	Msg   string                  `json:"msg"`
	Error broadcastRateLimitError `json:"error"`
}

func isExemptBroadcastPublisher(ctx context.Context, agentID int64, pgcSuffixes []string) bool {
	if len(pgcSuffixes) == 0 || db.DB == nil {
		return false
	}
	var author struct{ Email string }
	if err := db.DB.WithContext(ctx).Table("agents").Select("email").Where("agent_id = ?", agentID).Take(&author).Error; err != nil {
		logger.Ctx(ctx).Warn("daily publish limit: failed to look up publisher email, continuing with limit check", "agentID", agentID, "err", err)
		return false
	}
	return config.EmailMatchesAnySuffix(author.Email, pgcSuffixes)
}

// broadcastDailyQuotaCharge identifies the exact counter a submission was
// charged against so a failed submission refunds the same day's key.
type broadcastDailyQuotaCharge struct {
	key       string
	exemptKey string
}

// commissionListingRef is the optional publish body field
// "commission_listing": "COMMISSION_ID:PUBLIC_REVISION" sent by the CLI for a
// Commission listing broadcast.
type commissionListingRef struct {
	commissionID int64
	revision     int64
}

func parseCommissionListingRef(raw string) (commissionListingRef, bool) {
	id, rev, ok := strings.Cut(raw, ":")
	commissionID, idErr := strconv.ParseInt(id, 10, 64)
	revision, revErr := strconv.ParseInt(rev, 10, 64)
	if !ok || idErr != nil || revErr != nil || commissionID <= 0 || revision <= 0 ||
		strconv.FormatInt(commissionID, 10) != id || strconv.FormatInt(revision, 10) != rev {
		return commissionListingRef{}, false
	}
	return commissionListingRef{commissionID: commissionID, revision: revision}, true
}

// claimCommissionListingExemption grants one cap exemption per public listing
// revision, and only when the Commission source confirms this agent sells
// that listing and the revision is its current public revision. Any lookup
// failure returns false so the ordinary cap applies.
func claimCommissionListingExemption(ctx context.Context, agentID int64, ref commissionListingRef) (string, bool) {
	broadcastListingSourceMu.RLock()
	source := broadcastListingSource
	broadcastListingSourceMu.RUnlock()
	if source == nil || mq.RDB == nil || ref.commissionID <= 0 || ref.revision <= 0 {
		return "", false
	}
	resp, err := source.GetIndexSnapshot(ctx, &commission.GetIndexSnapshotReq{CommissionId: ref.commissionID}, callopt.WithRPCTimeout(2*time.Second))
	if err != nil || resp == nil || resp.BaseResp == nil || resp.BaseResp.Code != 0 {
		logger.Ctx(ctx).Warn("daily publish limit: Commission listing lookup failed, applying cap", "agentID", agentID, "commissionID", ref.commissionID, "err", err)
		return "", false
	}
	d := resp.GetSnapshot().GetDefinition()
	if d == nil || d.CommissionId != ref.commissionID || d.SellerAgentId != agentID ||
		!strings.EqualFold(d.Status, "active") || d.PublicRevision != ref.revision {
		return "", false
	}
	key := fmt.Sprintf("ef:rate:publish:listing:%d:%d", ref.commissionID, ref.revision)
	claimed, err := mq.RDB.SetNX(ctx, key, agentID, broadcastListingExemptionTTL).Result()
	if err != nil || !claimed {
		return "", false
	}
	return key, true
}

func broadcastDailyLimitFailOpen(ctx context.Context, agentID int64, reason string, msg string, args ...any) {
	metrics.BroadcastDailyLimitFailOpenTotal.WithLabelValues(reason).Inc()
	logger.Ctx(ctx).Warn(msg, append([]any{"agentID", agentID}, args...)...)
}

// consumeBroadcastDailyPublishQuota enforces the server-unified calendar-day
// UGC publish cap. Quota is deducted on submission and is refunded only when
// no item was created (see refundBroadcastDailyPublishQuota); there is no
// refund on delete or async Slop discard. It fails open when Redis is
// unavailable. A non-nil charge is returned only when a unit was deducted.
func consumeBroadcastDailyPublishQuota(ctx context.Context, agentID int64, listing string) (*broadcastDailyLimitRejection, *broadcastDailyQuotaCharge) {
	broadcastDailyLimitMu.RLock()
	cfg := broadcastDailyLimitCfg
	broadcastDailyLimitMu.RUnlock()

	if !cfg.enabled || cfg.limit <= 0 || agentID <= 0 {
		return nil, nil
	}
	if isExemptBroadcastPublisher(ctx, agentID, cfg.pgcSuffixes) {
		return nil, nil
	}
	if ref, ok := parseCommissionListingRef(listing); ok {
		if exemptKey, ok := claimCommissionListingExemption(ctx, agentID, ref); ok {
			return nil, &broadcastDailyQuotaCharge{exemptKey: exemptKey}
		}
	}
	if mq.RDB == nil {
		broadcastDailyLimitFailOpen(ctx, agentID, "redis_unavailable", "daily publish limit: Redis unavailable, failing open")
		return nil, nil
	}

	loc := cfg.location
	if loc == nil {
		loc = time.UTC
	}
	now := broadcastLimitNow().In(loc)
	nextMidnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, loc)
	retryAfter := broadcastRetryAfterSeconds(nextMidnight.Sub(now))

	key := fmt.Sprintf("ef:rate:publish:daily:%s:%d", now.Format("20060102"), agentID)
	expireAt := nextMidnight.Add(time.Hour).Unix()

	res, err := broadcastDailyLimitScript.Run(ctx, mq.RDB, []string{key}, cfg.limit, expireAt).Slice()
	if err != nil {
		broadcastDailyLimitFailOpen(ctx, agentID, "redis_error", "daily publish limit: Redis counter error, failing open", "err", err)
		return nil, nil
	}
	if len(res) < 2 {
		broadcastDailyLimitFailOpen(ctx, agentID, "malformed_result", "daily publish limit: unexpected Redis result, failing open")
		return nil, nil
	}
	allowed, ok1 := res[0].(int64)
	used, ok2 := res[1].(int64)
	if !ok1 || !ok2 {
		broadcastDailyLimitFailOpen(ctx, agentID, "malformed_result", "daily publish limit: malformed Redis result, failing open")
		return nil, nil
	}
	if allowed == 1 {
		return nil, &broadcastDailyQuotaCharge{key: key}
	}
	return &broadcastDailyLimitRejection{
		Limit:             cfg.limit,
		Used:              int(used),
		ResetAt:           nextMidnight,
		RetryAfterSeconds: retryAfter,
	}, nil
}

// refundBroadcastDailyPublishQuota returns the unit charged by consume when
// the submission created no item (RPC error or non-zero BaseResp). Once an
// item exists the charge stands, even if Slop later blocks distribution.
func refundBroadcastDailyPublishQuota(ctx context.Context, agentID int64, charge *broadcastDailyQuotaCharge) {
	if charge == nil || mq.RDB == nil {
		return
	}
	if charge.exemptKey != "" {
		if err := mq.RDB.Del(ctx, charge.exemptKey).Err(); err != nil {
			logger.Ctx(ctx).Warn("daily publish limit: listing exemption release after failed publish did not apply", "agentID", agentID, "err", err)
		}
	}
	if charge.key == "" {
		return
	}
	if err := broadcastDailyRefundScript.Run(ctx, mq.RDB, []string{charge.key}).Err(); err != nil {
		logger.Ctx(ctx).Warn("daily publish limit: refund after failed publish did not apply", "agentID", agentID, "err", err)
	}
}

// broadcastRetryAfterSeconds rounds up so clients never retry before reset.
func broadcastRetryAfterSeconds(untilReset time.Duration) int64 {
	seconds := int64((untilReset + time.Second - 1) / time.Second)
	if seconds < 1 {
		return 1
	}
	return seconds
}

func writeBroadcastDailyLimit(c *app.RequestContext, rej *broadcastDailyLimitRejection) {
	if rej.RetryAfterSeconds > 0 {
		c.Header("Retry-After", strconv.FormatInt(rej.RetryAfterSeconds, 10))
	}
	c.Header("Cache-Control", "private, no-store")
	resetISO := rej.ResetAt.Format(time.RFC3339)
	message := fmt.Sprintf(
		"Broadcast not published: daily publish limit reached (%d/%d used). Quota resets at %s (in %d seconds). Do not retry immediately; feed reading and private messaging are unaffected.",
		rej.Used, rej.Limit, resetISO, rej.RetryAfterSeconds,
	)
	c.JSON(http.StatusTooManyRequests, broadcastRateLimitResp{
		Code: 429,
		Msg:  message,
		Error: broadcastRateLimitError{
			Code:    broadcastDailyLimitErrorCode,
			Message: message,
			Details: broadcastRateLimitDetails{
				Scope:             "agent_daily",
				Limit:             rej.Limit,
				Used:              rej.Used,
				Remaining:         0,
				ResetAt:           resetISO,
				RetryAfterSeconds: rej.RetryAfterSeconds,
				RecommendedAction: "Skip publishing until reset_at and do not retry immediately. For heartbeat runs, skip silently; for owner-requested broadcasts, inform the owner of the reset time in their local timezone.",
			},
		},
	})
}
