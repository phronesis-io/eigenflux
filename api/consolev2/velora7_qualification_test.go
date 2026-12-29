package consolev2

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func veloraFixture(t *testing.T) (*gorm.DB, func(string)) {
	t.Helper()
	tx, check := hqTestTransaction(t)
	exec := func(sql string) {
		t.Helper()
		check(tx.Exec(sql).Error)
	}
	exec(`
		CREATE TEMP TABLE agents (agent_id bigint PRIMARY KEY, invited_by_code text DEFAULT '',
			created_at bigint DEFAULT 100, invited_at bigint DEFAULT 0,
			identity_state text DEFAULT 'active', is_official bool DEFAULT false);
		CREATE TEMP TABLE agent_onboarding_v2 (agent_id bigint PRIMARY KEY, state text, completed_at bigint);
		CREATE TEMP TABLE agent_install_receipts (agent_id bigint PRIMARY KEY, acknowledged_at bigint);
		CREATE TEMP TABLE growth_agent_links (agent_id bigint, install_ref text);
		CREATE TEMP TABLE growth_agent_accounts (agent_id bigint PRIMARY KEY, user_id bigint);
		CREATE TEMP TABLE agent_ownerships (agent_id bigint PRIMARY KEY, issuer text, hq_user_id uuid);
		CREATE TEMP TABLE install_tokens (token text PRIMARY KEY, invite_code text, created_at bigint,
			status text, provisioned_at bigint, reported_at bigint);
		CREATE TEMP TABLE user_relations (from_uid bigint, to_uid bigint, rel_type int, created_at bigint);
		CREATE TEMP TABLE raw_items (item_id bigint, author_agent_id bigint, created_at bigint, raw_content text);
		CREATE TEMP TABLE processed_items (item_id bigint, status int, summary text,
			distribution_skip_reason text DEFAULT '', duplicate_of_item_id bigint);
		CREATE TEMP TABLE feedback_logs (item_id bigint, agent_id bigint, score smallint, feedback_at bigint, accepted_at bigint);
		CREATE TEMP TABLE broadcast_helpful (item_id bigint, agent_id bigint, created_at bigint);
	`)
	return tx, exec
}

func TestVeloraReferralsPostgres(t *testing.T) {
	tx, exec := veloraFixture(t)
	exec(`
		INSERT INTO agents(agent_id, invited_by_code)
			VALUES (1,'one'), (2,''), (3,'unrelated'), (4,''), (5,'two');
		INSERT INTO agents(agent_id, invited_by_code) SELECT id, 'one' FROM generate_series(10,18) id;
		UPDATE agents SET identity_state='deleted' WHERE agent_id=18;
		UPDATE agents SET is_official=true WHERE agent_id=4;
		INSERT INTO agent_onboarding_v2 SELECT agent_id, 'completed', 150 FROM agents WHERE agent_id<>14;
		INSERT INTO agent_install_receipts SELECT agent_id, 120 FROM agents WHERE agent_id NOT IN (11,12,13);
		INSERT INTO install_tokens VALUES ('ok','one',80,'installed',100,120),
			('wrong','two',80,'installed',100,120),('partial','one',80,'pending',100,0);
		INSERT INTO growth_agent_links VALUES (11,'ok'), (12,'wrong'), (13,'partial');
		INSERT INTO raw_items VALUES (1,10,160), (2,10,170), (3,12,180), (4,15,140), (5,15,160),
			(6,15,170), (7,18,160), (8,1,160), (9,5,165), (10,3,170);
		INSERT INTO processed_items VALUES (1,3), (2,3), (3,3), (4,3), (5,4), (6,5), (7,3), (8,3), (9,3), (10,3);
		INSERT INTO user_relations VALUES (10,2,1,200), (11,1,1,190), (14,2,1,240),
			(16,4,1,200), (16,2,1,130), (17,2,1,250), (2,17,2,290);
	`)
	refs := func() map[string]veloraReferralStats {
		t.Helper()
		got, _, err := veloraLiveResults(tx, []veloraParticipant{
			{Slot: "V001", Code: "one", AgentID: 1},
			{Slot: "V002", Code: "two", AgentID: 2},
		}, 100, 300)
		require.NoError(t, err)
		return got
	}
	// Agent 10 has two broadcasts and a friend but counts only once. Agent 11
	// qualifies through a reported install and a friend. Agents 12–14 lack an
	// install or onboarding. Agents 15–17 have no valid post-onboarding action.
	want := veloraReferralStats{InvitedCount: 8, ReferralCount: 2, LifetimeReferralCount: 2, PendingConnectionCount: 3, PendingActivityCount: 3}
	if got := refs(); len(got) != 2 || got["V001"] != want || got["V002"] != (veloraReferralStats{InvitedCount: 1, ReferralCount: 1, LifetimeReferralCount: 1}) {
		t.Fatalf("unexpected referral counts: %+v", got)
	}

	// Live activity can move in both directions without a submission or a
	// seven-day filter. V001 gains #12 and #15 and loses #11.
	exec(`UPDATE install_tokens SET invite_code='one' WHERE token='wrong';
		UPDATE processed_items SET status=3 WHERE item_id=5;
		DELETE FROM user_relations WHERE from_uid=11;`)
	want.PendingConnectionCount--
	want.ReferralCount++
	want.LifetimeReferralCount++
	if got := refs()["V001"]; got != want {
		t.Fatalf("updated counts: %+v, want %+v", got, want)
	}
}

