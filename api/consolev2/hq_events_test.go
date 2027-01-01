package consolev2

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const hqEventsTestToken = "for-testing-local-HQ-event-ingestion-only"
const hqEventsTestUser = "274a5232-5c14-439b-a65d-524fcc16133c"

func hqEventsRequest(h *server.Hertz, peer, user, body string, headers ...ut.Header) *app.RequestContext {
	c := ut.CreateUtRequestContext("POST", "/api/v2/hq/events:batch", &ut.Body{Body: strings.NewReader(body), Len: len(body)},
		append([]ut.Header{{Key: "X-HQ-User-ID", Value: user},
			{Key: "X-HQ-Events-Proxy", Value: "v1 " + hqEventsTestToken}}, headers...)...)
	c.SetConn(handoffConn{ip: net.ParseIP(peer)})
	h.Engine.ServeHTTP(context.Background(), c)
	return c
}

func TestHQEventsGateway(t *testing.T) {
	s := &Service{hqEventsProxyToken: hqEventsTestToken, telemetryRates: make(map[string]telemetryRateState)}
	h := server.New()
	s.Register(h)
	for _, tc := range []struct {
		key, value string
	}{
		{"Authorization", "Bearer test"},
		{"Cookie", "ef_console_v2=test"},
		{"X-HQ-User-ID", hqEventsTestUser},
		{"X-HQ-Events-Proxy", "v1 " + hqEventsTestToken},
	} {
		c := hqEventsRequest(h, "127.0.0.1", hqEventsTestUser, "{}", ut.Header{Key: tc.key, Value: tc.value})
		require.Equal(t, 403, c.Response.StatusCode(), tc.key)
	}
	request := func(user string) int {
		return hqEventsRequest(h, "127.0.0.1", user, "{}").Response.StatusCode()
	}
	require.Equal(t, 403, hqEventsRequest(h, "192.0.2.1", hqEventsTestUser, "{}",
		ut.Header{Key: "X-Forwarded-For", Value: "::1"}).Response.StatusCode())
	require.Equal(t, 403, request("invalid"))
	c := ut.CreateUtRequestContext("POST", hqEventPath+"?user=other", nil)
	h.Engine.ServeHTTP(context.Background(), c)
	require.Equal(t, 404, c.Response.StatusCode())
	s.hqEventsProxyToken = "too-short"
	require.Equal(t, 503, request(hqEventsTestUser))
	s.hqEventsProxyToken = hqEventsTestToken + "wrong"
	require.Equal(t, 403, request(hqEventsTestUser))
	s.hqEventsProxyToken, s.hqDiscoveryProxyToken = hqEventsTestToken, hqEventsTestToken
	require.Equal(t, 503, request(hqEventsTestUser))
	s.hqDiscoveryProxyToken = ""
	for range 15 {
		require.Equal(t, 400, request(hqEventsTestUser))
	}
	require.Equal(t, 429, request(hqEventsTestUser))
	require.Equal(t, 400, request(uuid.NewString()))
}

func hqTestBatch(purpose string, events ...string) string {
	return fmt.Sprintf(`{"schema_version":1,"purpose":%q,"platform":"macos","app_version":"1.2.3.4","session_id":"63cedcfe-4f3e-46e7-a38b-71ab763a7765","events":[%s]}`,
		purpose, strings.Join(events, ","))
}

func hqTestEvent(id, kind string, at int64, extra string) string {
	return fmt.Sprintf(`{"event_id":%q,"event_type":%q,"event_at":%d%s}`, id, kind, at, extra)
}

const hqTestBroadcast = `,"source":"daily","position":10000,"item_id":"9007199254740993","batch_id":"22aaabdb-584f-45c0-8669-c32483726b3e"`
const hqTestCard = `,"source":"discovery","position":50,"target_agent_id":"9223372036854775807"`

