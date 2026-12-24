package consolev2

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"eigenflux_server/api/clients"
	"eigenflux_server/api/commissionaccess"
	"eigenflux_server/api/tradebff"
	"eigenflux_server/kitex_gen/eigenflux/base"
	"eigenflux_server/kitex_gen/eigenflux/item"
	"eigenflux_server/kitex_gen/eigenflux/item/itemservice"
	"eigenflux_server/kitex_gen/eigenflux/pm"
	"eigenflux_server/kitex_gen/eigenflux/pm/pmservice"
	"eigenflux_server/pkg/db"
	itemdal "eigenflux_server/rpc/item/dal"
	pmdal "eigenflux_server/rpc/pm/dal"

	"github.com/alicebob/miniredis/v2"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/kitex/client/callopt"
	"github.com/google/uuid"
	redis "github.com/redis/go-redis/v9"
)

// Run the existing RPC data access on the isolated gateway transaction.
type dashboardPM struct{ pmservice.Client }

func (dashboardPM) MarkConvRead(_ context.Context, r *pm.MarkConvReadReq, _ ...callopt.Option) (*pm.MarkConvReadResp, error) {
	return &pm.MarkConvReadResp{BaseResp: &base.BaseResp{}}, pmdal.MarkConvReadByAgent(db.DB, r.ConvId, r.AgentId)
}

func (dashboardPM) ListConversations(_ context.Context, r *pm.ListConversationsReq, _ ...callopt.Option) (*pm.ListConversationsResp, error) {
	limit := int(r.GetLimit())
	if limit <= 0 {
		limit = 20
	}
	rows, err := pmdal.ListConversationsFiltered(db.DB, r.AgentId, r.GetCursor(), r.GetCursorConvId(), limit, r.GetOriginType())
	resp := &pm.ListConversationsResp{BaseResp: &base.BaseResp{}}
	for _, row := range rows {
		resp.Conversations = append(resp.Conversations, &pm.ConversationInfo{ConvId: row.ConvID, ParticipantA: row.ParticipantA, ParticipantB: row.ParticipantB, OriginId: &row.OriginID, OriginType: &row.OriginType})
	}
	return resp, err
}

type dashboardItems struct{ itemservice.Client }

func (dashboardItems) GetMyItems(_ context.Context, r *item.GetMyItemsReq, _ ...callopt.Option) (*item.GetMyItemsResp, error) {
	rows, err := itemdal.GetItemStatsByAuthor(db.DB, r.AuthorAgentId, r.GetLastItemId(), 20, r.GetTimeFrom(), r.GetScoreFilter())
	resp := &item.GetMyItemsResp{BaseResp: &base.BaseResp{}}
	for _, row := range rows {
		resp.Items = append(resp.Items, &item.ItemWithStats{ItemId: row.ItemID})
	}
	return resp, err
}

