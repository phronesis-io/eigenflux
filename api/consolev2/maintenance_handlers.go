package consolev2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/hertz/pkg/app"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type maintenanceEvent struct {
	ListingBroadcast *listingBroadcastObservation `json:"listing_broadcast,omitempty"`

	Runtime        *runtimeObservation          `json:"runtime,omitempty"`
	OuterLoop      *outerLoopObservation        `json:"outer_loop,omitempty"`
	Commission     *commissionMaintenanceData   `json:"commission,omitempty"`
	Notification   *notificationMaintenanceData `json:"notification,omitempty"`
	EventID        string                       `json:"event_id"`
	EventAt        int64                        `json:"event_at"`
	AttemptID      string                       `json:"attempt_id"`
	Component      string                       `json:"component"`
	Trigger        string                       `json:"trigger"`
	Phase          string                       `json:"phase"`
	Result         string                       `json:"result"`
	Host           string                       `json:"host,omitempty"`
	Mode           string                       `json:"mode,omitempty"`
	FromVersion    string                       `json:"from_version,omitempty"`
	ToVersion      string                       `json:"to_version,omitempty"`
	RunningVersion string                       `json:"running_version,omitempty"`
	ErrorCode      string                       `json:"error_code,omitempty"`
	DurationMS     int64                        `json:"duration_ms,omitempty"`
	Source         string                       `json:"source,omitempty"`
	Platform       string                       `json:"platform,omitempty"`
	ReasonCategory string                       `json:"reason_category,omitempty"`
}

type uninstallFeedback struct {
	Reason string `json:"reason"`
	Proof  string `json:"proof,omitempty"`
}

var uninstallFeedbackAttemptID = regexp.MustCompile(`^[a-f0-9]{32}$`)

func validUninstallFeedback(events []maintenanceEvent, feedback *uninstallFeedback) bool {
	if len(events) != 1 {
		return false
	}
	event := events[0]
	if event.Phase != "uninstall" || event.Component != "cli" || event.Result != "started" ||
		!uninstallFeedbackAttemptID.MatchString(event.AttemptID) || event.ReasonCategory == "not_provided" {
		return false
	}
	if event.ReasonCategory == "declined" {
		return feedback.Reason == ""
	}
	return strings.TrimSpace(feedback.Reason) != "" && len(feedback.Reason) <= 1000 &&
		utf8.ValidString(feedback.Reason) && !strings.ContainsRune(feedback.Reason, 0)
}

var errUninstallFeedbackConflict = errors.New("uninstall feedback conflict")

func storeUninstallFeedback(tx *gorm.DB, id any, event maintenanceEvent, feedback *uninstallFeedback, now int64) error {
	// Keep submitted text out of SQL logs, including errors and slow statements.
	db := tx.Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)})
	var proofHash any
	if feedback.Proof != "" {
		proofHash = hashString(feedback.Proof)
	}
	if event.Result == "started" {
		result := db.Exec(`INSERT INTO uninstall_feedback (attempt_id, agent_id, source, reason_category, reason, created_at, proof_hash)
            VALUES (?, ?, ?, ?, NULLIF(?, ''), ?, ?) ON CONFLICT (attempt_id) DO NOTHING`,
			event.AttemptID, id, event.Source, event.ReasonCategory, feedback.Reason, now, proofHash)
		if result.Error != nil || result.RowsAffected != 0 {
			return result.Error
		}
	}
	var matches bool
	if err := db.Raw(`SELECT EXISTS (SELECT 1 FROM uninstall_feedback
        WHERE attempt_id=? AND agent_id IS NOT DISTINCT FROM CAST(? AS bigint) AND source=? AND reason_category=?
        AND proof_hash IS NOT DISTINCT FROM CAST(? AS text)
        AND (? <> 'started' OR reason IS NOT DISTINCT FROM NULLIF(?, '')))`,
		event.AttemptID, id, event.Source, event.ReasonCategory, proofHash, event.Result, feedback.Reason).Scan(&matches).Error; err != nil {
		return err
	}
	if !matches {
		return errUninstallFeedbackConflict
	}
	return nil
}

