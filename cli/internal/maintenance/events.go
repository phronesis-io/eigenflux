// Package maintenance persists bounded, account-scoped maintenance observations.
package maintenance

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Retain one maximum-size Commission upload burst alongside ordinary maintenance.
const MaxEvents = 1024
const Retention = 7 * 24 * time.Hour

var ErrBusy = errors.New("maintenance state is busy")
var safeValue = regexp.MustCompile(`^[A-Za-z0-9_.+-]{0,128}$`)
var idValue = regexp.MustCompile(`^[a-f0-9]{32,64}$`)

type Scope struct {
	Home, Server, AgentID string
	listingBroadcast      bool
}
type Event struct {
	ListingBroadcast *ListingBroadcast `json:"listing_broadcast,omitempty"`

	Runtime        *RuntimeObservation   `json:"runtime,omitempty"`
	OuterLoop      *OuterLoopObservation `json:"outer_loop,omitempty"`
	Commission     *Commission           `json:"commission,omitempty"`
	Notification   *Notification         `json:"notification,omitempty"`
	EventID        string                `json:"event_id"`
	EventAt        int64                 `json:"event_at"`
	AttemptID      string                `json:"attempt_id"`
	Component      string                `json:"component"`
	Trigger        string                `json:"trigger"`
	Phase          string                `json:"phase"`
	Result         string                `json:"result"`
	Host           string                `json:"host,omitempty"`
	Mode           string                `json:"mode,omitempty"`
	FromVersion    string                `json:"from_version,omitempty"`
	ToVersion      string                `json:"to_version,omitempty"`
	RunningVersion string                `json:"running_version,omitempty"`
	ErrorCode      string                `json:"error_code,omitempty"`
	DurationMS     int64                 `json:"duration_ms,omitempty"`
	Source         string                `json:"source,omitempty"`
	Platform       string                `json:"platform,omitempty"`
	ReasonCategory string                `json:"reason_category,omitempty"`
	PMReadback     string                `json:"pm_notice_recheck,omitempty"`
}

// CLIAdoption retains installation evidence across queue flushes and host-owned restarts.
// Principal and endpoint are local fences and are never uploaded.
type CLIAdoption struct {
	Event       Event  `json:"event"`
	PrincipalID string `json:"principal_id"`
	Endpoint    string `json:"endpoint"`
}

type State struct {
	UploadPermissionRetryAt int64                     `json:"upload_permission_retry_at,omitempty"`
	UploadCredential        string                    `json:"upload_credential,omitempty"`
	NeedCaptureStarted      bool                      `json:"need_capture_started,omitempty"`
	NeedCaptures            map[string]NeedCaptureRun `json:"need_captures,omitempty"`
	PendingCLIAdoption      *CLIAdoption              `json:"pending_cli_adoption,omitempty"`
	RuntimeNextFlush        int64                     `json:"runtime_next_flush,omitempty"`
	RuntimeFailures         uint                      `json:"runtime_failures,omitempty"`
	Cycles                  map[string]Cycle          `json:"cycles,omitempty"`
	ReadAttempts            map[string]Event          `json:"read_attempts,omitempty"`
	Events                  []Event                   `json:"events"`
	Dropped                 uint64                    `json:"dropped"`
	LastAttempt             int64                     `json:"last_attempt"`
	NextFlush               int64                     `json:"next_flush"`
	Failures                int                       `json:"failures"`
	Attempts                map[string]Event          `json:"attempts,omitempty"`
}

func NewID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
func NewEvent(attempt, component, trigger, phase, result string) Event {
	sum := sha256.Sum256([]byte(attempt + "\x00" + component + "\x00" + phase + "\x00" + result))
	return Event{EventID: hex.EncodeToString(sum[:]), EventAt: time.Now().UnixMilli(), AttemptID: attempt, Component: component, Trigger: trigger, Phase: phase, Result: result}
}

