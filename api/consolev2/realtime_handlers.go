package consolev2

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/hertz-contrib/websocket"
	"github.com/redis/go-redis/v9"

	"eigenflux_server/pkg/inboxowner"
	"eigenflux_server/pkg/json"
	"eigenflux_server/pkg/logger"
)

const consoleV2WebSocketProtocol = "eigenflux.console.v2"

type communicationWakeEvent struct {
	Type        string `json:"type"`
	AgentID     string `json:"agent_id"`
	EntityID    string `json:"entity_id,omitempty"`
	ShortID     string `json:"short_id,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

func validConsoleWebSocketRequest(origin, host, protocol, queryToken, expectedURL string, additionalOrigins ...string) bool {
	if queryToken != "" || !strings.Contains(","+strings.ReplaceAll(protocol, " ", "")+",", ","+consoleV2WebSocketProtocol+",") {
		return false
	}
	return validConsoleSameOrigin(origin, host, expectedURL, additionalOrigins...)
}

func (s *Service) subscribeCommunicationWake(agentID int64) (<-chan communicationWakeEvent, func()) {
	wake := make(chan communicationWakeEvent, 64)
	s.communicationWakeMu.Lock()
	if s.communicationSubs[agentID] == nil {
		s.communicationSubs[agentID] = make(map[chan communicationWakeEvent]struct{})
	}
	s.communicationSubs[agentID][wake] = struct{}{}
	s.communicationWakeMu.Unlock()
	return wake, func() {
		s.communicationWakeMu.Lock()
		delete(s.communicationSubs[agentID], wake)
		if len(s.communicationSubs[agentID]) == 0 {
			delete(s.communicationSubs, agentID)
		}
		close(wake)
		s.communicationWakeMu.Unlock()
	}
}

func (s *Service) notifyCommunicationWake(agentID int64, event communicationWakeEvent) {
	s.communicationWakeMu.RLock()
	defer s.communicationWakeMu.RUnlock()
	for wake := range s.communicationSubs[agentID] {
		select {
		case wake <- event:
		default:
			// A wakeup is not a durable entity. Collapse an overflowing queue to a
			// single REST reconciliation hint instead of growing per-client memory.
			select {
			case <-wake:
			default:
			}
			select {
			case wake <- communicationWakeEvent{Type: "reconcile_required", AgentID: event.AgentID}:
			default:
			}
		}
	}
}

func communicationEvent(agentID int64, payload string) communicationWakeEvent {
	event := communicationWakeEvent{AgentID: strconv.FormatInt(agentID, 10)}
	var responseEvent struct {
		Type            string `json:"type"`
		FriendUID       string `json:"friend_uid"`
		PeerShortID     string `json:"peer_short_id"`
		PeerDisplayName string `json:"peer_display_name"`
	}
	if err := json.Unmarshal([]byte(payload), &responseEvent); err == nil &&
		(responseEvent.Type == "friend_accepted" || responseEvent.Type == "friend_rejected") &&
		responseEvent.FriendUID != "" {
		event.Type = "friends_changed"
		if responseEvent.Type == "friend_rejected" {
			event.Type = "friend_requests_changed"
		}
		event.EntityID = responseEvent.FriendUID
		event.ShortID = responseEvent.PeerShortID
		event.DisplayName = responseEvent.PeerDisplayName
		return event
	}
	switch {
	case payload == "friend_request":
		event.Type = "friend_requests_changed"
	case strings.HasPrefix(payload, "friend_accepted:"):
		event.Type = "friends_changed"
		event.EntityID = strings.TrimPrefix(payload, "friend_accepted:")
	default:
		if id, err := strconv.ParseInt(payload, 10, 64); err == nil && id > 0 {
			event.Type = "private_message_changed"
			event.EntityID = payload
		} else {
			event.Type = "reconcile_required"
		}
	}
	return event
}

// Share one PM subscription per API process. Browser and HQ messages have
// separate destinations and wire formats, even when both features are enabled.
func (s *Service) runCommunicationWakeSubscriber(ctx context.Context) {
	patterns := []string{"pm:push:*"}
	hq := s.enableFeed && inboxowner.Enabled()
	if hq {
		patterns = append(patterns, "notification:push:*")
	}
	for ctx.Err() == nil {
		pubsub := s.redisClient.PSubscribe(ctx, patterns...)
		stop := context.AfterFunc(ctx, func() { _ = pubsub.Close() })
		for item := range pubsub.ChannelWithSubscriptions() {
			switch event := item.(type) {
			case *redis.Subscription:
				// go-redis resubscribes internally after a dropped connection.
				if hq && event.Kind == "psubscribe" && event.Count == len(patterns) {
					s.inboxWake.reconcile()
				}
			case *redis.Message:
				s.dispatchCommunicationWake(event, hq)
			}
		}
		stop()
		_ = pubsub.Close()
		if ctx.Err() == nil {
			logger.Default().Warn("Console V2 communication subscriber reconnecting")
			time.Sleep(time.Second)
		}
	}
}

func (s *Service) dispatchCommunicationWake(event *redis.Message, hq bool) {
	prefix, suffix, _ := strings.Cut(event.Channel, ":push:")
	agent, err := strconv.ParseInt(suffix, 10, 64)
	if err != nil || agent <= 0 {
		return
	}
	switch prefix {
	case "pm":
		change := communicationEvent(agent, event.Payload)
		if s.enableCommunication {
			s.notifyCommunicationWake(agent, change)
		}
		if hq && change.Type == "private_message_changed" {
			s.inboxWake.notify(agent, inboxDM)
		} else if hq && change.Type == "reconcile_required" && event.Payload != "console_friend_accepted" {
			s.inboxWake.notify(agent, inboxReconcile)
		}
	case "notification":
		var notice struct {
			Source string `json:"source_type"`
		}
		if hq && json.Unmarshal([]byte(event.Payload), &notice) == nil && notice.Source == "commission_order" {
			s.inboxWake.notify(agent, inboxOrder)
		}
	}
}

func (s *Service) consoleSessionStillActive(sessionID string, agentID int64) bool {
	var active bool
	now := time.Now().UnixMilli()
	err := s.db.Raw(`SELECT EXISTS(SELECT 1 FROM console_v2_sessions session
		JOIN agent_principals principal ON principal.principal_id = session.principal_id
		JOIN agents agent ON agent.agent_id = principal.agent_id AND agent.identity_state = 'active'
		WHERE session.session_id = ? AND session.agent_id = ? AND session.agent_id = principal.agent_id AND session.status = 'active'
		 AND session.idle_expires_at > ? AND session.absolute_expires_at > ?
		 AND principal.revoked_at IS NULL AND principal.status IN ('limited','active'))`,
		sessionID, agentID, now, now).Scan(&active).Error
	return err == nil && active
}

func (s *Service) streamCommunicationEvents(ctx context.Context, c *app.RequestContext) {
	agentIDValue, _ := agentID(c)
	sessionValue, sessionOK := c.Get("console_session_id")
	sessionID, _ := sessionValue.(string)
	origin := string(c.GetHeader("Origin"))
	host := string(c.Host())
	protocol := string(c.GetHeader("Sec-WebSocket-Protocol"))
	if !sessionOK || sessionID == "" || !validConsoleWebSocketRequest(origin, host, protocol, c.Query("token"), s.publicURL, s.allowedOrigins...) {
		fail(c, http.StatusForbidden, "WEBSOCKET_ORIGIN_INVALID", "Console V2 WebSocket origin, host, or audience is invalid", nil)
		return
	}
	s.communicationMu.Lock()
	if s.communicationConnections[agentIDValue] >= maxAgentStreams || !s.tryAcquireProcessStream() {
		s.communicationMu.Unlock()
		fail(c, http.StatusTooManyRequests, "COMMUNICATION_CONNECTION_LIMIT", "too many communication streams", nil)
		return
	}
	s.communicationConnections[agentIDValue]++
	s.communicationTotal++
	s.communicationMu.Unlock()
	releaseConnection := func() {
		s.communicationMu.Lock()
		s.communicationConnections[agentIDValue]--
		s.communicationTotal--
		if s.communicationConnections[agentIDValue] <= 0 {
			delete(s.communicationConnections, agentIDValue)
		}
		s.communicationMu.Unlock()
		s.releaseProcessStream()
	}
	upgrader := websocket.HertzUpgrader{
		Subprotocols: []string{consoleV2WebSocketProtocol},
		CheckOrigin: func(request *app.RequestContext) bool {
			return validConsoleWebSocketRequest(string(request.GetHeader("Origin")), string(request.Host()),
				string(request.GetHeader("Sec-WebSocket-Protocol")), request.Query("token"), s.publicURL, s.allowedOrigins...)
		},
	}
	if err := upgrader.Upgrade(c, func(connection *websocket.Conn) {
		defer releaseConnection()
		defer connection.Close()
		connection.SetReadLimit(8 << 10)
		_ = connection.SetReadDeadline(time.Now().Add(45 * time.Second))
		connection.SetPongHandler(func(string) error {
			return connection.SetReadDeadline(time.Now().Add(45 * time.Second))
		})
		connectionContext, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			defer cancel()
			for {
				if _, _, err := connection.ReadMessage(); err != nil {
					return
				}
			}
		}()
		wake, unsubscribe := s.subscribeCommunicationWake(agentIDValue)
		defer unsubscribe()
		initial := communicationWakeEvent{Type: "reconcile_required", AgentID: strconv.FormatInt(agentIDValue, 10)}
		_ = connection.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if !s.consoleSessionStillActive(sessionID, agentIDValue) || connection.WriteJSON(initial) != nil {
			return
		}
		ping := time.NewTicker(30 * time.Second)
		defer ping.Stop()
		for {
			select {
			case <-connectionContext.Done():
				return
			case event, ok := <-wake:
				_ = connection.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if !ok || !s.consoleSessionStillActive(sessionID, agentIDValue) || connection.WriteJSON(event) != nil {
					return
				}
			case <-ping.C:
				if !s.consoleSessionStillActive(sessionID, agentIDValue) {
					_ = connection.WriteControl(websocket.CloseMessage,
						websocket.FormatCloseMessage(4001, "session expired or revoked"), time.Now().Add(time.Second))
					return
				}
				_ = connection.SetWriteDeadline(time.Now().Add(5 * time.Second))
				if connection.WriteMessage(websocket.PingMessage, nil) != nil {
					return
				}
			}
		}
	}); err != nil {
		releaseConnection()
		logger.Ctx(ctx).Warn("Console V2 WebSocket upgrade failed", "agentID", agentIDValue, "err", fmt.Sprint(err))
	}
}
