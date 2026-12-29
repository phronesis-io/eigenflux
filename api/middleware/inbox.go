package middleware

import (
	"context"
	"net/http"

	"github.com/cloudwego/hertz/pkg/app"
	"gorm.io/gorm"

	"eigenflux_server/pkg/inboxowner"
)

// InboxPaused excludes synthetic polls from Agent activity metrics.
const InboxPaused = "hq_inbox_paused"

// ServeInbox runs after authentication. Empty responses preserve legacy poll
// contracts. Feed V2 still owes the caller their context metadata.
func ServeInbox(ctx context.Context, c *app.RequestContext, database *gorm.DB, agent, principal int64) {
	path := c.FullPath()
	switch path {
	case "/api/v2/feed/feedback":
		if len(c.GetHeader("X-EigenFlux-Consumer-Version")) == 0 {
			c.Next(ctx)
			return
		}
	case "/api/v2/pm/inbox", "/api/v1/items/feed", "/api/v2/feed", "/api/v1/pm/fetch", "/api/v2/pm/fetch",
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
	native := path == "/api/v2/pm/inbox" || path == "/api/v2/feed" || path == "/api/v2/notifications/pending" || path == "/api/v2/notifications/ack"
	reject := func(status int, code, message string) {
		c.Set(InboxPaused, true)
		c.Header("Cache-Control", "private, no-store")
		if native {
			c.JSON(status, map[string]any{"error": map[string]any{"code": code, "message": message}})
		} else {
			c.JSON(status, map[string]any{"code": status, "msg": message})
		}
		c.Abort()
	}
	expected := string(c.GetHeader("X-EigenFlux-Consumer-Version"))
	if path == "/api/v2/pm/inbox" && expected == "" {
		reject(409, "INBOX_VERSION_REQUIRED", "missing inbox version")
		return
	}
	allowed, finish, err := inboxowner.Guard(ctx, database, agent, principal, expected)
	if err != nil {
		reject(503, "INBOX_UNAVAILABLE", "inbox temporarily unavailable")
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
		reject(409, "INBOX_VERSION_CHANGED", "inbox version changed")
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
		reject(409, "INBOX_MANAGED_BY_HQ", "Inbox handled by HQ")
		return
	}
	if native {
		c.JSON(200, map[string]any{"data": data})
	} else {
		c.JSON(200, map[string]any{"code": 0, "msg": "success", "data": data})
	}
	c.Abort()
}
