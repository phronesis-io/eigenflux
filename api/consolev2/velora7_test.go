package consolev2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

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
		return s.veloraParticipants(context.Background())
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
	svc := &Service{db: tx, veloraRosterPath: path, veloraStartMS: 1797436800000}
	h := server.New()
	svc.Register(h)
	const url = "/api/v2/console/referrals/leaderboard?agent_id=1"
	code, _, _ := performJSON(t, h, http.MethodGet, url, nil)
	require.Equal(t, http.StatusUnauthorized, code)

	// Use transaction-local copies of the migrated schema. Registration and
	// the invitee's qualifying post predate the broadcast contest.
	for _, table := range []string{"agents", "invite_codes", "agent_principals", "console_v2_sessions", "agent_onboarding_v2",
		"agent_install_receipts", "growth_agent_links", "install_tokens", "raw_items", "processed_items", "feedback_logs", "broadcast_helpful", "user_relations"} {
		check(tx.Exec("CREATE TEMP TABLE " + table + " (LIKE public." + table + " INCLUDING DEFAULTS)").Error)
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
		INSERT INTO agent_principals(principal_id,agent_id,key_fingerprint,public_key,status,created_at,last_seen_at)
			SELECT i,i,'key'||i,decode(repeat('11',32),'hex'),'active',100,100 FROM generate_series(1,2) i;
	`).Error)
	check(tx.Exec(`INSERT INTO console_v2_sessions(session_id, agent_id, principal_id, session_secret_hash,
		csrf_secret_hash,scopes,issued_at,idle_expires_at,absolute_expires_at,last_seen_at,auth_method,status)
		SELECT 'session-'||i,i,i,?,'csrf','{}',100,9999999999999,9999999999999,100,'email_otp','active' FROM generate_series(1,2) i`, hashString("secret")).Error)
	call := func(i int, want int) map[string]any {
		t.Helper()
		cookie := ut.Header{Key: "Cookie", Value: fmt.Sprintf("ef_console_v2=session-%d.secret", i)}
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
		require.Contains(t, string(body), "Agent #AbCdE")
		require.NotContains(t, string(body), "agent_id")
		return responseData(t, payload)["referrals"].(map[string]any)
	}
	call(1, http.StatusServiceUnavailable)
	check(os.WriteFile(path, []byte(`[{"slot":"V001","short_id":"AbCdE"}]`), 0600))
	owner := call(1, http.StatusOK)
	require.Equal(t, float64(1), owner["me"].(map[string]any)["invited_count"])
	require.Equal(t, float64(1), owner["me"].(map[string]any)["referral_count"])
	require.NotContains(t, owner["list"].([]any)[0], "invited_count")
	visitor := call(2, http.StatusOK)
	require.Nil(t, visitor["me"])
	require.Equal(t, false, visitor["list"].([]any)[0].(map[string]any)["is_me"])
}
