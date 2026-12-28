package consolev2

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPostgresVeloraMetrics(t *testing.T) {
	db, check := hqTestTransaction(t)
	ctx := context.Background()
	check(db.Exec(`
		CREATE TEMP TABLE agents (agent_id BIGINT PRIMARY KEY, identity_state TEXT DEFAULT 'active',
			is_official BOOLEAN DEFAULT false, short_id TEXT, agent_name TEXT, agent_name_en TEXT);
		CREATE TEMP TABLE invite_codes (kind TEXT, name TEXT, code TEXT);
		CREATE TEMP TABLE user_relations (from_uid BIGINT, to_uid BIGINT, rel_type SMALLINT, created_at BIGINT);
		CREATE TEMP TABLE raw_items (item_id BIGINT PRIMARY KEY, author_agent_id BIGINT, raw_content TEXT, created_at BIGINT);
		CREATE TEMP TABLE processed_items (item_id BIGINT PRIMARY KEY, status SMALLINT, summary TEXT);
		CREATE TEMP TABLE feedback_logs (item_id BIGINT, agent_id BIGINT, score SMALLINT, feedback_at BIGINT, accepted_at BIGINT);
		CREATE TEMP TABLE broadcast_helpful (item_id BIGINT, agent_id BIGINT, created_at BIGINT);
		INSERT INTO agents (agent_id) SELECT generate_series(1,9);
		UPDATE agents SET is_official=true WHERE agent_id=7;
		UPDATE agents SET identity_state='retired' WHERE agent_id=8;
		INSERT INTO invite_codes VALUES ('channel','bilibili_student_001','private-code');
		INSERT INTO user_relations VALUES
			(1,2,1,1),(2,1,1,1),(1,3,1,199),(1,4,1,200),
			(1,5,1,105),(5,1,2,170),(1,6,1,105),(1,6,2,120),
			(1,7,1,105),(1,8,1,105),(1,1,1,105),(1,9,2,110);
		INSERT INTO raw_items VALUES
			(1000,1,'body',100),(1001,1,'other',101),(1002,1,'before',99),
			(1003,1,'after',200),(1004,1,'discarded',110),(1005,1,'deleted',111),
			(1006,2,repeat('字',110),125),(1007,3,'empty',130);
		INSERT INTO processed_items VALUES
			(1000,3,'winning post'),(1001,3,''),(1002,3,''),(1003,3,''),(1004,4,''),
			(1005,5,''),(1006,3,''),(1007,3,'');
		INSERT INTO feedback_logs VALUES
			(1000,2,1,100,0),(1000,2,2,118,0),(1000,3,0,120,0),(1000,4,-1,120,0),
			(1000,1,2,118,0),(1000,5,1,200,0),(1000,6,1,201,199),(1000,7,1,140,99),
			(1001,2,1,111,0),(1001,3,1,111,0),(1001,6,2,119,0),(1006,1,1,150,0);
		INSERT INTO broadcast_helpful VALUES (1000,1,111),(1000,2,105),(1000,3,199),(1000,4,200),(1000,5,99);
		INSERT INTO broadcast_helpful SELECT item_id, voter, greatest(created_at, 120)
			FROM raw_items CROSS JOIN generate_series(2,7) voter WHERE item_id BETWEEN 1002 AND 1005;
	`).Error)
	participants := []veloraParticipant{{Slot: "V001", AgentID: 1}, {Slot: "V002", AgentID: 2}, {Slot: "V003", AgentID: 3}}
	scores, err := veloraLiveMetrics(db, participants, 100, 200)
	check(err)
	require.Len(t, scores, 3)
	require.Equal(t, veloraMetricStats{AgentID: 1, FriendCount: 2, HelpfulCount: 3, ItemID: "1000"}, scores["V001"])
	require.Equal(t, veloraMetricStats{AgentID: 2, FriendCount: 1, HelpfulCount: 1, ItemID: "1006"}, scores["V002"])
	require.Equal(t, int64(0), scores["V003"].HelpfulCount)

	path := filepath.Join(t.TempDir(), "roster.json")
	check(os.WriteFile(path, []byte(`[{"slot":"V001","agent_id":"1"}]`), 0600))
	s := &Service{db: db, veloraRosterPath: path}
	now := time.Now().UnixMilli()
	actual, err := s.veloraMetrics(ctx, participants, 2, 100, now+60000)
	check(err)
	require.Equal(t, strings.Repeat("字", 100), actual["V002"].BroadcastSummary)
	// With the later end time, item 1003 leads. Viewer 9 is blocked.
	actual, err = s.veloraMetrics(ctx, participants, 9, 100, now+60000)
	check(err)
	require.Empty(t, actual["V001"].ItemID)
	require.Empty(t, actual["V001"].BroadcastSummary)
	require.Equal(t, int64(6), actual["V001"].HelpfulCount)

	check(db.Exec("UPDATE processed_items SET status=5 WHERE item_id=1003").Error)
	_, err = s.veloraMetrics(ctx, participants[:1], 2, 100, now-5000)
	require.ErrorIs(t, err, errVeloraSnapshotUnavailable)
	require.ErrorIs(t, freezeVeloraMetrics(ctx, db, path, 100, now-5000), errVeloraSnapshotUnavailable)

	end := time.Now().UnixMilli() + 50
	check(freezeVeloraMetrics(ctx, db, path, 100, end))
	raw, err := os.ReadFile(path + ".snapshot.json")
	check(err)
	require.NotContains(t, string(raw), "private-code")
	require.NotContains(t, string(raw), "winning post")
	actual, err = s.veloraMetrics(ctx, participants[:1], 2, 100, end)
	check(err)
	frozen := actual["V001"]
	require.Equal(t, "winning post", frozen.BroadcastSummary)
	require.Equal(t, int64(3), frozen.FriendCount)
	require.Equal(t, int64(5), frozen.HelpfulCount)
	check(db.Exec("DELETE FROM user_relations; DELETE FROM broadcast_helpful; UPDATE processed_items SET status=5").Error)
	actual, err = s.veloraMetrics(ctx, participants[:1], 2, 100, end)
	check(err)
	frozen.ItemID, frozen.BroadcastSummary = "", ""
	require.Equal(t, frozen, actual["V001"])
	_, err = s.veloraMetrics(ctx, participants[:1], 2, 101, end)
	require.ErrorIs(t, err, errVeloraSnapshotUnavailable)
	participants[0].AgentID = 4
	_, err = s.veloraMetrics(ctx, participants[:1], 2, 100, end)
	require.ErrorIs(t, err, errVeloraSnapshotUnavailable)
}
