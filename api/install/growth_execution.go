package install

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"time"

	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/growth"
	"github.com/cloudwego/hertz/pkg/app"
	"gorm.io/gorm"
)

var executionValue = regexp.MustCompile(`^[A-Za-z0-9_.-]{0,64}$`)
var errExecutionConflict = errors.New("execution belongs to a different ref or has ended")

type executionReport struct {
	Ref              string `json:"ref"`
	ExecutionID      string `json:"execution_id"`
	Phase            string `json:"phase"`
	Result           string `json:"result"`
	ActualAgentType  string `json:"actual_agent_type"`
	InstallMethod    string `json:"install_method"`
	DurationMS       int64  `json:"duration_ms"`
	FailureStage     string `json:"failure_stage"`
	ErrorCode        string `json:"error_code"`
	InstallerVersion string `json:"installer_version"`
	OS               string `json:"os"`
	Arch             string `json:"arch"`
}

func validateExecution(r *executionReport) bool {
	if !executionValue.MatchString(r.InstallerVersion) || !executionValue.MatchString(r.OS) || !executionValue.MatchString(r.Arch) {
		return false
	}
	if r.InstallerVersion == "" {
		r.InstallerVersion = "unknown"
	}
	if r.OS == "" {
		r.OS = "unknown"
	}
	if r.Arch == "" {
		r.Arch = "unknown"
	}
	if !ValidTokenFormat(r.Ref) || !growth.ID.MatchString(r.ExecutionID) || len(r.ExecutionID) > 112 || !executionValue.MatchString(r.ActualAgentType) || !executionValue.MatchString(r.FailureStage) || !executionValue.MatchString(r.ErrorCode) || r.DurationMS < 0 || r.DurationMS > 7*24*60*60*1000 {
		return false
	}
	if r.ActualAgentType == "" {
		r.ActualAgentType = "unknown"
	}
	if r.InstallMethod == "" {
		r.InstallMethod = "unknown"
	}
	if r.InstallMethod != "agent" && r.InstallMethod != "terminal" && r.InstallMethod != "unknown" {
		return false
	}
	return (r.Phase == "start" && r.Result == "") || (r.Phase == "result" && (r.Result == "success" || r.Result == "failure"))
}

// Installer reports are self-reported diagnostics, not proof of network access.
// No public report can attach an Agent ID, claim an account or change credentials.
func reportGrowthExecution(_ context.Context, c *app.RequestContext) {
	raw, _ := c.Body()
	if len(raw) > 4096 {
		reply(c, 413, 413, "report too large", nil)
		return
	}
	if !growthLimiter.Allow(clientIP(c)) {
		reply(c, 429, 429, "rate limited", nil)
		return
	}
	var r executionReport
	if json.Unmarshal(raw, &r) != nil || !validateExecution(&r) {
		reply(c, 400, 400, "invalid execution report", nil)
		return
	}
	now := time.Now().UnixMilli()
	err := db.DB.Transaction(func(tx *gorm.DB) error {
		var exists bool
		if err := tx.Raw(`SELECT EXISTS(SELECT 1 FROM install_tokens WHERE token=?)`, r.Ref).Scan(&exists).Error; err != nil {
			return err
		}
		if !exists {
			return ErrTokenNotFound
		}
		if err := tx.Exec(`INSERT INTO growth_install_executions(execution_id,install_ref,actual_agent_type,install_method)
            VALUES(?,?,?,?) ON CONFLICT DO NOTHING`, r.ExecutionID, r.Ref, r.ActualAgentType, r.InstallMethod).Error; err != nil {
			return err
		}
		var row struct {
			InstallRef string
			Result     string
		}
		if err := tx.Raw(`SELECT install_ref,result FROM growth_install_executions WHERE execution_id=? FOR UPDATE`, r.ExecutionID).Scan(&row).Error; err != nil {
			return err
		}
		if row.InstallRef != r.Ref || (row.Result != "pending" && r.Phase == "result" && row.Result != r.Result) {
			return errExecutionConflict
		}
		if row.Result != "pending" && r.Phase == "start" {
			return nil
		}
		name := "agent_install_start"
		props := map[string]interface{}{"actual_agent_type": r.ActualAgentType, "install_method": r.InstallMethod, "installer_version": r.InstallerVersion, "os": r.OS, "arch": r.Arch}
		if r.Phase == "start" {
			if err := tx.Exec(`UPDATE growth_install_executions SET started_at=COALESCE(started_at,?) WHERE execution_id=?`, now, r.ExecutionID).Error; err != nil {
				return err
			}
		} else {
			name = "agent_install_result"
			if err := tx.Exec(`UPDATE growth_install_executions SET ended_at=?,result=?,duration_ms=?,failure_stage=?,error_code=? WHERE execution_id=? AND result='pending'`, now, r.Result, r.DurationMS, r.FailureStage, r.ErrorCode, r.ExecutionID).Error; err != nil {
				return err
			}
			props["result"], props["duration_ms"], props["failure_stage"], props["error_code"] = r.Result, r.DurationMS, r.FailureStage, r.ErrorCode
		}
		encoded, _ := json.Marshal(props)
		_, err := growth.Insert(tx, []growth.Event{{EventID: r.ExecutionID + "-" + r.Phase, EventName: name, Platform: "installer", Origin: "installer", InstallRef: r.Ref, ExecutionID: r.ExecutionID, EventAt: now, ReceivedAt: now, Properties: encoded}})
		return err
	})
	if errors.Is(err, ErrTokenNotFound) {
		reply(c, 404, 404, "ref not found", nil)
		return
	}
	if errors.Is(err, errExecutionConflict) {
		reply(c, 409, 409, "execution conflict", nil)
		return
	}
	if err != nil {
		reply(c, 503, 503, "analytics unavailable", nil)
		return
	}
	reply(c, http.StatusAccepted, 0, "success", nil)
}
