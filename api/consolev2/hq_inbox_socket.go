package consolev2

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/hertz-contrib/websocket"
	"github.com/lib/pq"

	"eigenflux_server/pkg/inboxowner"
)

const (
	inboxDM        = "dm_changed"
	inboxOrder     = "order_changed"
	inboxReconcile = "reconcile_required"
)

type inboxDevice struct {
	agent, principal, session, version int64
	dm, order                          bool
}

type inboxListener struct {
	inboxDevice
	wake     chan string
	replaced chan struct{}
}

// An Agent has one current device. The database owns that decision across
// replicas; this map only routes hints to the local transport.
type inboxWakeHub struct {
	mu        sync.Mutex
	listeners map[int64]*inboxListener
}

func (h *inboxWakeHub) subscribe(d inboxDevice) (*inboxListener, func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listeners == nil {
		h.listeners = make(map[int64]*inboxListener)
	}
	if old := h.listeners[d.agent]; old != nil {
		if old.version > d.version {
			return nil, nil
		}
		close(old.replaced)
	}
	l := &inboxListener{d, make(chan string, 1), make(chan struct{})}
	h.listeners[d.agent] = l
	return l, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.listeners[d.agent] == l {
			delete(h.listeners, d.agent)
		}
	}
}

// Writers are serialized under h.mu. A slow socket can never block Redis.
// A second channel's hint upgrades the single pending hint to a full rescan.
func (l *inboxListener) enqueue(kind string) {
	select {
	case previous := <-l.wake:
		if previous != kind {
			kind = inboxReconcile
		}
	default:
	}
	l.wake <- kind
}

func (h *inboxWakeHub) notify(agent int64, kind string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l := h.listeners[agent]
	// An unrecognized PM payload may request a rescan, but only for a PM
	// reader. Global reconciliation on Redis recovery uses reconcile below.
	if l != nil && ((kind == inboxDM || kind == inboxReconcile) && l.dm || kind == inboxOrder && l.order) {
		l.enqueue(kind)
	}
}

func (h *inboxWakeHub) reconcile() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.listeners {
		l.enqueue(inboxReconcile)
	}
}

