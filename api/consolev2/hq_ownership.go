package consolev2

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"eigenflux_server/pkg/eigenaccount"
	"gorm.io/gorm"
)

// Per account, cap outstanding grants and new child identities per grant window.
const hqGrantLimit = 32

// A missing or revoked binding on an email-backed Bot must never turn it into
// a subject-only Bot. Use this predicate only for the account's own main row.
const hqAliasMainSQL = `m.email_kind='internal_alias' AND NOT EXISTS(
    SELECT FROM agent_email_bindings bindings WHERE bindings.agent_id=m.agent_id)`

type hqTarget struct {
	ID        int64
	Owned     bool
	Completed bool
	OldEmail  bool
	Disabled  bool
}

func recentHQProof(at, now int64) bool {
	return at > 0 && at <= now+30000 && at >= now-recentEmailAuthWindow.Milliseconds()
}

// Must run under the user's ownership lock. A missing mapping can only be
// claimed through the unique historical email owner, never a caller's Agent ID.
func (s *Service) hqTarget(tx *gorm.DB, r hqRequest, now int64) (hqTarget, error) {
	var t hqTarget
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", keyedHash(s.otpPepper, r.Email)).Error; err != nil {
		return t, err
	}
	var root struct {
		ID     int64
		Status string
		Alias  bool
	}
	if err := tx.Raw(`SELECT o.agent_id AS id,o.status,(`+hqAliasMainSQL+`) AS alias
        FROM agent_ownerships o JOIN agents m USING(agent_id)
        WHERE o.issuer=? AND o.hq_user_id=? AND o.identity_key='main' FOR UPDATE OF o,m`, r.Issuer, r.User).Scan(&root).Error; err != nil {
		return t, err
	}
	if root.ID != 0 && root.Status != "active" {
		return t, errConflict
	}
	// An HQ-only main Bot stays with its original issuer and user even if
	// another Agent later binds the Google account's third-party address.
	mainID := root.ID
	if !root.Alias {
		matches, err := uniqueEmailOwners(tx, r.Email)
		if err != nil {
			return t, err
		}
		if root.ID != 0 && (len(matches) != 1 || root.ID != matches[0]) {
			return t, errConflict
		}
		if len(matches) == 1 {
			mainID = matches[0]
		}
	}
	if mainID == 0 {
		// Soft deletion retires the binding and replaces the original email.
		var deleted bool
		if err := tx.Raw("SELECT EXISTS(SELECT FROM account_soft_delete_audit WHERE email_digest=decode(?,'hex'))", hashString(r.Email)).Scan(&deleted).Error; err != nil {
			return t, err
		}
		if deleted || r.Key != "main" {
			return t, errConflict
		}
		return t, nil
	}
	var main struct{ Active, Verified, Completed, Other bool }
	if err := tx.Raw(`SELECT a.identity_state='active'
        AND NOT EXISTS(SELECT FROM agent_principals p WHERE p.agent_id=a.agent_id AND p.status='suspended') AS active,
        EXISTS(SELECT FROM agent_email_bindings b WHERE b.agent_id=a.agent_id AND b.status='active'
            AND b.verification_state='verified' AND b.normalized_email=?) AS verified,
        EXISTS(SELECT FROM agent_onboarding_v2 o WHERE o.agent_id=a.agent_id AND o.state='completed') AS completed,
        EXISTS(SELECT FROM agent_ownerships o WHERE o.agent_id=a.agent_id AND
            (o.hq_user_id<>? OR o.issuer<>? OR o.identity_key<>'main')) OR
        EXISTS(SELECT FROM agent_email_bindings b WHERE b.agent_id=a.agent_id AND b.status='active' AND b.normalized_email<>?) AS other
        FROM agents a WHERE a.agent_id=? FOR UPDATE`, r.Email, r.User, r.Issuer, r.Email, mainID).Scan(&main).Error; err != nil {
		return t, err
	}
	if !main.Active || main.Other || (root.ID == 0 && r.Key != "main") ||
		(r.Key == "main" && r.Agent != "" && r.Agent != strconv.FormatInt(mainID, 10)) {
		return t, errConflict
	}
	oldEmail := !root.Alias && !main.Verified
	if oldEmail && root.ID != 0 {
		return t, errConflict
	}
	// Only an independent, pre-existing Agent can require mailbox recovery.
	// A matching third-party Google email alone does not establish ownership.
	if (root.ID == 0 && r.GoogleSubjectOnly) || (oldEmail && !recentHQProof(r.OTPVerified, now)) {
		// A private wallet existence check may use this locked candidate.
		// No network caller may authorize on an error.
		return hqTarget{ID: mainID, OldEmail: oldEmail}, errHQVerification
	}
	if r.Key == "main" {
		return hqTarget{ID: mainID, Owned: root.ID != 0, Completed: main.Completed, OldEmail: oldEmail}, nil
	}
	if !main.Completed {
		return t, errConflict
	}
	err := tx.Raw(`SELECT o.agent_id AS id,true AS owned,COALESCE(ob.state='completed',false) AS completed,
        o.status<>'active' OR a.identity_state<>'active' OR a.email_kind<>'internal_alias'
        OR EXISTS(SELECT FROM agent_principals p WHERE p.agent_id=a.agent_id AND p.status='suspended') AS disabled
        FROM agent_ownerships o JOIN agents a USING(agent_id) LEFT JOIN agent_onboarding_v2 ob USING(agent_id)
        WHERE o.issuer=? AND o.hq_user_id=? AND o.identity_key=? FOR UPDATE OF o,a`, r.Issuer, r.User, r.Key).Scan(&t).Error
	if err != nil {
		return t, err
	}
	if t.Disabled {
		return t, errConflict
	}
	return t, nil
}

