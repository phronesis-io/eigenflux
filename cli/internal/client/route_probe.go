package client

import (
	"context"
	"mime"
	"net/http"
	"time"
)

// Race the actual dashboard origins without an Agent token, cookies or ticket.
// A close result keeps the previous route, or the primary on a cold start.
func probeConsoleRoute(ctx context.Context, hc *http.Client, previous string) string {
	if ctx.Err() != nil {
		return ""
	}
	if previous != registrationMirror {
		previous = registrationPrimary
	}

	probe := *hc
	probe.Jar = nil
	probe.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if _, standard := http.DefaultTransport.(*http.Transport); standard && probe.Transport == nil {
		probe.Transport = cliProxy()
	}
	if probe.Transport == nil {
		probe.Transport = http.DefaultTransport
	}

	// Give both sites a cold connection pool, even after an earlier API
	// call on this command. Preserve TLS roots and CONNECT compatibility.
	switch t := probe.Transport.(type) {
	case *http.Transport:
		probe.Transport = t.Clone()
		defer probe.CloseIdleConnections()
	case *proxyTransport:
		probe.Transport = &proxyTransport{standard: t.standard.Clone(), compatible: t.compatible.Clone()}
		defer probe.CloseIdleConnections()
	}

	deadline, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	results := make(chan string, 2) // Neither sender waits for a canceled caller.
	for _, host := range []string{registrationPrimary, registrationMirror} {
		go func() {
			if consoleReachable(deadline, &probe, host) {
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
			if best == previous {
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

func consoleReachable(ctx context.Context, hc *http.Client, host string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+host+"/dashboard/handoff", nil)
	if err != nil {
		return false
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	kind, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return resp.StatusCode == http.StatusOK && err == nil && kind == "text/html"
}
