package cmd

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"cli.eigenflux.ai/internal/auth"
	"cli.eigenflux.ai/internal/gatewaysign"
)

func TestAPIProductCallSignsExactBodyAndIdempotencyKey(t *testing.T) {
	tempHome(t)
	pub, _, _, err := auth.LoadOrCreateIdentity(activeServerName())
	if err != nil {
		t.Fatal(err)
	}
	wantPath := "/v1/call/3"
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		b, _ := io.ReadAll(r.Body)
		ts, n := r.Header.Get("EF-Timestamp"), r.Header.Get("EF-Nonce")
		sig, err := base64.RawURLEncoding.DecodeString(r.Header.Get("EF-Signature"))
		data, _ := gatewaysign.Canonical("POST", r.Host, wantPath, "", ts, n, "attempt", b)
		if r.URL.Path != wantPath || err != nil || !ed25519.Verify(pub, data, sig) || r.Header.Get("Authorization") != "" || r.Header.Get("EF-Key") != auth.IdentityFingerprint(pub) || string(b) != "{}" {
			t.Error("incorrect signed request")
		}
		io.WriteString(w, "{}")
	}))
	defer srv.Close()
	for path, args := range map[string][]string{
		"/v1/call/3":              {"call", "3"},
		"/v1/workflows":           {"workflow"},
		"/v1/workflows/45/call/3": {"call", "3", "--workflow-id", "45"},
	} {
		wantPath, called = path, false
		cmd := newAPIProductsCmd()
		cmd.SetArgs(append(args, "--gateway", srv.URL, "--idempotency-key", "attempt"))
		cmd.SetIn(strings.NewReader("{}"))
		cmd.SetOut(io.Discard)
		if err := cmd.ExecuteContext(context.Background()); err != nil || !called {
			t.Fatalf("call=%t err=%v", called, err)
		}
	}
}

func TestAPIProductOutputAndRecoveryFields(t *testing.T) {
	tempHome(t)
	old := formatFlag
	t.Cleanup(func() { formatFlag = old })
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "12")
		w.WriteHeader(status)
		if status == 200 {
			io.WriteString(w, `{"price_fen":9007199254740993}`)
			return
		}
		io.WriteString(w, `{"error_code":"LIMIT","console_url":"https://example.org/wallet","auto_pay_limit_fen":0}`)
	}))
	defer srv.Close()
	for _, format := range []string{"json", "table", "agent"} {
		formatFlag = format
		cmd := newAPIProductsCmd()
		var output strings.Builder
		cmd.SetOut(&output)
		cmd.SetArgs([]string{"products", "--gateway", srv.URL})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(output.String(), "9007199254740993") || (format == "table") != strings.Contains(output.String(), "PRICE_FEN") {
			t.Fatal(output.String())
		}
	}
	for _, s := range []int{403, 429} {
		status = s
		cmd := newAPIProductsCmd()
		cmd.SetArgs([]string{"products", "--gateway", srv.URL})
		err := cmd.Execute()
		if err == nil {
			t.Fatal("missing gateway error")
		}
		for _, field := range []string{"LIMIT", "auto_pay_limit_fen=0", "https://example.org/wallet", "Retry-After", "12"} {
			if !strings.Contains(err.Error(), field) {
				t.Fatal(err)
			}
		}
	}
}

func TestGatewayInvalidInputReportsFieldErrors(t *testing.T) {
	const body = `{"error_code":"INVALID_INPUT","field_errors":[{"field":"handle","rule":"pattern","message":"Use a username without @"},{"field":"max_cost_usd","rule":"enum","message":"Expected 0.00045"}]}`
	_, err := readGatewayResponse(&http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(body))})
	if err == nil {
		t.Fatal("expected validation error")
	}
	for _, want := range []string{"gateway HTTP 400 INVALID_INPUT", "handle", "pattern", "Use a username without @", "max_cost_usd", "0.00045"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in %v", want, err)
		}
	}
}

func TestSingleCallRecoveryKeepsInputAndKeyAcrossOwnerApproval(t *testing.T) {
	tempHome(t)
	public, _, _, err := auth.LoadOrCreateIdentity(activeServerName())
	if err != nil {
		t.Fatal(err)
	}
	const input = `{"address":"sample"}`
	var nonces []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		key, nonce, ts := r.Header.Get("Idempotency-Key"), r.Header.Get("EF-Nonce"), r.Header.Get("EF-Timestamp")
		nonces = append(nonces, nonce)
		transcript, _ := gatewaysign.Canonical(r.Method, r.Host, r.URL.EscapedPath(), "", ts, nonce, key, b)
		sig, _ := base64.RawURLEncoding.DecodeString(r.Header.Get("EF-Signature"))
		if string(b) != input || key != "logical-call" || !ed25519.Verify(public, transcript, sig) {
			t.Error("retry changed the signed request identity")
		}
		switch len(nonces) {
		case 1:
			w.WriteHeader(402)
			io.WriteString(w, `{"error_code":"INSUFFICIENT_BALANCE","topup_url":"https://console.example/dashboard/earnings/topup"}`)
		case 2:
			w.WriteHeader(403)
			io.WriteString(w, `{"error_code":"AUTO_PAY_LIMIT_EXCEEDED","approval_id":"9007199254740993","confirmation_url":"https://console.example/dashboard/api-approvals/9007199254740993","price_fen":77,"price_micros":765432,"expires_at":2000}`)
		default:
			io.WriteString(w, `{"result":"ok"}`)
		}
	}))
	defer srv.Close()
	for i, fields := range [][]string{{"topup_url=", "/dashboard/earnings/topup", "exact stdin bytes"}, {"confirmation_url=", "approval_id=", "price_micros=765432", "expires_at=2000", "exact stdin bytes", "fresh nonce"}, nil} {
		cmd := newAPIProductsCmd()
		cmd.SetArgs([]string{"call", "1", "--gateway", srv.URL, "--idempotency-key", "logical-call"})
		cmd.SetIn(strings.NewReader(input))
		cmd.SetOut(io.Discard)
		err := cmd.Execute()
		if i == 2 && err != nil {
			t.Fatal(err)
		}
		for _, field := range fields {
			if err == nil || !strings.Contains(err.Error(), field) {
				t.Errorf("missing recovery field %s: %v", field, err)
			}
		}
	}
	if len(nonces) != 3 || nonces[0] == nonces[1] || nonces[1] == nonces[2] {
		t.Fatal("retry nonce must be fresh")
	}
}

