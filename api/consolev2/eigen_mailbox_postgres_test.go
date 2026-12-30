package consolev2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"eigenflux_server/pkg/eigenaccount"
	"github.com/cloudwego/hertz/pkg/app"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func mailboxBridge(db *gorm.DB) accountBridge {
	s := &Service{db: db, otpPepper: "mailbox-test", idgen: &fixedIDGenerator{id: time.Now().UnixNano()}}
	s.accountIssuer = "https://hq.example"
	return accountBridge{Service: s, issuer: s.accountIssuer}
}

func TestEigenAccountHQFirst(t *testing.T) {
	tx, check := hqTestTransaction(t)
	b := mailboxBridge(tx)
	ctx, now := context.Background(), time.Now().UnixMilli()
	email, subject := uuid.NewString()+"@gmail.com", uuid.NewString()
	owner, err := b.loginAccount(ctx, tx, subject, " "+strings.ToUpper(email)+" ", now)
	check(err)
	other, err := b.loginAccount(ctx, tx, uuid.NewString(), email, now)
	check(err)
	if owner.ID == "" || owner.ClaimRequired || !other.ClaimRequired || other.ID == owner.ID {
		t.Fatalf("competing HQ subjects: %+v %+v", owner, other)
	}
	for _, issuer := range []string{"", "https://other.example"} {
		b.accountIssuer = issuer
		err = tx.Transaction(func(inner *gorm.DB) error {
			_, _, err := b.resolveSwitchEmail(inner, email, now)
			return err
		})
		if err != errWalletLookup {
			t.Fatal("a different issuer reused the former owner's mailbox")
		}
	}
	b.accountIssuer = b.issuer
	agent, created, err := b.resolveSwitchEmail(tx, email, now)
	check(err)
	if !created {
		t.Fatal("HQ login enrolled an Agent")
	}
	for i := 0; i < 2; i++ {
		again, fresh, err := b.resolveSwitchEmail(tx, email, now)
		check(err)
		payer, err := eigenaccount.Resolve(tx, agent)
		check(err)
		if !payer.Shared || payer.ID != owner.ID || agent != again || fresh {
			t.Fatal("payer changed across entries")
		}
		login, err := b.loginAccount(ctx, tx, subject, email, now)
		check(err)
		if login.ID != owner.ID {
			t.Fatal("HQ payer changed")
		}
	}
	legacy, err := eigenaccount.LegacyAgents(tx, owner.ID)
	check(err)
	var networkOwner bool
	check(tx.Raw("SELECT EXISTS(SELECT FROM agent_ownerships WHERE agent_id=?)", agent).Row().Scan(&networkOwner))
	if len(legacy) != 0 || networkOwner {
		t.Fatal("HQ-first match exposed legacy authority or enrolled the Agent")
	}
	if _, status := b.closeWallet(ctx, owner.ID); status != 409 {
		t.Fatal("closure orphaned an Agent")
	}
	changed := uuid.NewString() + "@gmail.com"
	_, err = b.loginAccount(ctx, tx, subject, changed, now)
	check(err)
	unrelated, _, err := b.resolveSwitchEmail(tx, changed, now)
	check(err)
	hint, err := eigenaccount.Lookup(tx, unrelated)
	check(err)
	if hint.ID != "" {
		t.Fatal("a session hint allocated a payer or a changed address transferred one")
	}
}

