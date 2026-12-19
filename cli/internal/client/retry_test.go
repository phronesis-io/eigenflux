package client

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

type retryTransport func(*http.Request) (*http.Response, error)

func (rt retryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return rt(r) }

const registrationPath = "/agent-identities/registration-challenges"
const provisionPath = "/agent-identities/provision"

var testPayload = map[string]string{"idempotency_key": "registration-example-123", "signature": "fixed", "nonce": "same"}

func retryResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestRegistrationReplaysIdenticalBytes(t *testing.T) {
	for _, path := range []string{registrationPath, provisionPath} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New("https://example.com/api/v2", "", "1", Meta{})
				c.RetryRegistration = true
				var times []time.Time
				var retries []int
				c.OnRetry = func(n int) { retries = append(retries, n) }
				var original string
				c.HTTPClient.Transport = retryTransport(func(r *http.Request) (*http.Response, error) {
					body, err := io.ReadAll(r.Body)
					r.Body.Close()
					if err != nil || r.URL.Path != "/api/v2"+path || r.Method != "POST" || len(body) == 0 {
						t.Fatalf("changed request: %v", err)
					}
					if len(times) == 0 {
						original = string(body)
					}
					if string(body) != original {
						t.Fatal("changed signed bytes")
					}
					times = append(times, time.Now())
					switch len(times) {
					case 1:
						return nil, syscall.ECONNRESET
					case 2:
						return retryResponse(503, ""), nil
					case 3:
						return &http.Response{StatusCode: 201, Body: io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))}, nil
					default:
						return retryResponse(200, `{"code":0,"data":{"agent_id":"1"}}`), nil
					}
				})
				res, err := c.Post(path, testPayload)
				if err != nil || string(res.Data) != `{"agent_id":"1"}` || len(times) != 4 || !slices.Equal(retries, []int{1, 2, 3}) {
					t.Fatalf("err=%v retries=%v", err, retries)
				}
				for i := 1; i < len(times); i++ {
					delay := times[i].Sub(times[i-1])
					base := 500 * time.Millisecond << (i - 1)
					if delay < base || delay >= base+100*time.Millisecond {
						t.Fatalf("unexpected backoff %v", delay)
					}
				}
			})
		})
	}
}

func TestRegistrationStopsAtPolicyBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, path   string
		status       int
		header, body string
		attempts     int
	}{
		{"gateway", provisionPath, 504, "", "", 4},
		{"conflict", provisionPath, 409, "", "", 1},
		{"auth", registrationPath, 401, "", "", 1},
		{"denied", registrationPath, 403, "", "", 1},
		{"invalid", provisionPath, 400, "", "", 1},
		{"handoff", "/console/handoffs", 502, "", "", 1},
		{"other write", "/items", 503, "", "", 1},
		{"missing key", provisionPath, 503, "", "", 1},
		{"implicit recovery", provisionPath, 503, "", "", 1},
		{"bound identity", provisionPath, 503, "", "", 1},
		{"redirect", provisionPath, 307, "", "", 1},
		{"rate limit", registrationPath, 429, "", `{"error":{"details":{"retry_after_ms":31000}}}`, 1},
		{"seconds", registrationPath, 429, "60", "", 1},
		{"distant", registrationPath, 429, "Fri, 31 Dec 9999 23:59:59 GMT", "", 1},
		{"overflow", registrationPath, 429, "9999999999999999999999", "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tries := 0
				c := New("https://example.com/api/v2", "", "1", Meta{})
				c.RetryRegistration = true
				c.HTTPClient.Transport = retryTransport(func(r *http.Request) (*http.Response, error) {
					tries++
					r.Body.Close()
					resp := retryResponse(tc.status, tc.body)
					resp.Header.Set("Retry-After", tc.header)
					resp.Header.Set("Location", "https://elsewhere.invalid")
					return resp, nil
				})
				p := testPayload
				switch tc.name {
				case "missing key":
					p = map[string]string{}
				case "implicit recovery":
					c.RetryRegistration = false
				case "bound identity":
					p = map[string]string{"idempotency_key": "provision-existing-1234", "expected_agent_id": "42"}
				}
				_, err := c.Post(tc.path, p)
				if err == nil || tries != tc.attempts {
					t.Fatalf("err=%v attempts=%d", err, tries)
				}
				var api *APIError
				if tc.status >= 400 && (!errors.As(err, &api) || api.StatusCode != tc.status) {
					t.Fatalf("lost original error: %v", err)
				}
			})
		})
	}
}

