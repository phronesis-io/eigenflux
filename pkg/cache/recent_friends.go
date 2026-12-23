package cache

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"time"

	"eigenflux_server/pkg/cache/keys"
	"eigenflux_server/pkg/metrics"

	"github.com/redis/go-redis/v9"
)

const (
	RecentFriendsLimit = 50
	recentFriendsTTL   = 30 * time.Second
	recentEmptyTTL     = 5 * time.Second
	recentRedisTimeout = 100 * time.Millisecond
)

// RecentFriendRef is only a hint. The API matches every field against live
// rows before returning the current public identity of any peer.
type RecentFriendRef struct {
	AgentID       int64 `json:"peer"`
	RelationID    int64 `json:"rel"`
	ConvID        int64 `json:"conv"`
	MsgCount      int64 `json:"n"`
	MsgID         int64 `json:"msg"`
	LastContactAt int64 `json:"ts"`
}

type recentRanking struct {
	Owner      int64             `json:"owner"`
	Generation string            `json:"generation"`
	Until      int64             `json:"until"`
	Rows       []RecentFriendRef `json:"rows"`
}

// ReadRecentFriends returns nil rows on a miss, a non-nil empty slice on a
// negative hit, and an empty generation when Redis should be bypassed.
func ReadRecentFriends(ctx context.Context, r *redis.Client, owner int64) (string, []RecentFriendRef) {
	if r == nil {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, recentRedisTimeout)
	defer cancel()
	key := fmt.Sprintf(keys.PMRecentGeneration, owner)
	values, err := r.MGet(ctx, key, fmt.Sprintf(keys.PMRecentRows, owner)).Result()
	if err != nil {
		return "", nil
	}
	gen, _ := values[0].(string)
	if gen == "" {
		// Establish the fence before the SQL snapshot. Losing a generation
		// (including eviction) must never make a previous fill valid again.
		gen = rand.Text()
		won, err := r.SetNX(ctx, key, gen, 24*time.Hour).Result()
		if err != nil {
			return "", nil
		}
		if !won {
			gen, _ = r.Get(ctx, key).Result()
		}
		return gen, nil
	}
	var entry recentRanking
	raw, _ := values[1].(string)
	if raw == "" || len(raw) > 16*1024 || json.Unmarshal([]byte(raw), &entry) != nil ||
		entry.Owner != owner || entry.Generation != gen || entry.Until <= time.Now().UnixMilli() ||
		len(entry.Rows) > RecentFriendsLimit {
		return gen, nil
	}
	return gen, entry.Rows
}

var publishRecentFriends = redis.NewScript(`
if redis.call("GET", KEYS[1]) ~= ARGV[1] then return 0 end
redis.call("SET", KEYS[2], ARGV[2], "PX", ARGV[3])
return 1`)

// StoreRecentFriends returns false only when a concurrent eviction makes a
// fresh SQL read necessary. Redis errors leave the SQL result usable.
func StoreRecentFriends(ctx context.Context, r *redis.Client, owner int64, gen string, started time.Time, rows []RecentFriendRef) bool {
	if r == nil || gen == "" || rows == nil || len(rows) > RecentFriendsLimit {
		return true
	}
	ttl := recentFriendsTTL
	if len(rows) == 0 {
		ttl = recentEmptyTTL
	}
	until := started.Add(ttl)
	data, err := json.Marshal(recentRanking{Owner: owner, Generation: gen, Until: until.UnixMilli(), Rows: rows})
	remaining := time.Until(until).Milliseconds()
	if err != nil || remaining <= 0 {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, recentRedisTimeout)
	defer cancel()
	pair := []string{fmt.Sprintf(keys.PMRecentGeneration, owner), fmt.Sprintf(keys.PMRecentRows, owner)}
	written, err := publishRecentFriends.Run(ctx, r, pair, gen, data, remaining).Int()
	if err != nil {
		metrics.RecentFriendsCacheTotal.WithLabelValues("write_error").Inc()
		return true
	}
	return written == 1
}

// InvalidateRecentFriends runs after commit. Each pair of same-slot keys
// is deleted atomically, with one round trip for both participants.
func InvalidateRecentFriends(ctx context.Context, r *redis.Client, owners ...int64) {
	if r == nil || len(owners) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recentRedisTimeout)
	defer cancel()
	_, err := r.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for _, owner := range owners {
			pipe.Del(ctx, fmt.Sprintf(keys.PMRecentGeneration, owner), fmt.Sprintf(keys.PMRecentRows, owner))
		}
		return nil
	})
	if err != nil {
		metrics.RecentFriendsCacheTotal.WithLabelValues("invalidate_error").Inc()
	}
}