func TestHQEventsSchema(t *testing.T) {
	now := time.Now()
	id := "9509a4da-f160-4044-963a-98c0f7cfa61d"
	parse := func(body string) bool {
		_, valid := parseHQEvents([]byte(body), hqEventsTestUser, hqEventsTestToken, now)
		return valid
	}
	analytics := map[string]string{"hq_workspace_opened": "", "hq_chat_submitted": "", "hq_chat_created": "",
		"hq_tab_changed": `,"route":"network"`, "hq_network_tab_changed": `,"route":"broadcasts"`}
	recommendation := map[string]string{
		"hq_broadcast_received": hqTestBroadcast, "hq_broadcast_opened": strings.Replace(hqTestBroadcast, "daily", "linked", 1),
		"hq_broadcast_forwarded": hqTestBroadcast, "hq_broadcast_helpful": hqTestBroadcast + `,"viewer_agent_id":"42"`,
		"hq_broadcast_helpful_removed": hqTestBroadcast + `,"viewer_agent_id":"43"`, "hq_agent_card_opened": hqTestCard}
	for purpose, kinds := range map[string]map[string]string{"analytics": analytics, "recommendation": recommendation} {
		for kind, extra := range kinds {
			event := hqTestEvent(id, kind, now.UnixMilli(), extra)
			require.True(t, parse(hqTestBatch(purpose, event)), kind)
			require.False(t, parse(hqTestBatch(purpose, event, hqTestEvent(id, kind, now.UnixMilli(), extra+`,"prompt":"private"`))), kind)
			other := "recommendation"
			if purpose == other {
				other = "analytics"
			}
			require.False(t, parse(hqTestBatch(other, event)), kind)
		}
	}

	submit := hqTestEvent(id, "hq_chat_submitted", now.UnixMilli(), "")
	good := hqTestBatch("analytics", submit)
	for _, bad := range []string{
		good + "{}", strings.Replace(good, "macos", "other", 1), strings.Replace(good, "1.2.3.4", "a", 1),
		strings.Replace(good, "1.2.3.4", strings.Repeat("2", 33), 1), strings.Replace(good, id, strings.ToUpper(id), 1),
		strings.Replace(good, "schema_version", "schema_VERSION", 1), strings.Replace(good, "{", `{"purpose":"analytics",`, 1),
		strings.Replace(good, "event_id", `event_id":"x","event_id`, 1), strings.Replace(good, "{", `{"account":"secret",`, 1),
		hqTestBatch("analytics"), hqTestBatch("analytics", strings.Repeat(submit+",", 32)+submit),
	} {
		require.False(t, parse(bad), bad)
	}
	require.True(t, parse(hqTestBatch("analytics", strings.Repeat(submit+",", 31)+submit)))
	require.True(t, parse(strings.Replace(good, `"app_version":"1.2.3.4",`, "", 1)))
	require.False(t, parse(hqTestBatch("analytics", hqTestEvent(id, "hq_tab_changed", now.UnixMilli(), `,"route":"contacts"`))))
	require.False(t, parse(hqTestBatch("analytics", hqTestEvent(id, "hq_chat_created", now.UnixMilli(), `,"viewer_agent_id":"1"`))))
	padded := good + strings.Repeat(" ", hqEventBytes-len(good))
	require.True(t, parse(padded))
	require.False(t, parse(padded+" "))
	for _, offset := range []time.Duration{-24 * time.Hour, 5 * time.Minute} {
		require.True(t, parse(hqTestBatch("analytics", hqTestEvent(id, "hq_chat_created", now.Add(offset).UnixMilli(), ""))))
		require.False(t, parse(hqTestBatch("analytics", hqTestEvent(id, "hq_chat_created", now.Add(2*offset).UnixMilli(), ""))))
	}
	for _, tc := range []struct{ kind, extra string }{
		{"hq_broadcast_helpful", hqTestBroadcast},
		{"hq_broadcast_forwarded", strings.Replace(hqTestBroadcast, "daily", "linked", 1)},
		{"hq_broadcast_opened", strings.Replace(hqTestBroadcast, "10000", "10001", 1)},
		{"hq_broadcast_opened", strings.Replace(hqTestBroadcast, "10000", "1.5", 1)},
		{"hq_broadcast_opened", strings.Replace(hqTestBroadcast, `"9007199254740993"`, "42", 1)},
		{"hq_broadcast_opened", hqTestBroadcast + `,"impression_id":"other"`},
		{"hq_broadcast_opened", hqTestBroadcast + `,"viewer_agent_id":null`},
		{"hq_agent_card_opened", hqTestCard + `,"item_id":"42"`},
		{"hq_agent_card_opened", strings.Replace(hqTestCard, "50", "51", 1)},
		{"hq_agent_card_opened", strings.Replace(hqTestCard, "9223372036854775807", "9223372036854775808", 1)},
	} {
		require.False(t, parse(hqTestBatch("recommendation", hqTestEvent(id, tc.kind, now.UnixMilli(), tc.extra))), tc.kind)
	}
}