// validPMNoticeDiagnostic accepts only fixed values, never provider text or IDs.
func validPMNoticeDiagnostic(result, code string) bool {
	switch result {
	case "main_deferred":
		return code == "main_busy"
	case "kept_silent":
		return code == "recheck_unavailable" || code == "recheck_inconclusive"
	case "fallback_selected":
		return code == "main_unavailable" || code == "main_missed"
	case "fallback_unavailable":
		return code == "desktop_unavailable"
	case "summary_synced", "main_checkpointed", "fallback_queued", "desktop_checkpointed", "desktop_submitted":
		return code == ""
	case "fallback_stage_failed", "fallback_enqueue_failed":
		return code == "local_write_failed" || code == "queue_full" || code == "invalid_desktop_target"
	case "fallback_release_failed",
		"desktop_checkpoint_failed", "desktop_receipt_write_failed":
		return code == "local_write_failed"
	case "desktop_setup_blocked", "desktop_retry_pending", "desktop_submission_unknown":
		return contains([]string{"timeout", "cancelled", "permission_denied", "permission_required",
			"helper_missing", "unsupported_platform", "provider_failed", "setting_unavailable", "setup_required",
			"registration", "winrt_load", "notifier_create", "setting_read", "toast_xml", "toast_create",
			"toast_show", "service_name_unavailable"}, code)
	default:
		return false
	}
}

