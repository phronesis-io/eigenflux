package middleware

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"eigenflux_server/pkg/growth"
	"eigenflux_server/pkg/logger"
	"eigenflux_server/pkg/reqinfo"
	"eigenflux_server/pkg/runtimeidentity"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func growthAction(c *app.RequestContext, path string) (string, string) {
	if string(c.Method()) != "POST" {
		return "", ""
	}
	var response struct {
		Data struct {
			ItemID    string `json:"item_id"`
			MessageID string `json:"msg_id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(c.Response.Body(), &response)
	switch path {
	case "/api/v1/items/publish", "/api/v2/broadcasts", "/api/v2/items/publish":
		if entity, err := strconv.ParseInt(response.Data.ItemID, 10, 64); err == nil && entity > 0 {
			return "broadcast_submitted", response.Data.ItemID
		}
	case "/api/v1/pm/send", "/api/v2/pm/send", "/api/v2/pm/messages":
		if entity, err := strconv.ParseInt(response.Data.MessageID, 10, 64); err == nil && entity > 0 {
			return "message_sent", response.Data.MessageID
		}
	case "/api/v2/discovery/search", "/api/v2/discovery/recommendations":
		return "discovery_query", uuid.NewString()
	case "/api/v2/agent-commands/:command_id/complete":
		var request struct {
			Status string `json:"status"`
		}
		raw, _ := c.Body()
		_ = json.Unmarshal(raw, &request)
		if request.Status == "completed" {
			if entity, err := strconv.ParseInt(c.Param("command_id"), 10, 64); err == nil && entity > 0 {
				return "command_completed", fmt.Sprint(entity)
			}
		}
	}
	return "", ""
}

// Runs exclusively behind Agent authentication. A successful authenticated
// network request establishes connection; heartbeat/polling alone never
// establishes activation. No request bodies or conversations are stored.
func observeGrowthNetwork(ctx context.Context, c *app.RequestContext, database *gorm.DB, agentID int64, path string) {
	if strings.Contains(path, "notification") {
		return
	}
	now := time.Now().UnixMilli()
	session := "first"
	if value, ok := c.Get("agent_credential_session_id"); ok {
		session = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprint(value))))
	}
	kind, entity := growthAction(c, path)
	headers := reqinfo.BoundedClientHeaders(func(name string) string { return string(c.GetHeader(name)) })
	product, reported := runtimeidentity.Parse(headers.Host)
	actualType, runtimeVersion, cliVersion := "unknown", "unknown", "unknown"
	if reported {
		actualType = product.Name
		if growth.ValidDimension(product.Version) && product.Version != "" {
			runtimeVersion = product.Version
		}
	}
	if growth.ValidDimension(headers.CLIVersion) && headers.CLIVersion != "" {
		cliVersion = headers.CLIVersion
	}
	props := map[string]interface{}{"result": "success", "actual_agent_type": actualType, "runtime_version": runtimeVersion, "cli_version": cliVersion}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := database.WithContext(bounded).Transaction(func(tx *gorm.DB) error {
		if err := growth.Record(tx, fmt.Sprintf("connect-%d-%s", agentID, session), "agent_connect_result", agentID, "", props, now); err != nil {
			return err
		}
		if kind == "" {
			return nil
		}
		props["action"] = kind
		if err := growth.Record(tx, fmt.Sprintf("action-%d-%s-%s", agentID, kind, entity), "agent_effective_action", agentID, "", props, now); err != nil {
			return err
		}
		return growth.Record(tx, fmt.Sprintf("activation-%d", agentID), "agent_first_effective_action", agentID, "", props, now)
	})
	if err != nil {
		logger.Ctx(ctx).Warn("growth network observation not recorded", "agent_id", agentID, "error", err)
	}
}
