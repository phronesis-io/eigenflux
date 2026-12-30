package consolev2

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"eigenflux_server/pkg/eigenaccount"
	"github.com/cloudwego/hertz/pkg/app"
	"gorm.io/gorm"
)

var errWalletLookup = errors.New("wallet lookup unavailable")

func walletLookupUnavailable(c *app.RequestContext, err error) bool {
	if !errors.Is(err, errWalletLookup) {
		return false
	}
	c.Header("Retry-After", "1")
	fail(c, 503, "PAYMENT_IDENTITY_UNAVAILABLE", "could not verify payment ownership, retry shortly", nil)
	return true
}

type walletLookup struct {
	HasWallet *bool `json:"has_wallet"`
	Unused    bool  `json:"unused"`
}

func (b accountBridge) lookupWallet(ctx context.Context, agent int64) (walletLookup, error) {
	input, _ := json.Marshal(map[string]string{"agent_id": strconv.FormatInt(agent, 10)})
	body, status := b.call(ctx, valueRequest{Action: "lookup", Input: input})
	var result walletLookup
	if status != 200 || json.Unmarshal(body, &result) != nil || result.HasWallet == nil {
		return walletLookup{}, errWalletLookup
	}
	return result, nil
}

func (s *Service) paymentMailbox(email string) string {
	return keyedHash(s.otpPepper, "eigen-account-mailbox\x00"+email)
}

func (s *Service) paymentMailboxConflict(tx *gorm.DB, issuer, subject, email string) (bool, error) {
	digest := s.paymentMailbox(email)
	var conflict bool
	err := tx.Raw(`SELECT EXISTS(SELECT FROM eigen_account_identities WHERE
        (verified_mailbox_hmac=? AND (issuer<>? OR subject<>?)) OR
        (issuer=? AND subject=? AND verified_mailbox_hmac<>?))`,
		digest, issuer, subject, issuer, subject, digest).Row().Scan(&conflict)
	return conflict, err
}

func (s *Service) pinPaymentMailbox(tx *gorm.DB, issuer, subject, email string, candidate int64) error {
	if err := tx.Exec(`UPDATE eigen_account_identities SET verified_mailbox_hmac=?
        WHERE issuer=? AND subject=? AND verified_mailbox_hmac IS NULL`, s.paymentMailbox(email), issuer, subject).Error; err != nil {
		return err
	}
	if candidate == 0 {
		return nil
	}
	return s.reuseVerifiedMailbox(tx, email, candidate, false)
}

// Every caller owns the same normalized email lock used for HQ discovery.
// The email must also be verified on the active EF identity. Neither a CLI
// handoff nor an HQ network grant can pass an arbitrary Agent as a payer.
func (s *Service) reuseVerifiedMailbox(tx *gorm.DB, email string, agent int64, created bool) error {
	var match struct {
		Issuer, Subject string
		Pending         bool
	}
	q := tx.Raw(`SELECT i.issuer,i.subject,i.claim_required AS pending
        FROM eigen_account_identities i JOIN eigen_accounts e USING(eigen_account_id)
        JOIN agents a ON a.agent_id=?
        JOIN agent_email_bindings b ON b.agent_id=a.agent_id
        WHERE i.verified_mailbox_hmac=? AND e.status='active'
          AND (i.matched_agent_id IS NULL OR i.matched_agent_id=a.agent_id)
          AND a.identity_state='active' AND b.status='active'
          AND b.verification_state='verified' AND b.normalized_email=?
          AND NOT EXISTS(SELECT FROM agent_ownerships o WHERE o.agent_id=a.agent_id AND
            (o.status<>'active' OR o.issuer<>i.issuer OR o.hq_user_id<>i.subject OR o.identity_key<>'main'))
          AND NOT EXISTS(SELECT FROM eigen_account_agents linked LEFT JOIN agent_ownerships owned USING(agent_id)
            WHERE linked.eigen_account_id=i.eigen_account_id AND linked.agent_id<>a.agent_id AND owned.agent_id IS NULL)
          AND NOT EXISTS(SELECT FROM agent_principals p WHERE p.agent_id=a.agent_id AND p.status='suspended')
          AND NOT EXISTS(SELECT FROM agent_email_bindings other WHERE other.agent_id=a.agent_id AND other.status='active' AND other.normalized_email<>?)
          AND NOT EXISTS(SELECT FROM account_soft_delete_audit WHERE email_digest=decode(?,'hex'))
        FOR UPDATE OF a,i`, agent, s.paymentMailbox(email), email, email, hashString(email)).Scan(&match)
	if q.Error != nil || q.RowsAffected == 0 {
		return q.Error
	}
	// Never resurrect a subject belonging to a retired HQ issuer.
	if s.accountIssuer == "" || s.accountIssuer != match.Issuer {
		return errWalletLookup
	}
	owners, err := uniqueEmailOwners(tx, email)
	if errors.Is(err, errConflict) || err == nil && (len(owners) != 1 || owners[0] != agent) {
		return nil
	}
	if err != nil {
		return err
	}
	if match.Pending {
		// The HQ login proved the same mailbox but the EF owner needed
		// to upgrade a legacy binding. Preserve its existing account ID.
		_, err := eigenaccount.BindVerified(tx, match.Issuer, match.Subject, agent)
		return err
	}
	return eigenaccount.ReuseVerified(tx, match.Issuer, match.Subject, agent, func() (bool, error) {
		if created {
			// The Agent was inserted in this very transaction.
			return true, nil
		}
		if s.accountLookup == nil {
			return false, errWalletLookup
		}
		result, err := s.accountLookup(tx.Statement.Context, agent)
		if err != nil {
			return false, err
		}
		return !*result.HasWallet || result.Unused, nil
	})
}

// Serialize account deletion with EF enrollment. After the ledger closes,
// the former login address must not lead a new Agent to the closed wallet.
func (b accountBridge) closeWallet(ctx context.Context, owner string) ([]byte, int) {
	var data []byte
	status := 409
	err := b.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT eigen_account_id FROM eigen_account_identities WHERE eigen_account_id=? FOR UPDATE", owner).Error; err != nil {
			return err
		}
		var attached bool
		if err := tx.Raw(`SELECT EXISTS(SELECT FROM eigen_account_agents WHERE eigen_account_id=?)
            OR EXISTS(SELECT FROM eigen_account_merges WHERE target_id=? AND state='committing')
            OR EXISTS(SELECT FROM eigen_account_identities i JOIN eigen_legacy_owners o USING(issuer,subject) WHERE i.eigen_account_id=?)
            OR EXISTS(SELECT FROM eigen_account_identities i JOIN agent_ownerships o ON o.issuer=i.issuer AND o.hq_user_id=i.subject WHERE i.eigen_account_id=?)`, owner, owner, owner, owner).Row().Scan(&attached); err != nil || attached {
			return err
		}
		data, status = b.call(ctx, valueRequest{Owner: owner, Action: "close", Input: json.RawMessage("{}")})
		if status != 200 {
			return nil
		}
		var ack struct {
			Closed bool `json:"closed"`
		}
		if json.Unmarshal(data, &ack) != nil || !ack.Closed {
			return errors.New("wallet closure not confirmed")
		}
		return tx.Exec("UPDATE eigen_account_identities SET verified_mailbox_hmac=NULL WHERE eigen_account_id=?", owner).Error
	})
	if err != nil {
		return nil, 503
	}
	return data, status
}