func TestRegistrationRateLimitAndCancellation(t *testing.T) {
	for _, mode := range []string{"server", "cancel", "blocked", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tries := 0
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				c := New("https://example.com/api/v2", "", "1", Meta{}).WithContext(ctx)
				c.RetryRegistration = true
				c.HTTPClient.Transport = retryTransport(func(r *http.Request) (*http.Response, error) {
					tries++
					r.Body.Close()
					if mode == "deadline" || (mode == "blocked" && tries == 1) {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					if tries == 1 {
						resp := retryResponse(429, `{"error":{"details":{"retry_after_ms":2500}}}`)
						resp.Header.Set("Retry-After", time.Now().Add(time.Second).UTC().Format(http.TimeFormat))
						if mode == "cancel" {
							time.AfterFunc(100*time.Millisecond, cancel)
						}
						return resp, nil
					}
					return retryResponse(200, `{"code":0}`), nil
				})
				start := time.Now()
				_, err := c.Post(registrationPath, testPayload)
				elapsed := time.Since(start)
				switch mode {
				case "server":
					if err != nil || tries != 2 || elapsed < 2500*time.Millisecond || elapsed >= 2600*time.Millisecond {
						t.Fatalf("tries=%d wait=%v err=%v", tries, elapsed, err)
					}
				case "cancel":
					if !errors.Is(err, context.Canceled) || tries != 1 || elapsed != 100*time.Millisecond {
						t.Fatalf("tries=%d elapsed=%v err=%v", tries, elapsed, err)
					}
				case "blocked":
					if err != nil || tries != 2 || elapsed < 8500*time.Millisecond || elapsed >= 8600*time.Millisecond {
						t.Fatalf("tries=%d elapsed=%v err=%v", tries, elapsed, err)
					}
				case "deadline":
					if !errors.Is(err, context.DeadlineExceeded) || tries != 4 || elapsed != stepTimeout {
						t.Fatalf("tries=%d elapsed=%v err=%v", tries, elapsed, err)
					}
				}
			})
		})
	}
}

type delayedReader struct {
	io.Reader
	delay time.Duration
}

func (r *delayedReader) Read(buf []byte) (int, error) {
	time.Sleep(r.delay)
	r.delay = 0
	return r.Reader.Read(buf)
}

func TestDownloadTimeoutCoversHeadersWithoutTruncatingTransfer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var b RetryBudget
		attempts := 0
		c := &http.Client{Transport: retryTransport(func(r *http.Request) (*http.Response, error) {
			attempts++
			if attempts == 1 {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			status := http.StatusOK
			delay := 10 * time.Second
			if attempts == 2 {
				status = 503
				delay = time.Minute
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(&delayedReader{strings.NewReader("skills"), delay})}, nil
		})}
		req, _ := http.NewRequest("GET", "https://example.com/skills", nil)
		start := time.Now()
		_, data, err := b.Get(c, req, 100)
		elapsed := time.Since(start)
		if err != nil || string(data) != "skills" || attempts != 3 || elapsed < 19500*time.Millisecond || elapsed > 19700*time.Millisecond {
			t.Fatalf("data=%q attempts=%d wait=%v err=%v", data, attempts, elapsed, err)
		}
	})
}

func TestRegistrationTLSFallbackSharesBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New("https://www.eigenflux.ai/api/v2", "", "1", Meta{})
		c.RetryRegistration = true
		var hosts []string
		var body string
		c.HTTPClient.Transport = retryTransport(func(r *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(r.Body)
			r.Body.Close()
			if err != nil || r.URL.Scheme != "https" || r.Host != r.URL.Host || r.URL.Path != "/api/v2"+provisionPath {
				t.Errorf("bad request %v, Host=%s", r.URL, r.Host)
			}
			hosts = append(hosts, r.Host)
			if len(hosts) == 1 {
				body = string(raw)
				return nil, io.ErrUnexpectedEOF // the server may have committed
			}
			if body == "" || string(raw) != body {
				t.Error("signed bytes changed")
			}
			if len(hosts) == 2 {
				if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.TLSHandshakeStart != nil {
					tr.TLSHandshakeStart()
				}
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return retryResponse(503, ""), nil
		})
		_, err := c.Post(provisionPath, testPayload)
		if err == nil || !slices.Equal(hosts, []string{"www.eigenflux.ai", "www.eigenflux.ai", "www.eigenflux.net", "www.eigenflux.net"}) {
			t.Fatalf("hosts=%v err=%v", hosts, err)
		}
	})
}

func TestRegistrationTLSFallbackScope(t *testing.T) {
	for _, tc := range []struct {
		name, base, want string
	}{
		{"handshake", "https://www.eigenflux.ai", "www.eigenflux.net"},
		{"redial", "https://www.eigenflux.ai", "www.eigenflux.net"},
		{"connect", "https://www.eigenflux.ai", "www.eigenflux.ai"},
		{"response", "https://www.eigenflux.ai", "www.eigenflux.ai"},
		{"custom", "https://example.com", "example.com"},
		{"authenticated", "https://www.eigenflux.ai", "www.eigenflux.ai"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New(tc.base+"/api/v2", "", "1", Meta{})
				if tc.name == "authenticated" {
					c.Token = "test"
				}
				c.RetryRegistration = true
				calls := 0
				c.HTTPClient.Transport = retryTransport(func(r *http.Request) (*http.Response, error) {
					r.Body.Close()
					calls++
					if calls == 1 {
						if tr := httptrace.ContextClientTrace(r.Context()); tr != nil && tr.TLSHandshakeStart != nil && tc.name != "connect" {
							if tc.name == "redial" {
								tr.GotConn(httptrace.GotConnInfo{Reused: true})
								if tr.GetConn != nil {
									tr.GetConn(r.URL.Host)
								}
							}
							tr.TLSHandshakeStart()
							if tc.name == "response" {
								tr.TLSHandshakeDone(tls.ConnectionState{}, nil)
								tr.GotConn(httptrace.GotConnInfo{})
							}
						}
						return nil, context.DeadlineExceeded
					}
					if r.URL.Host != tc.want || r.Host != tc.want {
						t.Errorf("attempt %d: host=%s want=%s", calls, r.URL.Host, tc.want)
					}
					return retryResponse(200, `{"code":0}`), nil
				})
				for _, path := range []string{registrationPath, provisionPath} {
					if _, err := c.Post(path, testPayload); err != nil {
						t.Fatal(err)
					}
				}
				if calls != 3 {
					t.Fatalf("got %d requests", calls)
				}
			})
		})
	}
}

func TestRegistrationTLSProxyBoundary(t *testing.T) {
	req, _ := http.NewRequest("POST", "https://www.eigenflux.ai/api/v2"+registrationPath, nil)
	proxy := &url.URL{Scheme: "https", Host: "proxy.invalid"}
	rt := NewProxyTransport(&http.Transport{Proxy: http.ProxyURL(proxy)})
	traced, inTLS := traceRegistrationTLS(rt, req)
	tr := httptrace.ContextClientTrace(traced.Context())
	tr.TLSHandshakeStart()
	if inTLS() {
		t.Fatal("counted proxy TLS as destination TLS")
	}
	tr.TLSHandshakeDone(tls.ConnectionState{}, nil)
	tr.TLSHandshakeStart()
	if !inTLS() {
		t.Fatal("missed destination TLS after CONNECT")
	}

	rt = &http.Transport{Proxy: func(r *http.Request) (*url.URL, error) {
		if r.URL.Host == "www.eigenflux.net" {
			return nil, nil // NO_PROXY
		}
		return proxy, nil
	}}
	if _, check := traceRegistrationTLS(rt, req); check != nil {
		t.Fatal("allowed fallback to bypass proxy")
	}
}