func (s *Service) hqGrant(tx *gorm.DB, r hqRequest, t hqTarget, out map[string]any, now int64) error {
	pub, err := decodePublicKey(r.PublicKey)
	if err != nil || !hqUUID(strings.ToLower(r.RequestID)) {
		return errConflict
	}
	if t.ID == 0 && (!r.Create || !s.hq.create) {
		return errConflict
	}
	var key struct {
		ID              int64
		Managed, Active bool
	}
	if err := tx.Raw(`SELECT agent_id AS id,hq_session_id IS NOT NULL AS managed,status IN ('limited','active') AND revoked_at IS NULL AS active
        FROM agent_principals WHERE key_type='ed25519-v1' AND key_fingerprint=?`, fingerprint(pub)).Scan(&key).Error; err != nil {
		return err
	}
	if key.ID != 0 && (!key.Managed || !key.Active || key.ID != t.ID || !t.Owned) {
		return errConflict
	}
	// A live Google session covers new Bots and devices of an existing HQ
	// owner. Linking an independent account for the first time still needs
	// recent proof, even if the caller supplied create=true.
	if t.ID != 0 && !t.Owned && !recentHQProof(r.Verified, now) {
		return errHQVerification
	}
	var count int64
	if err := tx.Raw(`SELECT count(*) FROM agent_bootstrap_grants WHERE hq_context IS NOT NULL AND hq_context->>'hq_user_id'=? AND status='issued' AND expires_at>? AND request_id<>?`, r.User, now, r.RequestID).Scan(&count).Error; err != nil {
		return err
	}
	if count >= hqGrantLimit {
		return errRateLimited
	}
	request := issueGrantRequest{IdempotencyKey: r.RequestID, Channel: hqChannel, Policy: "limited", PublicKey: r.PublicKey,
		EntitlementID: strings.Join([]string{hqChannel, r.Issuer, r.User, r.Session, r.Key, r.RequestID}, "|")}
	if t.ID != 0 {
		request.SubjectAgentID = &t.ID
	}
	grant, err := s.issueBootstrapGrantRecordWithDB(tx, request, pub)
	if err != nil {
		return err
	}
	r.NonceHash = hashString(grant.Nonce)
	proof, _ := json.Marshal(r.hqProof)
	res := tx.Exec(`UPDATE agent_bootstrap_grants SET hq_context=?::jsonb WHERE jti_hash=? AND status='issued'`, string(proof), hashString(grant.BootstrapGrant))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return errConflict
	}
	if t.ID == 0 {
		out["state"] = "pending"
	}
	out["bootstrap_grant"], out["nonce"], out["key_fingerprint"], out["expires_at"] = grant.BootstrapGrant, grant.Nonce, grant.KeyFingerprint, grant.ExpiresAt
	return nil
}

