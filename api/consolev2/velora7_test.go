package consolev2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"eigenflux_server/pkg/config"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/stretchr/testify/require"
)

func TestVeloraRankingTiesAndPersonalRow(t *testing.T) {
	var participants []veloraParticipant
	scores := map[string]int64{}
	for i := 23; i > 0; i-- {
		slot := fmt.Sprintf("V%03d", i)
		participants = append(participants, veloraParticipant{Slot: slot, AgentID: int64(i), AgentName: slot})
		scores[slot] = int64(23 - i)
	}
	scores["V002"] = scores["V001"]
	scores["V021"] = scores["V020"]
	board := func(viewer int64) veloraBoard {
		return veloraRanking(participants, viewer, func(slot string) int64 {
			return scores[slot]
		}, func(entry veloraStanding, _ bool) any { return entry })
	}
	for viewer, expectedRank := range map[int64]int{1: 1, 2: 1, 3: 3, 20: 20, 21: 20, 22: 22, 23: 0} {
		b := board(viewer)
		require.Len(t, b.List, 20)
		for i, row := range b.List {
			entry := row.(veloraStanding)
			require.Equal(t, fmt.Sprintf("V%03d", i+1), entry.Slot)
			require.Equal(t, viewer == int64(i+1), entry.IsMe)
		}
		me := b.Me.(veloraStanding)
		require.Equal(t, expectedRank, me.Rank)
		require.True(t, me.IsMe)
	}
	require.Nil(t, board(99).Me)
	clear(scores)
	require.Empty(t, board(1).List)
	require.Zero(t, board(1).Me.(veloraStanding).Rank)
}

func TestVeloraRosterPostgres(t *testing.T) {
	tx, check := hqTestTransaction(t)
	check(tx.Exec(`
		CREATE TEMP TABLE agents(agent_id bigint PRIMARY KEY, short_id text, agent_name text, agent_name_en text, identity_state text);
		CREATE TEMP TABLE invite_codes(kind text, name text, code text);
		INSERT INTO agents VALUES (1,'AbXyZ','One','','active'), (2,'abxyz','Two','','active'),
			(3,'GhIjK','Gone','','deleted'), (4,'XXXXX','Not enrolled','','active');
		INSERT INTO invite_codes SELECT 'channel','bilibili_student_'||lpad(i::text,3,'0'),'code'||i FROM generate_series(1,5) i;
	`).Error)
	s := &Service{db: tx, veloraRosterPath: filepath.Join(t.TempDir(), "roster.json")}
	load := func(data string) ([]veloraParticipant, error) {
		check(os.WriteFile(s.veloraRosterPath, []byte(data), 0600))
		return veloraParticipants(tx, s.veloraRosterPath)
	}
	p, err := load(`[{"slot":"V001","short_id":"AbXyZ"},{"slot":"V002","agent_id":"2"},{"slot":"V003","agent_id":"3"},{"slot":"V004","short_id":"AbxyZ"}]`)
	check(err)
	require.Len(t, p, 2)
	require.Equal(t, "code1", p[0].Code)
	require.Equal(t, int64(1), p[0].AgentID)
	require.Equal(t, int64(2), p[1].AgentID)
	p, err = load(`[{"slot":"V004","short_id":"abxyz"}]`)
	check(err)
	require.Len(t, p, 1)
	require.Equal(t, int64(2), p[0].AgentID)
	require.Equal(t, "V004", p[0].Slot)
	for _, bad := range []string{
		`[]`, `[{"slot":"V000","agent_id":"1"}]`, `[{"slot":"V201","agent_id":"1"}]`,
		`[{"slot":"V001","short_id":"TooLng"}]`,
		`[{"slot":"V001","agent_id":"1"},{"slot":"V001","agent_id":"2"}]`,
		`[{"slot":"V001","short_id":"AbXyZ"},{"slot":"V002","agent_id":"1"}]`,
	} {
		_, err := load(bad)
		require.Error(t, err)
	}
}