func Validate(e Event) error {
	if !idValue.MatchString(e.EventID) || !idValue.MatchString(e.AttemptID) {
		return errors.New("invalid maintenance identity")
	}
	if e.Phase == ListingBroadcastPhase {
		return validateListingBroadcast(e)
	}
	if e.ListingBroadcast != nil {
		return errors.New("listing broadcast metadata requires listing broadcast phase")
	}
	if e.PMReadback != "" && e.Phase != "pm_owner_notice" {
		return errors.New("PM readback requires PM owner notice phase")
	}
	if e.Phase == "environment" || e.Phase == "cycle" || e.Phase == "lifecycle" {
		return ValidateRuntime(e)
	}
	if e.Runtime != nil {
		return fmt.Errorf("runtime metadata requires runtime phase")
	}
	if e.OuterLoop != nil {
		return validateOuterLoop(e)
	}
	if e.Phase == "commission" {
		return ValidateCommission(e)
	}
	if e.Commission != nil {
		return errors.New("commission metadata requires commission phase")
	}
	if e.Phase == "notification" {
		return validateNotification(e)
	}
	if e.Notification != nil {
		return errors.New("notification metadata requires notification phase")
	}
	if e.Phase == "pm_notice_diagnostic" {
		if e.Component != "watch" || e.Trigger != "auto" || e.Source != "codex" ||
			!contains([]string{"darwin", "windows", "linux"}, e.Platform) || !safeValue.MatchString(e.FromVersion) ||
			e.Host != "" || e.Mode != "" || e.ToVersion != "" || e.RunningVersion != "" ||
			e.ReasonCategory != "" || e.DurationMS != 0 || !validPMNoticeDiagnostic(e.Result, e.ErrorCode) {
			return errors.New("invalid PM notice diagnostic")
		}
		return nil
	}
	if e.Phase == "pm_owner_notice" {
		main := e.Component == "watch" && e.Source == "codex" && contains([]string{"darwin", "windows", "linux"}, e.Platform) && contains([]string{"submitted", "unconfirmed"}, e.Result)
		desktop := e.Component == "notifier" && contains([]string{"watch", "heartbeat"}, e.Source) && contains([]string{"darwin", "windows"}, e.Platform) && contains([]string{"submitted", "disabled", "failed"}, e.Result)
		hasDetails := e.ReasonCategory != "" || e.ErrorCode != "" || e.PMReadback != ""
		detailsOK := !hasDetails || (main && e.Result == "unconfirmed" &&
			contains([]string{"pre_submit", "submit", "readback"}, e.ReasonCategory) &&
			e.ErrorCode != "" && (CommissionBridgeCode(e.ErrorCode) == e.ErrorCode ||
			contains([]string{"invalid_receipt", "turn_failed", "empty_final"}, e.ErrorCode)) &&
			(e.PMReadback == "" || e.ReasonCategory == "readback" &&
				contains([]string{"delivered", "failed", "no_final", "inconclusive"}, e.PMReadback)))
		if !detailsOK || (!main && !desktop) || e.Trigger != "auto" || !safeValue.MatchString(e.FromVersion) ||
			e.Host != "" || e.Mode != "" || e.ToVersion != "" || e.RunningVersion != "" ||
			e.DurationMS != 0 {
			return errors.New("invalid PM owner notice observation")
		}
		return nil
	}
	if e.Phase == "uninstall" {
		if !contains([]string{"cli", "skills", "plugin", "scheduler", "notifier"}, e.Component) || e.Trigger != "manual" || !contains([]string{"started", "removed", "partial", "failed", "blocked"}, e.Result) {
			return errors.New("invalid uninstall category")
		}
		if !contains([]string{"agent", "manual"}, e.Source) || !contains([]string{"darwin", "windows", "linux"}, e.Platform) || !contains([]string{"not_provided", "declined", "other", "usability", "cost", "performance", "privacy", "no_longer_needed"}, e.ReasonCategory) {
			return errors.New("invalid uninstall metadata")
		}
		if !safeValue.MatchString(e.Host) || !safeValue.MatchString(e.FromVersion) || !safeValue.MatchString(e.ErrorCode) || e.DurationMS < 0 || e.DurationMS > int64(24*time.Hour/time.Millisecond) || e.Mode != "" && e.Mode != "skill" && e.Mode != "plugin" {
			return errors.New("invalid uninstall observation")
		}
		if e.ToVersion != "" || e.RunningVersion != "" {
			return errors.New("uninstall cannot claim runtime adoption")
		}
		return nil
	}
	if e.Source != "" || e.Platform != "" || e.ReasonCategory != "" {
		return errors.New("uninstall metadata requires uninstall phase")
	}
	if !contains([]string{"cli", "skills", "plugin", "scheduler"}, e.Component) || !contains([]string{"auto", "manual", "adoption"}, e.Trigger) {
		return errors.New("invalid maintenance component or trigger")
	}
	if !contains([]string{"check", "download", "verify", "probe", "install", "execute", "adoption", "load", "read", "migration"}, e.Phase) || !contains([]string{"started", "no_update", "installed", "executed", "runtime_ready", "loaded", "rules_read", "verified", "failed", "rolled_back", "restart_required", "blocked", "waiting_online", "not_installed"}, e.Result) {
		return errors.New("invalid maintenance phase or result")
	}
	if (e.Result == "runtime_ready" || e.Result == "executed") && e.Component != "cli" || e.Result == "rules_read" && e.Component != "skills" || e.Result == "loaded" && e.Component != "plugin" || e.Result == "verified" && e.Component != "scheduler" {
		return fmt.Errorf("result does not belong to component")
	}
	if e.Mode != "" && e.Mode != "skill" && e.Mode != "plugin" {
		return errors.New("invalid maintenance mode")
	}
	for _, s := range []string{e.Host, e.FromVersion, e.ToVersion, e.RunningVersion, e.ErrorCode} {
		if !safeValue.MatchString(s) {
			return errors.New("invalid maintenance metadata")
		}
	}
	if (e.Result == "runtime_ready" || e.Result == "executed" || e.Result == "loaded") && (e.ToVersion == "" || e.RunningVersion != e.ToVersion) {
		return fmt.Errorf("runtime observation requires matching target and running version")
	}
	if e.Result == "rules_read" && e.ToVersion == "" {
		return fmt.Errorf("rules read requires the observed revision")
	}
	if e.DurationMS < 0 || e.DurationMS > int64(24*time.Hour/time.Millisecond) {
		return errors.New("invalid maintenance duration")
	}
	return nil
}
func contains(values []string, v string) bool {
	for _, s := range values {
		if s == v {
			return true
		}
	}
	return false
}
func (s Scope) path() (string, error) {
	if !filepath.IsAbs(s.Home) || s.Server == "" || s.AgentID == "" {
		return "", errors.New("maintenance requires absolute Home, server and Agent identity")
	}
	sum := sha256.Sum256([]byte(s.Server + "\x00" + s.AgentID))
	suffix := "-events.json"
	if s.listingBroadcast {
		suffix = "-listing-broadcast.json"
	}
	return filepath.Join(s.Home, "maintenance", hex.EncodeToString(sum[:16])+suffix), nil
}
func prune(st *State, now time.Time) {
	pruneNeedCaptures(st, now)
	if st.PendingCLIAdoption != nil && st.PendingCLIAdoption.Event.EventAt < now.Add(-Retention).UnixMilli() {
		st.PendingCLIAdoption = nil
	}
	for id, c := range st.Cycles {
		if c.StartedAt < now.Add(-Retention).UnixMilli() {
			delete(st.Cycles, id)
		}
	}
	for key, receipt := range st.Attempts {
		if _, ok := st.Cycles[receipt.AttemptID]; !ok && strings.HasPrefix(key, stageFailureAttemptPrefix) {
			delete(st.Attempts, key)
		}
	}
	var receipts []Event
	for id, e := range st.ReadAttempts {
		if e.EventAt < now.Add(-Retention).UnixMilli() {
			delete(st.ReadAttempts, id)
		} else {
			receipts = append(receipts, e)
		}
	}
	sort.Slice(receipts, func(i, j int) bool { return receipts[i].EventAt < receipts[j].EventAt })
	if len(receipts) > 32 {
		for _, e := range receipts[:len(receipts)-32] {
			delete(st.ReadAttempts, e.AttemptID)
		}
	}
	kept := st.Events[:0]
	for _, e := range st.Events {
		if e.EventAt < now.Add(-Retention).UnixMilli() {
			st.Dropped++
		} else {
			kept = append(kept, e)
		}
	}
	st.Events = kept
	if len(st.Events) > MaxEvents {
		// New runtime telemetry must not evict pre-existing maintenance evidence.
		excess := len(st.Events) - MaxEvents
		kept := st.Events[:0]
		for _, event := range st.Events {
			if excess > 0 && event.Runtime != nil {
				excess--
				st.Dropped++
				continue
			}
			kept = append(kept, event)
		}
		st.Events = kept
		if excess > 0 {
			st.Dropped += uint64(excess)
			st.Events = st.Events[excess:]
		}
	}
}
func update(s Scope, fn func(*State) error) error {
	path, err := s.path()
	if err != nil {
		return err
	}
	if s.listingBroadcast {
		return updatePathWithWait(path, 0, fn)
	}
	return updatePath(path, fn)
}

