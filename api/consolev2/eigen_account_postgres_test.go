package consolev2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"eigenflux_server/pkg/eigenaccount"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/google/uuid"
)

func TestEigenAccountOwnershipAndRecovery(t *testing.T) {
	tx, check := hqTestTransaction(t)
	issuer, uid := "https://hq.example", uuid.NewString()
	user, err := eigenaccount.EnsureHQ(tx, issuer, uid)
	check(err)
	again, err := eigenaccount.EnsureHQ(tx, issuer, uid)
	check(err)
	if again != user || !user.Shared || user.ID == "" {
		t.Fatalf("owner changed: %+v -> %+v", user, again)
	}
	now := time.Now().UnixMilli()
	id := time.Now().UnixNano()
	for i, key := range []string{"main", uuid.NewString(), ""} {
		agent := id + int64(i)
		check(insertProvisionedAgent(tx, agent, uuid.NewString()+"@internal.invalid", "Account test", now))
		if key != "" {
			check(tx.Exec("INSERT INTO agent_ownerships(agent_id,issuer,hq_user_id,identity_key,created_at,updated_at) VALUES(?,?,?,?,?,?)", agent, issuer, uid, key, now, now).Error)
			a, err := eigenaccount.Resolve(tx, agent)
			check(err)
			if a != user {
				t.Fatal("separate payer for managed bot")
			}
		}
	}
	agent := id + 2
	standalone, err := eigenaccount.Resolve(tx, agent)
	check(err)
	if standalone.Shared || standalone.ID == user.ID {
		t.Fatal("unverified agent linked")
	}
	if _, err = eigenaccount.Offer(tx, agent, user.ID, true, "hq-proof"); !errors.Is(err, eigenaccount.ErrDenied) {
		t.Fatalf("HQ cannot unilaterally claim: %v", err)
	}
	m, err := eigenaccount.Offer(tx, agent, user.ID, false, "email-proof")
	check(err)
	if _, err = eigenaccount.Confirm(tx, uuid.NewString(), m.MergeID, agent, nil); !errors.Is(err, eigenaccount.ErrDenied) {
		t.Fatalf("wrong recipient: %v", err)
	}
	lost := errors.New("lost response")
	_, err = eigenaccount.Confirm(tx, user.ID, m.MergeID, agent, func(eigenaccount.Merge) (bool, error) { return false, lost })
	if !errors.Is(err, lost) {
		t.Fatalf("commit: %v", err)
	}
	if _, err = eigenaccount.Resolve(tx, agent); !errors.Is(err, eigenaccount.ErrDenied) {
		t.Fatalf("source not fenced: %v", err)
	}
	done, err := eigenaccount.Confirm(tx, user.ID, m.MergeID, agent, func(m eigenaccount.Merge) (bool, error) {
		if m.SourceID != standalone.ID || m.TargetID != user.ID {
			t.Fatal("changed transfer")
		}
		return false, nil
	})
	check(err)
	if done.State != "committed" {
		t.Fatal(done)
	}
	_, err = eigenaccount.Confirm(tx, user.ID, m.MergeID, agent, nil)
	check(err)
	a, err := eigenaccount.Resolve(tx, agent)
	check(err)
	if _, err = eigenaccount.Attach(tx, agent, issuer, uuid.NewString()); !errors.Is(err, eigenaccount.ErrDenied) {
		t.Fatalf("conflicting new HQ binding: %v", err)
	}
	if a.ID != user.ID || a.Version <= user.Version {
		t.Fatal("claim was not applied")
	}
}
func TestEigenAccountRejectsStaleOfferAndDisabledLegacyOwner(t *testing.T) {
	tx, check := hqTestTransaction(t)
	issuer, subject := "https://hq.test", uuid.NewString()
	user, err := eigenaccount.EnsureHQ(tx, issuer, subject)
	check(err)
	agent := time.Now().UnixNano()
	now := time.Now().UnixMilli()
	check(insertProvisionedAgent(tx, agent, uuid.NewString()+"@internal.invalid", "Claim", now))
	m, err := eigenaccount.Offer(tx, agent, user.ID, false, "verified-otp")
	check(err)
	check(tx.Exec("UPDATE eigen_accounts SET version=version+1 WHERE eigen_account_id=?", user.ID).Error)
	if _, err = eigenaccount.Confirm(tx, user.ID, m.MergeID, agent, nil); !errors.Is(err, eigenaccount.ErrDenied) {
		t.Fatalf("accepted stale target: %v", err)
	}
	managed := agent + 1
	check(insertProvisionedAgent(tx, managed, uuid.NewString()+"@internal.invalid", "Managed", now))
	check(tx.Exec("INSERT INTO agent_ownerships(agent_id,issuer,hq_user_id,identity_key,created_at,updated_at) VALUES(?,?,?,'main',?,?)", managed, issuer, subject, now, now).Error)
	check(tx.Exec("INSERT INTO eigen_legacy_owners VALUES(?,?,?)", managed, issuer, subject).Error)
	ids, err := eigenaccount.LegacyAgents(tx, user.ID)
	check(err)
	if len(ids) != 1 || ids[0] != managed {
		t.Fatalf("legacy group %v", ids)
	}
	check(tx.Exec("UPDATE agent_ownerships SET status='disabled' WHERE agent_id=?", managed).Error)
	ids, err = eigenaccount.LegacyAgents(tx, user.ID)
	check(err)
	if len(ids) > 0 {
		t.Fatal("disabled owner eligible for adoption")
	}
}
func TestEigenAccountLoginMatchesOnlyVerifiedOwners(t *testing.T) {
	tx, check := hqTestTransaction(t)
	now := time.Now().UnixMilli()
	s := &Service{db: tx, idgen: &fixedIDGenerator{id: time.Now().UnixNano()}, otpPepper: "otp-test"}
	lookup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-value" {
			w.WriteHeader(403)
			return
		}
		w.Write([]byte(`{"has_wallet":true}`))
	}))
	defer lookup.Close()
	b := accountBridge{Service: s, issuer: "https://hq.example", valueKey: "test-value", url: lookup.URL}
	s.accountIssuer = b.issuer
	login := func(uid, email string, at int64) eigenaccount.Account {
		a, err := b.loginAccount(context.Background(), tx, uid, email, at)
		check(err)
		return a
	}
	fixture := func() (int64, string) {
		addr := uuid.NewString() + "@gmail.com"
		agent, _, err := s.resolveSwitchEmail(tx, addr, now)
		check(err)
		return agent, addr
	}
	uid := uuid.NewString()
	agent, email := fixture()
	child, _ := fixture()
	for id, key := range map[int64]string{agent: "main", child: uuid.NewString()} {
		check(tx.Exec("INSERT INTO agent_ownerships(agent_id,issuer,hq_user_id,identity_key,created_at,updated_at) VALUES(?,?,?,?,?,?)", id, b.issuer, uid, key, now, now).Error)
		check(tx.Exec("INSERT INTO eigen_legacy_owners VALUES(?,?,?)", id, b.issuer, uid).Error)
	}
	managed := login(uid, email, now)
	members, err := eigenaccount.LegacyAgents(tx, managed.ID)
	check(err)
	if len(members) != 2 || members[0] != agent || members[1] != child {
		t.Fatalf("login hid child ledger: %v", members)
	}

	uid = uuid.NewString()
	agent, email = fixture()
	orig, err := eigenaccount.Resolve(tx, agent)
	check(err)
	first := login(uid, "  "+strings.ToUpper(email)+" ", now)
	if first.ID != orig.ID || first.ClaimRequired || !first.Shared || first != login(uid, email, now) || first != login(uid, "other@gmail.com", now) || first != login(uid, "", 0) {
		t.Fatalf("standalone account was replaced: %+v %+v", orig, first)
	}
	var n int
	check(tx.Raw("SELECT count(*) FROM agent_ownerships WHERE agent_id=?", agent).Row().Scan(&n))
	if n != 0 {
		t.Fatal("payment match enrolled an Agent")
	}
	group, err := eigenaccount.LegacyAgents(tx, first.ID)
	check(err)
	if len(group) != 1 || group[0] != agent {
		t.Fatal(group)
	}
	foreign := login(uuid.NewString(), email, now)
	if !foreign.ClaimRequired || foreign.ID == first.ID {
		t.Fatal("same email gave a second HQ subject access")
	}
	if a := login(uuid.NewString(), uuid.NewString()+"@gmail.com", now); a.ClaimRequired || !a.Shared {
		t.Fatal(a)
	}

	agent, email = fixture()
	uid = uuid.NewString()
	orig, err = eigenaccount.Resolve(tx, agent)
	check(err)
	pending := login(uid, email, now-600000)
	if !pending.ClaimRequired || pending.ID == orig.ID || pending != login(uid, "", 0) {
		t.Fatal("weak evidence opened a ledger")
	}
	if fresh := login(uid, email, now); fresh.ID != orig.ID || fresh.ClaimRequired {
		t.Fatal(fresh)
	}
	agent, email = fixture()
	check(tx.Exec("UPDATE agent_email_bindings SET verification_state='legacy_unverified',verified_at=NULL WHERE agent_id=?", agent).Error)
	uid = uuid.NewString()
	pending = login(uid, email, now)
	if !pending.ClaimRequired {
		t.Fatal("unverified EF owner accepted")
	}
	offer, err := eigenaccount.Offer(tx, agent, pending.ID, false, "console-otp")
	check(err)
	_, err = eigenaccount.Confirm(tx, pending.ID, offer.MergeID, agent, func(eigenaccount.Merge) (bool, error) { return false, nil })
	check(err)
	if done := login(uid, "", 0); done.ClaimRequired || done.ID != pending.ID {
		t.Fatal(done)
	}
	_, email = fixture()
	b.url = lookup.URL + "/broken"
	lookup.Close()
	uid = uuid.NewString()
	if _, err = b.loginAccount(context.Background(), tx, uid, email, 0); err == nil {
		t.Fatal("lookup failure failed open")
	}
	absent, err := eigenaccount.FindHQ(tx, b.issuer, uid)
	check(err)
	if absent.ID != "" {
		t.Fatal("failed lookup allocated an identity")
	}
}
func TestEigenAccountSnapshotCannotProvisionOrSelectOwner(t *testing.T) {
	tx, check := hqTestTransaction(t)
	uid, issuer := uuid.NewString(), "https://hq.example"
	owner, err := eigenaccount.EnsureHQ(tx, issuer, uid)
	check(err)
	var calls atomic.Int32
	ledger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var command valueRequest
		if json.NewDecoder(r.Body).Decode(&command) != nil || command.Owner != owner.ID || command.Action != "snapshot" || string(command.Input) != "{}" || len(command.Legacy) != 0 {
			t.Error("unexpected wallet command")
			w.WriteHeader(400)
			return
		}
		id := owner.ID
		if calls.Add(1) > 1 {
			id = uuid.NewString()
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"payment_wallet": map[string]any{"wallet_id": id, "balance_fen": 1000, "currency": "CNY"}}); err != nil {
			t.Error(err)
		}
	}))
	defer ledger.Close()
	b := accountBridge{Service: &Service{db: tx}, issuer: issuer, hqKey: "test-key", url: ledger.URL}
	request := func(action, subject string, input map[string]any, want int) string {
		t.Helper()
		c := app.NewContext(0)
		body, err := json.Marshal(map[string]any{"action": action, "subject": subject, "issuer": issuer, "input": input})
		check(err)
		c.Request.SetBody(body)
		c.Request.Header.Set("Authorization", "Bearer "+b.hqKey)
		b.account(context.Background(), c)
		if c.Response.StatusCode() != want || string(c.Response.Header.Peek("Cache-Control")) != "no-store" {
			t.Fatalf("snapshot status %d, want %d", c.Response.StatusCode(), want)
		}
		return string(c.Response.Body())
	}
	read := func(subject string, input map[string]any, want int) string {
		t.Helper()
		return request("snapshot", subject, input, want)
	}
	empty := map[string]any{}
	missing := uuid.NewString()
	if got := request("close", missing, empty, 200); got != `{"closed":true}` {
		t.Fatal(got)
	}
	if got := read(missing, empty, 200); got != `{"payment_wallet":null}` {
		t.Fatal(got)
	}
	a, err := eigenaccount.FindHQ(tx, issuer, missing)
	check(err)
	if a.ID != "" {
		t.Fatal("read opened a payment identity")
	}
	pending := uuid.NewString()
	_, err = eigenaccount.ReserveHQ(tx, issuer, pending, true)
	check(err)
	read(pending, empty, 428)
	read(uid, map[string]any{"agent_id": "1"}, 400)
	if calls.Load() != 0 {
		t.Fatal("ledger read before verified owner")
	}
	if got := read(uid, empty, 200); !strings.Contains(got, owner.ID) {
		t.Fatal(got)
	}
	read(uid, empty, 503)
}
