package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Only the proxy can reach the TLS test server. Never resolve example.com.
func proxyClient(t *testing.T, proxy http.Handler, origin *httptest.Server) *http.Client {
	t.Helper()
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("test", "secret")
	roots := x509.NewCertPool()
	if origin != nil {
		roots.AddCert(origin.Certificate())
	}
	base := &http.Transport{
		Proxy:           http.ProxyURL(u),
		TLSClientConfig: &tls.Config{RootCAs: roots},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != u.Host {
				t.Errorf("unexpected direct connection to %s", addr)
				return nil, fmt.Errorf("direct connection")
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	c := &http.Client{Transport: NewProxyTransport(base), Timeout: 5 * time.Second}
	t.Cleanup(c.CloseIdleConnections)
	return c
}

func TestProxyConnectCompatibility(t *testing.T) {
	for _, tc := range []struct {
		name, method            string
		first, status, connects int
	}{
		{"standard", "GET", 200, 200, 1},
		{"skills", "GET", 502, 200, 2},
		{"registration", "POST", 502, 201, 2},
		{"origin error", "POST", 200, 502, 1},
		{"origin error after retry", "POST", 503, 502, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits, connects atomic.Int32
			path, body := "/skills/latest/manifest.json", ""
			if tc.method == "POST" {
				path, body = "/api/v2/agent-identities/registration-challenges", `{"idempotency_key":"test"}`
			}
			origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				b, err := io.ReadAll(r.Body)
				if err != nil || string(b) != body || r.Method != tc.method || r.URL.Path != path {
					t.Errorf("wrong origin request: %s %s %q %v", r.Method, r.URL.Path, b, err)
				}
				if r.Header.Get("Proxy-Connection") != "" || r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Authorization") != "Bearer test" {
					t.Error("incorrect origin headers")
				}
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(origin.Close)
			c := proxyClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := connects.Add(1)
				if r.Method != "CONNECT" || r.Host != "example.com:443" || r.Header.Get("Authorization") != "" || r.Header.Get("Proxy-Authorization") != "Basic dGVzdDpzZWNyZXQ=" {
					t.Error("incorrect CONNECT or proxy authentication")
				}
				if n == 1 && tc.first != 200 {
					w.WriteHeader(tc.first)
					return
				}
				if n > 1 && (r.Header.Get("Proxy-Connection") != "Keep-Alive" || r.UserAgent() != "EigenFlux-CLI") {
					t.Error("missing compatibility headers")
				}
				tunnel(t, w, origin.Listener.Addr().String())
			}), origin)
			req, err := http.NewRequest(tc.method, "https://example.com"+path, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer test")
			resp, err := c.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.status || hits.Load() != 1 || int(connects.Load()) != tc.connects {
				t.Fatalf("status=%d origin=%d CONNECT=%d", resp.StatusCode, hits.Load(), connects.Load())
			}
		})
	}
}

func tunnel(t *testing.T, w http.ResponseWriter, addr string) {
	t.Helper()
	up, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Error(err)
		return
	}
	defer up.Close()
	down, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	defer down.Close()
	io.WriteString(down, "HTTP/1.1 200 Connection Established\r\n\r\n")
	go io.Copy(up, down)
	io.Copy(down, up)
}

func TestProxyConnectFailure(t *testing.T) {
	for _, tc := range []struct {
		status, count int
		stream        bool
	}{
		{403, 1, false}, {407, 1, false}, {502, 2, false}, {504, 2, false}, {502, 1, true},
	} {
		t.Run(fmt.Sprintf("status%d/stream%t", tc.status, tc.stream), func(t *testing.T) {
			var calls atomic.Int32
			c := proxyClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
			}), nil)
			var body io.Reader = strings.NewReader("body")
			if tc.stream {
				body = io.NopCloser(body)
			}
			_, err := c.Post("https://example.com/submit", "text/plain", body)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("proxy CONNECT failed (HTTP %d)", tc.status)) || strings.Contains(err.Error(), "secret") || int(calls.Load()) != tc.count {
				t.Fatalf("CONNECT=%d, err=%v", calls.Load(), err)
			}
		})
	}
}

func TestProxyConnectKeepsCustomPolicy(t *testing.T) {
	base := &http.Transport{ProxyConnectHeader: http.Header{"Proxy-Authorization": {"custom"}}}
	if NewProxyTransport(base) != base {
		t.Fatal("overrode a custom proxy policy")
	}
}

func TestProxyConnectStillVerifiesTLS(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("sent request to untrusted destination")
	}))
	t.Cleanup(origin.Close)
	var calls atomic.Int32
	c := proxyClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		tunnel(t, w, origin.Listener.Addr().String())
	}), nil)
	_, err := c.Get("https://example.com/")
	var certErr x509.UnknownAuthorityError
	if !errors.As(err, &certErr) || calls.Load() != 2 {
		t.Fatalf("CONNECT=%d, err=%v", calls.Load(), err)
	}
}

func TestProxyAndOriginShareRegistrationAttempts(t *testing.T) {
	var hits, connects atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != "POST" || r.URL.Path != "/api/v2"+provisionPath || r.Header.Get("Proxy-Authorization") != "" {
			t.Error("unexpected registration")
		}
		// Force a fresh tunnel to exercise a later proxy failure as well.
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(origin.Close)
	c := New("https://example.com/api/v2", "", "1", Meta{})
	c.RetryRegistration = true
	c.HTTPClient = proxyClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := connects.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.Header.Get("Proxy-Connection") != "Keep-Alive" || r.UserAgent() != "EigenFlux-CLI" {
			t.Error("retry lost proxy compatibility")
		}
		if n == 3 {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		tunnel(t, w, origin.Listener.Addr().String())
	}), origin)
	c.HTTPClient.Timeout = 15 * time.Second
	_, err := c.Post(provisionPath, testPayload)
	var api *APIError
	if !errors.As(err, &api) || api.StatusCode != 503 || connects.Load() != 4 || hits.Load() != 2 {
		t.Fatalf("CONNECT=%d origin=%d err=%v", connects.Load(), hits.Load(), err)
	}
}

func TestOriginFailureKeepsAcceptedProxyHandshake(t *testing.T) {
	var hits atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Connection", "close")
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer origin.Close()
	c := proxyClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.UserAgent() == "EigenFlux-CLI" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		tunnel(t, w, origin.Listener.Addr().String())
	}), origin)
	req, _ := http.NewRequest(http.MethodGet, "https://example.com/skills/latest/manifest.json", nil)
	var b RetryBudget
	resp, _, err := b.Get(c, req, 1024)
	if err != nil || resp.StatusCode != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("origin hits=%d error=%v", hits.Load(), err)
	}
}

func TestCallerOwnedProxyAttempts(t *testing.T) {
	var calls atomic.Int32
	c := New("https://example.com/api/v1", "", "1", Meta{})
	c.HTTPClient = proxyClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if (r.UserAgent() == "EigenFlux-CLI") != (n > 1) {
			t.Error("wrong CONNECT handshake")
		}
		w.WriteHeader(http.StatusBadGateway)
	}), nil)
	for i := 0; i < 3; i++ {
		_, err := c.WithProxyAttempt(i).Post("/install/report", nil)
		if err == nil || int(calls.Load()) != i+1 {
			t.Fatalf("attempt %d: CONNECT=%d err=%v", i, calls.Load(), err)
		}
	}
}
