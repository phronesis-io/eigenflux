package consolev2

import (
	"net/http"
	"testing"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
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
				for _, stmt := range []string{
					"ALTER TABLE agents ADD COLUMN short_id TEXT",
					"ALTER TABLE agents ADD COLUMN agent_name TEXT",
					"CREATE TABLE user_relations(from_uid INTEGER, to_uid INTEGER, rel_type INTEGER)",
					"CREATE TABLE conversations(conv_id INTEGER, participant_a INTEGER, participant_b INTEGER, status INTEGER, msg_count INTEGER)",
					"CREATE TABLE private_messages(conv_id INTEGER, created_at INTEGER)",
					`INSERT INTO agents VALUES
                        (1,'active','First','First'), (2,'active','Other','Other'),
                        (3,'active','Block','Block'), (4,'active','Third','Third'),
                        (5,'active','Close','Close'), (6,'active','Sixth','Sixth'),
                        (7,'active','Draft','Draft'), (8,'deleted','Delet','Deleted'),
                        (9,'active','Forth','Fourth'), (10,'active','Fifth','Fifth')`,
					"INSERT INTO agent_onboarding_v2 VALUES (7,'draft',1)",
					"INSERT INTO user_relations VALUES (42,1,1),(42,2,1),(42,3,1),(3,42,2),(42,4,1),(42,5,1),(42,6,1),(42,7,1),(42,8,1),(42,9,1),(42,10,1)",
					"INSERT INTO conversations SELECT agent_id,42,agent_id,0,1 FROM agents WHERE agent_id<>42",
					"UPDATE conversations SET status=1 WHERE conv_id=5",
					// A second topic in the opposite direction, a stranger, and another viewer.
					"INSERT INTO conversations VALUES (11,1,42,0,1),(12,42,13,0,1),(13,13,2,0,1)",
					"INSERT INTO private_messages VALUES (1,1),(2,60),(3,100),(4,60),(5,100),(6,20),(7,100),(8,100),(9,40),(10,30),(11,70),(11,65),(12,500),(13,500)",
				} {
					if err := db.Exec(stmt).Error; err != nil {
						t.Fatal(err)
					}
				}
			}
			status, payload, _ := performJSON(t, h, http.MethodGet, "/api/v2/relations/recent-friends"+tc.query, nil, ut.Header{Key: "Authorization", Value: "Bearer efv2a_test"})
			if status != tc.status {
				t.Fatalf("status=%d payload=%#v", status, payload)
			}
			if status != 200 {
				return
			}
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
