package middleware

import (
	"context"
	"testing"

	"eigenflux_server/pkg/growth"
	"github.com/cloudwego/hertz/pkg/app"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestGrowthEffectiveActionBoundaries(t *testing.T) {
	tests := []struct{ path, body, want string }{
		{"/api/v2/runtime/heartbeat", `{"data":{}}`, ""},
		{"/api/v2/feed", `{"data":{"items":[1]}}`, ""},
		{"/api/v2/notifications/ack", `{"data":{}}`, ""},
		{"/api/v2/broadcasts", `{"data":{}}`, ""},
		{"/api/v2/broadcasts", `{"data":{"item_id":"42"}}`, "broadcast_submitted"},
		{"/api/v2/pm/messages", `{"data":{"msg_id":"84"}}`, "message_sent"},
		{"/api/v2/discovery/search", `{"data":{}}`, "discovery_query"},
	}
	for _, test := range tests {
		c := app.NewContext(0)
		c.Request.SetMethod("POST")
		c.Response.SetBodyString(test.body)
		kind, _ := growthAction(c, test.path)
		if kind != test.want {
			t.Fatalf("%s: %q", test.path, kind)
		}
	}
}

func TestGrowthConnectionDoesNotActivateAndEntityRetriesDeduplicate(t *testing.T) {
	g, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.AutoMigrate(&growth.Event{}); err != nil {
		t.Fatal(err)
	}
	c := app.NewContext(0)
	c.Request.SetMethod("POST")
	c.Set("agent_credential_session_id", "credential-session-123")
	count := func(name string) int64 {
		var n int64
		if err := g.Model(&growth.Event{}).Where("event_name=?", name).Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	observeGrowthNetwork(context.Background(), c, g, 42, "/api/v2/notifications/pending")
	if count("agent_connect_result") != 0 {
		t.Fatal("push endpoint entered growth analytics")
	}
	observeGrowthNetwork(context.Background(), c, g, 42, "/api/v2/runtime/heartbeat")
	if count("agent_connect_result") != 1 || count("agent_first_effective_action") != 0 {
		t.Fatal("heartbeat falsely activated an Agent")
	}
	c.Response.SetBodyString(`{"data":{"item_id":"123"}}`)
	observeGrowthNetwork(context.Background(), c, g, 42, "/api/v2/broadcasts")
	observeGrowthNetwork(context.Background(), c, g, 42, "/api/v2/broadcasts")
	if count("agent_connect_result") != 1 || count("agent_effective_action") != 1 || count("agent_first_effective_action") != 1 {
		t.Fatal("request replay changed activation or action counts")
	}
	c.Response.SetBodyString(`{"data":{"msg_id":"321"}}`)
	observeGrowthNetwork(context.Background(), c, g, 42, "/api/v2/pm/messages")
	if count("agent_effective_action") != 2 || count("agent_first_effective_action") != 1 {
		t.Fatal("later action changed first activation")
	}
}
