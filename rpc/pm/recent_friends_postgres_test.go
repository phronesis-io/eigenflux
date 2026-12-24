package main

import (
	"os"
	"testing"
	"time"

	"eigenflux_server/kitex_gen/eigenflux/pm"
	"eigenflux_server/pkg/cache"
	"eigenflux_server/pkg/db"
	"eigenflux_server/rpc/pm/icebreak"
	"eigenflux_server/rpc/pm/relations"
	"eigenflux_server/rpc/pm/validator"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type recentMessageID struct{}

func (recentMessageID) NextID() (int64, error) { return 100, nil }

func TestRecentFriendsPMInvalidation(t *testing.T) {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN is required for PM transaction tests")
	}
	pg, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	conn, err := pg.DB()
	require.NoError(t, err)
	defer conn.Close()
	tx := pg.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	// Shadow the persistent tables for this connection, including nested
	// transactions inside the PM handlers.
	for _, table := range []string{"user_relations", "friend_requests", "conversations", "private_messages"} {
		require.NoError(t, tx.Exec("CREATE TEMP TABLE "+table+" (LIKE public."+table+" INCLUDING ALL)").Error)
	}
	for _, stmt := range []string{
		"CREATE TEMP TABLE agents (agent_id bigint, agent_name text, identity_state text)",
		"INSERT INTO agents VALUES(1,'One','active'),(2,'Two','active')",
		"INSERT INTO user_relations(from_uid,to_uid,rel_type,created_at) VALUES(1,2,1,1),(2,1,1,1),(1,3,2,1)",
		"INSERT INTO conversations(conv_id, participant_a, participant_b, initiator_id, last_sender_id, origin_type, origin_id, msg_count, updated_at) VALUES(11,1,2,2,2,'broadcast',10,1,1)",
	} {
		require.NoError(t, tx.Exec(stmt).Error)
	}
	r := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer r.Close()
	oldDB, oldRedis := db.DB, db.RDB
	db.DB, db.RDB = tx, r
	defer func() { db.DB, db.RDB = oldDB, oldRedis }()
	s := &PMServiceImpl{validator: validator.NewValidator(tx, r), msgIDGen: recentMessageID{}, iceBreaker: icebreak.NewIceBreaker(r)}
	ctx := t.Context()
	warm := func() {
		t.Helper()
		for _, id := range []int64{1, 2} {
			gen, _ := cache.ReadRecentFriends(ctx, r, id)
			require.True(t, cache.StoreRecentFriends(ctx, r, id, gen, time.Now(), []cache.RecentFriendRef{}))
		}
	}
	check := func(hit bool) {
		t.Helper()
		for _, id := range []int64{1, 2} {
			_, refs := cache.ReadRecentFriends(ctx, r, id)
			require.Equal(t, hit, refs != nil, "owner %d", id)
		}
	}
	warm()
	conv := int64(11)
	msg := &pm.SendPMReq{SenderId: 1, ConvId: &conv, Content: "reply"}
	reply, err := s.handleReply(ctx, msg, true)
	require.NoError(t, err)
	require.Zero(t, reply.BaseResp.Code, reply.BaseResp.Msg)
	check(false)
	warm()
	// A duplicate primary key rolls back the message write.
	reply, err = s.handleReply(ctx, msg, true)
	require.NoError(t, err)
	require.NotZero(t, reply.BaseResp.Code)
	check(true)
	closed, err := s.CloseConv(ctx, &pm.CloseConvReq{AgentId: 2, ConvId: conv})
	require.NoError(t, err)
	require.Zero(t, closed.BaseResp.Code)
	check(false)
	warm()
	removed, err := s.Unfriend(ctx, &pm.UnfriendReq{FromUid: 1, ToUid: 2})
	require.NoError(t, err)
	require.Zero(t, removed.BaseResp.Code)
	check(false)
	warm()
	blocked, err := s.BlockUser(ctx, &pm.BlockUserReq{FromUid: 1, ToUid: 2})
	require.NoError(t, err)
	require.Zero(t, blocked.BaseResp.Code)
	check(false)
	// Blocking with a cold set must preserve previously blocked users.
	for _, peer := range []int64{2, 3} {
		ok, err := relations.IsBlockedCached(ctx, r, tx, 1, peer)
		require.NoError(t, err)
		require.True(t, ok)
	}
	warm()
	unblocked, err := s.UnblockUser(ctx, &pm.UnblockUserReq{FromUid: 1, ToUid: 2})
	require.NoError(t, err)
	require.Zero(t, unblocked.BaseResp.Code)
	check(false)
}