func hqOwnerActive(tx *gorm.DB, agentID, principalID int64, sid string, now int64) (bool, error) {
	if !hqUUID(sid) {
		return false, nil
	}
	var ok bool
	err := tx.Raw(`SELECT EXISTS(SELECT FROM agent_principals p JOIN agent_ownerships o USING(agent_id)
        JOIN agent_ownerships root ON root.issuer=o.issuer AND root.hq_user_id=o.hq_user_id AND root.identity_key='main'
        JOIN agents a ON a.agent_id=root.agent_id
        WHERE p.agent_id=? AND p.principal_id=? AND p.hq_session_id=? AND p.hq_expires_at>?
        AND p.revoked_at IS NULL AND p.status IN ('active','limited') AND o.status='active' AND root.status='active'
        AND a.identity_state='active' AND NOT EXISTS(SELECT FROM agent_principals ap WHERE ap.agent_id=a.agent_id AND ap.status='suspended'))`,
		agentID, principalID, sid, now).Scan(&ok).Error
	return ok, err
}

func (s *Service) hqProvision(ctx context.Context, tx *gorm.DB, grant, nonce string, subject *int64, now int64) (hqRequest, error) {
	var r hqRequest
	var data string
	if err := tx.Raw("SELECT hq_context::text FROM agent_bootstrap_grants WHERE jti_hash=? AND hq_context IS NOT NULL", hashString(grant)).Scan(&data).Error; err != nil {
		return r, err
	}
	if json.Unmarshal([]byte(data), &r.hqProof) != nil || !r.validForEnrollment(now) || r.NonceHash != hashString(nonce) {
		return r, errUnauthorized
	}
	email, err := s.hq.check(ctx, r.hqProof)
	if err != nil {
		return r, err
	}
	r.Email = email
	t, err := s.hqTarget(tx, r, now)
	if errors.Is(err, errHQVerification) {
		return r, errUnauthorized
	}
	if err != nil {
		return r, err
	}
	if subject != nil {
		if t.ID != *subject {
			return r, errConflict
		}
		if t.OldEmail {
			id, created, err := s.resolveSwitchEmail(tx, email, now)
			if err != nil {
				return r, err
			}
			if created || id != t.ID {
				return r, errConflict
			}
		}
		// Enrollment may win the race with the HQ provisioning worker.
		// Preserve a verified standalone payer before Attach can allocate
		// a blank HQ identity. Existing HQ groups keep their cutover set.
		if r.Key == "main" && !t.Owned {
			if !recentHQProof(r.Verified, now) {
				return r, errUnauthorized
			}
			conflict, err := s.paymentMailboxConflict(tx, r.Issuer, r.User, email)
			if err != nil {
				return r, err
			}
			if conflict {
				return r, errConflict
			}
			payer, err := eigenaccount.BindVerified(tx, r.Issuer, r.User, t.ID)
			if err != nil {
				return r, err
			}
			if s.accountLookup != nil && !payer.ClaimRequired {
				// Network enrollment may complete before the HQ login worker.
				if err := s.pinPaymentMailbox(tx, r.Issuer, r.User, email, t.ID); err != nil {
					return r, err
				}
			}
		}
	} else {
		if !s.hq.create || t.ID != 0 {
			return r, errConflict
		}
		if r.Key != "main" {
			var counts struct{ Total, Recent int }
			if err := tx.Raw(`SELECT count(*) AS total,count(*) FILTER(WHERE created_at>?) AS recent
				FROM agent_ownerships WHERE issuer=? AND hq_user_id=? AND identity_key<>'main'`,
				now-grantTTL.Milliseconds(), r.Issuer, r.User).Scan(&counts).Error; err != nil {
				return r, err
			}
			if counts.Total >= s.hq.childLimit || counts.Recent >= hqGrantLimit {
				return r, errConflict
			}
		}
	}
	return r, nil
}