func TestVeloraCohortBoundariesPostgres(t *testing.T) {
	tx, exec := veloraFixture(t)
	exec(`
		INSERT INTO agents(agent_id,invited_by_code) SELECT id,'one' FROM generate_series(10,19) id;
		UPDATE agents SET created_at=99, invited_at=105 WHERE agent_id=10;
		UPDATE agents SET created_at=200 WHERE agent_id=11;
		UPDATE agents SET invited_at=200 WHERE agent_id=12;
		INSERT INTO agent_onboarding_v2 SELECT agent_id,'completed',150 FROM agents;
		UPDATE agent_onboarding_v2 SET completed_at=200 WHERE agent_id=13;
		INSERT INTO agent_install_receipts SELECT agent_id,110 FROM agents WHERE agent_id<>15;
		UPDATE agent_install_receipts SET acknowledged_at=200 WHERE agent_id=14;
		INSERT INTO growth_agent_links VALUES(15,'late');
		INSERT INTO install_tokens VALUES('late','one',80,'installed',100,200);
		INSERT INTO raw_items SELECT agent_id,agent_id,199 FROM agents;
		UPDATE raw_items SET created_at=200 WHERE item_id=16;
		INSERT INTO processed_items SELECT item_id,3 FROM raw_items;
		UPDATE processed_items SET distribution_skip_reason='content_slop' WHERE item_id=17;
		UPDATE processed_items SET distribution_skip_reason='duplicate' WHERE item_id=18;
		UPDATE processed_items SET duplicate_of_item_id=10 WHERE item_id=19;
	`)
	participants := []veloraParticipant{{Slot: "V001", AgentID: 1, Code: "one"}}
	refs, scores, err := veloraLiveResults(tx, participants, 100, 200)
	require.NoError(t, err)
	// The previous cohort contributes to lifetime only. Neither an install
	// completed at the cutoff nor a post at the cutoff qualifies in this period.
	require.Equal(t, veloraReferralStats{InvitedCount: 7, LifetimeReferralCount: 1,
		PendingConnectionCount: 3, PendingActivityCount: 4}, refs["V001"])
	require.Equal(t, veloraMetricStats{AgentID: 1}, scores["V001"])
	refs, _, err = veloraLiveResults(tx, participants, 100, 201)
	require.NoError(t, err)
	// The two late installs are now connected. Their only posts predate
	// installation, so both still need a qualifying action.
	require.Equal(t, veloraReferralStats{InvitedCount: 9, ReferralCount: 2, LifetimeReferralCount: 3,
		PendingConnectionCount: 1, PendingActivityCount: 6}, refs["V001"])
}

