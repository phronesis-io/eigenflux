package consolev2

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const (
	inboxTestToken    = "efv2a_hq_loopback"
	inboxOrderPayload = `{"source_type":"commission_order","notification_id":"8198"}`
)

type inboxFixture struct {
	*Service
	server *server.Hertz
	url    string
	redis  *miniredis.Miniredis
}

// Exercise the registered V2 route and Redis subscription over loopback. Only
// the database rows, Redis service, and client credentials are fixtures.
func newInboxFixture(t *testing.T, address string) *inboxFixture {
	t.Helper()
	t.Setenv("HQ_INBOX_TAKEOVER", "true")
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	require.NoError(t, db.Exec(`
		CREATE TABLE agents (agent_id INTEGER PRIMARY KEY, identity_state TEXT);
		CREATE TABLE agent_principals (principal_id INTEGER PRIMARY KEY, agent_id INTEGER, status TEXT, revoked_at INTEGER, hq_session_id TEXT, hq_expires_at INTEGER);
		CREATE TABLE agent_credential_sessions (session_id INTEGER PRIMARY KEY, principal_id INTEGER, scopes TEXT, audience TEXT, expires_at INTEGER, revoked_at INTEGER, access_refresh_required BOOLEAN, access_token_hash TEXT);
		CREATE TABLE agent_onboarding_v2 (agent_id INTEGER PRIMARY KEY, state TEXT, current_step INTEGER);
		CREATE TABLE agent_ownerships (agent_id INTEGER PRIMARY KEY, status TEXT, issuer TEXT, consumer_principal_id INTEGER, consumer_version INTEGER);
		INSERT INTO agents VALUES (123,'active');
		INSERT INTO agent_principals VALUES (5,123,'active',NULL,'session',5000000000000);
		INSERT INTO agent_onboarding_v2 VALUES (123,'completed',0);
		INSERT INTO agent_ownerships VALUES (123,'active','fixture',5,7);`).Error)
	require.NoError(t, db.Exec("INSERT INTO agent_credential_sessions VALUES(99,5,'{communication:read,feed:read}', 'agent_v2',5000000000000,NULL,FALSE,?)", hashString(inboxTestToken)).Error)
	m := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: m.Addr()})
	s := &Service{db: db, enableFeed: true, hq: hqNetwork{issuer: "fixture"}, redisClient: client}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.runCommunicationWakeSubscriber(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = client.Close()
	})
	require.Eventually(t, func() bool { return m.PubSubNumPat() == 2 }, 3*time.Second, time.Millisecond)
	ln, err := net.Listen("tcp4", address)
	require.NoError(t, err)
	h := server.New(server.WithListener(ln))
	s.Register(h)
	return &inboxFixture{Service: s, server: h, url: "ws://" + ln.Addr().String() + "/api/v2/hq/inbox/ws", redis: m}
}

func (f *inboxFixture) start(t *testing.T) {
	t.Helper()
	go func() { _ = f.server.Run() }()
	t.Cleanup(func() { _ = f.server.Close() })
	require.Eventually(t, f.server.IsRunning, 3*time.Second, time.Millisecond)
}

func inboxHeaders() http.Header {
	h := make(http.Header)
	h.Set("Authorization", "Bearer "+inboxTestToken)
	h.Set("X-EigenFlux-Expected-Agent-ID", "123")
	h.Set("X-EigenFlux-Consumer-Version", "7")
	return h
}

func (f *inboxFixture) connect(t *testing.T) *websocket.Conn {
	t.Helper()
	conn, resp, err := websocket.DefaultDialer.Dial(f.url, inboxHeaders())
	if resp != nil {
		defer resp.Body.Close()
	}
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	expectInboxHint(t, conn, "reconcile_required")
	return conn
}

func expectInboxHint(t *testing.T, c *websocket.Conn, kind string) {
	t.Helper()
	require.NoError(t, c.SetReadDeadline(time.Now().Add(3*time.Second)))
	var message map[string]interface{}
	require.NoError(t, c.ReadJSON(&message))
	require.Equal(t, map[string]interface{}{"type": kind}, message)
}

