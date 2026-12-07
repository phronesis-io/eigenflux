package consolev2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"eigenflux_server/pkg/growth"
	"eigenflux_server/pkg/logger"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var growthCode = regexp.MustCompile(`^[A-Za-z0-9_.-]{0,128}$`)

// Outcomes are observed after their account-service handlers return. Client
// correlation headers carry no authority over Agent or human identities.
func (s *Service) growthOutcome(name string) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		c.Next(ctx)
		if err := s.recordGrowthOutcome(c, name); err != nil {
			logger.Ctx(ctx).Warn("growth outcome not recorded", "event", name, "error", err)
		}
	}
}

func (s *Service) recordGrowthOutcome(c *app.RequestContext, name string) error {
	if s.db == nil {
		return errors.New("growth database unavailable")
	}
	now := time.Now().UnixMilli()
	result := "failure"
	if c.Response.StatusCode() >= 200 && c.Response.StatusCode() < 300 {
		result = "success"
	}
	agent, _ := agentID(c)
	var response struct {
		Data struct {
			AgentID string `json:"agent_id"`
		} `json:"data"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(c.Response.Body(), &response)
	if name == "login_result" && result == "success" {
		agent, _ = strconv.ParseInt(response.Data.AgentID, 10, 64)
	}
	props := map[string]interface{}{"result": result}
	if growthCode.MatchString(response.Error.Code) && response.Error.Code != "" {
		props["error_code"] = response.Error.Code
	}
	encoded, _ := json.Marshal(props)
	event := growth.Event{EventID: uuid.NewString(), EventName: name, Platform: "server", Origin: "server", EventAt: now, ReceivedAt: now, Properties: encoded}
	anon, session := string(c.GetHeader("X-EF-Anonymous-ID")), string(c.GetHeader("X-EF-Session-ID"))
	if growth.ID.MatchString(anon) && growth.ID.MatchString(session) {
		event.AnonymousID, event.SessionID = anon, session
	}
	if agent > 0 {
		event.AgentID = &agent
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		if result == "success" && agent > 0 && (name == "login_result" || name == "agent_claim_result" || name == "console_session_observed") {
			var req struct {
				Email string `json:"email"`
			}
			raw, _ := c.Body()
			_ = json.Unmarshal(raw, &req)
			var binding struct {
				BindingID       int64
				NormalizedEmail string
				VerifiedAt      int64
			}
			query := tx.Table("agent_email_bindings").Select("binding_id,normalized_email,verified_at").Where("agent_id=? AND status='active' AND verification_state='verified'", agent)
			if name != "console_session_observed" {
				query = query.Where("normalized_email=?", strings.ToLower(strings.TrimSpace(req.Email)))
			}
			if err := query.Order("verified_at DESC").Limit(1).Scan(&binding).Error; err != nil {
				return err
			}
			// Successful recovery preparation is not a completed claim.
			if binding.BindingID == 0 && name == "agent_claim_result" {
				return nil
			}
			if binding.BindingID > 0 {
				key := keyedHash(s.otpPepper, "growth-account:"+binding.NormalizedEmail)
				var firstVerified int64
				if err := tx.Raw(`SELECT COALESCE(MIN(verified_at), ?) FROM agent_email_bindings WHERE normalized_email=? AND verified_at>0`, binding.VerifiedAt, binding.NormalizedEmail).Scan(&firstVerified).Error; err != nil {
					return err
				}
				if err := tx.Exec(`INSERT INTO growth_accounts(account_key,first_verified_at,created_at) VALUES(?,?,?) ON CONFLICT(account_key) DO UPDATE SET first_verified_at=LEAST(growth_accounts.first_verified_at,EXCLUDED.first_verified_at)`, key, firstVerified, now).Error; err != nil {
					return err
				}
				var user int64
				if err := tx.Raw(`SELECT user_id FROM growth_accounts WHERE account_key=?`, key).Scan(&user).Error; err != nil {
					return err
				}
				event.UserID = &user
				if err := tx.Exec(`INSERT INTO growth_agent_accounts(agent_id,user_id,updated_at) VALUES(?,?,?) ON CONFLICT(agent_id) DO UPDATE SET user_id=EXCLUDED.user_id,updated_at=EXCLUDED.updated_at`, agent, user, now).Error; err != nil {
					return err
				}
				if name == "agent_claim_result" {
					event.EventID = fmt.Sprintf("claim-%d-%d", binding.BindingID, binding.VerifiedAt)
					event.EventAt = binding.VerifiedAt
				}
			}
		}
		if result == "success" && event.AnonymousID != "" && agent > 0 {
			headAgent := agent
			headUser := event.UserID
			if name == "logout" {
				headAgent = 0
				headUser = nil
			}
			change := tx.Exec(`INSERT INTO growth_identity_heads(anonymous_id,session_id,agent_id,user_id,updated_at)
			    VALUES(?,?,?,?,?) ON CONFLICT(anonymous_id,session_id) DO UPDATE
			    SET agent_id=EXCLUDED.agent_id,user_id=EXCLUDED.user_id,updated_at=EXCLUDED.updated_at
			    WHERE growth_identity_heads.agent_id IS DISTINCT FROM EXCLUDED.agent_id
			       OR growth_identity_heads.user_id IS DISTINCT FROM EXCLUDED.user_id`, event.AnonymousID, event.SessionID, headAgent, headUser, now)
			if change.Error != nil {
				return change.Error
			}
			if name == "console_session_observed" && change.RowsAffected == 0 {
				return nil
			}
		}
		if name == "console_session_observed" && event.AnonymousID == "" {
			return nil
		}
		_, err := growth.Insert(tx, []growth.Event{event})
		return err
	})
}
