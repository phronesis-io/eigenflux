package client

import (
	"context"
	"net/http"
	"strings"
	"time"

	"cli.eigenflux.ai/internal/cache"
	"cli.eigenflux.ai/internal/config"
)

// ConsoleRoute is scoped to a single registration or handoff. Never save its
// endpoint to the user's server config, or take an origin from the network.
type ConsoleRoute struct {
	Endpoint string
	cacheDir string
}

func SelectConsoleRoute(ctx context.Context, server config.Server) ConsoleRoute {
	if ctx == nil {
		ctx = context.Background()
	}
	route := ConsoleRoute{Endpoint: server.Endpoint}
	origin := strings.TrimSuffix(server.Endpoint, "/")
	if ctx.Err() != nil || (origin != "https://"+registrationPrimary && origin != "https://"+registrationMirror) {
		return route
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodHead, origin+"/dashboard/handoff", nil)
	rt := http.DefaultTransport
	if _, standard := rt.(*http.Transport); standard {
		if proxy := cliProxy(); proxy != nil {
			rt = proxy
		}
	}
	if _, ok := registrationProxy(rt, req); !ok {
		return route
	}
	dir := cache.ServerDir(server.Name)
	key := routeNetworkKey()
	host, fresh := readRouteCache(dir, key, time.Now())
	if !fresh {
		if host == "" {
			host = req.URL.Host
		}
		host = probeConsoleRoute(ctx, rt, host)
		if host == "" {
			return route
		}
		writeRouteCache(dir, key, host, time.Now())
	}
	return ConsoleRoute{Endpoint: "https://" + host, cacheDir: dir}
}

// A missing preference leaves the choice to the server, including for old
// clients, inconclusive probes and installations with custom origins.
func (r ConsoleRoute) PreferredDomain() string {
	if r.cacheDir == "" {
		return ""
	}
	switch r.Endpoint {
	case "https://" + registrationPrimary:
		return "ai"
	case "https://" + registrationMirror:
		return "net"
	}
	return ""
}

// Configure only the clients used for this registration, handoff or its
// credential refresh. Other commands and custom endpoints keep their policy.
func (r ConsoleRoute) Configure(c *Client) {
	if c.officialV2() {
		c.route = &r
	}
}