func TestEigenAccountReverseExistingAgent(t *testing.T) {
	for _, tc := range []struct {
		label, body          string
		wantReuse, wantError bool
	}{
		{"unallocated", `{"has_wallet":false}`, true, false},
		{"unused", `{"has_wallet":true,"unused":true}`, true, false},
		{"history", `{"has_wallet":true}`, false, false},
		{"unavailable", `{}`, false, true},
		{"inflight", "", false, true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			tx, check := hqTestTransaction(t)
			b := mailboxBridge(tx)
			email, subject := uuid.NewString()+"@gmail.com", uuid.NewString()
			now, ctx := time.Now().UnixMilli(), context.Background()
			// Old HQ account opened from a subject-only or stale proof.
			owner, err := b.loginAccount(ctx, tx, subject, email, now-600000)
			check(err)
			agent, _, err := b.resolveSwitchEmail(tx, email, now)
			check(err)
			before, err := eigenaccount.Resolve(tx, agent)
			check(err)
			if before.Shared || before.ID == owner.ID {
				t.Fatal("accepted a stale mailbox proof")
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var v valueRequest
				if json.NewDecoder(r.Body).Decode(&v) != nil || v.Owner != "" || v.Action != "lookup" || strings.Contains(string(v.Input), email) {
					t.Error("lookup leaked caller information")
				}
				if tc.body == "" {
					w.WriteHeader(409)
					return
				}
				w.Write([]byte(tc.body))
			}))
			defer server.Close()
			b.url = server.URL
			b.accountLookup = b.lookupWallet
			err = tx.Transaction(func(inner *gorm.DB) error {
				_, err := b.loginAccount(ctx, inner, subject, email, now)
				return err
			})
			if (err != nil) != tc.wantError {
				t.Fatalf("lookup result: %v", err)
			}
			after, err := eigenaccount.Resolve(tx, agent)
			check(err)
			if tc.wantReuse && after.ID != owner.ID || !tc.wantReuse && after.ID != before.ID {
				t.Fatalf("owner=%s old=%s result=%s", owner.ID, before.ID, after.ID)
			}
			var status string
			check(tx.Raw("SELECT status FROM eigen_accounts WHERE eigen_account_id=?", before.ID).Row().Scan(&status))
			if (status == "closed") != tc.wantReuse {
				t.Fatalf("unexpected source status: %s", status)
			}
		})
	}
}

func TestEigenAccountReverseLegacyAndSuspension(t *testing.T) {
	tx, check := hqTestTransaction(t)
	b := mailboxBridge(tx)
	now, ctx := time.Now().UnixMilli(), context.Background()
	email := uuid.NewString() + "@gmail.com"
	agent, _, err := b.resolveSwitchEmail(tx, email, now)
	check(err)
	old, err := eigenaccount.Resolve(tx, agent)
	check(err)
	check(tx.Exec("UPDATE agent_email_bindings SET verification_state='legacy_unverified',verified_at=NULL WHERE agent_id=?", agent).Error)
	ledger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"has_wallet":true}`)) }))
	defer ledger.Close()
	b.url = ledger.URL
	subject := uuid.NewString()
	pending, err := b.loginAccount(ctx, tx, subject, email, now)
	check(err)
	if !pending.ClaimRequired || pending.ID == old.ID {
		t.Fatal("unverified binding admitted")
	}
	check(tx.Exec(`INSERT INTO agent_principals(agent_id,key_type,key_fingerprint,public_key,status,created_at,last_seen_at)
            VALUES (?, 'ed25519-v1', ?, decode(repeat('11',32),'hex'), 'suspended', ?, ?)`, agent, uuid.NewString(), now, now).Error)
	if _, _, err := b.resolveSwitchEmail(tx, email, now); err == nil {
		t.Fatal("accepted suspended Agent")
	}
	waiting, err := eigenaccount.FindHQ(tx, b.issuer, subject)
	check(err)
	if !waiting.ClaimRequired {
		t.Fatal("suspension lost the claim fence")
	}
	check(tx.Exec("UPDATE agent_principals SET status='active' WHERE agent_id=?", agent).Error)
	_, _, err = b.resolveSwitchEmail(tx, email, now)
	check(err)
	confirmed, err := eigenaccount.FindHQ(tx, b.issuer, subject)
	check(err)
	if confirmed.ClaimRequired || confirmed.ID != old.ID {
		t.Fatalf("fresh EF proof did not preserve original ledger: %+v", confirmed)
	}
}

func TestEigenAccountClosedMailbox(t *testing.T) {
	tx, check := hqTestTransaction(t)
	b := mailboxBridge(tx)
	now, ctx := time.Now().UnixMilli(), context.Background()
	email := uuid.NewString() + "@gmail.com"
	owner, err := b.loginAccount(ctx, tx, uuid.NewString(), email, now)
	check(err)
	ledger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"closed":true}`)) }))
	defer ledger.Close()
	b.url = ledger.URL
	if _, status := b.closeWallet(ctx, owner.ID); status != 200 {
		t.Fatalf("close status=%d", status)
	}
	agent, _, err := b.resolveSwitchEmail(tx, email, now)
	check(err)
	who, err := eigenaccount.Resolve(tx, agent)
	check(err)
	if who.Shared || who.ID == owner.ID {
		t.Fatal("reused a closed HQ wallet")
	}
}