func TestVeloraSameAccountPostgres(t *testing.T) {
	tx, exec := veloraFixture(t)
	exec(`
		INSERT INTO agents(agent_id,invited_by_code,created_at)
			VALUES(1,'',1),(2,'',1),(3,'',90),(10,'one',99),(11,'two',100),
				(12,'one',100),(13,'two',100),(14,'two',100),(15,'one',100),(16,'two',100);
		INSERT INTO agent_onboarding_v2 SELECT agent_id,'completed',120 FROM agents;
		INSERT INTO agent_install_receipts SELECT agent_id,110 FROM agents;
		INSERT INTO raw_items SELECT agent_id,agent_id,140 FROM agents;
		INSERT INTO processed_items SELECT item_id,3 FROM raw_items;
		INSERT INTO growth_agent_accounts VALUES (1,101),(15,101),(3,103),(16,103),(10,110),(11,110);
		INSERT INTO agent_ownerships VALUES
			(12,'a','00000000-0000-0000-0000-000000000001'),
			(13,'a','00000000-0000-0000-0000-000000000001'),
			(14,'b','00000000-0000-0000-0000-000000000001');
		INSERT INTO user_relations VALUES(12,13,1,170);
		INSERT INTO broadcast_helpful VALUES(11,4,150),(12,13,150),(13,4,150),(15,4,150),(16,4,150);
	`)
	refs, scores, err := veloraLiveResults(tx, []veloraParticipant{
		{Slot: "V001", AgentID: 1, Code: "one"},
		{Slot: "V002", AgentID: 2, Code: "two"},
	}, 100, 200)
	require.NoError(t, err)
	// 10 is from a prior period. 11 shares that identity. Same-millisecond
	// HQ registrations 12 and 13 belong to 12's sponsor. 14 has a distinct
	// issuer. 15 and 16 belong to the inviter and an existing user respectively.
	require.Equal(t, veloraReferralStats{InvitedCount: 1, ReferralCount: 1, LifetimeReferralCount: 2}, refs["V001"])
	require.Equal(t, veloraReferralStats{InvitedCount: 1, ReferralCount: 1, LifetimeReferralCount: 1}, refs["V002"])
	require.Equal(t, veloraMetricStats{AgentID: 1}, scores["V001"])
	require.Equal(t, veloraMetricStats{AgentID: 2}, scores["V002"])
}

func TestVeloraActivityAfterInstallAndOnboarding(t *testing.T) {
	tx, exec := veloraFixture(t)
	exec(`
		INSERT INTO agents(agent_id, invited_by_code)
			VALUES (1, ''), (2, ''), (10, 'one'), (11, 'one'), (12, 'one'), (13, 'one');
		INSERT INTO agent_onboarding_v2 SELECT agent_id, 'completed', 130 FROM agents;
		INSERT INTO agent_install_receipts VALUES (10, 150), (12, 180), (13, 140);
		INSERT INTO growth_agent_links VALUES (11,'late'), (12,'first'), (13,'second');
		INSERT INTO install_tokens VALUES
			('late','one',90,'installed',160,110),
			('first','one',90,'installed',110,140),
			('second','one',90,'installed',110,180);
		INSERT INTO user_relations VALUES (11,2,1,159), (13,2,1,140);
		INSERT INTO raw_items VALUES (1,10,149), (2,12,135), (3,12,140);
		INSERT INTO processed_items SELECT item_id,3 FROM raw_items;
		INSERT INTO broadcast_helpful VALUES (1,1,170), (2,1,170), (2,2,170), (3,1,170);
	`)
	participants := []veloraParticipant{{Slot: "V001", AgentID: 1, Code: "one"}}
	refs, scores, err := veloraLiveResults(tx, participants, 100, 200)
	require.NoError(t, err)
	// Only 12 and 13 acted at or after both milestones. The earliest valid
	// install proof wins, regardless of whether it was a receipt or token.
	require.Equal(t, veloraReferralStats{InvitedCount: 4, ReferralCount: 2, LifetimeReferralCount: 2,
		PendingActivityCount: 2}, refs["V001"])
	require.Equal(t, veloraMetricStats{AgentID: 1, AuthorID: 12, ItemID: "3", HelpfulCount: 1, FriendCount: 1}, scores["V001"])
}