type paymentTransport func(*http.Request) (*http.Response, error)

func (f paymentTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAPIWorkflowWaitResumesAcrossBothOwnerActions(t *testing.T) {
	tempHome(t)
	pub, _, _, err := auth.LoadOrCreateIdentity(activeServerName())
	if err != nil {
		t.Fatal(err)
	}
	const input = `{"title":"lookup","items":[{"product_id":"1","revision":2,"max_calls":3},{"product_id":"2","revision":2,"max_calls":2}]}` + "\n"
	const pending = `{"workflow_id":"5","state":"pending","confirmation_url":"https://example.org/5"}`
	replies := []struct {
		status int
		body   string
	}{
		{402, `{"error_code":"INSUFFICIENT_BALANCE"}`},
		{200, pending},
		{200, pending},
		{200, `{"workflow_id":"5","state":"approved"}`},
	}
	old, oldFormat := http.DefaultTransport, formatFlag
	t.Cleanup(func() { http.DefaultTransport, formatFlag = old, oldFormat })
	formatFlag = "json"
	seen := map[string]bool{}
	http.DefaultTransport = paymentTransport(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		nonce := r.Header.Get("EF-Nonce")
		sig, _ := base64.RawURLEncoding.DecodeString(r.Header.Get("EF-Signature"))
		transcript, _ := gatewaysign.Canonical(r.Method, r.Host, r.URL.Path, "", r.Header.Get("EF-Timestamp"), nonce, "plan", b)
		if len(replies) == 0 || r.URL.Path != "/v1/workflows" || string(b) != input || r.Header.Get("Idempotency-Key") != "plan" || seen[nonce] || !ed25519.Verify(pub, transcript, sig) {
			return nil, errors.New("unexpected request or changed retry identity")
		}
		seen[nonce] = true
		reply := replies[0]
		replies = replies[1:]
		return &http.Response{StatusCode: reply.status, Body: io.NopCloser(strings.NewReader(reply.body))}, nil
	})
	synctest.Test(t, func(t *testing.T) {
		for _, step := range []struct{ wait, want string }{{"balance", "https://example.org/5"}, {"approval", "approved"}} {
			cmd := newAPIProductsCmd()
			var out strings.Builder
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"workflow", "--idempotency-key", "plan", "--wait-for", step.wait})
			cmd.SetIn(strings.NewReader(input))
			start := time.Now()
			err := cmd.Execute()
			if err != nil || time.Since(start) != 5*time.Second || !strings.Contains(out.String(), step.want) || strings.Count(out.String(), "workflow_id") != 1 {
				t.Fatalf("wait=%s out=%q err=%v", step.wait, out.String(), err)
			}
		}
	})
}

func TestAPIWaitDeadlineStopsPendingApproval(t *testing.T) {
	tempHome(t)
	if _, _, _, err := auth.LoadOrCreateIdentity(activeServerName()); err != nil {
		t.Fatal(err)
	}
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	attempts := 0
	http.DefaultTransport = paymentTransport(func(r *http.Request) (*http.Response, error) {
		attempts++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"workflow_id":"5","state":"pending"}`))}, nil
	})
	synctest.Test(t, func(t *testing.T) {
		cmd := newAPIProductsCmd()
		cmd.SetArgs([]string{"workflow", "--idempotency-key", "plan", "--wait-for", "approval"})
		cmd.SetIn(strings.NewReader("{}"))
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		start := time.Now()
		err := cmd.Execute()
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 15*time.Minute || attempts != 180 {
			t.Fatalf("elapsed=%s attempts=%d err=%v", time.Since(start), attempts, err)
		}
	})
}

func TestGatewayWaitStopsAtActionBoundary(t *testing.T) {
	for _, state := range []string{"approved", "cancelled", "expired", "closed"} {
		if awaitingGatewayAction("approval", "/v1/workflows", json.RawMessage(`{"state":"`+state+`"}`), nil) {
			t.Fatal(state)
		}
	}
	if awaitingGatewayAction("approval", "/v1/call/1", json.RawMessage(`{"state":"pending"}`), nil) ||
		awaitingGatewayAction("balance", "/v1/workflows", nil, errors.New("KEY_SPEND_CAP_EXCEEDED")) ||
		awaitingGatewayAction("balance", "/v1/call/1", nil, &gatewayWaitError{action: "approval"}) ||
		!awaitingGatewayAction("approval", "/v1/call/1", nil, &gatewayWaitError{action: "approval"}) {
		t.Fatal("retried beyond the requested owner action")
	}
}