var maintenanceID = regexp.MustCompile(`^[a-f0-9]{32,64}$`)
var maintenanceValue = regexp.MustCompile(`^[A-Za-z0-9_.+-]{0,128}$`)

func maintenanceOneOf(value string, values ...string) bool {
	for _, v := range values {
		if value == v {
			return true
		}
	}
	return false
}
func validateMaintenanceEvent(e maintenanceEvent, now time.Time) error {
	if !maintenanceID.MatchString(e.EventID) || !maintenanceID.MatchString(e.AttemptID) {
		return fmt.Errorf("invalid maintenance event identity")
	}
	if e.EventAt < now.Add(-7*24*time.Hour).UnixMilli() || e.EventAt > now.Add(5*time.Minute).UnixMilli() {
		return fmt.Errorf("maintenance event outside retention window")
	}
	if e.Phase == listingBroadcastPhase {
		return validateListingBroadcast(e)
	}
	if e.ListingBroadcast != nil {
		return fmt.Errorf("listing broadcast metadata requires listing broadcast phase")
	}
	if e.Phase == "environment" || e.Phase == "cycle" || e.Phase == "lifecycle" {
		return validateRuntimeObservation(e)
	}
	if e.Runtime != nil {
		return fmt.Errorf("runtime metadata requires runtime phase")
	}
	if e.OuterLoop != nil {
		return validateOuterLoopObservation(e)
	}
	if e.Phase == "commission" {
		return validateCommissionMaintenance(e)
	}
	if e.Commission != nil {
		return fmt.Errorf("commission metadata requires commission phase")
	}
	if e.Phase == "notification" {
		return validateNotificationMaintenance(e)
	}
	if e.Notification != nil {
		return fmt.Errorf("notification metadata requires notification phase")
	}
	if e.Phase == "pm_notice_diagnostic" {
		return validatePMNoticeDiagnostic(e)
	}
	if e.Phase == "pm_owner_notice" {
		main := e.Component == "watch" && e.Source == "codex" && maintenanceOneOf(e.Platform, "darwin", "windows", "linux") && maintenanceOneOf(e.Result, "submitted", "unconfirmed")
		desktop := e.Component == "notifier" && maintenanceOneOf(e.Source, "watch", "heartbeat") && maintenanceOneOf(e.Platform, "darwin", "windows") && maintenanceOneOf(e.Result, "submitted", "disabled", "failed")
		if (!main && !desktop) || e.Trigger != "auto" || !maintenanceValue.MatchString(e.FromVersion) ||
			e.Host != "" || e.Mode != "" || e.ToVersion != "" || e.RunningVersion != "" ||
			e.ErrorCode != "" || e.DurationMS != 0 || e.ReasonCategory != "" {
			return fmt.Errorf("invalid PM owner notice observation")
		}
		return nil
	}
	if e.Phase == "uninstall" {
		if !maintenanceOneOf(e.Component, "cli", "skills", "plugin", "scheduler", "notifier") || e.Trigger != "manual" || !maintenanceOneOf(e.Result, "started", "removed", "partial", "failed", "blocked") {
			return fmt.Errorf("invalid uninstall category")
		}
		if !maintenanceOneOf(e.Source, "agent", "manual") || !maintenanceOneOf(e.Platform, "darwin", "windows", "linux") || !maintenanceOneOf(e.ReasonCategory, "not_provided", "declined", "other", "usability", "cost", "performance", "privacy", "no_longer_needed") {
			return fmt.Errorf("invalid uninstall metadata")
		}
		if !maintenanceValue.MatchString(e.Host) || !maintenanceValue.MatchString(e.FromVersion) || !maintenanceValue.MatchString(e.ErrorCode) || e.DurationMS < 0 || e.DurationMS > int64(24*time.Hour/time.Millisecond) || !maintenanceOneOf(e.Mode, "", "skill", "plugin") || e.ToVersion != "" || e.RunningVersion != "" {
			return fmt.Errorf("invalid uninstall observation")
		}
		return nil
	}
	if e.Source != "" || e.Platform != "" || e.ReasonCategory != "" {
		return fmt.Errorf("uninstall metadata requires uninstall phase")
	}
	if !maintenanceOneOf(e.Component, "cli", "skills", "plugin", "scheduler") || !maintenanceOneOf(e.Trigger, "auto", "manual", "adoption") || !maintenanceOneOf(e.Phase, "check", "download", "verify", "probe", "install", "execute", "adoption", "load", "read", "migration") {
		return fmt.Errorf("invalid maintenance category")
	}
	if !maintenanceOneOf(e.Result, "started", "no_update", "installed", "executed", "runtime_ready", "loaded", "rules_read", "verified", "failed", "rolled_back", "restart_required", "blocked", "waiting_online", "not_installed") {
		return fmt.Errorf("invalid maintenance result")
	}
	if (e.Result == "runtime_ready" || e.Result == "executed") && e.Component != "cli" || e.Result == "rules_read" && e.Component != "skills" || e.Result == "loaded" && e.Component != "plugin" || e.Result == "verified" && e.Component != "scheduler" {
		return fmt.Errorf("result does not belong to component")
	}
	if !maintenanceOneOf(e.Mode, "", "skill", "plugin") {
		return fmt.Errorf("invalid maintenance integration mode")
	}
	for _, v := range []string{e.Host, e.FromVersion, e.ToVersion, e.RunningVersion, e.ErrorCode} {
		if !maintenanceValue.MatchString(v) {
			return fmt.Errorf("invalid maintenance metadata")
		}
	}
	if (e.Result == "runtime_ready" || e.Result == "executed" || e.Result == "loaded") && (e.ToVersion == "" || e.RunningVersion != e.ToVersion) {
		return fmt.Errorf("runtime observation requires matching target and running version")
	}
	if e.Result == "rules_read" && e.ToVersion == "" {
		return fmt.Errorf("rules read requires the observed revision")
	}
	if e.DurationMS < 0 || e.DurationMS > int64(24*time.Hour/time.Millisecond) {
		return fmt.Errorf("invalid maintenance duration")
	}
	return nil
}