func TestVeloraLeaderboardSessionPostgres(t *testing.T) {
	tx, check := hqTestTransaction(t)
	path := filepath.Join(t.TempDir(), "roster.json")
	now := time.Now().UnixMilli()
	svc := &Service{db: tx, veloraRosterPath: path, veloraPeriods: []veloraPeriod{{Number: 1, StartMS: 100, EndMS: now + 60000}}}
	h := server.New()
	svc.Register(h)
	const base = "/api/v2/console/referrals/leaderboard?agent_id=1"
	url := base
	code, _, _ := performJSON(t, h, http.MethodGet, url, nil)
	require.Equal(t, http.StatusUnauthorized, code)

	// Use transaction-local copies of the migrated schema. Exercise the real
	// auth middleware and campaign SQL without mutating the development roster.
	for _, table := range []string{"agents", "invite_codes", "agent_principals", "console_v2_sessions", "agent_onboarding_v2",
		"agent_install_receipts", "growth_agent_links", "install_tokens", "raw_items", "processed_items", "feedback_logs", "broadcast_helpful", "user_relations", "growth_agent_accounts", "agent_ownerships", "velora7_snapshots"} {
		check(tx.Exec("CREATE TEMP TABLE " + table + " (LIKE public." + table + " INCLUDING DEFAULTS INCLUDING INDEXES)").Error)
	}
	check(tx.Exec(`
		INSERT INTO agents(agent_id,email,agent_name,short_id,created_at,updated_at,invited_by_code)
		VALUES(1,'one@test.invalid','One','AbCdE',100,100,''),(2,'two@test.invalid','Two','FgHiJ',100,100,''),
		      (3,'three@test.invalid','Three','KlMnO',100,100,'private-code');
		UPDATE agents SET agent_name=email, agent_name_en='Alias <owner@test.invalid>' WHERE agent_id=1;
		INSERT INTO invite_codes(kind,name,code,created_at) VALUES ('channel','bilibili_student_001','private-code',50);
		INSERT INTO agent_install_receipts(agent_id,receipt_supported,acknowledged_at) VALUES (3,true,110);
		INSERT INTO agent_onboarding_v2(agent_id,state,active_context_revision,completed_at,created_at,updated_at)
			VALUES(3,'completed',1,120,120,120);
		INSERT INTO raw_items(item_id,author_agent_id,raw_content,created_at) VALUES (41,3,'old post',130);
		INSERT INTO processed_items(item_id,status,updated_at) VALUES (41,3,130);
		INSERT INTO broadcast_helpful(item_id,agent_id,created_at) VALUES (41,2,160);
        INSERT INTO user_relations(from_uid,to_uid,rel_type,created_at) VALUES(3,2,1,150);
        INSERT INTO agent_principals(principal_id,agent_id,key_fingerprint,public_key,status,created_at,last_seen_at)
			SELECT i,i,'key'||i,decode(repeat('11',32),'hex'),'active',100,100 FROM generate_series(1,2) i;
	`).Error)
	check(tx.Exec(`INSERT INTO console_v2_sessions(session_id, agent_id, principal_id, session_secret_hash,
		csrf_secret_hash,scopes,issued_at,idle_expires_at,absolute_expires_at,last_seen_at,auth_method,status)
		SELECT 'session-'||i,i,i,CASE WHEN i=1 THEN ? ELSE ? END,'csrf','{}',100,9999999999999,9999999999999,100,'email_otp','active' FROM generate_series(1,2) i`, hashString("secret1"), hashString("secret2")).Error)
	call := func(i int, want int) map[string]any {
		t.Helper()
		cookie := ut.Header{Key: "Cookie", Value: fmt.Sprintf("ef_console_v2=session-%d.secret%d", i, i)}
		code, payload, _ := performJSON(t, h, http.MethodGet, url, nil, cookie)
		require.Equal(t, want, code, payload)
		if want != http.StatusOK {
			return nil
		}
		body, err := json.Marshal(payload)
		check(err)
		require.NotContains(t, string(body), "private-code")
		require.NotContains(t, string(body), "@test.invalid")
		require.NotContains(t, string(body), "KlMnO")
		require.NotContains(t, string(body), "FgHiJ")
		require.NotContains(t, string(body), "author_id")
		require.NotContains(t, string(body), "agent_id")
		return responseData(t, payload)
	}
	call(1, http.StatusServiceUnavailable)
	check(os.WriteFile(path, []byte(`[{"slot":"V001","short_id":"AbCdE"}]`), 0600))
	board := call(1, http.StatusOK)
	require.Equal(t, "1", board["period_id"])
	require.Equal(t, "active", board["periods"].([]any)[0].(map[string]any)["status"])
	owner := board["referrals"].(map[string]any)
	require.Equal(t, "Agent #AbCdE", owner["me"].(map[string]any)["display_name"])
	require.Equal(t, float64(1), owner["me"].(map[string]any)["lifetime_referral_count"])
	require.NotContains(t, owner["list"].([]any)[0], "lifetime_referral_count")
	require.Equal(t, float64(1), owner["me"].(map[string]any)["invited_count"])
	require.Equal(t, float64(1), owner["me"].(map[string]any)["referral_count"])
	require.NotContains(t, owner["list"].([]any)[0], "invited_count")
	visitor := call(2, http.StatusOK)["referrals"].(map[string]any)
	require.Nil(t, visitor["me"])
	require.Equal(t, false, visitor["list"].([]any)[0].(map[string]any)["is_me"])
	// Publish the first period and query it after unfriend, undo, roster
	// replacement and the start of a new round.
	ctx := context.Background()
	end := time.Now().UnixMilli() + 80
	p := veloraPeriod{Number: 1, StartMS: 100, EndMS: end}
	svc.veloraPeriods = []veloraPeriod{p}
	svc.RunVeloraClosures(ctx)
	var raw string
	check(tx.Raw("SELECT results::text FROM velora7_snapshots WHERE period_number=1").Row().Scan(&raw))
	for _, value := range []string{"old post", "private-code", "AbCdE", "@test.invalid"} {
		require.NotContains(t, raw, value)
	}
	check(tx.Exec("DELETE FROM user_relations; DELETE FROM broadcast_helpful").Error)
	svc.veloraPeriods = []veloraPeriod{{Number: 2, StartMS: end, EndMS: end + 60000}, {Number: 3, StartMS: end + 60000, EndMS: end + 120000}}
	second := call(1, http.StatusOK)
	require.Equal(t, "2", second["period_id"])
	require.Len(t, second["periods"], 2)
	secondMe := second["referrals"].(map[string]any)["me"].(map[string]any)
	require.Zero(t, secondMe["referral_count"])
	require.Equal(t, float64(1), secondMe["lifetime_referral_count"])
	// No historical access relies on a live file, including an unmapped viewer.
	svc.veloraRosterPath = path + ".missing"
	url = base + "&period_id=1"
	past := call(1, http.StatusOK)
	require.Equal(t, "closed", past["periods"].([]any)[1].(map[string]any)["status"])
	require.Equal(t, float64(end-1), past["as_of_ms"])
	for _, key := range []string{"referrals", "friends", "broadcasts"} {
		require.Equal(t, board[key], past[key])
		require.Nil(t, call(2, http.StatusOK)[key].(map[string]any)["me"])
	}
	check(tx.Exec("UPDATE processed_items SET status=5 WHERE item_id=41").Error)
	hidden := call(1, http.StatusOK)["broadcasts"].(map[string]any)["me"].(map[string]any)
	require.Empty(t, hidden["broadcast_summary"])
	require.Empty(t, hidden["item_id"])
	require.Equal(t, float64(1), hidden["helpful_count"])
	for _, id := range []string{"0", "3", "7", "../roster", "01"} {
		url = base + "&period_id=" + id
		call(1, http.StatusNotFound)
	}
	// A missed cutoff is explicit. Never derive history from current relations.
	svc.veloraPeriods = []veloraPeriod{{Number: 2, StartMS: end, EndMS: end + 1}}
	url = base
	pending := call(1, http.StatusOK)
	require.Equal(t, "pending", pending["periods"].([]any)[0].(map[string]any)["status"])
	for _, key := range []string{"referrals", "friends", "broadcasts"} {
		require.Equal(t, true, pending[key].(map[string]any)["unavailable"])
	}
	require.ErrorIs(t, svc.freezeVelora(ctx, veloraPeriod{Number: 2, StartMS: 100, EndMS: now - 2000}), errVeloraSnapshotUnavailable)
}