func (f *inboxFixture) publish(t *testing.T, channel, payload string) {
	t.Helper()
	require.Equal(t, int64(1), f.redisClient.Publish(context.Background(), channel, payload).Val())
}

func TestHQInboxSocket(t *testing.T) {
	f := newInboxFixture(t, "127.0.0.1:0")
	f.start(t)
	conn := f.connect(t)
	f.publish(t, "pm:push:321", "99")
	f.publish(t, "pm:push:123", "friend_request")
	f.publish(t, "pm:push:123", "console_friend_accepted")
	f.publish(t, "notification:push:123", `{"source_type":"moderation"}`)
	f.publish(t, "notification:push:123", inboxOrderPayload)
	expectInboxHint(t, conn, "order_changed")
	f.publish(t, "pm:push:123", "990123456789")
	expectInboxHint(t, conn, "dm_changed")
}

func TestHQInboxHandshake(t *testing.T) {
	f := newInboxFixture(t, "127.0.0.1:0")
	f.start(t)
	for _, tc := range []struct {
		header, value string
		status        int
	}{
		{"Authorization", "", 401},
		{"Authorization", "Bearer efv2a_other", 401},
		{"X-EigenFlux-Expected-Agent-ID", "", 403},
		{"X-EigenFlux-Expected-Agent-ID", "124", 403},
		{"X-EigenFlux-Consumer-Version", "", 409},
		{"X-EigenFlux-Consumer-Version", "07", 409},
		{"X-EigenFlux-Consumer-Version", "8", 409},
		{"Origin", "https://example.test", 403},
	} {
		headers := inboxHeaders()
		headers.Set(tc.header, tc.value)
		_, resp, err := websocket.DefaultDialer.Dial(f.url, headers)
		require.ErrorIs(t, err, websocket.ErrBadHandshake)
		require.NotNil(t, resp)
		_ = resp.Body.Close()
		require.Equal(t, tc.status, resp.StatusCode, tc.header)
	}
}

func expectInboxClose(t *testing.T, conn *websocket.Conn, code int) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, _, err := conn.ReadMessage()
	require.True(t, websocket.IsCloseError(err, code), "expected close %d, got %v", code, err)
}

func TestHQInboxAccessFenced(t *testing.T) {
	for _, tc := range []struct {
		name, update string
		code         int
	}{
		{"session revoked", "UPDATE agent_credential_sessions SET revoked_at=1", 4001},
		{"expired HQ session", "UPDATE agent_principals SET hq_expires_at=0", 4001},
		{"scope revoked", "UPDATE agent_credential_sessions SET scopes='{}'", 4003},
		{"transferred", "UPDATE agent_ownerships SET consumer_principal_id=6", 4009},
		{"released", "UPDATE agent_ownerships SET consumer_principal_id=NULL", 4009},
		{"stale version", "UPDATE agent_ownerships SET consumer_version=8", 4009},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newInboxFixture(t, "127.0.0.1:0")
			f.start(t)
			conn := f.connect(t)
			require.NoError(t, f.db.Exec(tc.update).Error)
			f.publish(t, "pm:push:123", "1234")
			expectInboxClose(t, conn, tc.code)
			_, resp, err := websocket.DefaultDialer.Dial(f.url, inboxHeaders())
			require.ErrorIs(t, err, websocket.ErrBadHandshake)
			require.NotNil(t, resp)
			_ = resp.Body.Close()
			require.Equal(t, map[int]int{4001: 401, 4003: 403, 4009: 409}[tc.code], resp.StatusCode)
		})
	}
}

