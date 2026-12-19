package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cli.eigenflux.ai/internal/auth"
	"cli.eigenflux.ai/internal/client"
	"cli.eigenflux.ai/internal/config"
	"github.com/spf13/cobra"
)

func TestProvisionInstallReportAcknowledgement(t *testing.T) {
	const ref = "EF-Abcd1234"
	for _, tc := range []struct {
		name, body string
		status     int
		ok         bool
	}{
		{"conversion", `{"code":0,"data":{"converted":true,"attribution":{"ref":"EF-Abcd1234"}}}`, 200, true},
		{"duplicate", `{"code":0,"data":{"converted":false,"attribution":{"ref":"EF-Abcd1234"}}}`, 200, true},
		{"unexpected HTTP success", `{"code":0,"data":{"converted":true,"attribution":{"ref":"EF-Abcd1234"}}}`, 201, false},
		{"business rejection", `{"code":1,"msg":"invalid"}`, 200, false},
		{"missing receipt", `{"code":0,"data":{}}`, 200, false},
		{"wrong ref", `{"code":0,"data":{"converted":true,"attribution":{"ref":"EF-other123"}}}`, 200, false},
		{"temporary failure", `{"code":1}`, 503, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/v1/install/report" || r.Header.Get("Authorization") != "" {
					t.Errorf("unexpected report: %s %s", r.Method, r.URL.Path)
				}
				var body struct {
					Ref      string            `json:"ref"`
					Metadata map[string]string `json:"metadata"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Ref != ref || body.Metadata["via"] != "cli_v2_provision" {
					t.Errorf("invalid request: %+v %v", body, err)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer endpoint.Close()
			err := reportProvisionedInstall(config.Server{Endpoint: endpoint.URL + "/"}, ref, client.Meta{})
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v want success=%v", err, tc.ok)
			}
		})
	}
	if err := reportProvisionedInstall(config.Server{Endpoint: "http://127.0.0.1:1"}, "invalid", client.Meta{}); err == nil {
		t.Fatal("invalid referral accepted")
	}
}

func TestV2ProvisionRetriesSavedInstallAfterReportFailure(t *testing.T) {
	const ref = "EF-Abcd1234"
	reportCalls := 0
	provisionFail := false
	selectedName := "selected"
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/agent-identities/registration-challenges", "/api/v2/agent-identities/recovery-challenges":
			fmt.Fprint(w, `{"code":0,"data":{"bootstrap_grant":"grant","nonce":"nonce"}}`)
		case "/api/v2/agent-identities/provision":
			if provisionFail {
				w.WriteHeader(503)
				fmt.Fprint(w, `{"code":1}`)
				return
			}
			var body provisionV2Request
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Ref != ref {
				t.Errorf("saved ref lost: %+v %v", body, err)
			}
			fmt.Fprint(w, `{"code":0,"data":{"agent_id":"agent-1","access_token":"new-token","refresh_token":"refresh","expires_at":4102444800000,"created":false}}`)
		case "/api/v1/install/report":
			reportCalls++
			credentials, err := auth.LoadV2Credentials(selectedName)
			if err != nil || credentials.AccessToken != "new-token" {
				t.Errorf("report ran before credential save: %v", err)
			}
			if reportCalls <= 3 {
				w.WriteHeader(503)
				fmt.Fprint(w, `{"code":1}`)
				return
			}
			fmt.Fprint(w, `{"code":0,"data":{"converted":false,"attribution":{"ref":"EF-Abcd1234"}}}`)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer endpoint.Close()
	// The default endpoint must never receive the selected server's referral.
	cfg, _ := runtimeTestConfig(t, "http://127.0.0.1:1", false)
	if err := cfg.AddServer(selectedName, endpoint.URL); err != nil {
		t.Fatal(err)
	}
	serverFlag = selectedName
	selected, err := cfg.GetActive(selectedName)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := auth.RememberInstallRef(*selected, selected.Endpoint, ref); err != nil {
		t.Fatal(err)
	}
	command := &cobra.Command{}
	command.Flags().String("mode", "skill", "")
	command.Flags().String("runtime-name", "codex", "")
	command.Flags().Bool("no-handoff", true, "")
	for i, want := range []bool{false, true, true} {
		data, err := captureHeartbeatStdout(t, func() error { return agentV2ProvisionCmd.RunE(command, nil) })
		if err != nil {
			t.Fatalf("attempt %d: report failure aborted provision: %v", i, err)
		}
		var result map[string]any
		if err := json.Unmarshal([]byte(data), &result); err != nil || result["agent_id"] != "agent-1" || result["install_reported"] != want {
			t.Fatalf("attempt %d result=%s err=%v", i, data, err)
		}
	}
	if reportCalls != 5 {
		t.Fatalf("report calls=%d", reportCalls)
	}
	provisionFail = true
	if _, err := captureHeartbeatStdout(t, func() error { return agentV2ProvisionCmd.RunE(command, nil) }); err == nil {
		t.Fatal("failed provision accepted")
	}
	if reportCalls != 5 {
		t.Fatal("failed provision reported an installation")
	}
}

func TestV2ProvisionAcknowledgesAgentInstallWithoutRef(t *testing.T) {
	calls := 0
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/agent-identities/registration-challenges":
			fmt.Fprint(w, `{"code":0,"data":{"bootstrap_grant":"grant","nonce":"nonce"}}`)
		case "/api/v2/agent-identities/provision":
			var request provisionV2Request
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Ref != "" ||
				r.Header.Get("X-Agent-Install-Receipt") != "1" {
				t.Errorf("unexpected provision report capability or ref: %v", err)
			}
			fmt.Fprint(w, `{"code":0,"data":{"agent_id":"agent-1","access_token":"new-token","refresh_token":"refresh","expires_at":4102444800000,"created":true,"install_receipt_supported":true}}`)
		case "/api/v2/agents/me/install-receipt":
			calls++
			cfg, err := config.Load()
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			server, err := cfg.GetActive(serverFlag)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			credentials, err := auth.LoadV2Credentials(server.Name)
			if err != nil || credentials.AccessToken != "new-token" || r.Header.Get("Authorization") != "Bearer new-token" {
				t.Errorf("receipt must use the saved Agent credential: %v", err)
			}
			fmt.Fprint(w, `{"code":0,"data":{"recorded":true}}`)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer endpoint.Close()
	_, serverName := runtimeTestConfig(t, endpoint.URL, false)
	if err := auth.DeleteCredentials(serverName); err != nil {
		t.Fatal(err)
	}
	command := &cobra.Command{}
	command.Flags().String("mode", "skill", "")
	command.Flags().String("runtime-name", "codex", "")
	command.Flags().Bool("no-handoff", true, "")
	if _, err := captureHeartbeatStdout(t, func() error { return agentV2ProvisionCmd.RunE(command, nil) }); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("Agent install receipt calls=%d, want 1", calls)
	}
}

func TestInstallReportStopsOnProxyPolicy(t *testing.T) {
	for _, tc := range []struct {
		status int
		wait   string
	}{
		{403, ""}, {407, ""}, {429, "60"}, {503, "60"},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			var calls atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Retry-After", tc.wait)
				w.WriteHeader(tc.status)
			}))
			defer proxy.Close()
			u, _ := url.Parse(proxy.URL)
			prev := http.DefaultTransport
			defer func() { http.DefaultTransport = prev }()
			http.DefaultTransport = client.NewProxyTransport(&http.Transport{Proxy: http.ProxyURL(u)})
			err := reportProvisionedInstall(config.Server{Endpoint: "https://example.invalid"}, "EF-Abcd1234", client.Meta{})
			if err == nil || calls.Load() != 1 {
				t.Fatalf("CONNECT attempts=%d error=%v", calls.Load(), err)
			}
		})
	}
}

func TestProvisionInstallReportRetryBudget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		recover   bool
		wantCalls int
		wantOK    bool
	}{
		{"temporary unavailable", 503, true, 2, true},
		{"rate limited", 429, true, 2, true},
		{"retry after seconds", 429, false, 1, false},
		{"retry after date", 429, false, 1, false},
		{"request timeout", 408, true, 2, true},
		{"transport interrupted", 0, true, 2, true},
		{"retry exhausted", 503, false, 3, false},
		{"permanent rejection", 404, false, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				var body struct {
					Ref string `json:"ref"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Ref != "EF-Abcd1234" {
					t.Errorf("retry lost referral: %+v %v", body, err)
				}
				if tc.recover && calls > 1 {
					fmt.Fprint(w, `{"code":0,"data":{"converted":false,"attribution":{"ref":"EF-Abcd1234"}}}`)
					return
				}
				if tc.status == 0 {
					connection, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					_ = connection.Close()
					return
				}
				switch tc.name {
				case "retry after seconds":
					w.Header().Set("Retry-After", "60")
				case "retry after date":
					w.Header().Set("Retry-After", time.Now().Add(time.Minute).UTC().Format(http.TimeFormat))
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, `{"code":1}`)
			}))
			defer endpoint.Close()
			err := reportProvisionedInstall(config.Server{Endpoint: endpoint.URL}, "EF-Abcd1234", client.Meta{})
			if (err == nil) != tc.wantOK || calls != tc.wantCalls {
				t.Fatalf("calls=%d err=%v, want calls=%d ok=%v", calls, err, tc.wantCalls, tc.wantOK)
			}
		})
	}
}