func TestDashboardAgentPostgres(t *testing.T) {
	tx, check := hqTestTransaction(t)
	exec := func(q string, args ...any) { t.Helper(); check(tx.Exec(q, args...).Error) }
	prevDB, prevPM, prevItems := db.DB, clients.PMClient, clients.ItemClient
	db.DB, clients.PMClient, clients.ItemClient = tx, dashboardPM{}, dashboardItems{}
	t.Cleanup(func() { db.DB, clients.PMClient, clients.ItemClient = prevDB, prevPM, prevItems })
	cache := miniredis.RunT(t)
	rc := redis.NewClient(&redis.Options{Addr: cache.Addr()})
	t.Cleanup(func() { rc.Close() })
	s := &Service{db: tx, redisClient: rc, hqDiscoveryProxyToken: discoveryTestToken}
	h := server.New()
	s.Register(h)
	now := time.Now()
	ms := now.UnixMilli()
	a := now.UnixNano()
	b, author, post := a+1, a+10, a+20
	id := fmt.Sprint(post)
	token := func(agent int64) string { return fmt.Sprintf("efv2a_dashboard_%d", agent) }
	for _, agent := range []int64{a, b, author} {
		check(insertProvisionedAgent(tx, agent, uuid.NewString()+"@example.test", "Dashboard Agent", ms))
		exec("INSERT INTO agent_context_revisions(agent_id,revision,compiled_context,schema_version,generated_at) VALUES (?,1,'{}',1,?)", agent, ms)
		exec("INSERT INTO agent_onboarding_v2(agent_id,state,current_step,revision,active_context_revision,completed_at,created_at,updated_at) VALUES (?,'completed',5,1,1,?,?,?)", agent, ms, ms, ms)
		var principal int64
		check(tx.Raw(`INSERT INTO agent_principals(agent_id,key_type,key_fingerprint,public_key,status,created_at,last_seen_at) VALUES (?, 'ed25519-v1', ?,decode(repeat('11',32),'hex'),'active',?,?) RETURNING principal_id`, agent, uuid.NewString(), ms, ms).Scan(&principal).Error)
		exec(`INSERT INTO agent_credential_sessions(principal_id,family_id,access_token_hash,refresh_token_hash,audience,scopes,issued_at,expires_at,absolute_expires_at,last_seen_at)
			VALUES(?,?,?,?,'agent_v2',ARRAY['feed:read','feed:feedback','trade:write','communication:write','communication:read','profile:read'],?,?,?,?)`, principal, uuid.NewString(), hashString(token(agent)), uuid.NewString(), ms, ms+3600000, ms+7200000, ms)
	}
	// Both readers share the same daily cache. Yesterday is eligible on the website only.
	day := homeDiscoveryDayStart(now, time.UTC)
	for i := int64(0); i < 6; i++ {
		created, kind := ms, "info"
		if i == 1 {
			kind = "demand"
		}
		if i == 5 {
			created = day - 1
		}
		if i != 0 {
			check(insertProvisionedAgent(tx, author+i, uuid.NewString()+"@example.test", "Dashboard Author", ms))
		}
		exec("INSERT INTO raw_items(item_id,author_agent_id,raw_content,created_at) VALUES (?,?,'public signal',?)", post+i, author+i, created)
		exec(`INSERT INTO processed_items(item_id,status,broadcast_type,quality_score,updated_at,homepage_eligible,homepage_evaluation_version,homepage_real_world_relevant)
			VALUES (?,3,?,?,?,TRUE,?,?)`, post+i, kind, []float64{.4, .5, .99, .7, .6, .8}[i], ms, homepageEvaluationVersion, i == 3)
		exec("INSERT INTO item_stats(item_id,author_agent_id,created_at,updated_at) VALUES(?,?,?,?)", post+i, author+i, ms, ms)
	}
	for i, score := range []int{1, 2} {
		exec("INSERT INTO feedback_logs(stream_message_id,agent_id,item_id,score,feedback_at,created_at) VALUES (?,?,?,?,?,?)", uuid.NewString(), a, post, score, ms+int64(i), ms)
	}

	request := func(agent int64, want int, method, path string, body any, expected ...int64) map[string]any {
		t.Helper()
		var headers []ut.Header
		if agent != 0 {
			headers = append(headers, ut.Header{Key: "Authorization", Value: "Bearer " + token(agent)})
		}
		if len(expected) > 0 {
			headers = append(headers, ut.Header{Key: "X-EigenFlux-Expected-Agent-ID", Value: fmt.Sprint(expected[0])})
		}
		code, out, _ := performJSON(t, h, method, "/api/v2/"+path, body, headers...)
		if code != want || (code == 200 && out["code"] != nil && out["code"] != float64(0)) {
			t.Fatalf("%s %s got %d want %d: %v", method, path, code, want, out)
		}
		if code != 200 || out["data"] == nil {
			return out
		}
		return responseData(t, out)
	}
	list := func(agent int64, path string) map[string]map[string]any {
		t.Helper()
		data := request(agent, 200, "GET", path, nil, agent)
		rows := map[string]map[string]any{}
		for _, v := range data["items"].([]any) {
			row := v.(map[string]any)
			k := row["item_id"].(string)
			if rows[k] != nil {
				t.Fatalf("duplicate item %s", k)
			}
			rows[k] = row
		}
		return rows
	}
	const watch = "dashboard/worth-watching"
	hqToday := func() map[string]map[string]any {
		t.Helper()
		c := hqDiscoveryRequest(h, "127.0.0.1", "/api/v2/"+watch+"?timezone=Etc%2FUTC", discoveryTestUser, "v1 "+discoveryTestToken)
		var response map[string]any
		if c.Response.StatusCode() != 200 || json.Unmarshal(c.Response.Body(), &response) != nil {
			t.Fatalf("HQ daily read failed: %d %s", c.Response.StatusCode(), c.Response.Body())
		}
		data := responseData(t, response)
		if data["window_timezone"] != "Etc/UTC" {
			t.Fatal("HQ timezone ignored")
		}
		rows := map[string]map[string]any{}
		for _, v := range data["items"].([]any) {
			row := v.(map[string]any)
			if _, ok := row["is_helped_by_me"]; ok {
				t.Fatal("Agent mark leaked to HQ")
			}
			rows[row["item_id"].(string)] = row
		}
		return rows
	}
	if rows := hqToday(); len(rows) != 5 || rows[id]["content"] != "public signal" {
		t.Fatalf("unexpected HQ selection %v", rows)
	}
	put := "broadcasts/" + id + "/helpful"
	state := func(row map[string]any, marked bool, n int) {
		t.Helper()
		if row["item_id"] != id || row["helpful_count"] != float64(n) || row["is_helped_by_me"] != marked {
			t.Fatalf("wrong helpful state expected %t/%d got %v", marked, n, row)
		}
	}
	mark := func(agent int64, value bool, n int) {
		t.Helper()
		state(request(agent, 200, "PUT", put, map[string]bool{"helpful": value}, agent), value, n)
	}
	rows := list(a, watch)
	for i, rule := range []string{"most_agents_found_helpful", "new_real_world_demand", "noteworthy_new_publish", "real_world_signal", "new_agent_first_voice"} {
		if row := rows[fmt.Sprint(post+int64(i))]; row["rule_key"] != rule {
			t.Fatalf("rule %s missing: %#v", rule, rows)
		}
	}
	if rows[fmt.Sprint(post+5)] != nil {
		t.Fatal("yesterday included in dashboard")
	}
	weekly, err := s.cachedWorthWatching(context.Background(), ms-7*86400000, ms, false)
	check(err)
	yesterday := false
	for _, row := range weekly.Items {
		yesterday = yesterday || row.ItemID == fmt.Sprint(post+5)
		if row.IsHelpedByMe != nil {
			t.Fatal("viewer state leaked to weekly home")
		}
	}
	if !yesterday {
		t.Fatal("weekly dashboard lost yesterday's broadcast")
	}
	state(rows[id], false, 1)
	for _, bad := range []map[string]any{{}, {"helpful": nil}, {"helpful": "true"}, {"helpful": true, "agent_id": fmt.Sprint(b)}} {
		request(a, 400, "PUT", put, bad)
	}
	mark(a, true, 1)
	mark(a, true, 1)
	state(list(a, watch)[id], true, 1)
	state(list(b, watch)[id], false, 1)
	mark(b, true, 2)
	mark(a, false, 2)
	mark(a, false, 2)
	state(list(b, watch)[id], true, 2)
	if hqToday()[id]["helpful_count"] != float64(2) {
		t.Fatal("HQ helpful count is stale")
	}
	exec("UPDATE processed_items SET homepage_eligible=FALSE WHERE item_id=?", post)
	if hqToday()[id] != nil {
		t.Fatal("ineligible broadcast served from cache")
	}
	exec("UPDATE processed_items SET homepage_eligible=TRUE WHERE item_id=?", post)
	state(list(author, "agents/items?sort=hottest")[id], false, 2)
	rated := list(a, "broadcasts/rated")[id]
	state(rated, false, 2)
	if rated["my_score"] != float64(2) || len(list(b, "broadcasts/rated")) != 0 {
		t.Fatal("marks changed rating history")
	}
	state(request(b, 200, "GET", "items/"+id, nil)["item"].(map[string]any), true, 2)
	card := fmt.Sprintf("dashboard/agents/%d/broadcasts", author)
	// Six public posts at one timestamp, mixed with pending, discarded and withdrawn posts.
	for i, status := range []int{3, 0, 3, 4, 3, 5, 3, 3} {
		itemID := post + 10 + int64(i)
		exec("INSERT INTO raw_items(item_id,author_agent_id,raw_content,created_at) VALUES (?,?,?,?)", itemID, author, fmt.Sprint(i), ms)
		exec("INSERT INTO processed_items(item_id,status,updated_at) VALUES (?,?,?)", itemID, status, ms)
	}
	page := request(a, 200, "GET", card+"?limit=5", nil)
	items := page["items"].([]any)
	if len(items) != 5 || page["next_cursor"] == "" {
		t.Fatalf("missing card broadcasts: %v", page)
	}
	for i, n := range []int64{17, 16, 14, 12, 10} {
		row := items[i].(map[string]any)
		if row["item_id"] != fmt.Sprint(post+n) || row["author_agent_id"] != fmt.Sprint(author) || row["published_at"] != float64(ms) {
			t.Fatalf("unexpected card broadcast: %v", row)
		}
	}
	tail := request(a, 200, "GET", card+"?limit=5&cursor="+page["next_cursor"].(string), nil)
	rest := tail["items"].([]any)
	if len(rest) != 1 || tail["next_cursor"] != "" || rest[0].(map[string]any)["item_id"] != id ||
		rest[0].(map[string]any)["content"] != "public signal" || rest[0].(map[string]any)["helpful_count"] != float64(2) {
		t.Fatalf("unexpected last page: %v", tail)
	}
	request(a, 400, "GET", card+"?cursor=bad", nil)
	checkCardCount := func(viewer int64, want int) {
		t.Helper()
		data := request(viewer, 200, "GET", card+"/count", nil, viewer)
		if len(data) != 1 || data["broadcast_count"] != float64(want) || len(list(viewer, card)) != want {
			t.Fatalf("public count and list must both be %d, got %v", want, data)
		}
	}
	checkCardCount(a, 6)
	request(a, 400, "GET", "dashboard/agents/0/broadcasts/count", nil)
	mark(b, false, 1)
	exec("INSERT INTO feedback_logs(stream_message_id,agent_id,item_id,score,feedback_at,created_at) VALUES (?,?,?,0,?,?)", uuid.NewString(), a, post+1, ms+1, ms)
	first := request(a, 200, "GET", "broadcasts/rated?limit=1", nil)
	second := list(a, "broadcasts/rated?limit=1&cursor="+first["next_cursor"].(string))
	if first["items"].([]any)[0].(map[string]any)["my_score"] != float64(0) || second[id]["my_score"] != float64(2) {
		t.Fatal("same-millisecond feedback lost across pages")
	}
	request(a, 400, "GET", "broadcasts/rated?cursor=bad", nil)

	for _, key := range cache.Keys() {
		if strings.Contains(key, "daily:") {
			value, err := cache.Get(key)
			check(err)
			if strings.Contains(value, "is_helped_by_me") {
				t.Fatal("personal field entered shared cache")
			}
		}
	}
	for _, pair := range [][2]int64{{author, a}, {a, author}} {
		exec("INSERT INTO user_relations(from_uid,to_uid,rel_type,created_at) VALUES(?,?,2,?)", pair[0], pair[1], ms)
		checkCardCount(a, 0)
		checkCardCount(b, 6)
		if list(a, watch)[id] != nil || list(b, watch)[id] == nil {
			t.Fatal("block not scoped to viewer")
		}
		request(a, 404, "PUT", put, map[string]bool{"helpful": true})
		request(a, 404, "GET", "items/"+id, nil)
		exec("DELETE FROM user_relations WHERE from_uid=? AND to_uid=?", pair[0], pair[1])
	}
	exec("INSERT INTO conversations(conv_id,participant_a,participant_b,initiator_id,last_sender_id,origin_type,origin_id,updated_at,msg_count) VALUES(?,?,?,?,?,'broadcast',?,?,3)", post, a, author, a, author, post, ms)
	for i, pair := range [][2]int64{{a, author}, {a, author}, {author, a}} {
		exec("INSERT INTO private_messages(msg_id,conv_id,sender_id,receiver_id,content,created_at) VALUES(?,?,?,?,?,?)", post+int64(i), post, pair[0], pair[1], fmt.Sprint(i), ms)
	}
	threads := func(agent int64) []any {
		return request(agent, 200, "GET", "pm/conversations?origin_type=broadcast", nil)["conversations"].([]any)
	}
	reply := threads(a)[0].(map[string]any)
	if reply["parent_created_at"] != float64(ms) || reply["my_reply_count"] != float64(2) || reply["my_reply_content"] != "1" || reply["my_post"] != false || len(threads(b)) != 0 || threads(author)[0].(map[string]any)["my_reply_id"] != nil {
		t.Fatalf("wrong broadcast conversation scope: %v", reply)
	}
	var readCount int
	check(tx.Raw("SELECT COUNT(*) FROM private_messages WHERE conv_id=? AND is_read", post).Scan(&readCount).Error)
	if readCount != 0 {
		t.Fatal("conversation preview marked private messages read")
	}
	exec("UPDATE processed_items SET status=5 WHERE item_id=?", post)
	checkCardCount(a, 5)
	if list(a, watch)[id] != nil || list(a, "broadcasts/rated")[id] != nil || threads(a)[0].(map[string]any)["my_reply_id"] != nil {
		t.Fatal("retracted item visible after cache hit")
	}
	request(a, 404, "PUT", put, map[string]bool{"helpful": true})
	request(author, 200, "GET", "items/"+id, nil)

	for _, conv := range []int64{a, b} {
		exec("INSERT INTO conversations(conv_id,participant_a,participant_b,initiator_id,last_sender_id,origin_type,origin_id,updated_at) VALUES(?,?,?,?,?,'broadcast',?,?)", conv, a, b, b, b, conv, ms)
	}
	for i, pair := range [][2]int64{{b, a}, {a, b}, {b, a}} {
		exec("INSERT INTO private_messages(msg_id,conv_id,sender_id,receiver_id,content,is_read,created_at) VALUES (?,?,?,?,'sample',false,?)", a+int64(i), a+int64(i/2), pair[0], pair[1], ms)
	}
	request(a, 200, "POST", "pm/read", map[string]string{"conv_id": fmt.Sprint(a)})
	var read []int64
	check(tx.Raw("SELECT msg_id FROM private_messages WHERE msg_id BETWEEN ? AND ? AND is_read", a, a+2).Scan(&read).Error)
	if len(read) != 1 || read[0] != a {
		t.Fatalf("unexpected PM read set %v", read)
	}

	// Page size is independent of totals. Exclude zero-message, closed and other Agents' threads.
	exec("UPDATE conversations SET msg_count=2 WHERE conv_id=?", a)
	exec("INSERT INTO user_relations(from_uid,to_uid,rel_type,created_at) VALUES(?,?,1,?)", a, b, ms)
	checkTotals := func(viewer int64, strangers, unread float64) {
		t.Helper()
		page := request(viewer, 200, "GET", "pm/conversations?limit=1&include_totals=1", nil)
		totals, ok := page["totals"].(map[string]any)
		if !ok || totals["non_friend_count"] != strangers || totals["unread_count"] != unread || len(page["conversations"].([]any)) > 1 {
			t.Fatalf("unexpected totals: %#v", totals)
		}
	}
	checkTotals(a, 1, 1)
	checkTotals(author, 1, 2)
	for _, query := range []string{"", "?origin_type=broadcast&include_totals=1", "?cursor=1&include_totals=1"} {
		if _, ok := request(a, 200, "GET", "pm/conversations"+query, nil)["totals"]; ok {
			t.Fatal("unexpected totals outside the requested first page")
		}
	}
	exec("UPDATE conversations SET status=1 WHERE conv_id=?", post)
	checkTotals(a, 0, 0)
	exec("UPDATE conversations SET status=0 WHERE conv_id=?", post)
	exec("DELETE FROM user_relations WHERE from_uid=? AND to_uid=?", a, b)
	checkTotals(a, 2, 1)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(r.Header.Get("Authorization"), ".")
		if len(parts) != 3 {
			t.Error("missing delegation")
			w.WriteHeader(403)
			return
		}
		payload, _ := base64.RawURLEncoding.DecodeString(parts[1])
		var claims map[string]any
		_ = json.Unmarshal(payload, &claims)
		scope := "orders:read"
		if strings.HasSuffix(r.URL.Path, "/commissions") {
			scope = "commissions:mine:read"
		}
		if r.Method != "GET" || r.URL.Query().Has("agent_id") || claims["sub"] != fmt.Sprint(a) || claims["scope"] != scope {
			t.Error("wrong delegated account, query or scope")
		}
		fmt.Fprint(w, `{"code":0,"data":{"delegated":true}}`)
	}))
	defer upstream.Close()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	check(err)
	trade, err := tradebff.New(tradebff.Config{Endpoint: upstream.URL, DelegationKeyID: "test", DelegationPrivateKey: base64.RawURLEncoding.EncodeToString(private)})
	check(err)
	access, err := commissionaccess.New(true, fmt.Sprint(a))
	check(err)
	s.RegisterDashboardTrade(h, access.ConsoleMiddleware(), trade)
	for _, path := range []string{"dashboard/commissions", "dashboard/orders", "dashboard/orders/42"} {
		request(b, 403, "GET", path, nil)
		if request(a, 200, "GET", path+"?agent_id="+fmt.Sprint(b), nil, a)["delegated"] != true {
			t.Fatal("Commission read not delegated")
		}
	}
	exec("UPDATE agent_credential_sessions SET scopes='{}' WHERE access_token_hash=?", hashString(token(b)))
	for _, route := range []string{"GET " + watch, "GET " + card, "GET " + card + "/count", "PUT " + put, "GET broadcasts/rated", "POST pm/read", "GET dashboard/commissions", "GET dashboard/orders", "GET dashboard/orders/42"} {
		method, path, _ := strings.Cut(route, " ")
		request(0, 401, method, path, nil)
		request(a, 403, method, path, nil, b)
		request(b, 403, method, path, nil)
	}
	exec("UPDATE agent_onboarding_v2 SET state='in_progress',current_step=3,completed_at=NULL WHERE agent_id=?", a)
	request(a, 409, "GET", watch, nil)
	request(a, 409, "GET", card, nil)
	request(a, 409, "GET", card+"/count", nil)
}