func TestVeloraSchedule(t *testing.T) {
	cfg := &config.Config{}
	periods, err := veloraSchedule(cfg)
	require.NoError(t, err)
	require.Equal(t, []veloraPeriod{{Number: 1, StartMS: 1797868800000, EndMS: 1800633600000}}, periods)
	cfg.Velora7Periods = `[{"number":2,"start":"2027-01-23","end":"2027-01-23"}]`
	periods, err = veloraSchedule(cfg)
	require.NoError(t, err)
	require.Len(t, periods, 2)
	require.Equal(t, periods[0].EndMS, periods[1].StartMS)
	require.Equal(t, int64(86400000), periods[1].EndMS-periods[1].StartMS)
	for _, bad := range []string{"bad", "null", `[{"number":2,"start":"2027-01-22","end":"2027-02-22"}]`,
		`[{"number":1,"start":"2027-01-23","end":"2027-02-22"}]`,
		`[{"number":2,"start":"2027-01-23","end":"2027-02-29"}]`,
		`[{"number":2,"start":"2027-03-01","end":"2027-02-22"}]`} {
		cfg.Velora7Periods = bad
		_, err := veloraSchedule(cfg)
		require.Error(t, err)
	}
}

// Verify two completed rounds with independent rosters. The gateway no
// longer has either configuration and the first ambassador has retired.
func TestVeloraHistoricalPersonalRowsPostgres(t *testing.T) {
	db, check := hqTestTransaction(t)
	check(db.Exec(`
        CREATE TEMP TABLE velora7_snapshots (LIKE public.velora7_snapshots INCLUDING ALL);
        CREATE TEMP TABLE agents (agent_id BIGINT PRIMARY KEY, short_id TEXT, agent_name TEXT, agent_name_en TEXT, identity_state TEXT);
        INSERT INTO agents VALUES(1,'AbCde','Removed','','retired'),(99,'FgHiJ','New','','active');
    `).Error)
	for n := 1; n <= 2; n++ {
		r := veloraResults{Referrals: map[string]veloraReferralStats{}, Metrics: map[string]veloraMetricStats{}}
		for i := 1; i <= 25; i++ {
			id := int64(i)
			if n == 2 && i == 1 {
				id = 99
			}
			slot := fmt.Sprintf("V%03d", i)
			score := int64(25 - i)
			if n == 2 {
				score = int64(i - 1)
			}
			r.Referrals[slot] = veloraReferralStats{ReferralCount: score, InvitedCount: score, LifetimeReferralCount: score}
			r.Metrics[slot] = veloraMetricStats{AgentID: id, FriendCount: score}
		}
		bytes, err := json.Marshal(r)
		check(err)
		check(db.Exec("INSERT INTO velora7_snapshots VALUES (?,?,?,?,?::jsonb)", n, 100*n, 100*(n+1), 100*(n+1), string(bytes)).Error)
	}
	schedule := []veloraPeriod{{Number: 3, StartMS: 300, EndMS: 400}}
	check(checkVeloraSchedule(db, schedule))
	require.Error(t, checkVeloraSchedule(db, []veloraPeriod{{Number: 2, StartMS: 300, EndMS: 400}}))
	periods, err := veloraAvailable(db, schedule, 300)
	check(err)
	require.Len(t, periods, 3)
	require.Equal(t, "active", periods[0].Status)
	require.Equal(t, "2", periods[1].ID)
	require.Equal(t, "1", periods[2].ID)
	for _, i := range []int{2, 1, 2} {
		participants, res, err := veloraHistory(db, periods[i])
		check(err)
		require.Len(t, participants, 25)
		board := func(id int64) veloraBoard { return veloraBoards(participants, id, res)["friends"].(veloraBoard) }
		require.Len(t, board(24).List, 20)
		if i == 2 {
			require.Nil(t, board(99).Me)
			require.NotContains(t, fmt.Sprint(board(24).List), "Removed")
			require.Contains(t, fmt.Sprint(board(24).Me), "V024")
			b, err := json.Marshal(board(24).Me)
			check(err)
			require.JSONEq(t, `{"rank":24,"slot":"V024","short_id":"","display_name":"Agent","display_name_en":"","is_me":true,"friend_count":1}`, string(b))
		} else {
			require.Nil(t, board(1).Me)
			require.Contains(t, fmt.Sprint(board(99).Me), "New")
			require.NotNil(t, board(99).Me)
		}
	}
}

