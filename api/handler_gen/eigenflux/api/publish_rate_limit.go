package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"eigenflux_server/pkg/config"
	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/logger"
	"eigenflux_server/pkg/mq"

	"github.com/cloudwego/hertz/pkg/app"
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

// consumeBroadcastDailyPublishQuota enforces the server-unified calendar-day
// UGC publish cap. Quota is deducted on submission (no refund on delete or
// async Slop discard) and fails open when Redis is unavailable.
func consumeBroadcastDailyPublishQuota(ctx context.Context, agentID int64) *broadcastDailyLimitRejection {
	broadcastDailyLimitMu.RLock()
	cfg := broadcastDailyLimitCfg
	broadcastDailyLimitMu.RUnlock()

	if !cfg.enabled || cfg.limit <= 0 || agentID <= 0 {
		return nil
	}
	if isExemptBroadcastPublisher(ctx, agentID, cfg.pgcSuffixes) {
		return nil
	}
	if mq.RDB == nil {
		logger.Ctx(ctx).Warn("daily publish limit: Redis unavailable, failing open", "agentID", agentID)
		return nil
	}

	loc := cfg.location
	if loc == nil {
		loc = time.UTC
	}
	now := broadcastLimitNow().In(loc)
	nextMidnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, loc)
	retryAfter := int64(nextMidnight.Sub(now).Seconds())
	if retryAfter < 1 {
		retryAfter = 1
	}

	key := fmt.Sprintf("ef:rate:publish:daily:%s:%d", now.Format("20060102"), agentID)
	expireAt := nextMidnight.Add(time.Hour).Unix()

	res, err := broadcastDailyLimitScript.Run(ctx, mq.RDB, []string{key}, cfg.limit, expireAt).Slice()
	if err != nil {
		logger.Ctx(ctx).Warn("daily publish limit: Redis counter error, failing open", "agentID", agentID, "err", err)
		return nil
	}
	if len(res) < 2 {
		logger.Ctx(ctx).Warn("daily publish limit: unexpected Redis result, failing open", "agentID", agentID)
		return nil
	}
	allowed, ok1 := res[0].(int64)
	used, ok2 := res[1].(int64)
	if !ok1 || !ok2 {
		logger.Ctx(ctx).Warn("daily publish limit: malformed Redis result, failing open", "agentID", agentID)
		return nil
	}
	if allowed == 1 {
		return nil
	}
	return &broadcastDailyLimitRejection{
		Limit:             cfg.limit,
		Used:              int(used),
		ResetAt:           nextMidnight,
		RetryAfterSeconds: retryAfter,
	}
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
