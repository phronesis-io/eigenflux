package consolev2

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPostgresVeloraMetrics(t *testing.T) {
	db, exec := veloraFixture(t)
	exec(`
		INSERT INTO agents (agent_id) SELECT generate_series(1,20);
		UPDATE agents SET invited_by_code='one' WHERE agent_id IN (1,3,4,5,6);
		UPDATE agents SET invited_by_code='two' WHERE agent_id=2;
		UPDATE agents SET created_at=99 WHERE agent_id=5;
		UPDATE agents SET is_official=true WHERE agent_id=7;
		UPDATE agents SET identity_state='retired' WHERE agent_id=8;
		INSERT INTO agent_onboarding_v2 SELECT agent_id,'completed',100 FROM agents;
		INSERT INTO agent_install_receipts SELECT agent_id,100 FROM agents WHERE agent_id<>6;
		INSERT INTO user_relations VALUES
			(1,2,1,100),(2,1,1,100),(1,3,1,199),(1,4,1,200),
			(1,5,1,105),(5,1,2,170),(1,6,1,105),(1,6,2,120),
			(1,7,1,105),(1,8,1,105),(1,1,1,105),(1,9,2,110),
			(4,1,1,120),(4,2,1,120),(4,3,1,120);
		INSERT INTO user_relations SELECT id,peer,1,130 FROM unnest(ARRAY[5,6,10]) id CROSS JOIN generate_series(11,17) peer;
		INSERT INTO raw_items VALUES
			(1000,1,100,'body'),(1001,1,101,'other'),(1002,1,99,'before'),
			(1003,1,200,'after'),(1004,1,110,'discarded'),(1005,1,111,'deleted'),
			(1006,2,125,repeat('字',110)),(1007,3,130,'third'),
			(1008,5,130,'prior invitee'),(1009,6,130,'no install'),(1010,10,130,'ambassador');
		INSERT INTO processed_items SELECT item_id,3 FROM raw_items;
		UPDATE processed_items SET summary='winning post' WHERE item_id=1000;
		UPDATE processed_items SET status=4 WHERE item_id=1004;
		UPDATE processed_items SET status=5 WHERE item_id=1005;
		INSERT INTO feedback_logs VALUES
			(1000,2,1,100,0),(1000,2,2,118,0),(1000,3,0,120,0),(1000,4,-1,120,0),
			(1000,1,2,118,0),(1000,5,1,200,0),(1000,6,1,201,199),(1000,7,1,140,99),
			(1001,2,1,111,0),(1001,3,1,111,0),(1001,6,2,119,0),(1006,1,1,150,0);
		INSERT INTO broadcast_helpful VALUES
			(1000,1,111),(1000,2,105),(1000,3,199),(1000,4,200),(1000,5,99),
			(1007,2,140),(1007,1,150);
		INSERT INTO broadcast_helpful SELECT item_id, voter, greatest(created_at, 120)
			FROM raw_items CROSS JOIN generate_series(11,17) voter
			WHERE item_id BETWEEN 1002 AND 1005 OR item_id>=1008;
	`)
	participants := []veloraParticipant{
		{Slot: "V001", AgentID: 10, Code: "one"},
		{Slot: "V002", AgentID: 11, Code: "two"},
		{Slot: "V003", AgentID: 12, Code: "three"},
	}
	refs, scores, err := veloraLiveResults(db, participants, 100, 200)
	require.NoError(t, err)
	require.Equal(t, veloraReferralStats{InvitedCount: 4, ReferralCount: 3,
		PendingConnectionCount: 1, LifetimeReferralCount: 4}, refs["V001"])
	require.Equal(t, veloraReferralStats{}, refs["V003"])
	// Agent 4 supplies the friend maximum. Agent 1's earliest post wins
	// a tie after excluding repeat votes, self-votes and out-of-window votes.
	require.Len(t, scores, 3)
	require.Equal(t, veloraMetricStats{AgentID: 10, AuthorID: 1, FriendCount: 3, HelpfulCount: 3, ItemID: "1000"}, scores["V001"])
	require.Equal(t, veloraMetricStats{AgentID: 11, AuthorID: 2, FriendCount: 1, HelpfulCount: 1, ItemID: "1006"}, scores["V002"])
	require.Equal(t, veloraMetricStats{AgentID: 12}, scores["V003"])

	require.NoError(t, veloraVisibleMetrics(db, scores, 2))
	require.Equal(t, "winning post", scores["V001"].BroadcastSummary)
	require.Equal(t, strings.Repeat("字", 100), scores["V002"].BroadcastSummary)
	// Agent 9 is blocked by the winning author, not the sponsor.
	require.NoError(t, veloraVisibleMetrics(db, scores, 9))
	require.Empty(t, scores["V001"].ItemID)
	require.Empty(t, scores["V001"].BroadcastSummary)
	require.Equal(t, int64(3), scores["V001"].HelpfulCount)
	exec(`UPDATE processed_items SET status=5 WHERE item_id=1006; DELETE FROM user_relations WHERE from_uid=4;`)
	require.NoError(t, veloraVisibleMetrics(db, scores, 2))
	require.Empty(t, scores["V002"].ItemID)
	require.Empty(t, scores["V002"].BroadcastSummary)
	require.Equal(t, int64(1), scores["V002"].HelpfulCount)
	_, live, err := veloraLiveResults(db, participants, 100, 200)
	require.NoError(t, err)
	require.Equal(t, int64(2), live["V001"].FriendCount)
}

func TestVeloraDecemberPostCanEarnJanuaryVotes(t *testing.T) {
	tx, exec := veloraFixture(t)
	// Beijing midnight on Dec 22, Jan 1 and Jan 23, respectively.
	const start, newYear, end int64 = 1797868800000, 1798732800000, 1800633600000
	exec(`
		INSERT INTO agents(agent_id,invited_by_code,created_at) VALUES (10,'one',1797868800000);
		INSERT INTO agent_onboarding_v2 VALUES (10,'completed',1797868800002);
		INSERT INTO agent_install_receipts VALUES (10,1797868800001);
		INSERT INTO raw_items VALUES (1,10,1798732799999),(2,10,1798732800000);
		INSERT INTO processed_items SELECT item_id,3 FROM raw_items;
		INSERT INTO feedback_logs VALUES (1,11,1,1798732799999,0),(1,12,2,1798732800001,1798732800000);
		INSERT INTO broadcast_helpful VALUES
			(1,12,1798732800002),(1,13,1800633599999),(1,14,1800633600000),
			(2,11,1798732800000),(2,12,1798732800000);
	`)
	participants := []veloraParticipant{{Slot: "V001", AgentID: 1, Code: "one"}}
	for _, tc := range []struct{ until, votes int64 }{{newYear, 1}, {newYear + 1, 2}, {end, 3}} {
		referrals, metrics, err := veloraLiveResults(tx, participants, start, tc.until)
		require.NoError(t, err)
		require.Equal(t, int64(1), referrals["V001"].ReferralCount)
		require.Equal(t, "1", metrics["V001"].ItemID)
		require.Equal(t, tc.votes, metrics["V001"].HelpfulCount)
	}
}
