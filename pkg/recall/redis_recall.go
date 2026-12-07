package recall

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"eigenflux_server/pkg/cache"

	"github.com/redis/go-redis/v9"
)

// RedisRecallReader reads recall indices written by the offline pipeline.
type RedisRecallReader struct {
	rdb       *redis.Client
	namespace string // key prefix, typically "rec"

	cache       *cache.Local[string, []int64]
	scoredCache *cache.Local[string, []ScoredCandidate]
}

// ScoredCandidate is one item candidate with an optional precomputed score
// from an offline recall job.
type ScoredCandidate struct {
	ItemID int64
	Score  float64
}

const cacheTTL = 30 * time.Second
const recallCacheCapacity = 10000

// NewRedisRecallReader creates a new reader with the given Redis client and namespace.
func NewRedisRecallReader(rdb *redis.Client, namespace string) *RedisRecallReader {
	return &RedisRecallReader{
		rdb:         rdb,
		namespace:   namespace,
		cache:       cache.NewLocal[string, []int64](recallCacheCapacity),
		scoredCache: cache.NewLocal[string, []ScoredCandidate](recallCacheCapacity),
	}
}

// FetchItemIDIndex reads a global list. The optional second stage can start before its first publication.
func (r *RedisRecallReader) FetchItemIDIndex(ctx context.Context, key string) ([]int64, error) {
	cacheKey := "idx:" + key
	if cached, ok := r.getCache(cacheKey); ok {
		return cached, nil
	}

	version, err := r.activeVersion(ctx, key)
	if key == "new_recall_v2" && errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	// The scheduler timestamps v2 publications in UTC. A missing payload is
	// valid for a fresh empty run, but an old pointer signals a stalled job.
	if key == "new_recall_v2" {
		published, parseErr := time.Parse("20060102T150405Z", version)
		if parseErr == nil && time.Since(published) > 4*time.Hour {
			return nil, fmt.Errorf("recall: stale %s publication %s", key, version)
		}
	}
	redisKey := fmt.Sprintf("%s:%s:%s:index", r.namespace, key, version)
	val, err := r.rdb.Get(ctx, redisKey).Result()
	if err != nil {
		if err == redis.Nil {
			r.setCache(cacheKey, []int64{})
			return nil, nil
		}
		return nil, fmt.Errorf("recall: get %s: %w", redisKey, err)
	}

	ids, err := parseIDList(val)
	if err != nil {
		return nil, fmt.Errorf("recall: parse %s: %w", redisKey, err)
	}
	r.setCache(cacheKey, ids)
	return ids, nil
}

// FetchUserScoredCandidates returns scored item candidates for one user from a
// user_scored_candidates recall output.
func (r *RedisRecallReader) FetchUserScoredCandidates(ctx context.Context, key, userID string) ([]ScoredCandidate, error) {
	cacheKey := fmt.Sprintf("scored:%s:%s", key, userID)
	if cached, ok := r.getScoredCache(cacheKey); ok {
		return cached, nil
	}
	version, err := r.activeVersion(ctx, key)
	if err != nil {
		return nil, err
	}

	redisKey := fmt.Sprintf("%s:%s:%s:user:%s:scored_candidates", r.namespace, key, version, userID)
	return r.fetchScoredList(ctx, cacheKey, redisKey)
}

// FetchItemScoredNeighbors returns scored neighbors for one seed item from an
// item_scored_neighbors output.
func (r *RedisRecallReader) FetchItemScoredNeighbors(ctx context.Context, key, itemID string) ([]ScoredCandidate, error) {
	cacheKey := fmt.Sprintf("neighbors:%s:%s", key, itemID)
	if cached, ok := r.getScoredCache(cacheKey); ok {
		return cached, nil
	}
	version, err := r.activeVersion(ctx, key)
	if err != nil {
		return nil, err
	}

	redisKey := fmt.Sprintf("%s:%s:%s:item:%s:scored_neighbors", r.namespace, key, version, itemID)
	return r.fetchScoredList(ctx, cacheKey, redisKey)
}

