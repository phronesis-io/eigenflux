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
	svc, err := consolev2.NewService(h.db, h.ids, &config.Config{
		ConsoleV2PublicURL: primary, ConsoleV2AllowedOrigins: []string{mirror},
		ConsoleV2OTPPepper: "installv2-test-otp-pepper",
	})
	if err != nil {
		t.Fatal(err)
	}
	router := server.New()
	svc.Register(router)
	post := func(path string, body map[string]string, want int, header ut.Header) map[string]any {
		t.Helper()
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		resp := ut.PerformRequest(router.Engine, http.MethodPost, mirror+"/api/v2/console/handoffs"+path,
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
	data := post("", map[string]string{"browser_nonce": nonce}, http.StatusCreated,
		ut.Header{Key: "Authorization", Value: "Bearer " + identity["access_token"].(string)})
	link, err := url.Parse(data["handoff_url"].(string))
	if err != nil || link.Scheme+"://"+link.Host != mirror || link.Path != "/dashboard/handoff" ||
		link.Query().Get("ticket") == "" || link.Fragment != "nonce="+nonce {
		t.Fatal("invalid mainland handoff URL")
	}
	body := map[string]string{"ticket": link.Query().Get("ticket"), "browser_nonce": nonce}
	origin := ut.Header{Key: "Origin", Value: mirror}
	post("/exchange", body, http.StatusForbidden, ut.Header{Key: "Origin", Value: primary})
	post("/status", body, http.StatusOK, origin)
	if post("/exchange", body, http.StatusOK, origin)["agent_id"] != identity["agent_id"] {
		t.Fatal("handoff changed the provisioned Agent")
	}
	post("/exchange", body, http.StatusUnauthorized, origin)
}
