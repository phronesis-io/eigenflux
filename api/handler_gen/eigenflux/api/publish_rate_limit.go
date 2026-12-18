package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"eigenflux_server/pkg/config"
	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/logger"
	"eigenflux_server/pkg/metrics"
	"eigenflux_server/pkg/mq"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/redis/go-redis/v9"
)

const (
	broadcastDailyLimitErrorCode = "BROADCAST_DAILY_LIMIT_REACHED"
	broadcastRollingWindow       = 24 * time.Hour
	broadcastRollingKeyTTLSec    = int64((25 * time.Hour) / time.Second)
)

// broadcastDailyLimitScript atomically enforces a rolling 24-hour sliding
// window cap using a Redis sorted set keyed by submission timestamp (ms).
// Returns {allowed (1|0), count, oldest_score_ms}.
var broadcastDailyLimitScript = redis.NewScript(`
local key = KEYS[1]
local now_ms = tonumber(ARGV[1])
local window_ms = tonumber(ARGV[2])
local limit = tonumber(ARGV[3])
local member = ARGV[4]
local ttl_sec = tonumber(ARGV[5])

local cutoff_ms = now_ms - window_ms
redis.call('ZREMRANGEBYSCORE', key, '-inf', cutoff_ms)

local current = tonumber(redis.call('ZCARD', key))
if current >= limit then
	local oldest = redis.call('ZRANGE', key, 0, 0, 'WITHSCORES')
	local oldest_ms = now_ms
	if #oldest >= 2 then
		oldest_ms = math.floor(tonumber(oldest[2]))
	end
	return {0, current, oldest_ms}
end

redis.call('ZADD', key, now_ms, member)
redis.call('EXPIRE', key, ttl_sec)
return {1, current + 1, 0}
`)

type broadcastDailyLimitConfig struct {
	enabled     bool
	limit       int
	pgcSuffixes []string
}

var (
	broadcastDailyLimitMu   sync.RWMutex
	broadcastDailyLimitCfg  broadcastDailyLimitConfig
	broadcastLimitNow       = time.Now
	broadcastQuotaMemberSeq atomic.Uint64
)

