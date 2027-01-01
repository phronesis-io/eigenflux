package consolev2

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/hertz/pkg/app"
)

const (
	hqEventBytes = 32 << 10
	hqEventPath  = "/api/v2/hq/events:batch"
)

var hqAppVersion = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,3}$`)

type hqEventRow struct {
	telemetryEventRequest
	Viewer     string `json:"viewer,omitempty"`
	ActorID    string `json:"actor_id"`
	SessionID  string `json:"session_id"`
	Purpose    string `json:"purpose"`
	AppVersion string `json:"app_version,omitempty"`
}

// Object keys are exact and unique. A regular struct decoder accepts case
// aliases and repeated fields, including a second value for a viewer ID.
type hqEventFields map[string]json.RawMessage

func (f *hqEventFields) UnmarshalJSON(raw []byte) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	if start, err := d.Token(); err != nil || start != json.Delim('{') {
		return errors.New("expected HQ event object")
	}
	fields := hqEventFields{}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || fields[name] != nil {
			return errors.New("invalid HQ event key")
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return err
		}
		fields[name] = value
	}
	*f = fields
	return nil
}

// Every accepted field has a nonzero value. Unconsumed keys reject the event.
func takeHQField[T any](fields hqEventFields, key string) T {
	var value T
	raw := fields[key]
	delete(fields, key)
	if json.Unmarshal(raw, &value) != nil {
		var zero T
		return zero
	}
	return value
}

func parseHQEvents(raw []byte, user, secret string, now time.Time) ([]hqEventRow, bool) {
	var batch hqEventFields
	if len(raw) > hqEventBytes || !utf8.Valid(raw) || json.Unmarshal(raw, &batch) != nil {
		return nil, false
	}
	purpose := takeHQField[string](batch, "purpose")
	session := takeHQField[string](batch, "session_id")
	if !maintenanceOneOf(purpose, "analytics", "recommendation") || !hqUUID(session) ||
		takeHQField[int](batch, "schema_version") != 1 || takeHQField[string](batch, "platform") != "macos" {
		return nil, false
	}
	version := ""
	if _, present := batch["app_version"]; present {
		version = takeHQField[string](batch, "app_version")
		if len(version) > 32 || !hqAppVersion.MatchString(version) {
			return nil, false
		}
	}
	// Bound the number of decoded objects even for an array of tiny empty rows.
	events := json.NewDecoder(bytes.NewReader(batch["events"]))
	delete(batch, "events")
	if start, err := events.Token(); len(batch) != 0 || err != nil || start != json.Delim('[') {
		return nil, false
	}

	scope := purpose + "\x00" + user
	actor := keyedHash(secret, "actor\x00"+scope)
	rows := make([]hqEventRow, 0, 32)
	for events.More() {
		var fields hqEventFields
		if len(rows) >= 32 || events.Decode(&fields) != nil {
			return nil, false
		}
		id := takeHQField[string](fields, "event_id")
		var row hqEventRow
		row.EventType = takeHQField[string](fields, "event_type")
		row.EventAt = takeHQField[int64](fields, "event_at")
		if !hqUUID(id) || row.EventAt < now.Add(-24*time.Hour).UnixMilli() || row.EventAt > now.Add(5*time.Minute).UnixMilli() {
			return nil, false
		}
		row.EventID = "hqe_" + keyedHash(secret, "event\x00"+scope+"\x00"+id)
		row.ActorID, row.SessionID, row.Purpose, row.AppVersion = actor, session, purpose, version
		row.Properties = map[string]any{"schema_version": 1, "platform": "macos"}
		if !row.readProperties(purpose, fields) || len(fields) != 0 {
			return nil, false
		}
		rows = append(rows, row)
	}
	return rows, len(rows) != 0
}

func (r *hqEventRow) readProperties(purpose string, fields hqEventFields) bool {
	if purpose == "analytics" {
		switch r.EventType {
		case "hq_workspace_opened", "hq_chat_submitted", "hq_chat_created":
			return true
		case "hq_tab_changed", "hq_network_tab_changed":
			route := takeHQField[string](fields, "route")
			r.Properties["route"] = route
			if r.EventType == "hq_network_tab_changed" {
				return maintenanceOneOf(route, "universe", "broadcasts", "contacts", "delegation")
			}
			return maintenanceOneOf(route, "workspace", "boards", "network", "team", "brain", "settings")
		default:
			return false
		}
	}

	if _, present := fields["viewer_agent_id"]; present {
		r.Viewer = takeHQField[string](fields, "viewer_agent_id")
		if !canonicalPositiveNotificationID(r.Viewer) {
			return false
		}
		// The viewer FK becomes NULL on deletion. Never reclassify a
		// deleted viewer's events as account-only observations.
		r.Properties["viewer_bound"] = true
	}
	position := takeHQField[int](fields, "position")
	source := takeHQField[string](fields, "source")
	r.Properties["position"], r.Properties["source"] = position, source
	switch r.EventType {
	case "hq_agent_card_opened":
		target := takeHQField[string](fields, "target_agent_id")
		r.Properties["target_agent_id"] = target
		return source == "discovery" && position >= 1 && position <= 50 && canonicalPositiveNotificationID(target)
	case "hq_broadcast_helpful", "hq_broadcast_helpful_removed":
		if r.Viewer == "" {
			return false
		}
	case "hq_broadcast_received", "hq_broadcast_opened", "hq_broadcast_forwarded":
	default:
		return false
	}
	item := takeHQField[string](fields, "item_id")
	batch := takeHQField[string](fields, "batch_id")
	r.Properties["item_id"], r.Properties["batch_id"] = item, batch
	return canonicalPositiveNotificationID(item) && hqUUID(batch) && position >= 1 && position <= 10000 &&
		(source == "daily" || (r.EventType == "hq_broadcast_opened" && source == "linked"))
}

func (s *Service) recordHQEvents(ctx context.Context, c *app.RequestContext) {
	// The colon is literal. Refuse route parameters and query strings here too.
	if string(c.Request.RequestURI()) != hqEventPath {
		fail(c, http.StatusNotFound, "HQ_EVENTS_NOT_FOUND", "unknown HQ events route", nil)
		return
	}
	secret := s.hqEventsProxyToken
	if len(strings.TrimSpace(secret)) < 32 || maintenanceOneOf(secret, s.hqDiscoveryProxyToken, s.hq.secret, s.otpPepper, s.bootstrapSecret) {
		fail(c, http.StatusServiceUnavailable, "HQ_EVENTS_DISABLED", "HQ events unavailable", nil)
		return
	}
	headers := &c.Request.Header
	peer, _, err := net.SplitHostPort(c.RemoteAddr().String())
	user := string(headers.Peek("X-HQ-User-ID"))
	// PeekAll shares its backing array, so compare the proof before the next call.
	proofs := headers.PeekAll("X-HQ-Events-Proxy")
	if err != nil || !net.ParseIP(peer).IsLoopback() ||
		len(proofs) != 1 || subtle.ConstantTimeCompare(proofs[0], []byte("v1 "+secret)) != 1 ||
		len(headers.PeekAll("X-HQ-User-ID")) != 1 || !hqUUID(user) ||
		len(headers.PeekAll("Authorization")) != 0 || len(c.GetHeader("Cookie")) != 0 {
		fail(c, http.StatusForbidden, "HQ_EVENTS_PROXY_REQUIRED", "invalid HQ events gateway", nil)
		return
	}
	now := time.Now()
	if !s.allowTelemetryRequest("hq:"+keyedHash(secret, "rate\x00"+user), now) {
		fail(c, http.StatusTooManyRequests, "HQ_EVENTS_RATE_LIMITED", "HQ event request rate exceeded", nil)
		return
	}
	rows, ok := parseHQEvents(c.Request.Body(), user, secret, now)
	if !ok {
		fail(c, http.StatusBadRequest, "INVALID_HQ_EVENTS", "invalid HQ event batch", nil)
		return
	}
	events, err := json.Marshal(rows)
	if err != nil {
		fail(c, http.StatusInternalServerError, "HQ_EVENTS_ENCODING_FAILED", "could not encode HQ events", nil)
		return
	}
	var result struct {
		AcceptedEvents int64 `json:"accepted_events"`
		SkippedEvents  int64 `json:"skipped_events"`
	}
	// Reserve only eligible IDs, in a stable order for overlapping batches.
	// A failed insert rolls back its reservation. Retries on other days reuse it.
	// Suppress SQL parameter logging, including on failure, to protect the HQ UUID.
	err = s.authenticationDB(ctx).Raw(`
		WITH batch AS (
			SELECT * FROM jsonb_to_recordset(?::jsonb)
				AS e(event_id text, viewer bigint, event_type text, actor_id text, session_id uuid,
					purpose text, app_version text, properties jsonb, event_at bigint)
		), eligible AS (
			SELECT * FROM batch b WHERE b.viewer IS NULL OR EXISTS (
				SELECT 1 FROM agent_ownerships o JOIN agents a USING (agent_id)
				JOIN agent_ownerships root ON root.issuer=o.issuer AND root.hq_user_id=o.hq_user_id
					AND root.identity_key='main' AND root.status='active'
				JOIN agents m ON m.agent_id=root.agent_id AND m.identity_state='active'
				WHERE o.agent_id=b.viewer AND o.issuer=? AND o.issuer<>'' AND o.hq_user_id=?
					AND o.status='active' AND a.identity_state='active'
					AND NOT EXISTS (SELECT FROM agent_principals ap
						WHERE ap.agent_id IN (root.agent_id,o.agent_id) AND ap.status='suspended')
			)
		), reserved AS (
			INSERT INTO hq_event_keys (event_id)
			SELECT event_id FROM eligible ORDER BY event_id
			ON CONFLICT (event_id) DO NOTHING RETURNING event_id
		), inserted AS (
			INSERT INTO dwd_hq_event_di (dt, event_id, agent_id, event_type, actor_id, session_id,
				purpose, app_version, properties, event_at, created_at)
			SELECT DISTINCT ON (e.event_id) (to_timestamp(e.event_at / 1000.0) AT TIME ZONE 'UTC')::date,
				e.event_id, e.viewer, e.event_type, e.actor_id, e.session_id, e.purpose,
				e.app_version, e.properties, e.event_at, ?
			FROM eligible e JOIN reserved USING (event_id)
			ORDER BY e.event_id,e.event_at
			RETURNING 1
		)
		SELECT (SELECT count(*) FROM inserted) AS accepted_events,
			   (SELECT count(*) FROM batch) - (SELECT count(*) FROM eligible) AS skipped_events`,
		string(events), s.hq.issuer, user, now.UnixMilli()).Scan(&result).Error
	if err != nil {
		fail(c, http.StatusInternalServerError, "HQ_EVENTS_WRITE_FAILED", "could not persist HQ events", nil)
		return
	}
	reply(c, http.StatusAccepted, result)
}
