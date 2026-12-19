package client

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"cli.eigenflux.ai/internal/config"
)

func TestSelectConsoleRouteCache(t *testing.T) {
	t.Cleanup(config.UseHomeDir(t.TempDir()))
	server := config.Server{Name: "official", Endpoint: "https://" + registrationPrimary}
	dir := filepath.Join(config.HomeDir(), "servers", server.Name)
	key := routeNetworkKey()
	if key == "" {
		t.Skip("no active interface for a network-specific cache")
	}
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	var probes atomic.Int32
	http.DefaultTransport = retryTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != registrationMirror {
			return nil, context.DeadlineExceeded
		}
		probes.Add(1)
		resp := retryResponse(200, "")
		resp.Header.Set("Content-Type", "text/html")
		return resp, nil
	})

	writeRouteCache(dir, key, registrationPrimary, time.Now().Add(-5*time.Minute))
	route := SelectConsoleRoute(t.Context(), server)
	if route.Endpoint != "https://"+registrationMirror || route.PreferredDomain() != "net" {
		t.Fatalf("stale route was not remeasured: %+v", route)
	}
	route.ObserveError(&APIError{StatusCode: 401})
	if got := SelectConsoleRoute(t.Context(), server); got != route || probes.Load() != 1 {
		t.Fatalf("fresh route not reused: %+v probes=%d", got, probes.Load())
	}
	route.ObserveError(context.DeadlineExceeded)
	if host, _ := readRouteCache(dir, key, time.Now()); host != "" {
		t.Fatalf("retained unreachable route: %s", host)
	}
}

func TestSelectConsoleRouteBoundaries(t *testing.T) {
	t.Cleanup(config.UseHomeDir(t.TempDir()))
	dir := filepath.Join(config.HomeDir(), "servers", "official")
	writeRouteCache(dir, routeNetworkKey(), registrationMirror, time.Now())
	original, proxy := http.DefaultTransport, cliProxy
	t.Cleanup(func() { http.DefaultTransport, cliProxy = original, proxy })
	offline := retryTransport(func(*http.Request) (*http.Response, error) {
		t.Error("unexpected probe")
		return nil, context.DeadlineExceeded
	})
	http.DefaultTransport = offline
	cliProxy = func() http.RoundTripper { return offline }
	check := func(endpoint string) {
		t.Helper()
		got := SelectConsoleRoute(t.Context(), config.Server{Name: "official", Endpoint: endpoint})
		if got.Endpoint != endpoint || got.PreferredDomain() != "" {
			t.Fatalf("unexpected route for %s: %+v", endpoint, got)
		}
	}
	check("https://www.eigenflux.ai.example.org")
	http.DefaultTransport = &http.Transport{Proxy: func(r *http.Request) (*url.URL, error) {
		if r.URL.Host == registrationMirror {
			return nil, nil // NO_PROXY
		}
		return &url.URL{Scheme: "http", Host: "proxy.invalid"}, nil
	}}
	check("https://" + registrationPrimary)
}

func TestRegistrationMirrorTLSFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := ConsoleRoute{Endpoint: "https://" + registrationMirror, cacheDir: t.TempDir()}
		writeRouteCache(route.cacheDir, "key", registrationMirror, time.Now())
		c := New(route.Endpoint+"/api/v2", "", "1", Meta{})
		c.RetryRegistration = true
		signed, _ := json.Marshal(testPayload)
		calls := 0
		c.HTTPClient.Transport = retryTransport(func(r *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(r.Body)
			r.Body.Close()
			calls++
			if err != nil || !bytes.Equal(body, signed) || r.Host != r.URL.Host || r.Header.Get("Authorization") != "" {
				t.Fatal("changed signed registration request")
			}
			if calls == 1 {
				trace := httptrace.ContextClientTrace(r.Context())
				if r.Host != registrationMirror || trace == nil || trace.TLSHandshakeStart == nil {
					t.Fatal("missing mirror TLS trace")
				}
				trace.TLSHandshakeStart()
				return nil, context.DeadlineExceeded
			}
			if r.Host != registrationPrimary {
				t.Fatalf("retry host = %s", r.Host)
			}
			return retryResponse(200, `{"code":0}`), nil
		})
		if _, err := c.Post(provisionPath, testPayload); err != nil || calls != 2 {
			t.Fatalf("calls=%d err=%v", calls, err)
		}
		route.FollowRegistration(strings.TrimSuffix(c.BaseURL, "/api/v2"))
		if host, _ := readRouteCache(route.cacheDir, "key", time.Now()); host != "" || route.PreferredDomain() != "ai" {
			t.Fatalf("did not follow working registration host: %+v cache=%s", route, host)
		}
	})
}

func TestOfficialIdentityRejectsRedirect(t *testing.T) {
	for _, path := range []string{"/console/handoffs", "/agent-sessions/refresh", "/agent-identities/recovery-challenges", provisionPath} {
		c := New("https://"+registrationMirror+"/api/v2", "access", "1", Meta{})
		calls := 0
		c.HTTPClient.Transport = retryTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			r.Body.Close()
			resp := retryResponse(307, `{"code":0}`)
			resp.Header.Set("Location", "https://unexpected.example/redirect")
			return resp, nil
		})
		if _, err := c.Post(path, testPayload); err == nil || calls != 1 {
			t.Fatalf("%s followed a redirect or accepted its body", path)
		}
	}
}