// updatePath shares the existing bounded OS lock and atomic replacement protocol.
func updatePath(path string, fn func(*State) error) error {
	return updatePathWithWait(path, 300*time.Millisecond, fn)
}

func updatePathWithWait(path string, wait time.Duration, fn func(*State) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	deadline := time.Now().Add(wait)
	for {
		ok, e := tryLockFile(lock)
		if e != nil {
			return e
		}
		if ok {
			break
		}
		if wait == 0 || time.Now().After(deadline) {
			return ErrBusy
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer unlockFile(lock)
	var st State
	b, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(b, &st); err != nil {
			return fmt.Errorf("invalid maintenance state: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if st.ReadAttempts == nil {
		st.ReadAttempts = map[string]Event{}
	}
	if st.Attempts == nil {
		st.Attempts = map[string]Event{}
	}
	prune(&st, time.Now())
	if err = fn(&st); err != nil {
		return err
	}
	prune(&st, time.Now())
	b, err = json.Marshal(st)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".maintenance-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err == nil {
		err = ce
	}
	if err != nil {
		return err
	}
	if err = replaceFile(f.Name(), path); err != nil {
		return err
	}
	return syncParentDir(filepath.Dir(path))
}
func Record(s Scope, e Event) error {
	return record(s, e, nil)
}

// RecordCLIAdoption atomically queues the installation event and its restart context.
func RecordCLIAdoption(s Scope, e Event, principal, endpoint string) error {
	if e.Component != "cli" || e.Result != "installed" || e.ToVersion == "" || endpoint == "" {
		return errors.New("invalid CLI adoption context")
	}
	return record(s, e, &CLIAdoption{Event: e, PrincipalID: principal, Endpoint: endpoint})
}

func record(s Scope, e Event, adoption *CLIAdoption) error {
	if (e.Phase == ListingBroadcastPhase) != s.listingBroadcast {
		return errors.New("maintenance observation in wrong journal")
	}
	if err := Validate(e); err != nil {
		return err
	}
	return update(s, func(st *State) error {
		for _, old := range st.Events {
			if old.EventID == e.EventID {
				return nil
			}
		}
		st.Events = append(st.Events, e)
		st.Attempts[e.Component] = e
		if adoption != nil {
			st.PendingCLIAdoption = adoption
		}
		if pending := st.PendingCLIAdoption; pending != nil && e.Component == "cli" && e.Phase == "execute" && e.Result == "executed" && e.AttemptID == pending.Event.AttemptID && e.ToVersion == pending.Event.ToVersion {
			st.PendingCLIAdoption = nil
		}
		if e.Component == "skills" && e.Phase == "install" && (e.Result == "installed" || e.Result == "no_update") {
			st.ReadAttempts[e.AttemptID] = e
		}
		return nil
	})
}
func LastAttempt(s Scope, component string) (Event, error) {
	var e Event
	err := update(s, func(st *State) error { e = st.Attempts[component]; return nil })
	return e, err
}
func Snapshot(s Scope) (State, error) {
	var result State
	err := update(s, func(st *State) error { result = *st; return nil })
	return result, err
}
func Due(s Scope, now time.Time, interval time.Duration) (bool, error) {
	var due bool
	err := update(s, func(st *State) error {
		due = st.LastAttempt == 0 || now.UnixMilli() < st.LastAttempt || now.Sub(time.UnixMilli(st.LastAttempt)) >= interval
		return nil
	})
	return due, err
}
func MarkAttempt(s Scope, now time.Time) error {
	return update(s, func(st *State) error { st.LastAttempt = now.UnixMilli(); return nil })
}

// Flush sends at most one batch. Network work is outside the state lock; stable
// event IDs make overlapping flushes harmless. Only acknowledged IDs are removed.
func Flush(s Scope, now time.Time, send func([]Event) error) error {
	return flush(s, now, "", "", false, send)
}

// ErrUploadOnboarding indicates that the current credential cannot upload maintenance.
var ErrUploadOnboarding = errors.New("maintenance upload requires onboarding")

// Recheck occasionally because onboarding can grant scopes to an existing
// token without changing the locally cached credential.
const uploadPermissionRetry = 30 * time.Minute

// FlushForCredential defers background uploads when onboarding limits access.
func FlushForCredential(s Scope, now time.Time, credential string, restricted bool, send func([]Event) error) error {
	return flush(s, now, "", credential, restricted, send)
}

// FlushUninstall prioritizes the current physical attempt before the CLI leaves.
// It does not drain unrelated history or inherit automatic-maintenance backoff.
func FlushUninstall(s Scope, now time.Time, attempt string, send func([]Event) error) error {
	if !idValue.MatchString(attempt) {
		return errors.New("invalid uninstall flush attempt")
	}
	return flush(s, now, attempt, "", false, send)
}

func flush(s Scope, now time.Time, uninstallAttempt, credential string, restricted bool, send func([]Event) error) error {
	var batch []Event
	runtimeBatch := false
	if err := update(s, func(st *State) error {
		if credential != "" {
			if st.UploadCredential != credential {
				st.UploadCredential = credential
				st.UploadPermissionRetryAt = 0
				if restricted {
					st.UploadPermissionRetryAt = now.Add(uploadPermissionRetry).UnixMilli()
				}
			}
			if now.UnixMilli() < st.UploadPermissionRetryAt {
				return nil
			}
		}
		if !s.listingBroadcast {
			if err := reconcileObservationQueue(s, st, nil); err != nil {
				observationRecoveryDiagnostic()
			}
		}
		// Older servers reject unknown runtime fields. Never mix them with existing
		// maintenance events or let runtime backoff block legacy observations.
		runtimeBatch = uninstallAttempt == "" && len(st.Events) > 0
		for _, event := range st.Events {
			if event.Runtime == nil {
				runtimeBatch = false
				break
			}
		}
		nextFlush := st.NextFlush
		if runtimeBatch {
			nextFlush = st.RuntimeNextFlush
		}
		if uninstallAttempt == "" && now.UnixMilli() < nextFlush {
			return nil
		}
		for _, event := range st.Events {
			if uninstallAttempt == "" && (event.Runtime != nil) != runtimeBatch {
				continue
			}
			if uninstallAttempt != "" && (event.Phase != "uninstall" || event.AttemptID != uninstallAttempt) {
				continue
			}
			batch = append(batch, event)
			if len(batch) == 50 {
				break
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if len(batch) == 0 {
		return nil
	}
	sendErr := send(batch)
	err := update(s, func(st *State) error {
		if credential != "" && errors.Is(sendErr, ErrUploadOnboarding) {
			if st.UploadCredential == credential {
				st.UploadPermissionRetryAt = now.Add(uploadPermissionRetry).UnixMilli()
			}
			return nil
		}
		if sendErr != nil {
			if runtimeBatch {
				st.RuntimeFailures++
				if st.RuntimeFailures > 8 {
					st.RuntimeFailures = 8
				}
				st.RuntimeNextFlush = now.Add(time.Duration(1<<st.RuntimeFailures) * time.Second).UnixMilli()
				return nil
			}
			st.Failures++
			if st.Failures > 8 {
				st.Failures = 8
			}
			st.NextFlush = now.Add(time.Duration(1<<st.Failures) * time.Second).UnixMilli()
			return nil
		}
		if credential != "" && st.UploadCredential == credential {
			st.UploadPermissionRetryAt = 0
		}
		ids := map[string]bool{}
		for _, e := range batch {
			ids[e.EventID] = true
		}
		if runtimeBatch {
			if err := reconcileObservationQueue(s, st, ids); err != nil {
				observationRecoveryDiagnostic()
			}
		}
		kept := st.Events[:0]
		for _, e := range st.Events {
			if !ids[e.EventID] {
				kept = append(kept, e)
			}
		}
		st.Events = kept
		if runtimeBatch {
			st.RuntimeNextFlush = 0
			st.RuntimeFailures = 0
		} else {
			st.NextFlush = 0
			st.Failures = 0
		}
		return nil
	})
	if err != nil {
		return err
	}
	if credential != "" && errors.Is(sendErr, ErrUploadOnboarding) {
		return nil
	}
	return sendErr
}

// ReadAttempt retains bounded plan receipts across overlapping same-revision
// heartbeats. Successful uploads must not erase an Agent's in-flight plan.
func ReadAttempt(s Scope, id string) (Event, bool, error) {
	var e Event
	var ok bool
	err := update(s, func(st *State) error { e, ok = st.ReadAttempts[id]; return nil })
	return e, ok, err
}
