package client

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	maxAttempts         = 4
	stepTimeout         = 30 * time.Second
	registrationPrimary = "www.eigenflux.ai"
	registrationMirror  = "www.eigenflux.net"
)

// RetryBudget is owned by one operation, including legacy download paths.
// It is not shared between commands, goroutines, or distinct files.
type RetryBudget struct {
	OnRetry          func(int)
	attempts         int
	proxyFailures    int // Origin responses must not change an accepted proxy handshake.
	deadline         time.Time
	registrationHost string // Empty for downloads and non-official servers.
}

func (b *RetryBudget) Exhausted() bool {
	return b.attempts >= maxAttempts || (!b.deadline.IsZero() && time.Until(b.deadline) <= 0)
}

// Get returns bounded bytes and closes the response. A nil budget performs
// a single request with the caller's original client for background refreshes.
func (b *RetryBudget) Get(hc *http.Client, req *http.Request, limit int64) (*http.Response, []byte, error) {
	if req.Method != http.MethodGet || req.Body != nil {
		return nil, nil, errors.New("expected a bodyless download")
	}
	if b == nil {
		return readOnce(hc, req, limit, true)
	}
	return b.read(hc, req, limit)
}

// Only these POSTs have a server-side receipt for identical payloads.
// Freeze the already signed JSON. Never re-run registration or sign again.
func canReplayRegistration(method, path string, body []byte) bool {
	if method != http.MethodPost || (path != "/agent-identities/registration-challenges" && path != "/agent-identities/provision") {
		return false
	}
	var payload struct {
		Key             string `json:"idempotency_key"`
		ExpectedAgentID string `json:"expected_agent_id"`
	}
	return json.Unmarshal(body, &payload) == nil && payload.ExpectedAgentID == "" && len(payload.Key) >= 16 && len(payload.Key) <= 128
}

func readOnce(hc *http.Client, req *http.Request, limit int64, download bool) (*http.Response, []byte, error) {
	// Reserve time for a retry if the proxy or server never replies.
	// A successful download can keep reading until the overall deadline.
	var timer *time.Timer
	_, managed := req.Context().Value(managedAttempt{}).(int)
	if _, standard := http.DefaultTransport.(*http.Transport); standard && hc.Transport == nil && (managed || !download) {
		local := *hc
		local.Transport = cliProxy()
		hc = &local
	}
	if managed {
		ctx, cancel := context.WithCancelCause(req.Context())
		defer cancel(nil)
		timer = time.AfterFunc(8*time.Second, func() { cancel(context.DeadlineExceeded) })
		defer timer.Stop()
		req = req.WithContext(ctx)
	}
	resp, err := hc.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) && context.Cause(req.Context()) == context.DeadlineExceeded {
			err = context.DeadlineExceeded
		}
		return nil, nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()
	if download {
		if resp.StatusCode != http.StatusOK {
			// CDN errors need only the status and Retry-After header.
			return resp, nil, nil
		}
		if timer != nil {
			timer.Stop()
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if errors.Is(err, context.Canceled) && context.Cause(req.Context()) == context.DeadlineExceeded {
			err = context.DeadlineExceeded
		}
		return resp, nil, fmt.Errorf("read response: %w", err)
	}
	if int64(len(data)) > limit {
		return resp, nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return resp, data, nil
}

func otherRegistrationHost(host string) string {
	if host == registrationMirror {
		return registrationPrimary
	}
	return registrationMirror
}

// Both sites must follow the same proxy policy, even on a cache hit.
func registrationProxy(rt http.RoundTripper, req *http.Request) (tlsProxy, compatible bool) {
	if rt == nil {
		rt = http.DefaultTransport
	}
	if p, ok := rt.(*proxyTransport); ok {
		rt = p.standard
	}
	t, ok := rt.(*http.Transport)
	if !ok || t.Proxy == nil {
		return false, true
	}
	proxy, err := t.Proxy(req)
	if err != nil {
		return false, false
	}
	other := req.Clone(req.Context())
	other.URL.Host = otherRegistrationHost(req.URL.Host)
	other.Host = other.URL.Host
	alt, err := t.Proxy(other)
	if err != nil || (proxy == nil) != (alt == nil) {
		return false, false
	}
	if proxy == nil {
		return false, true
	}
	return proxy.Scheme == "https", proxy.String() == alt.String()
}

// The eight-second attempt deadline can fire before Go's own TLS timeout.
// A TLS proxy has a separate handshake before CONNECT.
func traceRegistrationTLS(rt http.RoundTripper, req *http.Request) (*http.Request, func() bool) {
	tlsProxy, ok := registrationProxy(rt, req)
	if !ok {
		return req, nil
	}
	target := int32(1)
	if tlsProxy {
		target++
	}

	var starts atomic.Int32
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{
		// Transport can redial within one Do after a stale pooled connection.
		GetConn: func(string) {
			starts.Store(0)
			connected.Store(false)
		},
		TLSHandshakeStart: func() { starts.Add(1) },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			if err == nil && starts.Load() == target {
				connected.Store(true)
			}
		},
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}
	return req.WithContext(httptrace.WithClientTrace(req.Context(), trace)), func() bool {
		return starts.Load() == target && !connected.Load()
	}
}