func TestVeloraPublishedPeriodsAtBeijingMidnight(t *testing.T) {
	db, check := hqTestTransaction(t)
	check(db.Exec("CREATE TEMP TABLE velora7_snapshots (LIKE public.velora7_snapshots INCLUDING ALL)").Error)
	periods, err := veloraSchedule(&config.Config{Velora7Periods: `[{"number":2,"start":"2027-02-01","end":"2027-02-20"}]`})
	check(err)
	p1, p2 := periods[0], periods[1]
	check(db.Exec(`INSERT INTO velora7_snapshots (period_number,start_ms,end_ms,taken_ms,results)
		VALUES (1,?,?,?,'{"archived":true}')`, p1.StartMS, p1.EndMS, p1.EndMS).Error)

	for _, tc := range []struct {
		now             int64
		count           int
		current, status string
	}{
		{p1.StartMS - 1, 0, "", ""},
		{p1.StartMS, 1, "1", "active"},
		{p1.EndMS - 1, 1, "1", "active"},
		{p1.EndMS, 1, "1", "closed"},
		{p2.StartMS - 1, 1, "1", "closed"},
		{p2.StartMS, 2, "2", "active"},
		{p2.EndMS - 1, 2, "2", "active"},
		{p2.EndMS, 2, "2", "pending"},
	} {
		got, err := veloraAvailable(db, periods, tc.now)
		require.NoError(t, err)
		require.Len(t, got, tc.count)
		if tc.count > 0 {
			require.Equal(t, tc.current, got[0].ID)
			require.Equal(t, tc.status, got[0].Status)
		}
		if tc.count == 2 {
			require.Equal(t, "1", got[1].ID)
			require.Equal(t, "closed", got[1].Status)
		}
	}
}
