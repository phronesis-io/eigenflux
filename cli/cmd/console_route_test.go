package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"cli.eigenflux.ai/internal/auth"
	"cli.eigenflux.ai/internal/cache"
	"cli.eigenflux.ai/internal/output"
	"github.com/spf13/cobra"
)

// Exercise the real command paths with offline HTTP responses for both sites.
func TestConsoleRouteCommands(t *testing.T) {
	const ai, mirror = "www.eigenflux.ai", "www.eigenflux.net"
	for _, tc := range []struct {
		name                                    string
		command                                 *cobra.Command
		available, target, preference, returned string
		expired, reject                         bool
	}{
		{"automatic registration", agentV2ProvisionCmd, mirror, mirror, "net", mirror, false, false},
		{"dashboard primary", dashboardCmd, ai, ai, "ai", ai, false, false},
		{"server fallback", dashboardCmd, "", ai, "", mirror, false, false},
		{"old server ignores preference", dashboardCmd, mirror, mirror, "net", ai, false, false},
		{"switch after expiry", agentV2SwitchAccountCmd, mirror, mirror, "net", mirror, true, false},
		{"switch after unauthorized", agentV2SwitchAccountCmd, mirror, mirror, "net", mirror, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("EIGENFLUX_BOOTSTRAP_GRANT", "")
			t.Setenv("EIGENFLUX_BOOTSTRAP_NONCE", "")
			register := tc.command == agentV2ProvisionCmd
			_, name := runtimeTestConfig(t, "https://"+ai, !register)
			if register {
				if err := auth.DeleteCredentials(name); err != nil {
					t.Fatal(err)
				}
			}
			if tc.expired {
				creds, err := auth.LoadV2Credentials(name)
				if err != nil {
					t.Fatal(err)
				}
				creds.ExpiresAt = 1
				if err := auth.SaveV2Credentials(name, creds); err != nil {
					t.Fatal(err)
				}
			}
			old := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = old })
			var posts []string
			const path = "/dashboard/handoff?ticket=still%2Bone#nonce=preserve%2Fencoding"
			link := "https://" + tc.returned + path
			reply := func(code int, data string) (*http.Response, error) {
				return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"text/html"}}, Body: io.NopCloser(strings.NewReader(data))}, nil
			}
			http.DefaultTransport = orderReadTestTransport(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodHead {
					if req.Host == tc.available {
						return reply(200, "")
					}
					return nil, context.DeadlineExceeded
				}
				if req.Method != http.MethodPost || req.Host != tc.target {
					t.Fatalf("unexpected request %s %s", req.Method, req.URL)
				}
				if req.Body != nil {
					defer req.Body.Close()
				}
				posts = append(posts, req.URL.Path)
				switch req.URL.Path {
				case "/api/v2/agent-identities/registration-challenges":
					return reply(200, `{"data":{"bootstrap_grant":"grant","nonce":"nonce"}}`)
				case "/api/v2/agent-identities/provision":
					return reply(200, `{"data":{"agent_id":"agent-1","access_token":"test-v2","refresh_token":"refresh","expires_at":4102444800000,"created":true,"install_receipt_supported":true}}`)
				case "/api/v2/agents/me/install-receipt":
					if req.Header.Get("Authorization") != "Bearer test-v2" {
						t.Fatal("wrong receipt credential")
					}
					resp, _ := reply(http.StatusTemporaryRedirect, "")
					resp.Header.Set("Location", "/unexpected-redirect")
					return resp, nil
				case "/api/v2/agent-sessions/refresh-challenges":
					return reply(200, `{"data":{"nonce":"refresh-nonce","issued_at":1234567890}}`)
				case "/api/v2/agent-sessions/refresh":
					return reply(200, `{"data":{"agent_id":"agent-2","access_token":"updated","refresh_token":"next","expires_at":4102444800000}}`)
				case "/api/v2/console/handoffs":
					var body map[string]any
					if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
						t.Fatal(err)
					}
					pref, sent := body["preferred_console_domain"]
					if sent != (tc.preference != "") || (sent && pref != tc.preference) || body["browser_nonce"] == nil {
						t.Fatalf("unexpected preference %v, sent=%t", pref, sent)
					}
					wantToken, wantCapability := "test-v2", "account_recovery_v1"
					if tc.reject && len(posts) == 1 {
						return reply(401, `{}`)
					}
					if tc.command == agentV2SwitchAccountCmd {
						wantToken, wantCapability = "updated", "account_switch_v1"
					}
					if req.Header.Get("Authorization") != "Bearer "+wantToken || fmt.Sprint(body["client_capabilities"]) != "["+wantCapability+"]" {
						t.Fatal("wrong credential or capability")
					}
					return reply(201, fmt.Sprintf(`{"data":{"handoff_url":%q,"expires_at":4102444800000}}`, link))
				}
				t.Fatalf("unexpected API %s", req.URL.Path)
				return nil, nil
			})
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			cmd.Flags().String("mode", "skill", "")
			cmd.Flags().String("runtime-name", "codex", "")
			out, err := captureHeartbeatStdout(t, func() error { return tc.command.RunE(cmd, nil) })
			if err != nil || !strings.Contains(out, link) || (tc.command == agentV2SwitchAccountCmd && !strings.Contains(out, "agent-2")) {
				t.Fatalf("result=%s err=%v", out, err)
			}
			var want []string
			if register {
				want = append(want, "/api/v2/agent-identities/registration-challenges", "/api/v2/agent-identities/provision", "/api/v2/agents/me/install-receipt")
			}
			if tc.reject {
				want = append(want, "/api/v2/console/handoffs")
			}
			if tc.expired || tc.reject {
				want = append(want, "/api/v2/agent-sessions/refresh-challenges", "/api/v2/agent-sessions/refresh")
			}
			want = append(want, "/api/v2/console/handoffs")
			if !slices.Equal(posts, want) {
				t.Fatalf("got %v, want %v", posts, want)
			}
			srv, err := loadServer(name)
			if err != nil || srv.Endpoint != "https://"+ai {
				t.Fatal("route changed the saved server")
			}
		})
	}
}

func TestSwitchAccountChecksCredentialsBeforeProbing(t *testing.T) {
	_, name := runtimeTestConfig(t, "https://www.eigenflux.ai", false)
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	var calls atomic.Int32
	http.DefaultTransport = orderReadTestTransport(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, context.DeadlineExceeded
	})
	for _, state := range []string{"missing", "corrupt"} {
		if state == "corrupt" {
			if err := os.WriteFile(filepath.Join(cache.ServerDir(name), "agent-v2-credentials.json"), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		err := agentV2SwitchAccountCmd.RunE(&cobra.Command{}, nil)
		if err == nil || reportCommandFailure(io.Discard, err) != output.ExitAuthRequired || calls.Load() != 0 {
			t.Fatalf("%s: requests=%d err=%v", state, calls.Load(), err)
		}
	}
}
