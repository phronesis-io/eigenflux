package cmd

import (
	"cli.eigenflux.ai/internal/auth"
	"cli.eigenflux.ai/internal/gatewaysign"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
