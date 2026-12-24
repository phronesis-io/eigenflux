package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"eigenflux_server/pkg/cache/keys"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func recentFixture(t *testing.T) (*redis.Client, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	r := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = r.Close() })
	return r, server
}

func TestRecentFriendsExpiryAndIsolation(t *testing.T) {
	ctx := t.Context()
	r, server := recentFixture(t)
	const owner int64 = 9007199254740993
	rows := []RecentFriendRef{{AgentID: owner + 1, RelationID: 4, ConvID: 5, MsgCount: 2, MsgID: owner + 2, LastContactAt: 11}}
	gen, miss := ReadRecentFriends(ctx, r, owner)
	require.NotEmpty(t, gen)
	require.Nil(t, miss)
	require.True(t, StoreRecentFriends(ctx, r, owner, gen, time.Now(), rows))
	_, hit := ReadRecentFriends(ctx, r, owner)
	require.Equal(t, rows, hit)
	other, miss := ReadRecentFriends(ctx, r, 2)
	require.NotEqual(t, gen, other)
	require.Nil(t, miss)
	require.True(t, StoreRecentFriends(ctx, r, 2, other, time.Now(), []RecentFriendRef{}))
	_, empty := ReadRecentFriends(ctx, r, 2)
	require.NotNil(t, empty)
	require.Empty(t, empty)
	server.FastForward(6 * time.Second)
	_, miss = ReadRecentFriends(ctx, r, 2)
	require.Nil(t, miss)
	_, hit = ReadRecentFriends(ctx, r, owner)
	require.Equal(t, rows, hit)
	server.FastForward(25 * time.Second)
	_, miss = ReadRecentFriends(ctx, r, owner)
	require.Nil(t, miss, "reads must not extend expiry")
}

func TestRecentFriendsInvalidationFencesDelayedFill(t *testing.T) {
	ctx := t.Context()
	r, _ := recentFixture(t)
	before := make(map[int64]string)
	for _, id := range []int64{1, 2, 3} {
		gen, _ := ReadRecentFriends(ctx, r, id)
		before[id] = gen
		require.True(t, StoreRecentFriends(ctx, r, id, gen, time.Now(), []RecentFriendRef{}))
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	InvalidateRecentFriends(canceled, r, 1, 2)
	for _, id := range []int64{1, 2} {
		gen, rows := ReadRecentFriends(ctx, r, id)
		require.Nil(t, rows)
		require.NotEqual(t, before[id], gen)
		current := []RecentFriendRef{{AgentID: 3}}
		require.True(t, StoreRecentFriends(ctx, r, id, gen, time.Now(), current))
		require.False(t, StoreRecentFriends(ctx, r, id, before[id], time.Now(), []RecentFriendRef{}))
		_, got := ReadRecentFriends(ctx, r, id)
		require.Equal(t, current, got)
	}
	gen, rows := ReadRecentFriends(ctx, r, 3)
	require.Equal(t, before[3], gen)
	require.NotNil(t, rows)
}

func TestRecentFriendsRejectBadEntries(t *testing.T) {
	ctx := t.Context()
	r, server := recentFixture(t)
	gen, _ := ReadRecentFriends(ctx, r, 7)
	key := fmt.Sprintf(keys.PMRecentRows, 7)
	future := time.Now().Add(time.Second).UnixMilli()
	for _, entry := range []recentRanking{
		{7, gen, 0, []RecentFriendRef{}},
		{8, gen, future, []RecentFriendRef{}},
		{7, "expired-generation", future, []RecentFriendRef{}},
		{7, gen, future, make([]RecentFriendRef, RecentFriendsLimit+1)},
	} {
		raw, err := json.Marshal(entry)
		require.NoError(t, err)
		require.NoError(t, server.Set(key, string(raw)))
		_, got := ReadRecentFriends(ctx, r, 7)
		require.Nil(t, got)
	}
	require.NoError(t, server.Set(key, "{"))
	_, got := ReadRecentFriends(ctx, r, 7)
	require.Nil(t, got)
	require.NoError(t, r.Close())
	gen, got = ReadRecentFriends(ctx, r, 7)
	require.Empty(t, gen)
	require.Nil(t, got)
}
