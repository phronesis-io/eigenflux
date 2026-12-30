package wechatauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

const (
	bundle  = "ai.eigenflux.app"
	session = "trusted-pre-login-session"
	// S256 test vector from RFC 7636, Appendix B.
	verifier  = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	challenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	grantCode = "abc-._~09"
	success   = `{"openid":"mobile-123","access_token":"private","refresh_token":"private"}`
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func fixture(t *testing.T) (*Client, *miniredis.Miniredis, *atomic.Int32) {
	t.Helper()
	store := miniredis.RunT(t)
	db := redis.NewClient(&redis.Options{Addr: store.Addr(), MaxRetries: -1})
	t.Cleanup(func() { db.Close() })
	c, err := New(db, bundle, "mobile", "fake-secret")
	if err != nil {
		t.Fatal(err)
	}
	calls := &atomic.Int32{}
	c.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		q := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Scheme != "https" || r.URL.Host != "api.weixin.qq.com" ||
			r.URL.Path != "/sns/oauth2/access_token" || len(q) != 4 || q.Get("code") != grantCode ||
			q.Get("secret") != "fake-secret" || q.Get("appid") != "mobile" || q.Get("grant_type") != "authorization_code" {
			t.Error("unexpected provider request")
		}
		return response(200, success), nil
	})
	return c, store, calls
}

func begin(t *testing.T, c *Client, binding string) Grant {
	t.Helper()
	state, err := c.Begin(t.Context(), binding, Start{bundle, challenge})
	if err != nil || !stateFormat.MatchString(state) {
		t.Fatal("could not begin", err)
	}
	return Grant{bundle, state, grantCode, verifier}
}

func TestMobileWireAndStorage(t *testing.T) {
	c, store, calls := fixture(t)
	var start Start
	if err := json.Unmarshal([]byte(`{"bundle_id":"ai.eigenflux.app","challenge":"`+challenge+`"}`), &start); err != nil {
		t.Fatal(err)
	}
	state, err := c.Begin(t.Context(), session, start)
	if err != nil {
		t.Fatal(err)
	}
	var grant Grant
	if err := json.Unmarshal([]byte(`{"bundle_id":"ai.eigenflux.app","state":"`+state+`","code":"abc-._~09","verifier":"`+verifier+`"}`), &grant); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		ttl      time.Duration
		exchange bool
	}{{120 * time.Second, false}, {15 * time.Minute, true}} {
		if step.exchange {
			got, err := c.Exchange(t.Context(), session, grant)
			if err != nil || got != (Subject{"mobile", "mobile-123"}) || calls.Load() != 1 {
				t.Fatal("unexpected exchange", err)
			}
		}
		keys := store.Keys()
		if len(keys) != 1 || store.TTL(keys[0]) != step.ttl {
			t.Fatal("wrong key count or lifetime")
		}
		value, err := store.Get(keys[0])
		if err != nil {
			t.Fatal(err)
		}
		visible := keys[0] + value + fmt.Sprintf("%+v %#v", grant, c)
		for _, raw := range []string{session, state, challenge, grantCode, verifier, "fake-secret", "private"} {
			if strings.Contains(visible, raw) {
				t.Fatal("raw grant material in storage or formatting")
			}
		}
	}
}

