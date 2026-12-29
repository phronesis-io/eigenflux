package middleware

import (
	"context"
	"net/http"

	"github.com/cloudwego/hertz/pkg/app"
	"gorm.io/gorm"

	"eigenflux_server/pkg/inboxowner"
)

const InboxPaused = "hq_inbox_paused"

// ServeInbox runs after authentication. Empty responses preserve legacy poll
// contracts. Feed V2 still owes the caller their context metadata.
func ServeInbox(ctx context.Context, c *app.RequestContext, database *gorm.DB, agent, principal int64) {
	path := c.FullPath()
	switch path {
	case "/api/v1/items/feed", "/api/v2/feed", "/api/v1/pm/fetch", "/api/v2/pm/fetch",
		"/api/v2/notifications/pending", "/api/v2/notifications/ack":
	case "/api/v2/pm/messages":
		if string(c.Method()) != http.MethodGet {
			c.Next(ctx)
			return
		}
	default:
		c.Next(ctx)
		return
	}
	expected := string(c.GetHeader("X-EigenFlux-Consumer-Version"))
	allowed, finish, err := inboxowner.Guard(ctx, database, agent, principal, expected)
	if err != nil {
		c.JSON(503, map[string]any{"code": 503, "msg": "inbox temporarily unavailable"})
		c.Abort()
		return
	}
	if allowed {
		defer finish()
		c.Next(ctx)
		return
	}
	c.Set(InboxPaused, true)
	c.Header("Cache-Control", "private, no-store")
	if expected != "" {
		c.JSON(409, map[string]any{"error": map[string]any{"code": "INBOX_VERSION_CHANGED"}})
		c.Abort()
		return
	}
	data := map[string]any{}
	switch path {
	case "/api/v2/feed":
		c.Next(ctx)
		return
	case "/api/v1/items/feed":
		data = map[string]any{"items": []any{}, "notifications": []any{}, "has_more": false, "impression_id": "", "output_contract": ""}
	case "/api/v1/pm/fetch", "/api/v2/pm/fetch", "/api/v2/pm/messages":
		data = map[string]any{"messages": []any{}, "next_cursor": "0"}
	case "/api/v2/notifications/pending":
		data = map[string]any{"notifications": []any{}, "has_more": false, "next_cursor": ""}
	default:
		// Never acknowledge someone else's notification.
		c.JSON(409, map[string]any{"code": 409, "msg": "Inbox handled by HQ", "error": map[string]any{"code": "INBOX_MANAGED_BY_HQ"}})
		c.Abort()
		return
	}
	c.JSON(200, map[string]any{"code": 0, "msg": "success", "data": data})
	c.Abort()
}
