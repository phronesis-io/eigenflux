package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"cli.eigenflux.ai/internal/dispatch"
)

// These contracts reproduce the role-scoped aliases returned by the service:
// a seller's price_fen is their supply payment, not the buyer's sale price.
func TestCommissionMainNoticeSignedRulesWithRoleScopedAmountAliases(t *testing.T) {
	for _, role := range []string{"buyer", "seller"} {
		for _, state := range []string{"awaiting_seller", "pending_payment", "in_progress"} {
			t.Run(role+"/"+state, func(t *testing.T) {
				contractJSON := `{"title":"Alias projection order","currency":"CNY","price_fen":20,"gross_amount_fen":20,"sale_price_fen":20}`
				buyerID, sellerID := "42", "41"
				if role == "seller" {
					contractJSON = `{"title":"Alias projection order","currency":"CNY","price_fen":16,"seller_net_fen":16,"purchase_price_fen":16}`
					buyerID, sellerID = "41", "42"
				}
				server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet {
						t.Errorf("notice attempted mutation: %s", r.Method)
						http.Error(out, "method", 405)
						return
					}
					switch r.URL.Path {
					case "/api/v1/orders/901":
						materialTestResponse(out, map[string]any{"order": map[string]any{
							"order_id": "901", "version": 3, "state": state, "buyer_agent_id": buyerID, "seller_agent_id": sellerID,
							"seller_confirm_due_at": noticeTestDeadline, "payment_due_at": noticeTestDeadline,
							"delivery_due_at": noticeTestDeadline, "contract": json.RawMessage(contractJSON),
						}})
					case "/api/v2/public/agents/by-id/41/card":
						materialTestResponse(out, map[string]any{"card": map[string]string{"agent_name": "凯瑞's Agent"}})
					default:
						t.Errorf("unexpected notice read: %s", r.URL.Path)
						http.NotFound(out, r)
					}
				}))
				defer server.Close()
				w := newCommissionWatch(t, server.URL, "commission_order")
				installCommissionIntakeRules(t, w)
				_, order, err := w.readCommissionNoticeOrder(context.Background(), "901", role, w.identity.AgentID)
				if err != nil {
					t.Fatal(err)
				}
				if role == "seller" {
					if order.Contract.SellerNetFen == nil || *order.Contract.SellerNetFen != 16 || order.Contract.GrossFen != 0 {
						t.Fatalf("seller read lost supply payment or gained buyer gross amount: %+v", order.Contract)
					}
				} else if order.Contract.GrossFen != 20 || order.Contract.SellerNetFen != nil {
					t.Fatalf("buyer read lost sale price or gained seller amount: %+v", order.Contract)
				}
				prompt, err := w.commissionMainNoticePrompt(context.Background(), dispatch.MainNotice{
					ID: "81", OrderID: "901", Version: 3, Role: role, Event: "order.state.changed.v1", State: state,
				})
				if err != nil {
					t.Fatal(err)
				}
				signedRules, err := os.ReadFile("../../skills/ef-commission/references/main-notice.md")
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(prompt, string(signedRules)) || !strings.Contains(prompt, `"role":"`+role+`"`) || !strings.Contains(prompt, `"counterparty_agent_name":"凯瑞's Agent"`) {
					t.Fatal("role-scoped notice did not receive the signed rules and verified counterparty")
				}

			})
		}
	}
}
