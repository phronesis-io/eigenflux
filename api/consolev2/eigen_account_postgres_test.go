package consolev2

import (
	"errors"
	"testing"
	"time"

	"eigenflux_server/pkg/eigenaccount"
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
