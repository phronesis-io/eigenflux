package client

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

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
	if _, ok := registrationProxy(http.DefaultTransport, req); !ok {
		return route
	}
	dir := filepath.Join(config.HomeDir(), "servers", server.Name)
	key := routeNetworkKey()
	host, fresh := readRouteCache(dir, key, time.Now())
	if !fresh {
		if host == "" {
			host = req.URL.Host
		}
		host = probeConsoleRoute(ctx, &http.Client{}, host)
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
	if r.cacheDir != "" {
		switch r.Endpoint {
		case "https://" + registrationPrimary:
			return "ai"
		case "https://" + registrationMirror:
			return "net"
		}
	}
	return ""
}

// Forget a failed route for the next command. Never replay a handoff to
// compensate for a lost response, or change routes on an auth rejection.
func (r ConsoleRoute) ObserveError(err error) {
	var api *APIError
	if err == nil || errors.Is(err, context.Canceled) || (errors.As(err, &api) && api.StatusCode < 500) {
		return
	}
	clearRouteCache(r.cacheDir)
}

// Registration may have switched origins on a destination TLS timeout.
// Follow the working origin for the rest of the command and remeasure next time.
func (r *ConsoleRoute) FollowRegistration(endpoint string) {
	if r.Endpoint != endpoint {
		clearRouteCache(r.cacheDir)
		r.Endpoint = endpoint
	}
}
