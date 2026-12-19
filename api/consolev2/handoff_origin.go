package consolev2

import (
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/cloudwego/hertz/pkg/app"
)

const (
	globalConsoleOrigin   = "https://www.eigenflux.ai"
	mainlandConsoleOrigin = "https://www.eigenflux.net"
)

// Only select between configured official origins. Never copy a request header
// into a URL carrying a ticket and browser nonce.
func (s *Service) handoffOrigin(c *app.RequestContext) string {
	if !strings.EqualFold(s.publicURL, globalConsoleOrigin) ||
		!validConsoleSameOrigin(mainlandConsoleOrigin, "www.eigenflux.net", s.publicURL, s.allowedOrigins...) {
		return s.publicURL
	}

	switch strings.TrimSuffix(strings.ToLower(string(c.Host())), ":443") {
	case "www.eigenflux.net", "eigenflux.net":
		return mainlandConsoleOrigin
	case "www.eigenflux.ai", "eigenflux.ai":
		if s.mainlandViaCloudflare(c) {
			return mainlandConsoleOrigin
		}
	}
	return s.publicURL
}

// The .ai ingress is Cloudflare -> Caddy -> API. Caddy replaces untrusted
// X-Forwarded-For with its peer address. Reject ambiguous or unexpected chains.
func (s *Service) mainlandViaCloudflare(c *app.RequestContext) bool {
	country := c.Request.Header.PeekAll("CF-IPCountry")
	if len(country) != 1 || !strings.EqualFold(strings.TrimSpace(string(country[0])), "CN") {
		return false
	}
	host, _, err := net.SplitHostPort(c.RemoteAddr().String())
	if err != nil {
		return false
	}
	peer := net.ParseIP(host)
	if !slices.ContainsFunc(s.trustedProxyNets, func(n *net.IPNet) bool { return n.Contains(peer) }) {
		return false
	}
	forwarded := c.Request.Header.PeekAll("X-Forwarded-For")
	if len(forwarded) != 1 {
		return false
	}
	edge, err := netip.ParseAddr(strings.TrimSpace(string(forwarded[0])))
	if err != nil || edge.Zone() != "" {
		return false
	}
	return slices.ContainsFunc(cloudflareEdgeNetworks, func(p netip.Prefix) bool { return p.Contains(edge.Unmap()) })
}

// Published ranges from https://www.cloudflare.com/ips-v4/ and
// https://www.cloudflare.com/ips-v6/. Unknown edges use the default origin.
var cloudflareEdgeNetworks = []netip.Prefix{
	netip.MustParsePrefix("173.245.48.0/20"),
	netip.MustParsePrefix("103.21.244.0/22"),
	netip.MustParsePrefix("103.22.200.0/22"),
	netip.MustParsePrefix("103.31.4.0/22"),
	netip.MustParsePrefix("141.101.64.0/18"),
	netip.MustParsePrefix("108.162.192.0/18"),
	netip.MustParsePrefix("190.93.240.0/20"),
	netip.MustParsePrefix("188.114.96.0/20"),
	netip.MustParsePrefix("197.234.240.0/22"),
	netip.MustParsePrefix("198.41.128.0/17"),
	netip.MustParsePrefix("162.158.0.0/15"),
	netip.MustParsePrefix("104.16.0.0/13"),
	netip.MustParsePrefix("104.24.0.0/14"),
	netip.MustParsePrefix("172.64.0.0/13"),
	netip.MustParsePrefix("131.0.72.0/22"),
	netip.MustParsePrefix("2400:cb00::/32"),
	netip.MustParsePrefix("2606:4700::/32"),
	netip.MustParsePrefix("2803:f800::/32"),
	netip.MustParsePrefix("2405:b500::/32"),
	netip.MustParsePrefix("2405:8100::/32"),
	netip.MustParsePrefix("2a06:98c0::/29"),
	netip.MustParsePrefix("2c0f:f248::/32"),
}
