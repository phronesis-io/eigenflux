package growth

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestClientBoundary(t *testing.T) {
	now := time.Now().UnixMilli()
	valid := func() Event {
		return Event{EventID: "event-123456", EventName: "install_copy_result", AnonymousID: "anonymous-123", SessionID: "session-123", Platform: "ios", EventAt: now, Properties: json.RawMessage(`{"result":"success","entry":"codex"}`)}
	}
	e := valid()
	agent := int64(42)
	e.AgentID = &agent
	if err := ValidateClient(&e, now); err != nil || e.AgentID != nil || e.Origin != "client" {
		t.Fatalf("client identity boundary: %+v %v", e, err)
	}
	if !strings.HasPrefix(e.EventID, "client-") {
		t.Fatal("client can reserve server event namespace")
	}
	other := valid()
	other.AnonymousID = "other-anonymous"
	_ = ValidateClient(&other, now)
	if other.EventID == e.EventID {
		t.Fatal("one anonymous instance can reserve another's event")
	}
	cases := map[string]func(*Event){
		"business outcome": func(e *Event) { e.EventName = "agent_claim_result" },
		"email":            func(e *Event) { e.Properties = json.RawMessage(`{"source":"person@example.com"}`) },
		"raw error":        func(e *Event) { e.Properties = json.RawMessage(`{"error_description":"sensitive"}`) },
		"nested data":      func(e *Event) { e.Properties = json.RawMessage(`{"result":{"email":"private"}}`) },
		"installer id":     func(e *Event) { e.ExecutionID = "execution-123" },
		"old event":        func(e *Event) { e.EventAt = now - int64(8*24*time.Hour/time.Millisecond) },
		"future event":     func(e *Event) { e.EventAt = now + 600000 },
		"push":             func(e *Event) { e.EventName = "push_click" },
		"unknown platform": func(e *Event) { e.Platform = "unknown" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := valid()
			mutate(&e)
			if ValidateClient(&e, now) == nil {
				t.Fatal("unsafe event accepted")
			}
		})
	}
}
