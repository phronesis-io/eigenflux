package consolev2

import "testing"

func TestHQCardApprovalScope(t *testing.T) {
	for _, test := range []struct {
		name   string
		edit   func(draft, card, boundary map[string]any)
		direct bool
	}{
		{"standard", nil, true},
		{"missing name", func(_, card, _ map[string]any) { delete(card, "agent_name") }, false},
		{"invalid bio", func(_, card, _ map[string]any) { card["bio"] = nil }, false},
		{"extra public field", func(_, card, _ map[string]any) { card["offering"] = []string{"x"} }, false},
		{"invalid goal", func(d, _, _ map[string]any) { d["network_goal"] = " " }, false},
		{"unknown section", func(d, _, _ map[string]any) { d["extra"] = true }, false},
		{"implicit permissions", func(d, _, _ map[string]any) { delete(d, "security_boundary") }, false},
		{"missing setting", func(_, _, b map[string]any) { delete(b, "auto_reply_pm") }, false},
		{"unknown setting", func(_, _, b map[string]any) { b["extra"] = true }, false},
		{"automatic replies", func(_, _, b map[string]any) { b["auto_reply_pm"] = true }, false},
		{"automatic comments", func(_, _, b map[string]any) { b["auto_comment"] = true }, false},
		{"scheduled posts", func(_, _, b map[string]any) { b["recurring_publish"] = true }, false},
		{"non-default visibility", func(_, _, b map[string]any) { b["show_add_friend"] = false }, false},
		{"actions", func(d, _, _ map[string]any) { d["intent_actions"] = []any{map[string]any{}} }, false},
		{"null actions", func(d, _, _ map[string]any) { d["intent_actions"] = nil }, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			card := map[string]any{"agent_name": "HQ Bot", "bio": "Research"}
			boundary := map[string]any{"recurring_publish": false, "auto_reply_pm": false, "auto_comment": false, "show_add_friend": true}
			draft := map[string]any{"identity_card": card, "network_goal": "Meet researchers", "intent_actions": []any{}, "security_boundary": boundary}
			if test.edit != nil {
				test.edit(draft, card, boundary)
			}
			if _, direct := hqApprovedCard(draft, map[string]string{"network_goal": fieldSourceAgentUserContext}); direct != test.direct {
				t.Fatalf("direct enrollment = %v, want %v", direct, test.direct)
			}
			if test.direct {
				for _, sources := range []map[string]string{nil, {"network_goal": fieldSourceAgentInferred}, {"network_goal": fieldSourceSystemGenerated}} {
					if _, direct := hqApprovedCard(draft, sources); direct {
						t.Fatal("goal without user context bypassed review")
					}
				}
			}
		})
	}
}
