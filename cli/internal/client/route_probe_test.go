package client

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestProbeConsoleRoute(t *testing.T) {
	const ai, mirror = registrationPrimary, registrationMirror
	for _, test := range []struct {
		name, previous        string
		aiMS, netMS, cancelMS int
		want                  string
		elapsedMS             int
	}{
		{"cold close race", "", 119, 20, 0, ai, 119},
		{"retain mirror", mirror, 20, 119, 0, mirror, 119},
		{"primary wins", mirror, 20, 900, 0, ai, 120},
		{"mirror wins", "", 900, 20, 0, mirror, 120},
		{"no wait for slower route", ai, 20, 900, 0, ai, 20},
		{"failed primary", ai, -1, 900, 0, mirror, 900},
		{"failed mirror", mirror, 20, -1, 0, ai, 20},
		{"both failed", "", -1, -1, 0, "", 0},
		{"both slow", "", 3000, 3000, 0, "", 2000},
		{"deadline during grace", "", 3000, 1990, 0, mirror, 2000},
		{"caller canceled", "", 3000, 20, 40, "", 40},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hc := &http.Client{Transport: retryTransport(func(req *http.Request) (*http.Response, error) {
					delay := test.aiMS
					if req.URL.Host == mirror {
						delay = test.netMS
					}
					if delay < 0 {
						return nil, errors.New("offline")
					}
					select {
					case <-req.Context().Done():
						return nil, req.Context().Err()
					case <-time.After(time.Duration(delay) * time.Millisecond):
						resp := retryResponse(http.StatusOK, "")
						resp.Header.Set("Content-Type", "text/html; charset=utf-8")
						return resp, nil
					}
				})}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if test.cancelMS > 0 {
					time.AfterFunc(time.Duration(test.cancelMS)*time.Millisecond, cancel)
				}
				start := time.Now()
				got := probeConsoleRoute(ctx, hc, test.previous)
				if elapsed := time.Since(start); got != test.want || elapsed != time.Duration(test.elapsedMS)*time.Millisecond {
					t.Errorf("got %q in %v, want %q in %dms", got, elapsed, test.want, test.elapsedMS)
				}
			})
		})
	}
}

func TestProbeConsoleRouteAnonymousAndStrict(t *testing.T) {
	jar, _ := cookiejar.New(nil)
	for _, host := range []string{registrationPrimary, registrationMirror} {
		jar.SetCookies(&url.URL{Scheme: "https", Host: host, Path: "/"}, []*http.Cookie{{Name: "session", Value: "secret"}})
	}
	hc := &http.Client{Jar: jar}
	original, proxy := http.DefaultTransport, cliProxy
	t.Cleanup(func() { http.DefaultTransport, cliProxy = original, proxy })
	cliProxy = func() http.RoundTripper {
		t.Error("unexpected proxy initialization for custom default transport")
		return nil
	}
	http.DefaultTransport = retryTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodHead || req.Body != nil || len(req.Header) != 0 ||
			req.URL.Scheme != "https" || req.URL.RequestURI() != "/dashboard/handoff" || req.URL.User != nil {
			t.Errorf("unexpected probe: %+v", req)
		}
		switch req.URL.Host {
		case registrationPrimary:
			resp := retryResponse(http.StatusFound, "")
			resp.Header.Set("Content-Type", "text/html")
			resp.Header.Set("Location", "https://unexpected.example/")
			return resp, nil
		case registrationMirror:
			resp := retryResponse(http.StatusOK, "")
			resp.Header.Set("Content-Type", "text/html-fake")
			return resp, nil
		default:
			t.Errorf("unexpected destination: %v", req.URL)
			return nil, errors.New("unexpected destination")
		}
	})
	if got := probeConsoleRoute(t.Context(), hc, ""); got != "" {
		t.Errorf("accepted an invalid response from %q", got)
	}
	if hc.Jar != jar || hc.CheckRedirect != nil || hc.Transport != nil {
		t.Error("probe changed caller's HTTP client")
	}
}

// Simulate the two origins on one local TLS listener. An API connection left
// open by provisioning must neither win the race for free nor be closed by it.
func TestProbeConsoleRouteColdPool(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Host != registrationPrimary {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	var dials atomic.Int32
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.TLSClientConfig.ServerName = "127.0.0.1"
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == registrationPrimary+":443" {
			dials.Add(1)
		}
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	hc := &http.Client{Transport: tr, Timeout: 3 * time.Second}
	defer hc.CloseIdleConnections()
	if !consoleReachable(t.Context(), hc, registrationPrimary) || dials.Load() != 1 {
		t.Fatal("failed to warm caller's pool")
	}
	if got := probeConsoleRoute(t.Context(), hc, registrationPrimary); got != registrationPrimary || dials.Load() != 2 {
		t.Fatalf("route %q, primary connections %d, want two", got, dials.Load())
	}
	if !consoleReachable(t.Context(), hc, registrationPrimary) || dials.Load() != 2 {
		t.Fatal("closed caller's warm connection")
	}
}