func TestBindingAndMalformedRequests(t *testing.T) {
	c, _, calls := fixture(t)
	ctx := t.Context()
	for _, id := range []string{bundle, "net.eigenflux.app"} {
		for _, suffix := range []string{"", ".beta", ".dev"} {
			if _, err := New(c.db, id+suffix, "mobile", "secret"); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, config := range [][3]string{{"ai.eigenflux.hq", "hq", "secret"}, {bundle, "", "secret"}, {bundle, "mobile", ""}} {
		if _, err := New(c.db, config[0], config[1], config[2]); err != ErrUnavailable {
			t.Fatal("invalid config accepted")
		}
	}
	for _, req := range []Start{{bundle + ".dev", challenge}, {bundle, ""}, {bundle, challenge + "="}, {bundle, challenge[:42] + "N"}} {
		if _, err := c.Begin(ctx, session, req); err != ErrInvalid {
			t.Fatal("invalid start accepted")
		}
	}
	if _, err := c.Begin(ctx, "", Start{bundle, challenge}); err != ErrInvalid {
		t.Fatal("empty session")
	}
	valid := begin(t, c, session)
	reject := func(client *Client, binding string, grant Grant) {
		t.Helper()
		if subject, err := client.Exchange(ctx, binding, grant); err != ErrInvalid || subject != (Subject{}) {
			t.Fatal("unexpected exchange", err)
		}
	}
	reject(c, "", valid)
	reject(c, "another", valid)
	for _, mutate := range []func(*Grant){
		func(g *Grant) { g.BundleID = "net.eigenflux.app" },
		func(g *Grant) { g.State = strings.Repeat("0", 48) },
		func(g *Grant) { g.State += "0" },
		func(g *Grant) { g.Verifier = challenge },
		func(g *Grant) { g.Verifier = verifier[:42] + "l" },
		func(g *Grant) { g.Code = "" },
		func(g *Grant) { g.Code = "x&code=y" },
		func(g *Grant) { g.Code = strings.Repeat("x", 257) },
	} {
		g := valid
		mutate(&g)
		reject(c, session, g)
	}
	other := *c
	other.appID = "other"
	reject(&other, session, valid)
	other = *c
	other.bundleID = bundle + ".dev"
	wrong := valid
	wrong.BundleID = other.bundleID
	reject(&other, session, wrong)
	if calls.Load() != 0 {
		t.Fatal("provider called before validation")
	}
	if _, err := c.Exchange(ctx, session, valid); err != nil {
		t.Fatal("bad guesses spent valid state", err)
	}
}

func TestReplacementAndExpiry(t *testing.T) {
	c, store, calls := fixture(t)
	first := begin(t, c, session)
	second := begin(t, c, session)
	if first.State == second.State {
		t.Fatal("state reused")
	}
	if _, err := c.Exchange(t.Context(), session, first); err != ErrInvalid {
		t.Fatal("old state accepted")
	}
	if _, err := c.Exchange(t.Context(), session, second); err != nil {
		t.Fatal("replacement rejected", err)
	}
	fresh := begin(t, c, session)
	fresh.Code = "fresh"
	store.FastForward(attemptTTL)
	if _, err := c.Exchange(t.Context(), session, fresh); err != ErrInvalid {
		t.Fatal("expired state accepted")
	}
	if calls.Load() != 1 {
		t.Fatal("unexpected provider calls")
	}
}

func TestConcurrentClaimsAndCrossSessionReplay(t *testing.T) {
	c, _, calls := fixture(t)
	grant := begin(t, c, session)
	var wg sync.WaitGroup
	var wins atomic.Int32
	for range 16 {
		wg.Go(func() {
			if _, err := c.Exchange(t.Context(), session, grant); err == nil {
				wins.Add(1)
			} else if err != ErrInvalid {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 || calls.Load() != 1 {
		t.Fatal("expected one claim")
	}
	other := begin(t, c, "other")
	if _, err := c.Exchange(t.Context(), "other", other); err != ErrInvalid {
		t.Fatal("code replay")
	}
	other.Code = "different"
	if _, err := c.Exchange(t.Context(), "other", other); err != ErrInvalid || calls.Load() != 1 {
		t.Fatal("state replay")
	}
}

func TestProviderFailureIsTerminalAndRedacted(t *testing.T) {
	for _, kind := range []string{"network", "redirect", "non-200", "oversize", "bad-json", "provider-error", "busy", "no-token", "no-subject"} {
		t.Run(kind, func(t *testing.T) {
			c, _, calls := fixture(t)
			c.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				calls.Add(1)
				switch kind {
				case "network":
					return nil, errors.New(r.URL.String())
				case "redirect":
					resp := response(302, "")
					resp.Header.Set("Location", "https://other.invalid/")
					return resp, nil
				case "non-200":
					return response(500, success), nil
				case "oversize":
					return response(200, success+strings.Repeat(" ", 1<<15)), nil
				case "bad-json":
					return response(200, success+"{}"), nil
				case "provider-error":
					return response(200, `{"errcode":40029,"errmsg":"private","openid":"bad","access_token":"private"}`), nil
				case "busy":
					return response(200, `{"errcode":-1}`), nil
				case "no-token":
					return response(200, `{"openid":"bad"}`), nil
				default:
					return response(200, `{"access_token":"private"}`), nil
				}
			})
			grant := begin(t, c, session)
			want := ErrUnavailable
			if kind == "provider-error" {
				want = ErrInvalid
			}
			if sub, err := c.Exchange(t.Context(), session, grant); err != want || sub != (Subject{}) {
				t.Fatal("unsafe error or subject")
			}
			if _, err := c.Exchange(t.Context(), session, grant); err != ErrInvalid || calls.Load() != 1 {
				t.Fatal("request retried")
			}
		})
	}
}

func TestStoreFailureIsClosed(t *testing.T) {
	c, store, calls := fixture(t)
	grant := begin(t, c, session)
	store.SetError("ERR private")
	if _, err := c.Begin(context.Background(), session, Start{bundle, challenge}); err != ErrUnavailable {
		t.Fatal("unsafe begin")
	}
	if _, err := c.Exchange(t.Context(), session, grant); err != ErrUnavailable || calls.Load() != 0 {
		t.Fatal("unsafe claim")
	}
}

func TestStructuredRedaction(t *testing.T) {
	c, _, _ := fixture(t)
	grant := begin(t, c, session)
	subject, err := c.Exchange(t.Context(), session, grant)
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	slog.New(slog.NewJSONHandler(&log, nil)).Info("login", "client", c, "subject", subject, "grant", grant)
	payload, err := json.Marshal([]any{c, subject, grant})
	if err != nil {
		t.Fatal(err)
	}
	rendered := log.String() + string(payload) + fmt.Sprintf("%+v", subject)
	for _, s := range []string{subject.OpenID, grant.State, grant.Code, grant.Verifier, c.secret} {
		if strings.Contains(rendered, s) {
			t.Fatal("leak in structured output")
		}
	}
}

func TestProviderTransportAndCancellation(t *testing.T) {
	client := providerClient()
	tr := client.Transport.(*http.Transport)
	if client.Timeout <= 0 || tr.Proxy != nil || !tr.DisableKeepAlives || tr.Protocols == nil || tr.Protocols.HTTP2() || !tr.Protocols.HTTP1() {
		t.Fatal("unsafe provider transport")
	}
	c, _, _ := fixture(t)
	grant := begin(t, c, session)
	ctx, cancel := context.WithCancel(httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{}))
	defer cancel()
	c.http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if httptrace.ContextClientTrace(r.Context()) != nil {
			t.Fatal("leaked caller trace")
		}
		cancel()
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(time.Second):
			t.Fatal("cancellation lost")
			return nil, nil
		}
	})
	if _, err := c.Exchange(ctx, session, grant); err != ErrUnavailable {
		t.Fatal("cancelled request succeeded")
	}
	if _, err := c.Exchange(t.Context(), session, grant); err != ErrInvalid {
		t.Fatal("cancelled grant reused")
	}
}

func TestCodeReplayScopeIsMobileAppID(t *testing.T) {
	c, _, _ := fixture(t)
	if _, err := c.Exchange(t.Context(), session, begin(t, c, session)); err != nil {
		t.Fatal(err)
	}
	other, err := New(c.db, bundle, "other", "secret")
	if err != nil {
		t.Fatal(err)
	}
	other.http.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return response(200, success), nil })
	if sub, err := other.Exchange(t.Context(), session, begin(t, other, session)); err != nil || sub.AppID != "other" {
		t.Fatal("wrong code scope", err)
	}
}
