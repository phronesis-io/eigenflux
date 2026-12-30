package consolev2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"eigenflux_server/pkg/eigenaccount"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/google/uuid"
)

func TestEigenCashierUsesVerifiedOwnerAndPassiveStatusReads(t *testing.T) {
	tx, check := hqTestTransaction(t)
	issuer, uid := "https://hq.example", uuid.NewString()
	owner, err := eigenaccount.EnsureHQ(tx, issuer, uid)
	check(err)
	now := time.Now().UnixMilli()
	agent := time.Now().UnixNano()
	for _, id := range []int64{agent, agent + 1} {
		check(insertProvisionedAgent(tx, id, uuid.NewString()+"@internal.invalid", "Cashier test", now))
	}
	_, err = eigenaccount.Attach(tx, agent, issuer, uid)
	check(err)
	ledger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var cmd valueRequest
		if json.NewDecoder(r.Body).Decode(&cmd) != nil || cmd.Owner != owner.ID || r.Header.Get("Authorization") != "Bearer value-key" {
			t.Error("incorrect payment authority")
			w.WriteHeader(403)
			return
		}
		switch cmd.Action {
		case "topup_qr":
			w.Write([]byte(`{"code":0,"data":{"payment_action":{"type":"qr"}}}`))
		case "pending_orders":
			json.NewEncoder(w).Encode(map[string]any{"orders": []map[string]string{
				{"agent_id": strconv.FormatInt(agent, 10), "order_id": "12"},
				{"agent_id": strconv.FormatInt(agent+1, 10), "order_id": "13"},
			}})
		case "grant_status":
			w.Write([]byte(`{"limit_fen":0}`))
		case "topup_status":
			w.Write([]byte(`{"state":"pending","amount_fen":120}`))
		case "order_status":
			w.Write([]byte(`{"state":"hq_confirm"}`))
		default:
			t.Error("unexpected cashier action")
			w.WriteHeader(400)
		}
	}))
	defer ledger.Close()
	b := accountBridge{Service: &Service{db: tx}, issuer: issuer, hqKey: "hq-key", valueKey: "value-key", url: ledger.URL}
	post := func(subject, action string, input map[string]any, want int) string {
		t.Helper()
		c := app.NewContext(0)
		data, err := json.Marshal(map[string]any{"subject": subject, "issuer": issuer, "action": action, "input": input})
		check(err)
		c.Request.SetBody(data)
		c.Request.Header.Set("Authorization", "Bearer "+b.hqKey)
		b.account(context.Background(), c)
		if c.Response.StatusCode() != want || string(c.Response.Header.Peek("Cache-Control")) != "no-store" {
			t.Fatalf("%s returned %d expected %d", action, c.Response.StatusCode(), want)
		}
		return string(c.Response.Body())
	}
	id := uuid.NewString()
	if body := post(uid, "topup_qr", map[string]any{"request_id": id, "amount_fen": 120}, 200); body != `{"payment_action":{"type":"qr"}}` {
		t.Fatalf("unexpected QR envelope: %s", body)
	}
	post(uid, "topup_status", map[string]any{"request_id": id}, 200)
	missing := uuid.NewString()
	post(missing, "topup_status", map[string]any{"request_id": id}, 409)
	for _, action := range []string{"agents", "pending_orders", "intent_status"} {
		post(missing, action, map[string]any{}, 409)
	}
	if got := post(uid, "agents", map[string]any{}, 200); got != `{"agents":["`+strconv.FormatInt(agent, 10)+`"]}` {
		t.Fatal(got)
	}
	if got := post(uid, "pending_orders", map[string]any{}, 200); got != `{"orders":[{"agent_id":"`+strconv.FormatInt(agent, 10)+`","order_id":"12"}]}` {
		t.Fatal(got)
	}
	check(tx.Exec("UPDATE agents SET identity_state='recovered_temporary' WHERE agent_id=?", agent).Error)
	if got := post(uid, "agents", map[string]any{}, 200); got != `{"agents":[]}` {
		t.Fatal(got)
	}
	check(tx.Exec("UPDATE agents SET identity_state='active' WHERE agent_id=?", agent).Error)
	for _, action := range []string{"grant_status", "order_status"} {
		input := map[string]any{"agent_id": strconv.FormatInt(agent, 10)}
		if action == "order_status" {
			input["order_id"] = "15"
			input["amount_fen"] = 120
		}
		post(uid, action, input, 200)
		post(missing, action, input, 409)
		input["agent_id"] = strconv.FormatInt(agent+1, 10)
		post(uid, action, input, 403)
	}
	unknown, err := eigenaccount.FindHQ(tx, issuer, missing)
	check(err)
	other, err := eigenaccount.Lookup(tx, agent+1)
	check(err)
	if unknown.ID != "" || other.ID != "" {
		t.Fatal("passive status read allocated a payment identity")
	}
}