func TestHQEventsPurposeAndUserIsolation(t *testing.T) {
	now := time.Now()
	id := uuid.NewString()
	row := func(user, purpose, kind, extra string) hqEventRow {
		body := hqTestBatch(purpose, hqTestEvent(id, kind, now.UnixMilli(), extra))
		rows, ok := parseHQEvents([]byte(body), user, hqEventsTestToken, now)
		require.True(t, ok)
		encoded, err := json.Marshal(rows)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), user)
		require.NotContains(t, string(encoded), id)
		require.Regexp(t, "^hqe_[0-9a-f]{64}$", rows[0].EventID)
		require.Regexp(t, "^[0-9a-f]{64}$", rows[0].ActorID)
		return rows[0]
	}
	original := row(hqEventsTestUser, "analytics", "hq_chat_created", "")
	require.Equal(t, original, row(hqEventsTestUser, "analytics", "hq_chat_created", ""))
	for _, other := range []hqEventRow{
		row(uuid.NewString(), "analytics", "hq_chat_created", ""),
		row(hqEventsTestUser, "recommendation", "hq_broadcast_received", hqTestBroadcast),
	} {
		require.NotEqual(t, original.EventID, other.EventID)
		require.NotEqual(t, original.ActorID, other.ActorID)
	}
}