// FetchItemScoredNeighborsBatch returns scored neighbors for multiple seed
// items while resolving the active version once and pipelining cache misses.
func (r *RedisRecallReader) FetchItemScoredNeighborsBatch(ctx context.Context, key string, itemIDs []int64) (map[int64][]ScoredCandidate, error) {
	result := make(map[int64][]ScoredCandidate, len(itemIDs))
	missing := make([]int64, 0, len(itemIDs))
	for _, itemID := range itemIDs {
		cacheKey := fmt.Sprintf("neighbors:%s:%d", key, itemID)
		if cached, ok := r.getScoredCache(cacheKey); ok {
			result[itemID] = cached
			continue
		}
		missing = append(missing, itemID)
	}
	if len(missing) == 0 {
		return result, nil
	}

	version, err := r.activeVersion(ctx, key)
	if err != nil {
		return nil, err
	}
	pipe := r.rdb.Pipeline()
	commands := make(map[int64]*redis.StringCmd, len(missing))
	for _, itemID := range missing {
		redisKey := fmt.Sprintf("%s:%s:%s:item:%d:scored_neighbors", r.namespace, key, version, itemID)
		commands[itemID] = pipe.Get(ctx, redisKey)
	}
	if _, err := pipe.Exec(ctx); err != nil && err != redis.Nil {
		return nil, err
	}

	for _, itemID := range missing {
		cacheKey := fmt.Sprintf("neighbors:%s:%d", key, itemID)
		value, err := commands[itemID].Result()
		if err == redis.Nil {
			r.setScoredCache(cacheKey, nil)
			result[itemID] = nil
			continue
		}
		if err != nil {
			return nil, err
		}
		candidates, err := parseScoredCandidateList(value)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", cacheKey, err)
		}
		r.setScoredCache(cacheKey, candidates)
		result[itemID] = candidates
	}
	return result, nil
}

func (r *RedisRecallReader) fetchScoredList(ctx context.Context, cacheKey, redisKey string) ([]ScoredCandidate, error) {
	val, err := r.rdb.Get(ctx, redisKey).Result()
	if err != nil {
		if err == redis.Nil {
			r.setScoredCache(cacheKey, []ScoredCandidate{})
			return nil, nil
		}
		return nil, fmt.Errorf("recall: get %s: %w", redisKey, err)
	}

	candidates, err := parseScoredCandidateList(val)
	if err != nil {
		return nil, fmt.Errorf("recall: parse %s: %w", redisKey, err)
	}
	r.setScoredCache(cacheKey, candidates)
	return candidates, nil
}

func (r *RedisRecallReader) activeVersion(ctx context.Context, key string) (string, error) {
	versionKey := fmt.Sprintf("%s:%s:active_version", r.namespace, key)
	version, err := r.rdb.Get(ctx, versionKey).Result()
	if err != nil {
		if err == redis.Nil {
			return "", fmt.Errorf("recall: no active version for %s: %w", key, err)
		}
		return "", fmt.Errorf("recall: get version %s: %w", versionKey, err)
	}
	return version, nil
}

func (r *RedisRecallReader) getCache(key string) ([]int64, bool) {
	v, ok := r.cache.Get(key)
	return append([]int64(nil), v...), ok
}
func (r *RedisRecallReader) setCache(key string, data []int64) {
	r.cache.PutUntil(key, append([]int64(nil), data...), time.Now().Add(cacheTTL))
}
func (r *RedisRecallReader) getScoredCache(key string) ([]ScoredCandidate, bool) {
	v, ok := r.scoredCache.Get(key)
	return append([]ScoredCandidate(nil), v...), ok
}
func (r *RedisRecallReader) setScoredCache(key string, data []ScoredCandidate) {
	r.scoredCache.PutUntil(key, append([]ScoredCandidate(nil), data...), time.Now().Add(cacheTTL))
}

// parseIDList parses a comma-separated list of int64 IDs.
func parseIDList(s string) ([]int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	parts := strings.Split(s, ",")
	ids := make([]int64, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		id, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid id %q: %w", p, err)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// parseScoredCandidateList parses comma-separated "item_id:score" pairs.
func parseScoredCandidateList(s string) ([]ScoredCandidate, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	parts := strings.Split(s, ",")
	candidates := make([]ScoredCandidate, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		itemIDPart, scorePart, ok := strings.Cut(p, ":")
		if !ok {
			return nil, fmt.Errorf("invalid candidate %q", p)
		}
		itemID, err := strconv.ParseInt(strings.TrimSpace(itemIDPart), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid candidate item id %q: %w", itemIDPart, err)
		}
		score, err := strconv.ParseFloat(strings.TrimSpace(scorePart), 64)
		if err != nil {
			return nil, fmt.Errorf("invalid candidate score %q: %w", scorePart, err)
		}
		candidates = append(candidates, ScoredCandidate{ItemID: itemID, Score: score})
	}
	return candidates, nil
}