func bindHQ(tx *gorm.DB, r hqRequest, agent, principal, now int64, created bool) error {
	if created && r.Key == "main" && !r.GoogleSubjectOnly {
		if err := tx.Exec(`INSERT INTO agent_email_bindings(agent_id,normalized_email,verification_state,verified_at,created_at,updated_at)
             VALUES(?,?,'verified',?,?,?)`, agent, r.Email, now, now, now).Error; err != nil {
			return err
		}
		if err := tx.Exec("UPDATE agents SET email=?,email_kind='v2_bound',email_verified_at=? WHERE agent_id=?", r.Email, now, agent).Error; err != nil {
			return err
		}
	}
	result := tx.Exec(`INSERT INTO agent_ownerships(agent_id,issuer,hq_user_id,identity_key,created_at,updated_at)
        VALUES (?,?,?,?,?,?) ON CONFLICT(agent_id) DO UPDATE SET updated_at=EXCLUDED.updated_at
        WHERE agent_ownerships.issuer=EXCLUDED.issuer AND agent_ownerships.hq_user_id=EXCLUDED.hq_user_id
        AND agent_ownerships.identity_key=EXCLUDED.identity_key AND agent_ownerships.status='active'`, agent, r.Issuer, r.User, r.Key, now, now)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return errConflict
	}
	// A restart of the same Home must not invalidate its open confirmation page.
	var changed bool
	if err := tx.Raw("SELECT hq_session_id IS DISTINCT FROM ? FROM agent_principals WHERE principal_id=? FOR UPDATE", r.Session, principal).Scan(&changed).Error; err != nil {
		return err
	}
	if changed {
		if err := revokeHQDevice(tx, principal, now); err != nil {
			return err
		}
	} else if err := revokeHQCredentials(tx, principal, now); err != nil {
		return err
	}
	return tx.Exec("UPDATE agent_principals SET hq_session_id=?,hq_expires_at=? WHERE principal_id=?", r.Session, r.Expires, principal).Error
}

func revokeHQCredentials(tx *gorm.DB, id, now int64) error {
	return tx.Exec("UPDATE agent_credential_sessions SET revoked_at=? WHERE principal_id=? AND revoked_at IS NULL", now, id).Error
}

func revokeHQDevice(tx *gorm.DB, id, now int64) error {
	if err := revokeHQCredentials(tx, id, now); err != nil {
		return err
	}
	for _, stmt := range []string{
		"UPDATE console_v2_sessions SET status='revoked',revoked_at=? WHERE principal_id=? AND status='active'",
		"UPDATE console_v2_handoffs SET revoked_at=? WHERE principal_id=? AND consumed_at IS NULL AND revoked_at IS NULL",
	} {
		if err := tx.Exec(stmt, now, id).Error; err != nil {
			return err
		}
	}
	return nil
}

func revokeHQ(tx *gorm.DB, r hqRequest, fp string, now int64) error {
	if err := tx.Exec(`UPDATE agent_bootstrap_grants SET status='revoked' WHERE status='issued' AND hq_context IS NOT NULL AND hq_context->>'hq_user_id'=?
        AND hq_context->>'session_id'=? AND (?='' OR key_fingerprint=?)`, r.User, r.Session, fp, fp).Error; err != nil {
		return err
	}
	var ids []int64
	if err := tx.Raw(`UPDATE agent_principals p SET hq_expires_at=0 FROM agent_ownerships o
        WHERE o.agent_id=p.agent_id AND o.issuer=? AND o.hq_user_id=? AND p.hq_session_id=?
        AND (?='' OR (p.key_fingerprint=? AND o.identity_key=?)) RETURNING p.principal_id`, r.Issuer, r.User, r.Session, fp, fp, r.Key).Scan(&ids).Error; err != nil {
		return err
	}
	for _, id := range ids {
		if err := revokeHQDevice(tx, id, now); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) hqRenew(ctx context.Context, tx *gorm.DB, principal, agent, now int64, expectedSession string) (int64, error) {
	var p struct {
		Session, Issuer, User, Email string
		Expires                      int64
		Alias                        bool
	}
	err := tx.Raw(`SELECT p.hq_session_id AS session,p.hq_expires_at AS expires,o.issuer,o.hq_user_id AS "user",
        b.normalized_email AS email,(`+hqAliasMainSQL+`) AS alias
        FROM agent_principals p JOIN agent_ownerships o USING(agent_id)
        JOIN agent_ownerships root ON root.issuer=o.issuer AND root.hq_user_id=o.hq_user_id AND root.identity_key='main'
        JOIN agents m ON m.agent_id=root.agent_id
        LEFT JOIN agent_email_bindings b ON b.agent_id=root.agent_id AND b.status='active' AND b.verification_state='verified'
        WHERE p.principal_id=?`, principal).Scan(&p).Error
	if err != nil {
		return 0, err
	}
	if p.Expires <= now || (expectedSession != "" && expectedSession != p.Session) {
		return 0, errUnauthorized
	}
	active, err := hqOwnerActive(tx, agent, principal, p.Session, now)
	if err != nil {
		return 0, err
	}
	if !active {
		return 0, errUnauthorized
	}
	email, err := s.hq.check(ctx, hqProof{Issuer: p.Issuer, User: p.User, Session: p.Session})
	if err != nil {
		return 0, err
	}
	if !p.Alias && email != p.Email {
		return 0, errUnauthorized
	}
	return p.Expires, nil
}
