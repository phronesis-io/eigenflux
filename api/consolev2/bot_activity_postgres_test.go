package consolev2

import (
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
)

const botActivityTestPath = "/api/v2/console/home/bot-activity"

func testBotActivity(t *testing.T, svc *Service, h *server.Hertz, cookie ut.Header,
	owner, peer, other int64, shortID, peerShortID string, now int64) {
	t.Helper()
	db := svc.db
	tx := db.Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	svc.db = tx
	t.Cleanup(func() { svc.db = db; tx.Rollback() })
	exec := func(sql string, args ...any) {
		t.Helper()
		if err := tx.Exec(sql, args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	var cursor string
	var dayStart, todayCount int64
	read := func(query string, size int, more bool) []map[string]any {
		t.Helper()
		status, payload, _ := performJSON(t, h, http.MethodGet, botActivityTestPath+query, nil, cookie)
		if status != http.StatusOK || strings.Contains(fmt.Sprint(payload), "secret-marker") {
			t.Fatalf("unexpected response or private data: %d %#v", status, payload)
		}
		data := responseData(t, payload)
		dayStart = int64(data["day_start"].(float64))
		todayCount = int64(data["today_count"].(float64))
		events, ok := data["events"].([]any)
		cursor, _ = data["next_cursor"].(string)
		if !ok || len(events) != size || data["has_more"] != more || (cursor != "") != more ||
			data["agent_id"] != strconv.FormatInt(owner, 10) || data["short_id"] != shortID {
			t.Fatalf("query %q: expected %d events, has_more=%t, got %#v", query, size, more, data)
		}
		rows := make([]map[string]any, len(events))
		seen := map[string]bool{}
		for i, event := range events {
			row := event.(map[string]any)
			id, _ := row["id"].(string)
			if id == "" || seen[id] {
				t.Fatalf("missing or duplicate event ID: %#v", row)
			}
			seen[id] = true
			rows[i] = row
		}
		return rows
	}

	proxy := hqDiscoveryRequest(h, "127.0.0.1", botActivityTestPath, discoveryTestUser, "v1 "+discoveryTestToken)
	if proxy.Response.StatusCode() != http.StatusUnauthorized {
		t.Fatal("a discovery-only identity must not read private Bot activity")
	}
	for _, query := range []string{"limit=0", "limit=101", "limit=invalid", "cursor=invalid",
		fmt.Sprintf("cursor=%d/profile:%d:1", now, other), fmt.Sprintf("cursor=%d/profile:%d:x", now, owner)} {
		status, payload, _ := performJSON(t, h, http.MethodGet, botActivityTestPath+"?"+query, nil, cookie)
		if status != http.StatusBadRequest {
			t.Fatalf("query %q: %d %#v", query, status, payload)
		}
	}

	// Other Bots, empty pulls, stale events and conversations without messages are invisible.
	exec(`INSERT INTO agent_activity_log (log_id,agent_id,event_type,detail,created_at) VALUES
		(?,?,'feed_pull','{"count":42}',?), (?,?,'feed_pull','{"count":0}',?),
		(?,?,'feed_pull','{"count":3}',?), (?,?,'feedback','{"count":1}',?)`,
		owner+10, other, now, owner+11, owner, now, owner+12, owner, now-(25*time.Hour).Milliseconds(), owner+13, owner, now)
	exec(`INSERT INTO conversations (conv_id,participant_a,participant_b,initiator_id,last_sender_id,origin_type,origin_id,msg_count,updated_at)
		VALUES (?,?,?,?,?,'friend',0,0,?)`, owner+20, owner, other, owner, owner, now)
	read("", 0, false)
	if todayCount != 0 || dayStart != homeDiscoveryDayStart(time.Now(), time.UTC) {
		t.Fatalf("unexpected empty day %d count %d", dayStart, todayCount)
	}
	// A recent topic change on an old conversation and private-only profile
	// changes must not appear as a new encounter or a public Card update.
	exec(`UPDATE conversations SET msg_count=1 WHERE conv_id=?`, owner+20)
	exec(`INSERT INTO private_messages (msg_id,conv_id,sender_id,receiver_id,content,created_at)
		VALUES (?,?,?,?,'secret-marker old',?)`, owner+15, owner+20, owner, other, now-(25*time.Hour).Milliseconds())
	exec(`INSERT INTO agent_profile_change_events (agent_id,source_version,actor_type,changed_paths,created_at)
		VALUES (?,1,'human','["geo","timezone","current_focus"]',?)`, owner, now)
	read("", 0, false)
	status, payload, _ := performJSON(t, h, http.MethodGet, botActivityTestPath+"?agent_id="+strconv.FormatInt(other, 10), nil, cookie)
	if status != http.StatusBadRequest && (status != http.StatusOK || responseData(t, payload)["agent_id"] != strconv.FormatInt(owner, 10) ||
		len(responseData(t, payload)["events"].([]any)) != 0) {
		t.Fatalf("a query parameter changed the authorized Bot: %d %#v", status, payload)
	}

	ownItem, peerItem, conv := owner+21, owner+22, owner+23
	profileAt := now - (23 * time.Hour).Milliseconds()
	exec(`INSERT INTO agent_profile_change_events (agent_id,source_version,actor_type,changed_paths,reason,created_at)
		VALUES (?,2,'human','["agent_description","geo"]','secret-marker audit',?), (?,2,'human','["agent_name"]','',?)`,
		owner, profileAt, other, now)
	exec(`INSERT INTO agent_activity_log (log_id,agent_id,event_type,detail,created_at)
		VALUES (?,?,'feed_pull','{"count":7}',?)`, owner+14, owner, now-5000)
	exec(`INSERT INTO raw_items (item_id,author_agent_id,raw_content,created_at)
		VALUES (?,?,'my publication',?), (?,?,'original post',?)`, ownItem, owner, now-4000, peerItem, peer, now-6000)
	exec(`INSERT INTO processed_items (item_id,status,updated_at) VALUES (?,3,?), (?,3,?)`, ownItem, now, peerItem, now)
	exec(`INSERT INTO agent_cards (agent_id,public_card,private_card,generated_at)
		VALUES (?, '{"agent_description":"public bio"}', '{"agent_description":"secret-marker card"}', ?)`, peer, now)
	exec(`INSERT INTO conversations (conv_id,participant_a,participant_b,initiator_id,last_sender_id,origin_type,origin_id,msg_count,updated_at)
		VALUES (?,?,?,?,?,'broadcast',?,2,?)`, conv, owner, peer, owner, peer, peerItem, now-2500)
	exec(`INSERT INTO private_messages (msg_id,conv_id,sender_id,receiver_id,content,created_at)
		VALUES (?,?,?,?,'secret-marker outgoing',?), (?,?,?,?,'secret-marker incoming',?)`,
		owner+24, conv, owner, peer, now-3000, owner+25, conv, peer, owner, now-2500)
	exec(`INSERT INTO user_relations (from_uid,to_uid,rel_type,created_at) VALUES (?,?,1,?), (?,?,1,?)`,
		owner, peer, now-2000, peer, owner, now-2000)
	if got := read("", 6, false)[1]; got["type"] != "encounter" || got["created_at"] != float64(now-2500) {
		t.Fatalf("missing conversation encounter: %#v", got)
	}
	t.Run("communication disabled", func(t *testing.T) {
		svc.enableCommunication = false
		defer func() { svc.enableCommunication = true }()
		for _, row := range read("", 3, false) {
			if row["counterpart_id"] != nil {
				t.Fatalf("disabled communication exposed a peer: %#v", row)
			}
		}
	})
	// A later exposure to the same author updates a single encounter.
	exec(`INSERT INTO agent_feed_exposures (agent_id,source_type,source_id,content_class,author_agent_id,first_seen_at,last_seen_at)
		VALUES (?,'broadcast',?,'ugc',?,?,?)`, owner, peerItem, peer, now-6000, now-1000)
	rows := read("", 6, false)
	for i, want := range []struct {
		kind string
		at   int64
	}{
		{"encounter", now - 1000}, {"friend", now - 2000}, {"reply", now - 3000},
		{"broadcast", now - 4000}, {"received", now - 5000}, {"profile", profileAt},
	} {
		if rows[i]["type"] != want.kind || rows[i]["created_at"] != float64(want.at) {
			t.Fatalf("event %d: want %v, got %#v", i, want, rows[i])
		}
	}
	for _, row := range rows[:2] {
		if row["counterpart_id"] != strconv.FormatInt(peer, 10) || row["counterpart_short_id"] != peerShortID ||
			row["counterpart_name"] != "Demand Contract Agent" {
			t.Fatalf("wrong counterpart: %#v", row)
		}
	}
	if rows[0]["counterpart_description"] != "public bio" || rows[4]["received_count"] != float64(7) ||
		rows[2]["broadcast_id"] != strconv.FormatInt(peerItem, 10) || rows[2]["broadcast_content"] != "original post" ||
		rows[3]["broadcast_id"] != strconv.FormatInt(ownItem, 10) || rows[3]["broadcast_content"] != "my publication" {
		t.Fatalf("incorrect activity details: %#v", rows)
	}
	if !reflect.DeepEqual(read("?limit=1", 1, true), rows[:1]) || !reflect.DeepEqual(read("?limit=6", 6, false), rows) {
		t.Fatal("limiting a repeat read changed the event order or identity")
	}
	for _, pair := range [][2]int64{{owner, peer}, {peer, owner}} {
		exec(`INSERT INTO user_relations (from_uid,to_uid,rel_type,created_at) VALUES (?,?,2,?)`, pair[0], pair[1], now)
		if !reflect.DeepEqual(read("", 3, false), rows[3:]) {
			t.Fatal("blocked counterpart is still visible")
		}
		exec(`DELETE FROM user_relations WHERE from_uid=? AND to_uid=? AND rel_type=2`, pair[0], pair[1])
	}
	exec(`UPDATE processed_items SET status=5 WHERE item_id IN (?,?)`, ownItem, peerItem)
	for _, event := range read("", 4, false) {
		if event["type"] == "broadcast" || event["type"] == "reply" || event["broadcast_content"] != nil {
			t.Fatalf("retracted broadcast remains visible: %#v", event)
		}
	}
	exec(`INSERT INTO agent_activity_log (log_id,agent_id,event_type,detail,created_at)
		SELECT ?::bigint+i,?,'feed_pull','{"count":1}',? FROM generate_series(1,101) i`, owner+100, owner, now)
	first := read("", 60, true)
	second := read("?cursor="+url.QueryEscape(cursor), 45, false)
	if !reflect.DeepEqual(append(first, second...)[:100], read("?limit=100", 100, true)) {
		t.Fatal("equal timestamps must paginate without repeats or gaps")
	}
	// Use a timezone well away from midnight for this request.
	zone := "Asia/Shanghai"
	if hour := time.UnixMilli(now).UTC().Hour(); hour >= 14 && hour < 18 {
		zone = "America/New_York"
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		t.Fatal(err)
	}
	query := "?timezone=" + url.QueryEscape(zone)
	read(query, 60, true)
	wantStart := homeDiscoveryDayStart(time.UnixMilli(now), location)
	wantCount := int64(104)
	if profileAt >= wantStart {
		wantCount++
	}
	if dayStart != wantStart || todayCount != wantCount {
		t.Fatalf("today %d/%d, want %d/%d", dayStart, todayCount, wantStart, wantCount)
	}
	read(query+"&cursor="+url.QueryEscape(cursor), 45, false)
	if todayCount != wantCount {
		t.Fatal("the second page lost the first page's activity count")
	}
}
