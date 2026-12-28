package consolev2

import (
	"context"
	"testing"
)

func TestVeloraReferralsPostgres(t *testing.T) {
	tx, check := hqTestTransaction(t)
	exec := func(sql string) {
		t.Helper()
		check(tx.Exec(sql).Error)
	}
	exec(`
		CREATE TEMP TABLE agents (agent_id bigint PRIMARY KEY, invited_by_code text,
			created_at bigint DEFAULT 100, identity_state text DEFAULT 'active', is_official bool DEFAULT false);
		CREATE TEMP TABLE agent_onboarding_v2 (agent_id bigint PRIMARY KEY, state text, completed_at bigint);
		CREATE TEMP TABLE agent_install_receipts (agent_id bigint PRIMARY KEY, acknowledged_at bigint);
		CREATE TEMP TABLE growth_agent_links (agent_id bigint, install_ref text);
		CREATE TEMP TABLE install_tokens (token text PRIMARY KEY, invite_code text, created_at bigint,
			status text, provisioned_at bigint, reported_at bigint);
		CREATE TEMP TABLE user_relations (from_uid bigint, to_uid bigint, rel_type int, created_at bigint);
		CREATE TEMP TABLE raw_items (item_id bigint, author_agent_id bigint, created_at bigint);
		CREATE TEMP TABLE processed_items (item_id bigint, status int);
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
	s := Service{db: tx}
	refs := func() map[string]veloraReferralStats {
		t.Helper()
		got, err := s.veloraReferrals(context.Background(), []veloraParticipant{
			{Slot: "V001", Code: "one", AgentID: 1},
			{Slot: "V002", Code: "two", AgentID: 2},
		})
		check(err)
		return got
	}
	// Agent 10 has two broadcasts and a friend but counts only once. Agent 11
	// qualifies through a reported install and a friend. Agents 12–14 lack an
	// install or onboarding. Agents 15–17 have no valid post-onboarding action.
	want := veloraReferralStats{InvitedCount: 8, ReferralCount: 2, PendingConnectionCount: 3, PendingActivityCount: 3}
	if got := refs(); len(got) != 2 || got["V001"] != want || got["V002"] != (veloraReferralStats{InvitedCount: 1, ReferralCount: 1}) {
		t.Fatalf("unexpected referral counts: %+v", got)
	}

	// Live activity can move in both directions without a submission or a
	// seven-day filter. V001 gains #12 and #15 and loses #11.
	exec(`UPDATE install_tokens SET invite_code='one' WHERE token='wrong';
		UPDATE processed_items SET status=3 WHERE item_id=5;
		DELETE FROM user_relations WHERE from_uid=11;`)
	want.PendingConnectionCount--
	want.ReferralCount++
	if got := refs()["V001"]; got != want {
		t.Fatalf("updated counts: %+v, want %+v", got, want)
	}
}
