package consolev2

import (
	"reflect"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/google/uuid"
)

func TestHQHarnessRequestBounds(t *testing.T) {
	s := &Service{hq: hqNetwork{secret: uuid.NewString(), issuer: "https://hq.example.test"}}
	h := server.New()
	h.POST("/internal/hq/network", s.hqNetwork)
	r := hqRequest{hqProof: hqProof{Issuer: s.hq.issuer, User: uuid.NewString(), Session: uuid.NewString()}, Action: "harnesses"}
	tooMany := make([]string, 51)
	for i := range tooMany {
		tooMany[i] = "42"
	}
	for _, ids := range [][]string{nil, {}, {"0"}, {"2", "-1"}, {"01"}, {"1.2"}, {"9223372036854775808"}, tooMany} {
		r.AgentIDs = ids
		status, _, _ := performJSON(t, h, "POST", "/internal/hq/network", r, ut.Header{Key: "Authorization", Value: "Bearer " + s.hq.secret})
		if status != 400 {
			t.Fatalf("accepted invalid IDs %v: %d", ids, status)
		}
	}
	status := ut.PerformRequest(h.Engine, "POST", "/internal/hq/network", nil).Result().StatusCode()
	if status != 404 {
		t.Fatalf("unauthenticated lookup: %d", status)
	}
	r.AgentIDs = []string{"42"}
	r.Issuer = "https://wrong.example.test"
	status, _, _ = performJSON(t, h, "POST", "/internal/hq/network", r, ut.Header{Key: "Authorization", Value: "Bearer " + s.hq.secret})
	if status != 400 {
		t.Fatalf("wrong issuer: %d", status)
	}
}

func TestPostgresHQHarnesses(t *testing.T) {
	tx, check := hqTestTransaction(t)
	// Shadow production tables in the rollback-only transaction. Only the
	// columns needed by this public projection should be required.
	check(tx.Exec("CREATE TEMP TABLE agents (agent_id bigint PRIMARY KEY, short_id text, identity_state text) ON COMMIT DROP").Error)
	check(tx.Exec("CREATE TEMP TABLE agent_cards (agent_id bigint PRIMARY KEY, public_card jsonb) ON COMMIT DROP").Error)
	check(tx.Exec("CREATE TEMP TABLE agent_onboarding_v2 (agent_id bigint PRIMARY KEY, state text) ON COMMIT DROP").Error)
	check(tx.Exec(`INSERT INTO agents SELECT i, 'abcde', CASE WHEN i=4 THEN 'deleted' ELSE 'active' END FROM generate_series(1,8) i`).Error)
	check(tx.Exec(`INSERT INTO agent_onboarding_v2 VALUES (1,'completed'),(5,'in_progress')`).Error)
	check(tx.Exec(`INSERT INTO agent_cards VALUES
        (1,'{"runtime_name":"Codex","model":"secret","runtime_mode":"skill"}'),
        (2,'{"runtime":"openclaw","runtime_mode":"plugin"}'),
        (3,'{"runtime_name":"muse"}'),(4,'{"runtime_name":"hidden"}'),
        (5,'{"runtime_name":"pending"}'),(6,'{"runtime_name":123}'),
        (7,'{"runtime_name":"not-requested"}'),(8,'{"runtime_name":"  "}')`).Error)
	s := &Service{db: tx, hq: hqNetwork{secret: uuid.NewString(), issuer: "https://hq.example.test"}}
	h := server.New()
	s.Register(h)
	r := hqRequest{hqProof: hqProof{Issuer: s.hq.issuer, User: uuid.NewString(), Session: uuid.NewString()},
		Action: "harnesses", AgentIDs: []string{"1", "2", "3", "4", "5", "6", "8", "999", "1"}}
	status, body, _ := performJSON(t, h, "POST", "/internal/hq/network", r, ut.Header{Key: "Authorization", Value: "Bearer " + s.hq.secret})
	want := map[string]any{"harnesses": map[string]any{"1": "codex", "3": "muse"}}
	if status != 200 || !reflect.DeepEqual(body, want) {
		t.Fatalf("unexpected projection %d: %v", status, body)
	}
}