// SetBroadcastDailyPublishLimitConfig configures the per-agent rolling 24-hour
// UGC broadcast submission cap. Disabled by default until enabled via env.
// The tz parameter is retained for config compatibility and is unused under
// the timezone-independent rolling 24-hour window.
func SetBroadcastDailyPublishLimitConfig(enabled bool, limit int, _ string, pgcSuffixes []string) {
	broadcastDailyLimitMu.Lock()
	broadcastDailyLimitCfg = broadcastDailyLimitConfig{
		enabled:     enabled && limit > 0,
		limit:       limit,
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
	Window            string `json:"window,omitempty"`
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

// broadcastDailyQuotaCharge identifies the exact sorted-set member a
// submission added so a failed submission refunds only that exact entry.
type broadcastDailyQuotaCharge struct {
	key    string
	member string
}

func broadcastDailyLimitFailOpen(ctx context.Context, agentID int64, reason string, msg string, args ...any) {
	metrics.BroadcastDailyLimitFailOpenTotal.WithLabelValues(reason).Inc()
	logger.Ctx(ctx).Warn(msg, append([]any{"agentID", agentID}, args...)...)
}

func broadcastQuotaKey(agentID int64) string {
	return fmt.Sprintf("ef:rate:publish:24h:%d", agentID)
}

func newBroadcastQuotaMember(nowMs int64) string {
	seq := broadcastQuotaMemberSeq.Add(1)
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return fmt.Sprintf("%d:%d:%s", nowMs, seq, hex.EncodeToString(buf[:]))
	}
	return fmt.Sprintf("%d:%d", nowMs, seq)
}

func parseRedisInt64(v interface{}) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case string:
		parsed, err := strconv.ParseInt(n, 10, 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

// consumeBroadcastDailyPublishQuota enforces a timezone-independent rolling
// 24-hour UGC publish cap. Quota is deducted on submission and is refunded
// only when no item was created (see refundBroadcastDailyPublishQuota); there
// is no refund on delete or async Slop discard. It fails open when Redis is
// unavailable. A non-nil charge is returned only when a slot was deducted.
func consumeBroadcastDailyPublishQuota(ctx context.Context, agentID int64) (*broadcastDailyLimitRejection, *broadcastDailyQuotaCharge) {
	broadcastDailyLimitMu.RLock()
	cfg := broadcastDailyLimitCfg
	broadcastDailyLimitMu.RUnlock()

	if !cfg.enabled || cfg.limit <= 0 || agentID <= 0 {
		return nil, nil
	}
	if isExemptBroadcastPublisher(ctx, agentID, cfg.pgcSuffixes) {
		return nil, nil
	}
	if mq.RDB == nil {
		broadcastDailyLimitFailOpen(ctx, agentID, "redis_unavailable", "daily publish limit: Redis unavailable, failing open")
		return nil, nil
	}

	now := broadcastLimitNow().UTC()
	nowMs := now.UnixMilli()
	key := broadcastQuotaKey(agentID)
	member := newBroadcastQuotaMember(nowMs)

	res, err := broadcastDailyLimitScript.Run(
		ctx,
		mq.RDB,
		[]string{key},
		nowMs,
		broadcastRollingWindow.Milliseconds(),
		cfg.limit,
		member,
		broadcastRollingKeyTTLSec,
	).Slice()
	if err != nil {
		broadcastDailyLimitFailOpen(ctx, agentID, "redis_error", "daily publish limit: Redis counter error, failing open", "err", err)
		return nil, nil
	}
	if len(res) < 3 {
		broadcastDailyLimitFailOpen(ctx, agentID, "malformed_result", "daily publish limit: unexpected Redis result, failing open")
		return nil, nil
	}
	allowed, ok1 := parseRedisInt64(res[0])
	used, ok2 := parseRedisInt64(res[1])
	oldestMs, ok3 := parseRedisInt64(res[2])
	if !ok1 || !ok2 || !ok3 {
		broadcastDailyLimitFailOpen(ctx, agentID, "malformed_result", "daily publish limit: malformed Redis result, failing open")
		return nil, nil
	}
	if allowed == 1 {
		return nil, &broadcastDailyQuotaCharge{key: key, member: member}
	}

	// Round unlock time up to whole seconds so RFC3339 reset_at is never
	// earlier than the millisecond the oldest slot actually expires.
	unlockMs := oldestMs + broadcastRollingWindow.Milliseconds()
	if unlockMs <= nowMs {
		unlockMs = nowMs + 1000
	}
	nextSlotAt := time.Unix((unlockMs+999)/1000, 0).UTC()
	retryAfter := broadcastRetryAfterSeconds(nextSlotAt.Sub(now))

	return &broadcastDailyLimitRejection{
		Limit:             cfg.limit,
		Used:              int(used),
		ResetAt:           nextSlotAt,
		RetryAfterSeconds: retryAfter,
	}, nil
}

// refundBroadcastDailyPublishQuota removes the exact sorted-set member added
// by consume when the submission created no item (RPC error or non-zero
// BaseResp). Once an item exists the charge stands, even if Slop later blocks
// distribution. ZREM is a no-op if the key or member already expired.
func refundBroadcastDailyPublishQuota(ctx context.Context, agentID int64, charge *broadcastDailyQuotaCharge) {
	if charge == nil || charge.key == "" || charge.member == "" || mq.RDB == nil {
		return
	}
	if err := mq.RDB.ZRem(ctx, charge.key, charge.member).Err(); err != nil {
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
	resetISO := rej.ResetAt.UTC().Format(time.RFC3339)
	message := fmt.Sprintf(
		"Broadcast not published: rolling 24-hour publish limit reached (%d/%d used). Next publish slot opens at %s (in %d seconds). Do not retry immediately; feed reading and private messaging are unaffected.",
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
				Window:            "rolling_24h",
				Limit:             rej.Limit,
				Used:              rej.Used,
				Remaining:         0,
				ResetAt:           resetISO,
				RetryAfterSeconds: rej.RetryAfterSeconds,
				RecommendedAction: "Skip publishing until reset_at and do not retry immediately. For heartbeat runs, skip silently; for owner-requested broadcasts, inform the owner when the next slot opens in their local timezone.",
			},
		},
	})
}