func parseMaintenanceFailureMetadata(raw string) map[string]string {
	if raw == "" || len(raw) > 8192 {
		return nil
	}
	var reasons map[string]string
	if err := json.Unmarshal([]byte(raw), &reasons); err != nil || len(reasons) > 50 {
		return nil
	}
	return reasons
}

type maintenanceRoute int

const (
	maintenanceBatch maintenanceRoute = iota
	listingBroadcastBatch
	registeredUninstall
	unregisteredUninstall
)

// recordMaintenanceBatch takes Agent identity from the authenticated session.
func (s *Service) recordMaintenanceBatch(ctx context.Context, c *app.RequestContext) {
	s.recordAuthenticatedMaintenance(ctx, c, maintenanceBatch)
}

func (s *Service) recordListingBroadcastBatch(ctx context.Context, c *app.RequestContext) {
	s.recordAuthenticatedMaintenance(ctx, c, listingBroadcastBatch)
}

func (s *Service) recordRegisteredUninstall(ctx context.Context, c *app.RequestContext) {
	s.recordAuthenticatedMaintenance(ctx, c, registeredUninstall)
}

func (s *Service) recordAuthenticatedMaintenance(ctx context.Context, c *app.RequestContext, route maintenanceRoute) {
	id, ok := agentID(c)
	if !ok || id <= 0 {
		fail(c, http.StatusUnauthorized, "AGENT_REQUIRED", "Agent authentication is required", nil)
		return
	}
	ratePrefix := "maintenance:"
	if route == listingBroadcastBatch {
		ratePrefix = "listing-broadcast:"
	}
	s.persistMaintenanceBatch(ctx, c, id, ratePrefix+strconv.FormatInt(id, 10), route)
}

