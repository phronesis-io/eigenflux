package installv2_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"eigenflux_server/api/consolev2"
	"eigenflux_server/pkg/config"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/ut"
)

func TestMainlandConsoleHandoff(t *testing.T) {
	const primary, mirror = "https://www.eigenflux.ai", "https://www.eigenflux.net"
	h := newHarness(t)
	key := newKey(t)
	identity := h.provision(t, key, h.request(t, key, ""))
	post := func(t *testing.T, router *server.Hertz, site, path string, body map[string]string, want int, header ut.Header) map[string]any {
		t.Helper()
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		resp := ut.PerformRequest(router.Engine, http.MethodPost, site+"/api/v2/console/handoffs"+path,
			&ut.Body{Body: bytes.NewReader(b), Len: len(b)}, header, ut.Header{Key: "Content-Type", Value: "application/json"}).Result()
		if resp.StatusCode() != want {
			t.Fatalf("handoffs%s: status %d, want %d", path, resp.StatusCode(), want)
		}
		var result struct{ Data map[string]any }
		if err := json.Unmarshal(resp.Body(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Data
	}

	const nonce = "installv2-browser-nonce-1234567890"
	auth := ut.Header{Key: "Authorization", Value: "Bearer " + identity["access_token"].(string)}
	for _, tc := range []struct {
		name, site, preferred, want string
		allowed                     []string
	}{
		{"no preference", mirror, "", mirror, []string{mirror}},
		{"prefer ai", mirror, "ai", primary, []string{mirror}},
		{"prefer net", primary, "net", mirror, []string{mirror}},
		{"invalid preference", mirror, "https://example.org", mirror, []string{mirror}},
		{"mirror disabled", primary, "net", primary, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, err := consolev2.NewService(h.db, h.ids, &config.Config{
				ConsoleV2PublicURL: primary, ConsoleV2AllowedOrigins: tc.allowed,
				ConsoleV2OTPPepper: "installv2-test-otp-pepper",
			})
			if err != nil {
				t.Fatal(err)
			}
			router := server.New()
			svc.Register(router)
			request := map[string]string{"browser_nonce": nonce}
			if tc.preferred != "" {
				request["preferred_console_domain"] = tc.preferred
			}
			data := post(t, router, tc.site, "", request, http.StatusCreated, auth)
			link, err := url.Parse(data["handoff_url"].(string))
			if err != nil || link.Scheme+"://"+link.Host != tc.want || link.Path != "/dashboard/handoff" ||
				link.Query().Get("ticket") == "" || link.Fragment != "nonce="+nonce {
				t.Fatalf("expected a handoff URL on %s", tc.want)
			}
			body := map[string]string{"ticket": link.Query().Get("ticket"), "browser_nonce": nonce}
			origin := ut.Header{Key: "Origin", Value: tc.want}
			other := primary
			if tc.want == primary {
				other = mirror
			}
			post(t, router, tc.want, "/exchange", body, http.StatusForbidden, ut.Header{Key: "Origin", Value: other})
			post(t, router, tc.want, "/status", body, http.StatusOK, origin)
			if post(t, router, tc.want, "/exchange", body, http.StatusOK, origin)["agent_id"] != identity["agent_id"] {
				t.Fatal("handoff changed the provisioned Agent")
			}
			post(t, router, tc.want, "/exchange", body, http.StatusUnauthorized, origin)
		})
	}
}
