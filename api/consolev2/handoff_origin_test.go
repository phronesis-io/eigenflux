package consolev2

import (
	"net"
	"net/http"
	"testing"

	"github.com/cloudwego/hertz/pkg/common/ut"
	"github.com/cloudwego/hertz/pkg/network"
)

type handoffConn struct {
	network.Conn
	ip net.IP
}

func (conn handoffConn) RemoteAddr() net.Addr { return &net.TCPAddr{IP: conn.ip, Port: 1234} }

func TestHandoffOrigin(t *testing.T) {
	const (
		primary = "https://www.eigenflux.ai"
		mirror  = "https://www.eigenflux.net"
		edge    = "162.158.1.2"
		proxy   = "127.0.0.1"
	)
	_, loopback, err := net.ParseCIDR(proxy + "/32")
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{publicURL: primary, allowedOrigins: []string{mirror}, trustedProxyNets: []*net.IPNet{loopback}}
	for _, tc := range []struct {
		name, host, country, forwarded, peer, want string
	}{
		{"mirror without location", "www.eigenflux.net", "", "", proxy, mirror},
		{"mirror overseas", "WWW.EIGENFLUX.NET:443", "US", edge, proxy, mirror},
		{"apex mirror", "eigenflux.net", "", "", proxy, mirror},
		{"mainland", "www.eigenflux.ai", "CN", edge, proxy, mirror},
		{"IPv6 edge", "www.eigenflux.ai:443", "cn", "2606:4700::1", proxy, mirror},
		{"overseas", "www.eigenflux.ai", "US", edge, proxy, primary},
		{"Hong Kong", "www.eigenflux.ai", "HK", edge, proxy, primary},
		{"unknown", "www.eigenflux.ai", "XX", edge, proxy, primary},
		{"missing country", "www.eigenflux.ai", "", edge, proxy, primary},
		{"missing edge", "www.eigenflux.ai", "CN", "", proxy, primary},
		{"untrusted peer", "www.eigenflux.ai", "CN", edge, "192.0.2.1", primary},
		{"direct to Caddy", "www.eigenflux.ai", "CN", "192.0.2.1", proxy, primary},
		{"ambiguous chain", "www.eigenflux.ai", "CN", edge + ", 192.0.2.1", proxy, primary},
		{"ambiguous country", "www.eigenflux.ai", "US,CN", edge, proxy, primary},
		{"suffix", "www.eigenflux.net.example.org", "CN", edge, proxy, primary},
		{"nonstandard port", "www.eigenflux.net:8443", "CN", edge, proxy, primary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := ut.CreateUtRequestContext(http.MethodPost, "https://"+tc.host+"/api/v2/console/handoffs", nil)
			c.SetConn(handoffConn{ip: net.ParseIP(tc.peer)})
			c.Request.Header.Set("X-Forwarded-Host", "www.eigenflux.net")
			if tc.country != "" {
				c.Request.Header.Set("CF-IPCountry", tc.country)
			}
			if tc.forwarded != "" {
				c.Request.Header.Set("X-Forwarded-For", tc.forwarded)
			}
			if got := s.handoffOrigin(c, ""); got != tc.want {
				t.Fatalf("origin = %q, want %q", got, tc.want)
			}
		})
	}

	for _, tc := range []struct {
		name, host, country, preferred, want string
	}{
		{"prefer ai over mirror", "www.eigenflux.net", "", "ai", primary},
		{"prefer ai over mainland", "WWW.EIGENFLUX.AI:443", "CN", "ai", primary},
		{"prefer net overseas", "www.eigenflux.ai", "US", "net", mirror},
		{"prefer net on apex", "eigenflux.ai", "", "net", mirror},
		{"unknown preference on mirror", "eigenflux.net", "", "unknown", mirror},
		{"unknown preference on mainland", "www.eigenflux.ai", "CN", "ai.example", mirror},
		{"reject arbitrary URL", "www.eigenflux.ai", "", "https://example.org", primary},
		{"reject lookalike host", "www.eigenflux.ai.example.org", "CN", "net", primary},
		{"reject nonstandard port", "www.eigenflux.ai:8443", "CN", "net", primary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := ut.CreateUtRequestContext(http.MethodPost, "https://"+tc.host+"/api/v2/console/handoffs", nil)
			c.SetConn(handoffConn{ip: net.ParseIP(proxy)})
			c.Request.Header.Set("CF-IPCountry", tc.country)
			c.Request.Header.Set("X-Forwarded-For", edge)
			if got := s.handoffOrigin(c, tc.preferred); got != tc.want {
				t.Fatalf("origin = %q, want %q", got, tc.want)
			}
		})
	}

	for _, name := range []string{"CF-IPCountry", "X-Forwarded-For"} {
		c := ut.CreateUtRequestContext(http.MethodPost, primary+"/api/v2/console/handoffs", nil)
		c.SetConn(handoffConn{ip: net.ParseIP(proxy)})
		c.Request.Header.Set("CF-IPCountry", "CN")
		c.Request.Header.Set("X-Forwarded-For", edge)
		c.Request.Header.Add(name, "unexpected")
		if got := s.handoffOrigin(c, ""); got != primary {
			t.Fatalf("duplicate %s selected %q", name, got)
		}
	}
	for _, svc := range []*Service{
		{publicURL: primary},
		{publicURL: primary, allowedOrigins: []string{"https://www.eigenflux.net.example.org"}},
		{publicURL: "https://console.example.test", allowedOrigins: []string{mirror}},
	} {
		c := ut.CreateUtRequestContext(http.MethodPost, mirror+"/api/v2/console/handoffs", nil)
		for _, preferred := range []string{"", "ai", "net"} {
			if got := svc.handoffOrigin(c, preferred); got != svc.publicURL {
				t.Fatalf("unexpected origin %q for configuration %q, %v and preference %q", got, svc.publicURL, svc.allowedOrigins, preferred)
			}
		}
	}
}
