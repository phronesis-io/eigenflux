// Loopback-only integration collector for the actual web/iOS analytics clients.
package main

import (
	"context"
	"log"
	"net/url"
	"os"
	"strings"

	"eigenflux_server/api/install"
	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/growth"
	"eigenflux_server/pkg/mq"
	"github.com/alicebob/miniredis/v2"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/redis/go-redis/v9"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func main() {
	dsn := os.Getenv("PG_DSN")
	parsed, err := url.Parse(dsn)
	if os.Getenv("GROWTH_LOCAL_TEST") != "1" || err != nil || (parsed.Hostname() != "127.0.0.1" && parsed.Hostname() != "localhost") || !strings.HasPrefix(parsed.Path, "/growth_") {
		log.Fatal("requires GROWTH_LOCAL_TEST=1 and a loopback growth_* test database")
	}
	db.DB, err = gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		log.Fatal(err)
	}
	if err := db.DB.Exec(`SELECT anonymous_id,attribution FROM growth_install_links LIMIT 0`).Error; err != nil {
		log.Fatal("apply current migrations before running collector")
	}
	memory, err := miniredis.Run()
	if err != nil {
		log.Fatal(err)
	}
	defer memory.Close()
	mq.RDB = redis.NewClient(&redis.Options{Addr: memory.Addr()})
	h := server.New(server.WithHostPorts("127.0.0.1:18766"))
	install.Register(h, "http://127.0.0.1:18766")
	h.GET("/__growth_test/health", func(_ context.Context, c *app.RequestContext) { c.JSON(200, map[string]interface{}{"ready": true}) })
	h.GET("/api/v2/console/session", func(_ context.Context, c *app.RequestContext) {
		c.JSON(401, map[string]interface{}{"error": map[string]string{"code": "CONSOLE_SESSION_REQUIRED", "message": "local signed-out fixture"}})
	})
	h.GET("/__growth_test/events", func(_ context.Context, c *app.RequestContext) {
		run := c.Query("run")
		if !growth.ID.MatchString(run) {
			c.JSON(400, map[string]string{"error": "run required"})
			return
		}
		var events []struct {
			EventName   string `json:"event_name"`
			Platform    string `json:"platform"`
			Result      string `json:"result"`
			AnonymousID string `json:"anonymous_id"`
		}
		result := db.DB.Raw(`SELECT event_name,platform,properties->>'result' AS result,anonymous_id FROM growth_events WHERE properties->>'test_run_id'=? OR properties->>'campaign_id'=? ORDER BY event_at,event_id`, run, run).Scan(&events)
		if result.Error != nil {
			c.JSON(500, map[string]string{"error": "query failed"})
			return
		}
		c.JSON(200, map[string]interface{}{"events": events})
	})
	h.Spin()
}
