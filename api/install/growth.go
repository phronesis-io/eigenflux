package install

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/growth"
	"eigenflux_server/pkg/logger"
	"github.com/cloudwego/hertz/pkg/app"
	"gorm.io/gorm"
)

var growthLimiter = newIPLimiter(120, time.Minute)

func rememberGrowthSource(tx *gorm.DB, ref, anonymousID, platform string, now int64, metadata ...map[string]string) {
	if !growth.ID.MatchString(anonymousID) || (platform != "web" && platform != "ios" && platform != "ios_web") {
		return
	}
	props := map[string]string{}
	if len(metadata) > 0 {
		for key, value := range metadata[0] {
			if value != "" && growth.ValidDimension(value) {
				props[key] = value
			}
		}
	}
	encoded, _ := json.Marshal(props)
	if err := tx.Exec(`INSERT INTO growth_install_links (install_ref, anonymous_id, platform, attribution, created_at)
        VALUES (?, ?, ?, ?::jsonb, ?) ON CONFLICT DO NOTHING`, ref, anonymousID, platform, string(encoded), now).Error; err != nil {
		logger.Default().Warn("growth install source not recorded", "ref", ref, "error", err)
	}
}

// RecordGrowthProvision runs only after a committed, signature-verified new
// Agent provision. Public install/report metadata cannot establish this link.
func RecordGrowthProvision(tx *gorm.DB, ref string, agentID int64, runtime string, now int64) {
	err := tx.Transaction(func(g *gorm.DB) error {
		if ValidTokenFormat(ref) {
			if err := g.Exec(`INSERT INTO growth_agent_links (install_ref, agent_id, created_at)
                SELECT token, ?, ? FROM install_tokens WHERE token = ? ON CONFLICT DO NOTHING`, agentID, now, ref).Error; err != nil {
				return err
			}
		} else {
			ref = ""
		}
		return growth.Record(g, fmt.Sprintf("provision-%d", agentID), "agent_provisioned", agentID, ref,
			map[string]interface{}{"actual_agent_type": runtime, "result": "success"}, now)
	})
	if err != nil {
		logger.Default().Warn("growth provision not recorded", "agent_id", agentID, "error", err)
	}
}

func growthBatch(_ context.Context, c *app.RequestContext) {
	c.Header("Cache-Control", "no-store")
	if isPreviewRequest(c) {
		reply(c, http.StatusAccepted, 0, "preview ignored", map[string]interface{}{"accepted_events": 0})
		return
	}
	raw, _ := c.Body()
	if len(raw) > 65536 {
		reply(c, http.StatusRequestEntityTooLarge, 413, "batch too large", nil)
		return
	}
	if !growthLimiter.Allow(clientIP(c)) {
		reply(c, 429, 429, "rate limited", nil)
		return
	}
	var body struct {
		Events []growth.Event `json:"events"`
	}
	if json.Unmarshal(raw, &body) != nil || len(body.Events) == 0 || len(body.Events) > 50 {
		reply(c, 400, 400, "expected 1 to 50 events", nil)
		return
	}
	now := time.Now().UnixMilli()
	for i := range body.Events {
		if err := growth.ValidateClient(&body.Events[i], now); err != nil {
			reply(c, 400, 400, err.Error(), nil)
			return
		}
	}
	accepted, err := growth.Insert(db.DB, body.Events)
	if err != nil {
		reply(c, 503, 503, "analytics unavailable", nil)
		return
	}
	reply(c, http.StatusAccepted, 0, "success", map[string]interface{}{"accepted_events": accepted})
}