// A managed attempt takes exactly one trip through proxyTransport. The
// compatibility handshake replaces the next attempt, never nests a retry.
type managedAttempt struct{}

func (b *RetryBudget) read(hc *http.Client, req *http.Request, limit int64) (*http.Response, []byte, error) {
	if b.deadline.IsZero() {
		timeout := stepTimeout
		if hc.Timeout > 0 {
			timeout = min(timeout, hc.Timeout)
		}
		b.deadline = time.Now().Add(timeout)
	}
	ctx, cancel := context.WithDeadline(req.Context(), b.deadline)
	defer cancel()
	deadline, _ := ctx.Deadline()
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if b.Exhausted() {
			return nil, nil, errors.New("request retry budget exhausted")
		}
		if b.attempts > 0 && b.OnRetry != nil {
			b.OnRetry(b.attempts)
		}
		attemptCtx := context.WithValue(ctx, managedAttempt{}, b.proxyFailures)
		next := req.Clone(attemptCtx)
		if b.attempts > 0 && req.Body != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, nil, err
			}
			next.Body = body
		}
		var inTLS func() bool
		if b.registrationHost != "" && b.registrationHost != req.URL.Host {
			next.URL.Host, next.Host = b.registrationHost, b.registrationHost
		} else if b.registrationHost != "" {
			next, inTLS = traceRegistrationTLS(hc.Transport, next)
		}
		b.attempts++
		resp, data, err := readOnce(hc, next, limit, req.Method == http.MethodGet)
		if ctx.Err() != nil || b.Exhausted() || (req.Body != nil && req.GetBody == nil) {
			return resp, data, err
		}
		minimum, ok := retryDelay(resp, data, err)
		if !ok {
			return resp, data, err
		}
		var network net.Error
		if inTLS != nil && inTLS() && errors.As(err, &network) && network.Timeout() {
			b.registrationHost = otherRegistrationHost(req.URL.Host)
		}
		var proxyErr ProxyConnectError
		if errors.As(err, &proxyErr) {
			b.proxyFailures++
		}
		delay := max(minimum, 500*time.Millisecond<<(b.attempts-1)) + rand.N(100*time.Millisecond)
		if delay >= time.Until(deadline) {
			return resp, data, err
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func retryDelay(resp *http.Response, data []byte, err error) (time.Duration, bool) {
	var proxyErr ProxyConnectError
	if errors.As(err, &proxyErr) {
		return proxyErr.wait, transientStatus(proxyErr.status)
	}
	if resp != nil && resp.StatusCode >= 400 {
		if !transientStatus(resp.StatusCode) {
			return 0, false
		}
		wait := retryAfter(resp.Header.Get("Retry-After"))
		if resp.StatusCode == http.StatusTooManyRequests {
			var envelope struct {
				Error struct {
					Details struct {
						Millis  int64 `json:"retry_after_ms"`
						Seconds int64 `json:"retry_after_seconds"`
					} `json:"details"`
				} `json:"error"`
			}
			if json.Unmarshal(data, &envelope) == nil {
				d := envelope.Error.Details
				wait = max(wait, boundedWait(d.Millis, time.Millisecond), boundedWait(d.Seconds, time.Second))
			}
		}
		return wait, true
	}
	var network net.Error
	return 0, errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EPIPE) || windowsConnectionLost(err) ||
		(errors.As(err, &network) && network.Timeout())
}

func transientStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// A delay beyond the step budget stops retries. Saturate before multiplying.
func boundedWait(n int64, unit time.Duration) time.Duration {
	return min(max(time.Duration(n), 0), stepTimeout/unit) * unit
}

func retryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil || errors.Is(err, strconv.ErrRange) {
		return boundedWait(n, time.Second)
	}
	if when, err := http.ParseTime(raw); err == nil {
		return min(stepTimeout, max(0, time.Until(when)))
	}
	return 0
}
