package consolev2

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"eigenflux_server/pkg/cache"
	"eigenflux_server/pkg/cache/keys"

	"github.com/alicebob/miniredis/v2"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestRecentFriendsAgent(t *testing.T) {
	for _, tc := range []struct {
		name, scopes, state, query string
		status                     int
	}{
		{"wrong scope", "{profile:read}", "completed", "", 403},
		{"incomplete", "{relations:read}", "draft", "", 409},
		{"zero", "{relations:read}", "completed", "?limit=0", 400},
		{"too large", "{relations:read}", "completed", "?limit=51", 400},
		{"invalid", "{relations:read}", "completed", "?limit=x", 400},
		{"default", "{relations:read}", "completed", "", 200},
		{"one", "{relations:read}", "completed", "?limit=1&agent_id=13", 200},
		{"maximum", "{relations:read}", "completed", "?limit=50", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := commissionAgentTestDB(t, tc.scopes, tc.state)
			svc := &Service{db: db}
			h := server.New()
			svc.Register(h)
			// Invalid requests must fail even without access to the graph.
			if tc.status == 200 {
				seedRecentFriends(t, db)
			}
			status, payload, _ := performJSON(t, h, http.MethodGet, "/api/v2/relations/recent-friends"+tc.query, nil, ut.Header{Key: "Authorization", Value: "Bearer efv2a_test"})
			if status != tc.status {
				t.Fatalf("status=%d payload=%#v", status, payload)
			}
			if status != 200 {
				return
			}
			require.Contains(t, payload, "data")
			require.NotContains(t, payload, "code")
			rows := responseData(t, payload)["friends"].([]any)
			want := []string{"1", "2", "4", "9", "10", "6"}
			if tc.name == "default" {
				want = want[:5]
			} else if tc.name == "one" {
				want = want[:1]
			}
			if len(rows) != len(want) {
				t.Fatalf("rows=%#v", rows)
			}
			for i, row := range rows {
				if row.(map[string]any)["agent_id"] != want[i] {
					t.Fatalf("rank %d: %#v", i, row)
				}
			}
			first := rows[0].(map[string]any)
			if first["short_id"] != "First" || first["last_contact_at"] != float64(70) {
				t.Fatalf("first=%#v", first)
			}
		})
	}
}

func seedRecentFriends(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, stmt := range []string{
		"ALTER TABLE agents ADD COLUMN short_id TEXT",
		"ALTER TABLE agents ADD COLUMN agent_name TEXT",
		"CREATE TABLE user_relations(id INTEGER PRIMARY KEY, from_uid INTEGER, to_uid INTEGER, rel_type INTEGER)",
		"CREATE TABLE conversations(conv_id INTEGER, participant_a INTEGER, participant_b INTEGER, status INTEGER, msg_count INTEGER)",
		"CREATE TABLE private_messages(msg_id INTEGER PRIMARY KEY, conv_id INTEGER, created_at INTEGER)",
		`INSERT INTO agents VALUES
                        (1,'active','First','First'), (2,'active','Other','Other'),
                        (3,'active','Block','Block'), (4,'active','Third','Third'),
                        (5,'active','Close','Close'), (6,'active','Sixth','Sixth'),
                        (7,'active','Draft','Draft'), (8,'deleted','Delet','Deleted'),
                        (9,'active','Forth','Fourth'), (10,'active','Fifth','Fifth')`,
		"INSERT INTO agent_onboarding_v2 VALUES (7,'draft',1)",
		"INSERT INTO user_relations(from_uid,to_uid,rel_type) VALUES (42,1,1),(42,2,1),(42,3,1),(3,42,2),(42,4,1),(42,5,1),(42,6,1),(42,7,1),(42,8,1),(42,9,1),(42,10,1)",
		"INSERT INTO conversations SELECT agent_id,42,agent_id,0,1 FROM agents WHERE agent_id<>42",
		"UPDATE conversations SET status=1 WHERE conv_id=5",
		// A second topic in the opposite direction, a stranger, and another viewer.
		"INSERT INTO conversations VALUES (11,1,42,0,1),(12,42,13,0,1),(13,13,2,0,1)",
		"INSERT INTO private_messages(conv_id,created_at) VALUES (1,1),(2,60),(3,100),(4,60),(5,100),(6,20),(7,100),(8,100),(9,40),(10,30),(11,70),(11,65),(12,500),(13,500)",
	} {
		if err := db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func TestRecentFriendsLiveChecksAndFallback(t *testing.T) {
	db := commissionAgentTestDB(t, "{relations:read}", "completed")
	seedRecentFriends(t, db)
	serverDB := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: serverDB.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	svc := &Service{db: db, redisClient: client}
	h := server.New()
	svc.Register(h)
	get := func(query string, want ...string) []any {
		t.Helper()
		status, payload, _ := performJSON(t, h, http.MethodGet, "/api/v2/relations/recent-friends"+query, nil, ut.Header{Key: "Authorization", Value: "Bearer efv2a_test"})
		require.Equal(t, 200, status, "%v", payload)
		rows := responseData(t, payload)["friends"].([]any)
		require.Len(t, rows, len(want))
		for i, id := range want {
			row := rows[i].(map[string]any)
			require.Equal(t, id, row["agent_id"])
			require.Len(t, row, 4, "internal cache fields must stay private")
		}
		return rows
	}
	get("?limit=1", "1")
	gen, refs := cache.ReadRecentFriends(t.Context(), client, 42)
	require.Len(t, refs, 6)
	require.Equal(t, int64(11), refs[0].ConvID)
	require.NotZero(t, refs[0].MsgID)
	serverDB.FastForward(10 * time.Second)
	require.NoError(t, db.Exec("UPDATE agents SET agent_name='Renamed' WHERE agent_id=1").Error)
	rows := get("?limit=50", "1", "2", "4", "9", "10", "6")
	require.Equal(t, "Renamed", rows[0].(map[string]any)["agent_name"])
	ttl := serverDB.TTL(fmt.Sprintf(keys.PMRecentRows, 42))
	require.Positive(t, ttl)
	require.LessOrEqual(t, ttl, 20*time.Second, "live names should not require a refill")
	// Bypass PM deliberately to simulate a missed eviction.
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"UPDATE conversations SET status=2 WHERE conv_id=11", []string{"2", "4", "9", "10", "6"}},
		{"DELETE FROM user_relations WHERE to_uid=2", []string{"4", "9", "10", "6", "1"}},
		{"INSERT INTO user_relations(from_uid,to_uid,rel_type) VALUES(4,42,2)", []string{"9", "10", "6", "1"}},
		{"INSERT INTO user_relations(from_uid,to_uid,rel_type) VALUES(42,9,2)", []string{"10", "6", "1"}},
		{"UPDATE agents SET identity_state='deleted' WHERE agent_id=10", []string{"6", "1"}},
		{"INSERT INTO agent_onboarding_v2 VALUES(6,'draft',1)", []string{"1"}},
		{"UPDATE agents SET short_id='' WHERE agent_id=1", nil},
	} {
		require.NoError(t, db.Exec(tc.query).Error)
		get("", tc.want...)
	}
	_, refs = cache.ReadRecentFriends(t.Context(), client, 42)
	require.NotNil(t, refs)
	require.Empty(t, refs)
	require.NoError(t, db.Exec("UPDATE agents SET short_id='First' WHERE agent_id=1").Error)
	cache.InvalidateRecentFriends(t.Context(), client, 42, 1)
	get("", "1")
	current, _ := cache.ReadRecentFriends(t.Context(), client, 42)
	require.NotEqual(t, gen, current)
	require.NoError(t, db.Exec("INSERT INTO private_messages(conv_id,created_at) VALUES(1,123)").Error)
	require.NoError(t, db.Exec("UPDATE conversations SET msg_count=2 WHERE conv_id=1").Error)
	rows = get("", "1")
	require.Equal(t, float64(123), rows[0].(map[string]any)["last_contact_at"])
	require.NoError(t, client.Close())
	get("", "1")
}

