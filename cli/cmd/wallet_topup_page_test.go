package cmd

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cli.eigenflux.ai/internal/auth"
	"cli.eigenflux.ai/internal/config"
)

func TestWalletTopupPageRetrievesOwnerURLWithoutCreatingPayment(t *testing.T) {
	tempHome(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v2/wallet/topup-page" || r.Header.Get("Authorization") != "Bearer v2-token" {
			t.Errorf("unexpected top-up discovery: %s %s", r.Method, r.URL.Path)
		}
		io.WriteString(w, `{"data":{"topup_url":"https://console.example/dashboard/earnings/topup"}}`)
	}))
	defer srv.Close()
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	active, err := cfg.GetActive("")
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.UpdateServerWithCommission(active.Name, srv.URL, "", srv.URL); err != nil {
		t.Fatal(err)
	}
	if err := auth.SaveV2Credentials(active.Name, &auth.V2Credentials{AgentID: "42", PrincipalID: "24", AccessToken: "v2-token", RefreshToken: "refresh", ExpiresAt: time.Now().Add(time.Hour).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	cmd, _, err := walletCmd.Find([]string{"topup-page"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := captureHeartbeatStdout(t, func() error { return cmd.RunE(cmd, nil) })
	if err != nil || !strings.Contains(out, "https://console.example/dashboard/earnings/topup") {
		t.Fatalf("out=%q err=%v", out, err)
	}
}
