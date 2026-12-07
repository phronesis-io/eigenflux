// Package growth records privacy-minimized product analytics. Client telemetry
// never supplies authoritative business identities or business outcomes.
package growth

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Event struct {
	EventID     string          `json:"event_id" gorm:"primaryKey"`
	EventName   string          `json:"event_name"`
	AnonymousID string          `json:"anonymous_id"`
	SessionID   string          `json:"session_id"`
	Platform    string          `json:"platform"`
	Origin      string          `json:"-"`
	InstallRef  string          `json:"install_ref,omitempty"`
	ExecutionID string          `json:"execution_id,omitempty"`
	AgentID     *int64          `json:"-"`
	UserID      *int64          `json:"-"`
	EventAt     int64           `json:"event_at"`
	ReceivedAt  int64           `json:"-"`
	Properties  json.RawMessage `json:"properties" gorm:"type:jsonb"`
}

func (Event) TableName() string { return "growth_events" }

var ID = regexp.MustCompile(`^[A-Za-z0-9_-]{8,128}$`)
var refPattern = regexp.MustCompile(`^EF-[A-Za-z0-9]{8}$`)
var safeValue = regexp.MustCompile(`^[A-Za-z0-9_.:/+-]{0,128}$`)

func ValidDimension(value string) bool { return safeValue.MatchString(value) }

var clientNames = names(`app_first_open app_first_observed app_launch app_foreground app_background splash_view page_view tab_click app_crash page_load_error external_link_result install_copy_click install_copy_result install_github_click agent_launch_click agent_launch_result tutorial_video_click tutorial_video_progress shell_section_view shell_copy_result welcome_login_click welcome_install_click login_submit dashboard_open dashboard_load_result community_section_view community_click qr_code_view qr_code_save support_email_click support_email_copy social_section_view social_channel_click operation_view operation_click operation_dismiss experiment_assignment experiment_exposure`)
var propertyNames = names(`page_name previous_page entry target_agent actual_agent_type install_method instruction_version result error_code failure_stage duration_ms startup_type login_status agent_connected_status app_version build_version os_version device_model splash_version video_version progress channel qr_version source medium campaign_id content_id creator_id referral_id first_touch_source last_touch_source attribution_status experiment_id variant_id placement_id creative_id target_group_id message_id action reason account_agent_count attempt_count is_first_open has_copied test_run_id crash_type crash_count diagnostic_period_start diagnostic_period_end diagnostic_app_version diagnostic_build_version visibility`)

func names(list string) map[string]bool {
	result := map[string]bool{}
	for _, name := range strings.Fields(list) {
		result[name] = true
	}
	return result
}

// ValidateClient rejects unknown fields and free-form text instead of persisting
// URLs, email addresses, commands, conversations, or raw error descriptions.
func ValidateClient(e *Event, now int64) error {
	if !ID.MatchString(e.EventID) || !ID.MatchString(e.AnonymousID) || !ID.MatchString(e.SessionID) || !clientNames[e.EventName] {
		return errors.New("invalid event identity or name")
	}
	if e.Platform != "ios" && e.Platform != "web" && e.Platform != "ios_web" {
		return errors.New("invalid platform")
	}
	if e.EventAt < now-int64(7*24*time.Hour/time.Millisecond) || e.EventAt > now+300000 {
		return errors.New("invalid event time")
	}
	if e.InstallRef != "" && !refPattern.MatchString(e.InstallRef) {
		return errors.New("invalid install ref")
	}
	if e.ExecutionID != "" {
		return errors.New("execution identity is installer-owned")
	}
	if len(e.Properties) == 0 {
		e.Properties = json.RawMessage(`{}`)
	}
	if len(e.Properties) > 4096 {
		return errors.New("properties too large")
	}
	var props map[string]interface{}
	if json.Unmarshal(e.Properties, &props) != nil || props == nil {
		return errors.New("invalid properties")
	}
	for key, value := range props {
		if !propertyNames[key] {
			return errors.New("unknown property")
		}
		switch v := value.(type) {
		case string:
			if !safeValue.MatchString(v) {
				return errors.New("invalid property value")
			}
		case bool:
		case float64:
			if v < 0 || v > 1e12 {
				return errors.New("invalid numeric property")
			}
		default:
			return errors.New("invalid property type")
		}
	}
	e.Origin, e.ReceivedAt = "client", now
	e.AgentID, e.UserID = nil, nil
	// Public IDs cannot reserve server milestone or installer event keys.
	e.EventID = fmt.Sprintf("client-%x", sha256.Sum256([]byte(e.AnonymousID+":"+e.EventID)))
	return nil
}

func Insert(tx *gorm.DB, events []Event) (int64, error) {
	if len(events) == 0 {
		return 0, nil
	}
	result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&events)
	return result.RowsAffected, result.Error
}

// Record is for server-confirmed outcomes only; callers use stable IDs to make
// transaction retries and duplicate callbacks idempotent.
func Record(tx *gorm.DB, id, name string, agentID int64, ref string, properties map[string]interface{}, at int64) error {
	encoded, err := json.Marshal(properties)
	if err != nil {
		return err
	}
	e := Event{EventID: id, EventName: name, Platform: "server", Origin: "server", InstallRef: ref, EventAt: at, ReceivedAt: time.Now().UnixMilli(), Properties: encoded}
	if agentID > 0 {
		e.AgentID = &agentID
	}
	_, err = Insert(tx, []Event{e})
	return err
}
