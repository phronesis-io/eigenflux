package consolev2

import (
	"net/http"
	"testing"

	"eigenflux_server/api/commissionaccess"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
)

func TestWalletTopupPageUsesConfiguredDashboardAndRequiresAgent(t *testing.T) {
	for _, tc := range []struct {
		name, scopes, state, token, allowed string
		status                              int
	}{
		{"valid", "{context:read}", "completed", "efv2a_test", "42", 200},
		{"unauthenticated", "{context:read}", "completed", "", "42", 401},
		{"wrong scope", "{profile:read}", "completed", "efv2a_test", "42", 403},
		{"not allowlisted", "{context:read}", "completed", "efv2a_test", "43", 403},
		{"incomplete", "{context:read}", "draft", "efv2a_test", "42", 409},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{db: commissionAgentTestDB(t, tc.scopes, tc.state), publicURL: "https://console.example.test"}
			gate, err := commissionaccess.New(true, tc.allowed)
			if err != nil {
				t.Fatal(err)
			}
			h := server.New()
			s.RegisterWalletTopupPage(h, gate.ConsoleMiddleware())
			r := ut.PerformRequest(h.Engine, http.MethodGet, "/api/v2/wallet/topup-page", nil, ut.Header{Key: "Authorization", Value: "Bearer " + tc.token}, ut.Header{Key: "Host", Value: "untrusted.example"}).Result()
			if r.StatusCode() != tc.status {
				t.Fatalf("status %d: %s", r.StatusCode(), r.Body())
			}
			if tc.status == 200 && string(r.Body()) != `{"data":{"topup_url":"https://console.example.test/dashboard/earnings/topup"}}` {
				t.Fatal(string(r.Body()))
			}
		})
	}
}