func TestEigenAccountConcurrentRegistrations(t *testing.T) {
	db, check := hqTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	b := mailboxBridge(db)
	email, subject, now := uuid.NewString()+"@gmail.com", uuid.NewString(), time.Now().UnixMilli()
	first := db.WithContext(ctx).Begin()
	check(first.Error)
	defer first.Rollback()
	owner, err := b.loginAccount(ctx, first, subject, email, now)
	check(err)
	t.Cleanup(func() {
		check(db.Exec("DELETE FROM eigen_account_identities WHERE subject=? AND eigen_account_id=?", subject, owner.ID).Error)
		check(db.Exec("DELETE FROM eigen_accounts WHERE eigen_account_id=?", owner.ID).Error)
	})
	second := db.WithContext(ctx).Begin()
	check(second.Error)
	defer second.Rollback()
	var backend int
	check(second.Raw("SELECT pg_backend_pid()").Row().Scan(&backend))
	done := make(chan error, 1)
	var agent int64
	go func() {
		var err error
		agent, _, err = b.resolveSwitchEmail(second, email, now)
		done <- err
	}()
	// Wait for an actual lock conflict, not a scheduler-dependent sleep.
	for {
		var blocked bool
		check(first.Raw("SELECT pg_backend_pid()=ANY(pg_blocking_pids(?))", backend).Row().Scan(&blocked))
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("registration bypassed mailbox lock: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	check(first.Commit().Error)
	check(<-done)
	payer, err := eigenaccount.Resolve(second, agent)
	check(err)
	if payer.ID != owner.ID || !payer.Shared {
		t.Fatal("concurrent registrations diverged")
	}
}

func TestEigenAccountConsoleBindingUsesVerifiedMailbox(t *testing.T) {
	tx, check := hqTestTransaction(t)
	b := mailboxBridge(tx)
	ctx, now := context.Background(), time.Now().UnixMilli()
	email := uuid.NewString() + "@gmail.com"
	owner, err := b.loginAccount(ctx, tx, uuid.NewString(), email, now)
	check(err)
	agent, err := b.idgen.NextID()
	check(err)
	check(insertProvisionedAgent(tx, agent, uuid.NewString()+"@internal.invalid", "Binding", now))
	var principal int64
	check(tx.Raw(`INSERT INTO agent_principals(agent_id,key_type,key_fingerprint,public_key,status,created_at,last_seen_at)
        VALUES (?, 'ed25519-v1', ?, decode(repeat('11',32),'hex'), 'limited', ?, ?) RETURNING principal_id`, agent, uuid.NewString(), now, now).Row().Scan(&principal))
	session := uuid.NewString()
	check(tx.Exec(`INSERT INTO console_v2_sessions(session_id,session_secret_hash,agent_id,principal_id,csrf_secret_hash,status,scopes,
        issued_at,idle_expires_at,absolute_expires_at,last_seen_at,auth_method)
        VALUES (?,?,?,?,?,'active','{}',?,?,?,?,'handoff')`, session, hashString(session), agent, principal, hashString("csrf"), now, now+60000, now+60000, now).Error)
	job, _, err := b.insertEmailChallenge(tx, email, "bind", &agent, &session, "test", now, true)
	check(err)
	verify := func(otp string, want int) {
		t.Helper()
		c := app.NewContext(0)
		c.Set("agent_id", agent)
		c.Set("principal_id", principal)
		c.Set("console_session_id", session)
		data, err := json.Marshal(verifyEmailRequest{ChallengeID: job.challengeID, Email: email, OTP: otp})
		check(err)
		c.Request.SetBody(data)
		b.verifyEmailBinding(ctx, c)
		if c.Response.StatusCode() != want {
			t.Fatalf("binding returned %d, want %d: %s", c.Response.StatusCode(), want, c.Response.Body())
		}
	}
	verify("invalid", 401)
	b.accountLookup = func(context.Context, int64) (walletLookup, error) { return walletLookup{}, errWalletLookup }
	verify(job.otp, 503)
	hint, err := eigenaccount.Lookup(tx, agent)
	check(err)
	if hint.ID != "" {
		t.Fatal("failed verification exposed a payer")
	}
	b.accountLookup = func(context.Context, int64) (walletLookup, error) { return walletLookup{HasWallet: new(bool)}, nil }
	verify(job.otp, 200)
	payer, err := eigenaccount.Resolve(tx, agent)
	check(err)
	if !payer.Shared || payer.ID != owner.ID {
		t.Fatal("Console enrollment created a second payer")
	}
}