func TestRecentFriendsNeverServesUnverifiedRows(t *testing.T) {
	db := commissionAgentTestDB(t, "{relations:read}", "completed")
	seedRecentFriends(t, db)
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	svc := &Service{db: db, redisClient: client}
	_, err := svc.loadRecentFriends(t.Context(), 42)
	require.NoError(t, err)
	require.NoError(t, db.Exec("DROP TABLE user_relations").Error)
	for _, viewer := range []int64{42, 13} {
		rows, err := svc.loadRecentFriends(t.Context(), viewer)
		require.Error(t, err)
		require.Empty(t, rows)
	}
	_, refs := cache.ReadRecentFriends(t.Context(), client, 13)
	require.Nil(t, refs, "SQL failures cannot become negative hits")
}

func TestRecentFriendsBackfillsPastCachedLimit(t *testing.T) {
	db := commissionAgentTestDB(t, "{relations:read}", "completed")
	seedRecentFriends(t, db)
	for _, stmt := range []string{
		`WITH RECURSIVE ids(id) AS (SELECT 100 UNION ALL SELECT id+1 FROM ids WHERE id<150)
         INSERT INTO agents SELECT id,'active','AB'||id,'Peer' FROM ids`,
		"INSERT INTO user_relations(from_uid,to_uid,rel_type) SELECT 42,agent_id,1 FROM agents WHERE agent_id>=100",
		"INSERT INTO conversations SELECT agent_id,agent_id,42,0,1 FROM agents WHERE agent_id>=100",
		"INSERT INTO private_messages(conv_id,created_at) SELECT agent_id,agent_id FROM agents WHERE agent_id>=100",
	} {
		require.NoError(t, db.Exec(stmt).Error)
	}
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	svc := &Service{db: db, redisClient: client}
	for _, first := range []int64{150, 149} {
		rows, err := svc.loadRecentFriends(t.Context(), 42)
		require.NoError(t, err)
		_, refs := cache.ReadRecentFriends(t.Context(), client, 42)
		require.Len(t, refs, 50)
		require.Len(t, rows, 50)
		for i, row := range rows {
			require.Equal(t, first-int64(i), row.AgentID)
			require.Equal(t, row.RecentFriendRef, refs[i])
		}
		if first == 150 {
			require.NoError(t, db.Exec("DELETE FROM user_relations WHERE to_uid=150").Error)
		}
	}
}
