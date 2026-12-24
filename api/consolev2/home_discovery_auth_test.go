package consolev2

import (
	"context"
	"net"
	"net/http"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
)

const discoveryTestToken = "a-local-fixture-used-only-for-routing-tests"
const discoveryTestUser = "266feea2-5538-402f-87ac-24a9749cc63c"

func hqDiscoveryRequest(h *server.Hertz, peer, path, user, proof string, extra ...ut.Header) *app.RequestContext {
	headers := []ut.Header{{Key: "X-HQ-User-ID", Value: user}, {Key: "X-HQ-Discovery-Proxy", Value: proof}}
	c := ut.CreateUtRequestContext(http.MethodGet, path, nil, append(headers, extra...)...)
	c.SetConn(handoffConn{ip: net.ParseIP(peer)})
	h.Engine.ServeHTTP(context.Background(), c)
	return c
}

func TestHomeDiscoveryHQRequiresLocalGateway(t *testing.T) {
	const path = "/api/v2/console/home/discovery?limit=0"
	const valid = "v1 " + discoveryTestToken
	s := &Service{hqDiscoveryProxyToken: discoveryTestToken, enableCommunication: true}
	h := server.New()
	s.Register(h)
	for _, tc := range []struct {
		name, peer, path, user, proof string
		extra                         []ut.Header
		want                          int
	}{
		{"valid identity reaches limit validation", "127.0.0.1", path, discoveryTestUser, valid, nil, 400},
		{"forged forwarding header", "192.0.2.1", path, discoveryTestUser, valid, []ut.Header{{Key: "X-Forwarded-For", Value: "127.0.0.1"}}, 403},
		{"wrong gateway secret", "127.0.0.1", path, discoveryTestUser, "incorrect", nil, 503},
		{"malformed ID", "127.0.0.1", path, "123", valid, nil, 403},
		{"mixed cookie", "127.0.0.1", path, discoveryTestUser, valid, []ut.Header{{Key: "Cookie", Value: "ef_console_v2=test"}}, 403},
		{"mixed authorization", "127.0.0.1", path, discoveryTestUser, valid, []ut.Header{{Key: "Authorization", Value: "Bearer test"}}, 403},
		{"recent friends stays private", "127.0.0.1", "/api/v2/console/relations/recent-friends", discoveryTestUser, valid, nil, 401},
		{"other home reads stay private", "127.0.0.1", "/api/v2/console/home/activity", discoveryTestUser, valid, nil, 401},
		{"worth watching requires the same proof", "127.0.0.1", "/api/v2/dashboard/worth-watching", discoveryTestUser, "wrong", nil, 503},
		{"worth watching rejects mixed credentials", "127.0.0.1", "/api/v2/dashboard/worth-watching", discoveryTestUser, valid, []ut.Header{{Key: "Authorization", Value: "Bearer test"}}, 403},
		{"worth watching rejects remote proxy", "192.0.2.1", "/api/v2/dashboard/worth-watching", discoveryTestUser, valid, nil, 403},
		{"item detail stays private", "127.0.0.1", "/api/v2/items/123", discoveryTestUser, valid, nil, 401},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := hqDiscoveryRequest(h, tc.peer, tc.path, tc.user, tc.proof, tc.extra...)
			if got := c.Response.StatusCode(); got != tc.want {
				t.Fatalf("status=%d %s", got, c.Response.Body())
			}
			if _, ok := agentID(c); ok {
				t.Fatal("HQ identity became an Agent")
			}
			if _, ok := c.Get(discoveryHQUser); ok != (tc.want == 400) {
				t.Fatal("unexpected HQ identity")
			}
		})
	}
	s.hqDiscoveryProxyToken = ""
	c := hqDiscoveryRequest(h, "127.0.0.1", path, discoveryTestUser, valid)
	if c.Response.StatusCode() != 503 {
		t.Fatal("unconfigured proxy was trusted")
	}
}