func TestV2ProvisionReportsInstallDespiteCredentialPersistenceFailure(t *testing.T) {
	const ref = "EF-Abcd1234"
	reportCalls := 0
	var credentialsPath string
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/agent-identities/registration-challenges":
			fmt.Fprint(w, `{"code":0,"data":{"bootstrap_grant":"grant","nonce":"nonce"}}`)
		case "/api/v2/agent-identities/provision":
			if err := os.MkdirAll(credentialsPath, 0700); err != nil {
				t.Error(err)
			}
			fmt.Fprint(w, `{"code":0,"data":{"agent_id":"agent-1","access_token":"new-token","refresh_token":"refresh","expires_at":4102444800000,"created":true}}`)
		case "/api/v1/install/report":
			reportCalls++
			var body struct {
				Ref string `json:"ref"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Ref != ref {
				t.Errorf("saved ref lost: %+v %v", body, err)
			}
			fmt.Fprint(w, `{"code":0,"data":{"converted":true,"attribution":{"ref":"EF-Abcd1234"}}}`)
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer endpoint.Close()
	cfg, _ := runtimeTestConfig(t, "http://127.0.0.1:1", false)
	if err := cfg.AddServer("selected", endpoint.URL); err != nil {
		t.Fatal(err)
	}
	serverFlag = "selected"
	selected, err := cfg.GetActive(serverFlag)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := auth.RememberInstallRef(*selected, selected.Endpoint, ref); err != nil {
		t.Fatal(err)
	}
	credentialsPath = filepath.Join(config.HomeDir(), "servers", "selected", "agent-v2-credentials.json")
	command := &cobra.Command{}
	command.Flags().String("mode", "skill", "")
	command.Flags().String("runtime-name", "codex", "")
	command.Flags().Bool("no-handoff", true, "")
	_, err = captureHeartbeatStdout(t, func() error { return agentV2ProvisionCmd.RunE(command, nil) })
	if err == nil || !strings.Contains(err.Error(), "agent-v2-credentials.json") || reportCalls != 1 {
		t.Fatalf("local save error not preserved or installation not reported: calls=%d err=%v", reportCalls, err)
	}
	record, err := auth.LoadInstallRef(*selected)
	if err != nil || record == nil || record.Ref != ref {
		t.Fatalf("saved ref lost: %+v %v", record, err)
	}
}
