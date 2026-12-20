package client

import (
	"context"
	"mime"
	"net/http"
	"time"
)

// A single RoundTrip carries no cookie jar and cannot follow redirects.
// A fresh pool keeps previous API requests from giving either site a head start.
func probeConsoleRoute(ctx context.Context, rt http.RoundTripper, previous string) string {
	if ctx.Err() != nil {
		return ""
	}
	switch t := rt.(type) {
	case *http.Transport:
		cold := t.Clone()
		defer cold.CloseIdleConnections()
		rt = cold
	case *proxyTransport:
		cold := &proxyTransport{standard: t.standard.Clone(), compatible: t.compatible.Clone()}
		defer cold.CloseIdleConnections()
		rt = cold
	}

	deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	results := make(chan string, 2) // Neither sender waits for a canceled caller.
	for _, host := range []string{registrationPrimary, registrationMirror} {
		go func() {
			if consoleReachable(deadline, rt, host) {
				results <- host
			} else {
				results <- ""
			}
		}()
	}

	var best string
	var grace <-chan time.Time
wait:
	for range 2 {
		select {
		case <-deadline.Done():
			break wait
		case <-grace:
			break wait
		case host := <-results:
			if host == "" {
				continue
			}
			best = host
			if previous == "" || best == previous {
				break wait
			}
			grace = time.After(100 * time.Millisecond)
		}
	}
	if ctx.Err() != nil {
		return ""
	}
	return best
}

func consoleReachable(ctx context.Context, rt http.RoundTripper, host string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+host+"/dashboard/handoff", nil)
	if err != nil {
		return false
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	kind, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return resp.StatusCode == http.StatusOK && err == nil && kind == "text/html"
}
