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
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"cli.eigenflux.ai/internal/config"
)

func TestSelectConsoleRouteCache(t *testing.T) {
	t.Cleanup(config.UseHomeDir(t.TempDir()))
	server := config.Server{Name: "official", Endpoint: "https://" + registrationPrimary + "//"}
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
	c := New(route.Endpoint+"/api/v2", "test", "1", Meta{})
	route.Configure(c)
	c.HTTPClient.Transport = retryTransport(func(*http.Request) (*http.Response, error) { return retryResponse(401, ""), nil })
	_, _ = c.Post("/console/handoffs", nil)
	if got := SelectConsoleRoute(t.Context(), server); got != route || probes.Load() != 1 {
		t.Fatalf("fresh route not reused: %+v probes=%d", got, probes.Load())
	}
	for _, status := range []int{0, 200, 503} {
		writeRouteCache(dir, key, registrationMirror, time.Now())
		c.HTTPClient.Transport = retryTransport(func(*http.Request) (*http.Response, error) {
			if status == 0 {
				return nil, context.DeadlineExceeded
			}
			return retryResponse(status, "<html>not an API</html>"), nil
		})
		_, err := c.Post("/console/handoffs", nil)
		if host, _ := readRouteCache(dir, key, time.Now()); err == nil || host != "" {
			t.Fatalf("failed site remained cached: status=%d host=%s err=%v", status, host, err)
		}
	}
}

func TestSelectConsoleRouteBoundaries(t *testing.T) {
	t.Cleanup(config.UseHomeDir(t.TempDir()))
	dir := filepath.Join(config.HomeDir(), "servers", "official")
	writeRouteCache(dir, routeNetworkKey(), registrationMirror, time.Now())
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	offline := retryTransport(func(*http.Request) (*http.Response, error) {
		t.Error("unexpected probe")
		return nil, context.DeadlineExceeded
	})
	http.DefaultTransport = offline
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
	oldProxy := cliProxy
	t.Cleanup(func() { cliProxy = oldProxy })
	cliProxy = func() http.RoundTripper { return http.DefaultTransport }
	check("https://" + registrationPrimary)
}

func TestRegistrationMirrorTLSFallback(t *testing.T) {
	for _, status := range []int{200, 400} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				route := ConsoleRoute{Endpoint: "https://" + registrationMirror, cacheDir: t.TempDir()}
				writeRouteCache(route.cacheDir, "key", registrationMirror, time.Now())
				c := New(route.Endpoint+"/api/v2", "", "1", Meta{})
				route.Configure(c)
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
					return retryResponse(status, `{"code":0}`), nil
				})
				if _, err := c.Post(provisionPath, testPayload); (err == nil) != (status == 200) || calls != 2 {
					t.Fatalf("calls=%d err=%v", calls, err)
				}
				if host, _ := readRouteCache(route.cacheDir, "key", time.Now()); host != "" {
					t.Fatalf("TLS failure left %s cached after HTTP %d", host, status)
				}
				if status == 200 && c.BaseURL != "https://"+registrationPrimary+"/api/v2" {
					t.Fatal("did not follow the working site")
				}
			})
		})
	}
}

func TestRedirectPolicyScopedToConsoleRoute(t *testing.T) {
	for _, routed := range []bool{true, false} {
		c := New("https://"+registrationMirror+"/api/v2", "access", "1", Meta{})
		dir := t.TempDir()
		writeRouteCache(dir, "key", registrationMirror, time.Now())
		if routed {
			ConsoleRoute{Endpoint: "https://" + registrationMirror, cacheDir: dir}.Configure(c)
		}
		calls := 0
		c.HTTPClient.Transport = retryTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			r.Body.Close()
			if calls == 2 {
				return retryResponse(200, `{"code":0}`), nil
			}
			resp := retryResponse(307, `{"code":0}`)
			resp.Header.Set("Location", "/redirect")
			return resp, nil
		})
		_, err := c.Post("/agent-sessions/refresh", testPayload)
		if _, fresh := readRouteCache(dir, "key", time.Now()); fresh == routed {
			t.Fatalf("routed=%t cache still fresh=%t", routed, fresh)
		}
		if (routed && (err == nil || calls != 1)) || (!routed && (err != nil || calls != 2)) {
			t.Fatalf("routed=%t calls=%d err=%v", routed, calls, err)
		}
	}
}