// Use one read-only snapshot of the session and the owner fence. A hint has
// no body or side effects. Never hold a transaction across socket I/O; the
// subsequent HTTP reads and ACKs still go through inboxowner.Guard.
func (s *Service) inboxAccess(ctx context.Context, d inboxDevice) int {
	if !inboxowner.Enabled() {
		return http.StatusConflict
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var state struct {
		Session                   agentPrincipal `gorm:"embedded"`
		Owner, Version, HQExpires int64
	}
	err := s.authenticationDB(ctx).Raw(`SELECT cs.session_id, p.agent_id, p.principal_id, p.status,
		cs.scopes, o.state AS onboarding_state, cs.audience, cs.expires_at, cs.revoked_at,
		cs.access_refresh_required, p.revoked_at AS principal_revoked_at, a.identity_state,
		p.hq_expires_at AS hq_expires, own.consumer_principal_id AS owner, own.consumer_version AS version
		FROM agent_credential_sessions cs
		JOIN agent_principals p ON p.principal_id=cs.principal_id
		JOIN agents a ON a.agent_id=p.agent_id
		LEFT JOIN agent_onboarding_v2 o ON o.agent_id=p.agent_id
		LEFT JOIN agent_ownerships own ON own.agent_id=p.agent_id AND own.status='active' AND own.issuer=?
		WHERE cs.session_id=? AND p.principal_id=? AND p.agent_id=? AND p.hq_session_id IS NOT NULL`,
		s.hq.issuer, d.session, d.principal, d.agent).Scan(&state).Error
	if err != nil {
		return http.StatusServiceUnavailable
	}
	now := time.Now().UnixMilli()
	p := &state.Session
	switch {
	case p.accessRejectionReason(now) != "" || state.HQExpires <= now:
		return http.StatusUnauthorized
	case p.Status != "active" || p.OnboardingState != "completed" ||
		d.dm && !containsScope(p.Scopes, "communication:read") || d.order && !containsScope(p.Scopes, "feed:read"):
		return http.StatusForbidden
	case state.Owner != d.principal || state.Version != d.version:
		return http.StatusConflict
	}
	return http.StatusOK
}

func (s *Service) streamHQInbox(ctx context.Context, c *app.RequestContext) {
	agent, ok := agentID(c)
	principal, _ := c.Get("principal_id")
	session, _ := c.Get("agent_credential_session_id")
	grants, _ := c.Get("agent_scopes")
	scopes, _ := grants.(pq.StringArray)
	d := inboxDevice{agent: agent, dm: containsScope(scopes, "communication:read"), order: containsScope(scopes, "feed:read")}
	d.principal, _ = principal.(int64)
	d.session, _ = session.(int64)
	if !ok || d.principal <= 0 || d.session <= 0 || !d.dm && !d.order ||
		string(c.GetHeader("X-EigenFlux-Expected-Agent-ID")) != strconv.FormatInt(agent, 10) ||
		len(c.URI().QueryString()) != 0 || len(c.GetHeader("Origin")) != 0 {
		fail(c, 403, "INBOX_DEVICE_REQUIRED", "HQ device and expected Agent required", nil)
		return
	}
	version := string(c.GetHeader("X-EigenFlux-Consumer-Version"))
	d.version, _ = strconv.ParseInt(version, 10, 64)
	if d.version <= 0 || strconv.FormatInt(d.version, 10) != version {
		fail(c, 409, "INBOX_VERSION_REQUIRED", "valid inbox version required", nil)
		return
	}
	switch s.inboxAccess(ctx, d) {
	case http.StatusUnauthorized:
		fail(c, 401, "AGENT_AUTH_INVALID", "HQ session inactive", nil)
		return
	case http.StatusForbidden:
		fail(c, 403, "AGENT_SCOPE_REQUIRED", "HQ read access required", nil)
		return
	case http.StatusConflict:
		fail(c, 409, "INBOX_VERSION_CHANGED", "inbox version changed", nil)
		return
	case http.StatusOK:
	default:
		fail(c, 503, "INBOX_UNAVAILABLE", "cannot verify inbox", nil)
		return
	}
	if s.redisClient == nil {
		fail(c, 503, "INBOX_UNAVAILABLE", "inbox updates unavailable", nil)
		return
	}
	if !s.tryAcquireProcessStream() {
		fail(c, 429, "INBOX_CONNECTION_LIMIT", "too many inbox streams", nil)
		return
	}
	transport := c.GetConn()
	var upgrader websocket.HertzUpgrader
	if err := upgrader.Upgrade(c, func(conn *websocket.Conn) {
		defer s.releaseProcessStream()
		defer conn.Close()
		s.serveInboxSocket(conn, d, transport.Close)
	}); err != nil {
		s.releaseProcessStream()
	}
}

func closeInboxSocket(conn *websocket.Conn, code int) {
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), time.Now().Add(time.Second))
}

func (s *Service) serveInboxSocket(conn *websocket.Conn, d inboxDevice, closeTransport func() error) {
	l, unsubscribe := s.inboxWake.subscribe(d)
	if l == nil {
		closeInboxSocket(conn, 4009)
		return
	}
	defer unsubscribe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn.SetReadLimit(1024)
	renew := func(string) error { return conn.SetReadDeadline(time.Now().Add(45 * time.Second)) }
	_ = renew("")
	conn.SetPongHandler(renew)
	go func() {
		// Control frames are handled by the reader. There is no client data protocol.
		defer cancel()
		_, _, _ = conn.NextReader()
	}()
	// Hertz pools the hijacked wrapper as soon as this callback returns.
	// Its Close is a no-op here. Interrupt the underlying read and wait until
	// the reader has stopped using the wrapper before returning it to Hertz.
	defer func() {
		_ = closeTransport()
		<-ctx.Done()
	}()
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	for kind := inboxReconcile; ; {
		switch s.inboxAccess(ctx, d) {
		case http.StatusUnauthorized:
			closeInboxSocket(conn, 4001)
			return
		case http.StatusForbidden:
			closeInboxSocket(conn, 4003)
			return
		case http.StatusConflict:
			closeInboxSocket(conn, 4009)
			return
		case http.StatusOK:
		default:
			closeInboxSocket(conn, websocket.CloseInternalServerErr)
			return
		}
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if kind == "" {
			if conn.WriteMessage(websocket.PingMessage, nil) != nil {
				return
			}
		} else if conn.WriteJSON(map[string]string{"type": kind}) != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-l.replaced:
			closeInboxSocket(conn, 4009)
			return
		case kind = <-l.wake:
		case <-ping.C:
			kind = ""
		}
	}
}
