package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"
)

// ProxyConnectError identifies a failed tunnel before any application request.
// Proxy status text may contain sensitive information, so use only the code.
type ProxyConnectError struct {
	status int
	wait   time.Duration
}

func (e ProxyConnectError) Error() string {
	return fmt.Sprintf("HTTPS proxy CONNECT failed (HTTP %d); check proxy access to the destination", e.status)
}

// CanRetryNow is for callers whose existing backoff cannot honor a proxy delay.
func (e ProxyConnectError) CanRetryNow() bool {
	return transientStatus(e.status) && e.wait == 0
}

type proxyTransport struct {
	standard, compatible *http.Transport
}

// Keep CLI proxy handling out of the process-wide default transport. Initialize
// after main configures the platform TLS roots and retain connection pooling.
var cliProxy = sync.OnceValue(func() http.RoundTripper {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok || (os.Getenv("HTTPS_PROXY") == "" && os.Getenv("https_proxy") == "") {
		return nil
	}
	return NewProxyTransport(base)
})

// NewProxyTransport wraps the CLI's default transport after TLS setup. Both
// pools use the same environment proxy, exclusions, authentication and roots.
func NewProxyTransport(base *http.Transport) http.RoundTripper {
	// A custom CONNECT policy owns its authentication and handshakes.
	if base.OnProxyConnectResponse != nil || base.GetProxyConnectHeader != nil || len(base.ProxyConnectHeader) != 0 {
		return base
	}
	standard := base.Clone()
	standard.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
		if resp.StatusCode != http.StatusOK {
			return ProxyConnectError{resp.StatusCode, retryAfter(resp.Header.Get("Retry-After"))}
		}
		return nil
	}
	// Some local proxies expect an explicit keep-alive on HTTP/1.1 CONNECT.
	// These headers go only to the proxy, never to the origin.
	compatible := standard.Clone()
	compatible.ProxyConnectHeader = http.Header{
		"Proxy-Connection": {"Keep-Alive"},
		"User-Agent":       {"EigenFlux-CLI"},
	}
	return &proxyTransport{standard, compatible}
}

// WithProxyAttempt lets a caller with its own retry loop select the handshake
// without starting a second retry loop in the transport.
func (c *Client) WithProxyAttempt(attempt int) *Client {
	ctx := c.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	return c.WithContext(context.WithValue(ctx, managedAttempt{}, attempt))
}

func (t *proxyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if attempt, ok := req.Context().Value(managedAttempt{}).(int); ok {
		if attempt > 0 {
			return t.compatible.RoundTrip(req)
		}
		return t.standard.RoundTrip(req)
	}
	resp, err := t.standard.RoundTrip(req)
	var code ProxyConnectError
	if err == nil || req.Context().Err() != nil || !errors.As(err, &code) || code.wait > 0 {
		return resp, err
	}
	switch code.status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
	default:
		return resp, err
	}

	// The tunnel failed before TLS or any application bytes were sent.
	// net/http still closes the body on failure, including for registration.
	retry := req.Clone(req.Context())
	if req.Body != nil && req.Body != http.NoBody {
		if req.GetBody == nil {
			return nil, err
		}
		body, bodyErr := req.GetBody()
		if bodyErr != nil {
			return nil, bodyErr
		}
		retry.Body = body
	}
	return t.compatible.RoundTrip(retry)
}

func (t *proxyTransport) CloseIdleConnections() {
	t.standard.CloseIdleConnections()
	t.compatible.CloseIdleConnections()
}