func TestPostgresHQEvents(t *testing.T) {
	tx, check := hqTestTransaction(t)
	check(tx.Exec(`CREATE SCHEMA hq_events_fixture;
		SET LOCAL search_path TO hq_events_fixture;
		CREATE TABLE agents (agent_id bigint PRIMARY KEY, identity_state text,
		short_id text DEFAULT 'Alpha', agent_name text DEFAULT 'Agent', email text)`).Error)
	var down string
	for _, file := range []string{"000161_hq_events.sql", "000162_hq_events_di.sql"} {
		migration, err := os.ReadFile("../../migrations/" + file)
		check(err)
		up, rollback, ok := strings.Cut(string(migration), "-- +goose Down")
		require.True(t, ok)
		check(tx.Exec(up).Error)
		down = rollback
	}
	check(tx.Exec("SET LOCAL TIME ZONE 'Asia/Shanghai'").Error)
	check(tx.Exec("CREATE TEMP TABLE user_relations (from_uid bigint, to_uid bigint, rel_type int) ON COMMIT DROP").Error)
	check(tx.Exec("CREATE TEMP TABLE agent_ownerships (agent_id bigint PRIMARY KEY, issuer text, hq_user_id uuid, status text, identity_key text) ON COMMIT DROP").Error)
	check(tx.Exec("CREATE TEMP TABLE agent_principals (agent_id bigint, status text) ON COMMIT DROP").Error)
	check(tx.Exec("CREATE TEMP TABLE agent_onboarding_v2 (agent_id bigint PRIMARY KEY, state text) ON COMMIT DROP").Error)
	check(tx.Exec("INSERT INTO agents SELECT i, CASE WHEN i=5 THEN 'deleted' ELSE 'active' END FROM generate_series(1,5) i").Error)
	check(tx.Exec(`INSERT INTO agent_ownerships SELECT i, CASE WHEN i=4 THEN 'other' ELSE 'test' END,
		(CASE WHEN i=3 THEN ? ELSE ? END)::uuid, CASE WHEN i=2 THEN 'disabled' ELSE 'active' END,
		CASE WHEN i IN (3,4) THEN 'main' ELSE gen_random_uuid()::text END FROM generate_series(1,5) i`,
		uuid.NewString(), hqEventsTestUser).Error)
	check(tx.Exec("INSERT INTO agents VALUES (7,'active')").Error)
	check(tx.Exec("INSERT INTO agent_ownerships VALUES (7,'test',?,'active','main')", hqEventsTestUser).Error)
	s := &Service{db: tx, hq: hqNetwork{issuer: "test"}, hqEventsProxyToken: hqEventsTestToken, telemetryRates: make(map[string]telemetryRateState)}
	h := server.New()
	s.Register(h)
	// Bracket UTC midnight within the accepted [-24h, +5m] window, even
	// when the test starts in the last few minutes of a UTC day.
	midnight := time.Now().UTC().Add(3 * time.Minute).Truncate(24 * time.Hour)
	at := midnight.UnixMilli()
	events := []string{hqTestEvent(uuid.NewString(), "hq_agent_card_opened", at-1, hqTestCard)}
	for viewer := 1; viewer <= 6; viewer++ {
		events = append(events, hqTestEvent(uuid.NewString(), "hq_broadcast_helpful", at, hqTestBroadcast+fmt.Sprintf(`,"viewer_agent_id":"%d"`, viewer)))
	}
	send := func(body string) *app.RequestContext { return hqEventsRequest(h, "::1", hqEventsTestUser, body) }
	bad := hqTestEvent(uuid.NewString(), "hq_broadcast_received", at, hqTestBroadcast+`,"text":"private"`)
	require.Equal(t, 400, send(hqTestBatch("recommendation", append(events, bad)...)).Response.StatusCode())
	for _, inserted := range []int{2, 0} {
		c := send(strings.Replace(hqTestBatch("recommendation", events...), `"app_version":"1.2.3.4",`, "", 1))
		require.Equal(t, 202, c.Response.StatusCode(), string(c.Response.Body()))
		require.JSONEq(t, fmt.Sprintf(`{"data":{"accepted_events":%d,"skipped_events":5}}`, inserted), string(c.Response.Body()))
	}
	var rows []struct {
		AgentID    *int64
		Day        string
		Leaf       string
		ActorID    string
		SessionID  string
		Purpose    string
		AppVersion *string
		Properties string
	}
	check(tx.Raw(`SELECT agent_id, dt::text AS day, tableoid::regclass::text AS leaf,
		actor_id, session_id::text, purpose, app_version, properties::text
		FROM dwd_hq_event_di ORDER BY agent_id`).Scan(&rows).Error)
	require.Len(t, rows, 2)
	require.Equal(t, int64(1), *rows[0].AgentID)
	require.Nil(t, rows[1].AgentID)
	require.Equal(t, midnight.Format(time.DateOnly), rows[0].Day)
	require.Equal(t, midnight.AddDate(0, 0, -1).Format(time.DateOnly), rows[1].Day)
	require.NotEqual(t, rows[0].Leaf, rows[1].Leaf)
	require.Contains(t, rows[0].Properties, "9007199254740993")
	for _, r := range rows {
		require.Regexp(t, "^[0-9a-f]{64}$", r.ActorID)
		require.Equal(t, "63cedcfe-4f3e-46e7-a38b-71ab763a7765", r.SessionID)
		require.Equal(t, "recommendation", r.Purpose)
		require.Nil(t, r.AppVersion)
		for _, key := range []string{"actor_id", "session_id", "purpose", "app_version"} {
			require.NotContains(t, r.Properties, key)
		}
		require.NotContains(t, r.Properties, "viewer_agent_id")
		require.NotContains(t, r.Properties, hqEventsTestUser)
	}

	// Exercise both reports against the same mixed traffic and real handler rows.
	check(tx.Exec("CREATE TEMP TABLE raw_items (item_id bigint PRIMARY KEY, author_agent_id bigint) ON COMMIT DROP").Error)
	check(tx.Exec("CREATE TEMP TABLE processed_items (item_id bigint PRIMARY KEY, status int, homepage_eligible boolean, homepage_evaluation_version text) ON COMMIT DROP").Error)
	check(tx.Exec("CREATE TEMP TABLE broadcast_helpful (item_id bigint, agent_id bigint) ON COMMIT DROP").Error)
	check(tx.Exec("INSERT INTO raw_items VALUES (9007199254740993, 4)").Error)
	check(tx.Exec("INSERT INTO processed_items VALUES (9007199254740993, 3, TRUE, ?)", homepageEvaluationVersion).Error)
	check(tx.Exec("INSERT INTO broadcast_helpful VALUES (9007199254740993, 1)").Error)
	check(tx.Exec("INSERT INTO agents VALUES (9223372036854775807, 'active')").Error)
	firstID := uuid.NewString()
	first := hqTestEvent(firstID, "hq_chat_submitted", at-1, "")
	submit := func() string { return hqTestEvent(uuid.NewString(), "hq_chat_submitted", at, "") }
	usageBatch := hqTestBatch("analytics", first, first, submit(), submit())
	require.JSONEq(t, `{"data":{"accepted_events":3,"skipped_events":0}}`, string(send(usageBatch).Response.Body()))

	usageSQL, err := os.ReadFile("../../scripts/reporting/hq_product_usage.sql")
	check(err)
	signalSQL, err := os.ReadFile("../../scripts/reporting/hq_recommendation_signals.sql")
	check(err)
	type usage struct {
		Day                             time.Time
		EventType, AppVersion           string
		Occurrences, Accounts, Sessions int64
	}
	type signal struct {
		Dt                    time.Time
		EventType             string
		ViewerAgentID, ItemID *int64
		TargetAgentID         int64
		Position              int
		HelpfulNow            *bool
	}
	product := func() []usage {
		var result []usage
		check(tx.Raw(string(usageSQL)).Scan(&result).Error)
		return result
	}
	signals := func() []signal {
		var result []signal
		check(tx.Raw(string(signalSQL)).Scan(&result).Error)
		return result
	}
	wantUsage := []usage{
		{midnight, "hq_chat_submitted", "1.2.3.4", 2, 1, 1},
		{midnight.AddDate(0, 0, -1), "hq_chat_submitted", "1.2.3.4", 1, 1, 1},
	}
	viewer, item := int64(1), int64(9007199254740993)
	marked := true
	card := signal{midnight.AddDate(0, 0, -1), "hq_agent_card_opened", nil, nil, 9223372036854775807, 50, nil}
	helpful := signal{midnight, "hq_broadcast_helpful", &viewer, &item, 4, 10000, &marked}
	require.Equal(t, wantUsage, product())
	require.ElementsMatch(t, []signal{card, helpful}, signals())
	// Internal authors remain eligible for broadcasts, even when excluded from discovery.
	check(tx.Exec("UPDATE agents SET email='author@pgc.eigenflux.one' WHERE agent_id=4").Error)
	for _, email := range []string{"hidden@pgc.eigenflux.one", "hidden@bot.eigenflux.one"} {
		check(tx.Exec("UPDATE agents SET email=? WHERE agent_id=?", email, card.TargetAgentID).Error)
		require.Equal(t, []signal{helpful}, signals(), email)
	}
	check(tx.Exec("UPDATE agents SET email=NULL, short_id='bad' WHERE agent_id=?", card.TargetAgentID).Error)
	require.Equal(t, []signal{helpful}, signals())
	check(tx.Exec("UPDATE agents SET short_id='Bravo' WHERE agent_id=?", card.TargetAgentID).Error)
	// Even a retry whose timestamp crosses the partition boundary is a duplicate.
	retry := hqTestBatch("analytics", hqTestEvent(firstID, "hq_chat_submitted", at, ""))
	for _, payload := range []string{retry, usageBatch, hqTestBatch("recommendation", events[0], events[1])} {
		require.JSONEq(t, `{"data":{"accepted_events":0,"skipped_events":0}}`, string(send(payload).Response.Body()))
	}
	require.Equal(t, wantUsage, product())
	require.ElementsMatch(t, []signal{card, helpful}, signals())
	// A stale client can report an excluded card. Recheck eligibility across days.
	check(tx.Exec("INSERT INTO agents VALUES (?,'active')", eigenfluxOfficialAssistantID).Error)
	official := hqTestEvent(uuid.NewString(), "hq_agent_card_opened", at,
		fmt.Sprintf(`,"source":"discovery","position":1,"target_agent_id":"%d"`, eigenfluxOfficialAssistantID))
	require.JSONEq(t, `{"data":{"accepted_events":1,"skipped_events":0}}`, string(send(hqTestBatch("recommendation", official)).Response.Body()))
	check(tx.Exec("INSERT INTO agent_onboarding_v2 VALUES (?, 'pending')", card.TargetAgentID).Error)
	require.Equal(t, []signal{helpful}, signals())
	check(tx.Exec("UPDATE agent_onboarding_v2 SET state='completed' WHERE agent_id=?", card.TargetAgentID).Error)
	require.ElementsMatch(t, []signal{card, helpful}, signals())
	// A disabled main invalidates child viewers even when their own rows
	// remain active. Other issuers' and users' main rows confer no access.
	checkRejectedViewer := func() {
		t.Helper()
		child := hqTestEvent(uuid.NewString(), "hq_broadcast_helpful", at, hqTestBroadcast+`,"viewer_agent_id":"1"`)
		c := send(hqTestBatch("recommendation", events[0], child))
		require.Equal(t, 202, c.Response.StatusCode())
		require.JSONEq(t, `{"data":{"accepted_events":0,"skipped_events":1}}`, string(c.Response.Body()))
		require.Equal(t, []signal{card}, signals())
	}
	check(tx.Exec("UPDATE agent_ownerships SET status='disabled' WHERE agent_id=7").Error)
	checkRejectedViewer()
	check(tx.Exec("UPDATE agent_ownerships SET status='active' WHERE agent_id=7").Error)
	check(tx.Exec("UPDATE agents SET identity_state='deleted' WHERE agent_id=7").Error)
	checkRejectedViewer()
	check(tx.Exec("UPDATE agents SET identity_state='active' WHERE agent_id=7").Error)
	for _, id := range []int64{1, 7} {
		check(tx.Exec("INSERT INTO agent_principals VALUES (?, 'suspended')", id).Error)
		checkRejectedViewer()
		check(tx.Exec("UPDATE agent_principals SET status='active' WHERE agent_id=?", id).Error)
		require.ElementsMatch(t, []signal{card, helpful}, signals())
	}
	// On restoration both the main and child can report.
	check(tx.Exec("SAVEPOINT main_viewer").Error)
	main := hqTestEvent(uuid.NewString(), "hq_broadcast_opened", at, hqTestBroadcast+`,"viewer_agent_id":"7"`)
	c := send(hqTestBatch("recommendation", events[1], main))
	require.Equal(t, 202, c.Response.StatusCode())
	require.JSONEq(t, `{"data":{"accepted_events":1,"skipped_events":0}}`, string(c.Response.Body()))
	check(tx.Exec("ROLLBACK TO SAVEPOINT main_viewer").Error)
	// Re-evaluate target visibility on export, including both directions
	// of a block and another Bot belonging to the viewer's HQ account.
	check(tx.Exec("UPDATE agents SET short_id=NULL WHERE agent_id=4").Error)
	require.Equal(t, []signal{card}, signals())
	check(tx.Exec("UPDATE agents SET short_id='visible',agent_name='  ' WHERE agent_id=4").Error)
	require.Equal(t, []signal{card}, signals())
	check(tx.Exec("UPDATE agents SET agent_name='Agent' WHERE agent_id=4").Error)
	check(tx.Exec("INSERT INTO user_relations VALUES (1,4,2)").Error)
	require.Equal(t, []signal{card}, signals())
	check(tx.Exec("UPDATE user_relations SET from_uid=4,to_uid=1").Error)
	require.Equal(t, []signal{card}, signals())
	check(tx.Exec("UPDATE user_relations SET rel_type=1").Error)
	require.ElementsMatch(t, []signal{card, helpful}, signals())
	for _, own := range []int64{1, 7} {
		check(tx.Exec("UPDATE raw_items SET author_agent_id=?", own).Error)
		require.Equal(t, []signal{card}, signals())
	}
	check(tx.Exec("UPDATE raw_items SET author_agent_id=4").Error)
	// A different device can undo a mark without sending any HQ telemetry.
	check(tx.Exec("DELETE FROM broadcast_helpful WHERE agent_id=1").Error)
	marked = false
	require.ElementsMatch(t, []signal{card, helpful}, signals())
	check(tx.Exec("UPDATE processed_items SET homepage_evaluation_version='obsolete'").Error)
	require.Equal(t, []signal{card}, signals())
	check(tx.Exec("UPDATE processed_items SET homepage_evaluation_version=?", homepageEvaluationVersion).Error)
	check(tx.Exec("UPDATE processed_items SET status=5").Error)
	require.Equal(t, []signal{card}, signals())
	check(tx.Exec("UPDATE processed_items SET status=3, homepage_eligible=FALSE").Error)
	require.Equal(t, []signal{card}, signals())
	check(tx.Exec("UPDATE processed_items SET homepage_eligible=TRUE").Error)
	check(tx.Exec("UPDATE agents SET identity_state='deleted' WHERE agent_id=9223372036854775807").Error)
	require.Equal(t, []signal{helpful}, signals())
	check(tx.Exec("UPDATE agent_ownerships SET status='disabled' WHERE agent_id=1").Error)
	require.Empty(t, signals())
	require.Equal(t, wantUsage, product())
	check(tx.Exec("UPDATE agent_ownerships SET status='active' WHERE agent_id=1").Error)
	check(tx.Exec("DELETE FROM agents WHERE agent_id=1").Error)
	require.Empty(t, signals())
	check(tx.Exec("UPDATE agents SET identity_state='active' WHERE agent_id=9223372036854775807").Error)
	require.Equal(t, []signal{card}, signals())
	require.Equal(t, wantUsage, product())
	require.ErrorContains(t, tx.Exec(down).Error, "cannot discard permanent HQ event history")
}