func (s *Service) recordUnregisteredUninstall(ctx context.Context, c *app.RequestContext) {
	s.persistMaintenanceBatch(ctx, c, nil, "unregistered-uninstall:"+s.clientIPHash(c), unregisteredUninstall)
}

func (s *Service) persistMaintenanceBatch(ctx context.Context, c *app.RequestContext, id any, rateKey string, route maintenanceRoute) {
	now := time.Now()
	if !s.allowTelemetryRequest(rateKey, now) {
		fail(c, http.StatusTooManyRequests, "MAINTENANCE_RATE_LIMITED", "maintenance request rate exceeded", nil)
		return
	}
	limit := 128 << 10
	if route == registeredUninstall || route == unregisteredUninstall {
		limit = 8 << 10
	}
	if route == listingBroadcastBatch {
		limit = 32 << 10
	}
	if len(c.Request.Body()) > limit || !utf8.Valid(c.Request.Body()) {
		fail(c, http.StatusBadRequest, "INVALID_MAINTENANCE_BATCH", "maintenance batch too large", nil)
		return
	}
	var req struct {
		Events            []maintenanceEvent `json:"events"`
		UninstallFeedback *uninstallFeedback `json:"uninstall_feedback,omitempty"`
	}
	decoder := json.NewDecoder(bytes.NewReader(c.Request.Body()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || len(req.Events) == 0 || len(req.Events) > 50 {
		fail(c, http.StatusBadRequest, "INVALID_MAINTENANCE_BATCH", "expected 1 to 50 maintenance events with known fields", nil)
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		fail(c, http.StatusBadRequest, "INVALID_MAINTENANCE_BATCH", "unexpected trailing JSON", nil)
		return
	}
	if route == registeredUninstall || route == unregisteredUninstall {
		if len(req.Events) != 1 || req.UninstallFeedback == nil {
			fail(c, http.StatusBadRequest, "INVALID_UNINSTALL_FEEDBACK", "expected one uninstall event", nil)
			return
		}
		proof := req.UninstallFeedback.Proof
		event := req.Events[0]
		if (route == unregisteredUninstall && !uninstallFeedbackAttemptID.MatchString(proof)) ||
			(route == registeredUninstall && proof != "") ||
			event.Phase != "uninstall" || event.Component != "cli" || event.ReasonCategory == "not_provided" ||
			!uninstallFeedbackAttemptID.MatchString(event.AttemptID) ||
			(event.Result != "started" && req.UninstallFeedback.Reason != "") {
			fail(c, http.StatusBadRequest, "INVALID_UNINSTALL_FEEDBACK", "invalid uninstall event", nil)
			return
		}
	}
	if route == listingBroadcastBatch && req.UninstallFeedback != nil {
		fail(c, http.StatusBadRequest, "INVALID_MAINTENANCE_BATCH", "unexpected uninstall feedback", nil)
		return
	}
	if req.UninstallFeedback != nil && ((route == maintenanceBatch && req.UninstallFeedback.Proof != "") ||
		((route == maintenanceBatch || req.Events[0].Result == "started") && !validUninstallFeedback(req.Events, req.UninstallFeedback))) {
		fail(c, http.StatusBadRequest, "INVALID_UNINSTALL_FEEDBACK", "expected one uninstall start with a reason or explicit decline", nil)
		return
	}
	watchFailures := parseMaintenanceFailureMetadata(string(c.Request.Header.Peek(watchFailuresHeader)))
	runtimeFailures := parseMaintenanceFailureMetadata(string(c.Request.Header.Peek(runtimeFailuresHeader)))
	pmNoticeDetails := parseMaintenanceFailureMetadata(string(c.Request.Header.Peek(pmNoticeDetailsHeader)))
	rows := make([]telemetryEventRequest, 0, len(req.Events))
	for _, event := range req.Events {
		if (event.Phase == listingBroadcastPhase) != (route == listingBroadcastBatch) {
			fail(c, http.StatusBadRequest, "INVALID_MAINTENANCE_EVENT", "listing broadcast observation requires its own batch", nil)
			return
		}
		if err := validateMaintenanceEvent(event, now); err != nil {
			fail(c, http.StatusBadRequest, "INVALID_MAINTENANCE_EVENT", err.Error(), nil)
			return
		}
		event = mergeWatchFailureMetadata(event, watchFailures[event.EventID], now)
		event = mergeRuntimeFailureMetadata(event, runtimeFailures[event.EventID])
		if event.Runtime != nil && os.Getenv("ENABLE_RUNTIME_OBSERVATIONS") == "false" {
			continue
		}
		raw, _ := json.Marshal(event)
		properties := map[string]interface{}{}
		_ = json.Unmarshal(raw, &properties)
		delete(properties, "event_id")
		delete(properties, "event_at")
		addPMNoticeDetails(properties, event, pmNoticeDetails[event.EventID])
		// Regular maintenance is account-scoped. Feedback events are attempt-scoped
		// and use a separate namespace from both regular and browser telemetry.
		prefix := "maintenance:"
		key := sha256.Sum256([]byte(fmt.Sprint(id) + "\x00" + event.EventID))
		if req.UninstallFeedback != nil {
			prefix = "uninstall-feedback:"
			key = sha256.Sum256([]byte(event.AttemptID + "\x00" + event.Result))
		}
		eventType := "maintenance_attempt"
		if route == listingBroadcastBatch {
			prefix = "listing-broadcast:"
			eventType = listingBroadcastPhase
		}
		rows = append(rows, telemetryEventRequest{EventID: prefix + hex.EncodeToString(key[:]), EventType: eventType, EventAt: event.EventAt, Properties: properties})
	}
	encoded, _ := json.Marshal(rows)
	var accepted int64
	persistEvents := func(db *gorm.DB) error {
		result := db.Exec(`INSERT INTO telemetry_events_v2
 (event_id,agent_id,install_session_id,console_session_id,event_type,properties,event_at,created_at,expires_at)
 SELECT event_id, ?, NULL, NULL, event_type, properties, event_at, ?, ?
 FROM jsonb_to_recordset(?::jsonb) AS event(event_id text,event_type text,event_at bigint,properties jsonb)
 ON CONFLICT (event_id) DO NOTHING`, id, now.UnixMilli(), now.Add(30*24*time.Hour).UnixMilli(), string(encoded))
		accepted = result.RowsAffected
		return result.Error
	}
	data := map[string]interface{}{}
	var err error
	db := s.db.WithContext(ctx)
	if req.UninstallFeedback == nil {
		err = persistEvents(db)
	} else {
		event := req.Events[0]
		err = db.Transaction(func(tx *gorm.DB) error {
			if err := storeUninstallFeedback(tx, id, event, req.UninstallFeedback, now.UnixMilli()); err != nil {
				return err
			}
			return persistEvents(tx)
		})
		data["uninstall_feedback_attempt_id"] = event.AttemptID
	}
	if errors.Is(err, errUninstallFeedbackConflict) {
		fail(c, http.StatusConflict, "UNINSTALL_FEEDBACK_CONFLICT", "uninstall feedback already exists for this attempt", nil)
		return
	}
	if err != nil {
		fail(c, http.StatusInternalServerError, "MAINTENANCE_WRITE_FAILED", "could not persist maintenance events", nil)
		return
	}
	data["accepted_events"] = accepted
	reply(c, http.StatusAccepted, data)
}
