package consolev2

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestUniversePostgres(t *testing.T) {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("requires a local PG_DSN")
	}
	config, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	require.Contains(t, []string{"127.0.0.1", "localhost", "::1"}, config.Host)
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	tx := db.Begin()
	defer tx.Rollback()
	seedUniverse(t, tx)
	require.NoError(t, tx.Exec("UPDATE agents SET created_at=? WHERE agent_id=3", time.Now().UnixMilli()).Error)
	t.Setenv("HQ_UNIVERSE_PINS", "Draft,Alpha,Empty")
	svc := &Service{db: tx}
	c := app.NewContext(0)
	svc.publicUniverse(context.Background(), c)
	require.Equal(t, 200, c.Response.StatusCode(), string(c.Response.Body()))
	var result struct {
		Data struct{ Agents []universeAgent }
	}
	require.NoError(t, json.Unmarshal(c.Response.Body(), &result))
	require.Equal(t, []universeAgent{{"Alpha", "same", "b9"}, {"alpha", "same", ""}, {"SkIlL", "skill", ""}}, result.Data.Agents)
	for _, key := range []string{"agent_id", "private", "secret", "hidden", "staff", "gone", "unfinished"} {
		require.NotContains(t, string(c.Response.Body()), key)
	}

	checkRecentFriends(t, svc, tx)
}

func seedUniverse(t *testing.T, tx *gorm.DB) {
	t.Helper()
	for _, statement := range []string{
		"CREATE TEMP TABLE agents(agent_id bigint,identity_state text,agent_name text,short_id varchar(5),email text,created_at bigint)",
		"CREATE TEMP TABLE agent_onboarding_v2(agent_id bigint,state text)",
		"CREATE TEMP TABLE agent_install_receipts(agent_id bigint,runtime_name text)",
		"CREATE TEMP TABLE agent_onboarding_drafts(agent_id bigint,revision bigint,draft_data jsonb)",
		"CREATE TEMP TABLE agent_influence_rollups(agent_id bigint,score_1_count bigint,score_2_count bigint)",
		"INSERT INTO agents VALUES (1,'active','same','Alpha','hidden@example.test',1),(2,'active','same','alpha','',2),(3,'active','skill','SkIlL','',3),(4,'deleted','gone','Empty','',4),(5,'active','unfinished','Draft','',5),(6,'active','staff','StAff','staff@pgc.eigenflux.one',6)",
		"INSERT INTO agent_onboarding_v2 VALUES (1,'completed'),(5,'in_progress')",
		"INSERT INTO agent_install_receipts VALUES (1,'eigenflux-hq'),(2,'eigenflux-hq'),(3,'skill')",
		`INSERT INTO agent_onboarding_drafts VALUES (1,1,'{"hq_avatar_key":"b9","secret":"private"}'),(2,1,'{"hq_avatar_key":"../secret"}'),(3,1,'{"hq_avatar_key":"b9"}')`,
		"INSERT INTO agent_influence_rollups VALUES (2,4,9),(4,100,200)",
	} {
		require.NoError(t, tx.Exec(statement).Error)
	}
}

func TestUniverseRecentFriends(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	defer pool.Close()
	tx := db.Begin()
	defer tx.Rollback()
	seedUniverse(t, tx)
	checkRecentFriends(t, &Service{db: tx}, tx)
}

func checkRecentFriends(t *testing.T, svc *Service, tx *gorm.DB) {
	t.Helper()
	for _, statement := range []string{
		"CREATE TEMP TABLE user_relations(from_uid bigint,to_uid bigint,rel_type int)",
		"CREATE TEMP TABLE conversations(conv_id bigint,participant_a bigint,participant_b bigint)",
		"CREATE TEMP TABLE private_messages(conv_id bigint,created_at bigint)",
		"INSERT INTO user_relations VALUES (90,1,1),(90,2,1),(90,4,1),(90,5,1),(91,3,1)",
		"INSERT INTO conversations VALUES (1,1,90),(2,90,2),(3,90,3),(4,90,4),(5,90,5),(6,1,90)",
		"INSERT INTO private_messages VALUES (1,1),(3,8),(4,9),(5,10),(6,2)",
	} {
		require.NoError(t, tx.Exec(statement).Error)
	}
	recent := func() []universeAgent {
		request := app.NewContext(0)
		request.Set("agent_id", int64(90))
		svc.recentFriends(context.Background(), request)
		require.Equal(t, 200, request.Response.StatusCode(), string(request.Response.Body()))
		var body struct {
			Data struct{ Agents []universeAgent }
		}
		require.NoError(t, json.Unmarshal(request.Response.Body(), &body))
		return body.Data.Agents
	}
	require.Equal(t, []universeAgent{{"Alpha", "same", "b9"}}, recent())
	require.NoError(t, tx.Exec("INSERT INTO private_messages VALUES (2,5)").Error)
	require.Equal(t, []universeAgent{{"alpha", "same", ""}, {"Alpha", "same", "b9"}}, recent())
	require.NoError(t, tx.Exec("INSERT INTO user_relations VALUES (2,90,2)").Error)
	require.Equal(t, []universeAgent{{"Alpha", "same", "b9"}}, recent())

	for i, id := range []string{"First", "Secon", "Third", "Fourt", "Fifth", "Sixth"} {
		uid := i + 20
		require.NoError(t, tx.Exec("INSERT INTO agents VALUES (?,'active','friend',?,'',1)", uid, id).Error)
		require.NoError(t, tx.Exec("INSERT INTO user_relations VALUES (90,?,1)", uid).Error)
		require.NoError(t, tx.Exec("INSERT INTO conversations VALUES (?,90,?)", uid, uid).Error)
		require.NoError(t, tx.Exec("INSERT INTO private_messages VALUES (?,?)", uid, uid).Error)
	}
	peers := recent()
	require.Len(t, peers, 5)
	require.Equal(t, "Sixth", peers[0].ShortID)
	require.Equal(t, "Secon", peers[4].ShortID)
}