func TestHQInboxScopeIsolation(t *testing.T) {
	for _, scope := range []string{"feed:read", "communication:read"} {
		t.Run(scope, func(t *testing.T) {
			f := newInboxFixture(t, "127.0.0.1:0")
			require.NoError(t, f.db.Exec("UPDATE agent_credential_sessions SET scopes=?", "{"+scope+"}").Error)
			f.start(t)
			conn := f.connect(t)
			if scope == "feed:read" {
				f.publish(t, "pm:push:123", "1")
				f.publish(t, "pm:push:123", "unknown")
				f.publish(t, "notification:push:123", inboxOrderPayload)
				expectInboxHint(t, conn, "order_changed")
			} else {
				f.publish(t, "notification:push:123", inboxOrderPayload)
				f.publish(t, "pm:push:123", "1")
				expectInboxHint(t, conn, "dm_changed")
			}
		})
	}
}

func TestHQInboxRedisRecovery(t *testing.T) {
	f := newInboxFixture(t, "127.0.0.1:0")
	f.start(t)
	conn := f.connect(t)
	f.redis.Close()
	require.NoError(t, f.redis.Restart())
	expectInboxHint(t, conn, "reconcile_required")
	f.publish(t, "pm:push:123", "1234")
	expectInboxHint(t, conn, "dm_changed")
}

func TestHQInboxReplacement(t *testing.T) {
	f := newInboxFixture(t, "127.0.0.1:0")
	f.start(t)
	old := f.connect(t)
	current := f.connect(t)
	expectInboxClose(t, old, 4009)
	f.publish(t, "notification:push:123", inboxOrderPayload)
	expectInboxHint(t, current, "order_changed")
	require.NoError(t, current.Close())
	require.Eventually(t, func() bool {
		f.processStreamMu.Lock()
		defer f.processStreamMu.Unlock()
		return f.processStreamTotal == 0
	}, 3*time.Second, time.Millisecond, "disconnected readers should release both stream slots")
}

func TestHQInboxWakeCoalescing(t *testing.T) {
	var h inboxWakeHub
	d := inboxDevice{agent: 123, version: 7, dm: true, order: true}
	l, end := h.subscribe(d)
	defer end()
	for i := 0; i < 100; i++ {
		h.notify(d.agent, inboxDM)
	}
	require.Equal(t, inboxDM, <-l.wake)
	h.notify(d.agent, inboxDM)
	h.notify(d.agent, inboxOrder)
	h.notify(d.agent, inboxDM)
	require.Equal(t, inboxReconcile, <-l.wake)
	d.version--
	stale, _ := h.subscribe(d)
	require.Nil(t, stale)
	select {
	case <-l.replaced:
		t.Fatal("older connection replaced the current device")
	default:
	}
}

func TestHQInboxConsoleIsolation(t *testing.T) {
	s := &Service{
		enableCommunication: true,
		communicationSubs:   make(map[int64]map[chan communicationWakeEvent]struct{}),
	}
	browser, closeBrowser := s.subscribeCommunicationWake(123)
	defer closeBrowser()
	hq, closeHQ := s.inboxWake.subscribe(inboxDevice{agent: 123, version: 7, dm: true, order: true})
	defer closeHQ()
	dispatch := func(channel, payload string) {
		s.dispatchCommunicationWake(&redis.Message{Channel: channel, Payload: payload}, true)
	}
	dispatch("pm:push:123", `{"type":"friend_accepted","friend_uid":"42"}`)
	require.Len(t, browser, 1)
	require.Equal(t, "friends_changed", (<-browser).Type)
	require.Empty(t, hq.wake)
	dispatch("notification:push:123", inboxOrderPayload)
	require.Empty(t, browser)
	require.Len(t, hq.wake, 1)
	require.Equal(t, inboxOrder, <-hq.wake)
	dispatch("pm:push:123", "42")
	require.Len(t, browser, 1)
	require.Equal(t, communicationWakeEvent{Type: "private_message_changed", AgentID: "123", EntityID: "42"}, <-browser)
	require.Len(t, hq.wake, 1)
	require.Equal(t, inboxDM, <-hq.wake)
	dispatch("pm:push:123", "unknown")
	require.Len(t, hq.wake, 1)
	require.Equal(t, inboxReconcile, <-hq.wake)
}
