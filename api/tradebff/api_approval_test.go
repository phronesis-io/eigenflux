package tradebff

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/route/param"
)

func TestAPIApprovalDelegation(t *testing.T) {
	const id = "9007199254740993"
	const body = `{"approval_id":"9007199254740993"}`
	const dto = `{"approval_id":"9007199254740993","price_fen":120,"state":"pending"}`
	for _, action := range []string{"read", "confirm", "cancel"} {
		t.Run(action, func(t *testing.T) {
			hits := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				got, _ := io.ReadAll(r.Body)
				claims := tokenClaims(t, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
				path := "/api/v1/wallet/api-approvals/" + id
				if claims.Subject != "42" || claims.Operation != "wallet.api_approval."+action {
					t.Error("delegation must bind the logged-in buyer and operation")
				}
				if action == "read" {
					if claims.Scope != "wallet:read" || r.Method != "GET" || r.URL.Path != path || len(got) > 0 {
						t.Error("unexpected read delegation")
					}
				} else if claims.Scope != "wallet:manage" || r.Method != "POST" || r.URL.Path != path+"/"+action || string(got) != body ||
					claims.BodySHA256 != delegationDigest(got) || claims.IdempotencyKeySHA256 != delegationDigest([]byte("key")) {
					t.Error("write delegation must bind the exact approval and retry key")
				}
				_, _ = io.WriteString(w, `{"code":0,"data":`+dto+`}`)
			}))
			defer srv.Close()
			svc := configuredService(t, srv.URL)
			run := map[string]app.HandlerFunc{"read": svc.APIApproval, "confirm": svc.ConfirmAPIApproval, "cancel": svc.CancelAPIApproval}[action]
			request := func(actor bool, pathID, content, key string) *app.RequestContext {
				c := app.NewContext(1)
				c.Params = param.Params{{Key: "approval_id", Value: pathID}}
				if actor {
					c.Set("agent_id", int64(42))
				}
				c.Request.SetBodyString(content)
				c.Request.Header.Set("Idempotency-Key", key)
				run(context.Background(), c)
				return c
			}
			if request(false, id, body, "key").Response.StatusCode() != 401 || request(true, "../", body, "key").Response.StatusCode() != 400 {
				t.Fatal("invalid subject or target reached the upstream")
			}
			if action != "read" {
				for _, invalid := range []string{`{}`, `{"approval_id":"43"}`, `{"approval_id":42}`, `{"approval_id":"9007199254740993","approved":true}`, `{"approval_id":"43","approval_id":"9007199254740993"}`} {
					if request(true, id, invalid, "key").Response.StatusCode() != 400 {
						t.Fatal("accepted incorrect approval payload")
					}
				}
				if request(true, id, body, "").Response.StatusCode() != 400 {
					t.Fatal("mutation lacks idempotency key")
				}
			}
			c := request(true, id, body, "key")
			if hits != 1 || c.Response.StatusCode() != 200 || !strings.Contains(string(c.Response.Body()), dto) || string(c.Response.Header.Peek("Cache-Control")) != "private, no-store" {
				t.Fatalf("approval result: %d %s; hits=%d", c.Response.StatusCode(), c.Response.Body(), hits)
			}
		})
	}
}

func TestAPIApprovalDecisionErrors(t *testing.T) {
	for status, code := range map[int]string{410: "APPROVAL_EXPIRED", 403: "KEY_SPEND_CAP_EXCEEDED"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"code":%d,"error_code":"%s"}`, status, code)
		}))
		defer srv.Close()
		c := app.NewContext(1)
		c.Params = param.Params{{Key: "approval_id", Value: "42"}}
		c.Set("agent_id", int64(7))
		c.Request.SetBodyString(`{"approval_id":"42"}`)
		c.Request.Header.Set("Idempotency-Key", "confirm")
		configuredService(t, srv.URL).ConfirmAPIApproval(context.Background(), c)
		if c.Response.StatusCode() != status || !strings.Contains(string(c.Response.Body()), code) {
			t.Fatal(string(c.Response.Body()))
		}
	}
}
