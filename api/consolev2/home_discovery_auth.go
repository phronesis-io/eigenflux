package consolev2

import (
	"context"
	"crypto/subtle"
	"net"
	"net/http"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/google/uuid"
)

const discoveryHQUser = "discovery_hq_user_id"

// Only discovery and today's curated broadcasts accept the gateway's read-only
// HQ identity. Each route keeps its normal authentication for Agent requests.
// An empty scope means the existing Console cookie route, which rejects bearers.
func (s *Service) hqReadHandlers(agentScope string, read app.HandlerFunc) []app.HandlerFunc {
	normal := s.consoleAuth(false)
	if agentScope != "" {
		normal = s.agentAuth(agentScope)
	}
	authenticate := func(ctx context.Context, c *app.RequestContext) {
		headers := &c.Request.Header
		// Hertz reuses the slice between PeekAll calls.
		userCount := len(headers.PeekAll("X-HQ-User-ID"))
		user := string(headers.Peek("X-HQ-User-ID"))
		proofs := headers.PeekAll("X-HQ-Discovery-Proxy")
		if userCount == 0 && len(proofs) == 0 && (agentScope != "" || len(c.GetHeader("Authorization")) == 0) {
			normal(ctx, c)
			return
		}
		// Trust only the local gateway with a dedicated secret. Never use
		// forwarded IP headers, a caller-supplied UUID or an HQ bearer alone.
		peer, _, err := net.SplitHostPort(c.RemoteAddr().String())
		if err != nil || !net.ParseIP(peer).IsLoopback() || len(c.GetHeader("Cookie")) != 0 || len(c.GetHeader("Authorization")) != 0 {
			fail(c, http.StatusForbidden, "DISCOVERY_PROXY_REQUIRED", "invalid discovery gateway", nil)
			c.Abort()
			return
		}
		if len(s.hqDiscoveryProxyToken) < 32 || len(proofs) != 1 || subtle.ConstantTimeCompare(proofs[0], []byte("v1 "+s.hqDiscoveryProxyToken)) != 1 || userCount != 1 {
			fail(c, http.StatusServiceUnavailable, "DISCOVERY_AUTH_UNAVAILABLE", "discovery authentication unavailable", nil)
			c.Abort()
			return
		}
		id, err := uuid.Parse(user)
		if err != nil || id == uuid.Nil || id.String() != user {
			fail(c, http.StatusForbidden, "DISCOVERY_IDENTITY_INVALID", "invalid discovery identity", nil)
			c.Abort()
			return
		}
		c.Set(discoveryHQUser, id)
		c.Next(ctx)
	}
	requireViewer := func(ctx context.Context, c *app.RequestContext) {
		if _, ok := c.Get(discoveryHQUser); ok {
			c.Next(ctx)
			return
		}
		s.requireCompleted(ctx, c)
	}
	return []app.HandlerFunc{authenticate, requireViewer, read}
}
