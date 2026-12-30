// Package eigenaccount resolves payment ownership independently of network identity.
package eigenaccount

import (
	"errors"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrDenied = errors.New("account unavailable")

type Account struct {
	ClaimRequired bool   `json:"claim_required"`
	ID            string `json:"eigen_account_id"`
	Version       int64  `json:"version"`
	Shared        bool   `json:"shared"`
}

func create(tx *gorm.DB) (string, error) {
	var id string
	err := tx.Raw("INSERT INTO eigen_accounts(created_at) VALUES(?) RETURNING eigen_account_id", time.Now().UnixMilli()).Row().Scan(&id)
	return id, err
}

func active(tx *gorm.DB, id string) (Account, error) {
	var a Account
	q := tx.Raw(`SELECT eigen_account_id AS id,version,EXISTS(SELECT FROM eigen_account_identities i WHERE i.eigen_account_id=e.eigen_account_id) AS shared,
 EXISTS(SELECT FROM eigen_account_identities i WHERE i.eigen_account_id=e.eigen_account_id AND claim_required) AS claim_required
 FROM eigen_accounts e WHERE eigen_account_id=? AND status='active'`, id).Scan(&a)
	if q.Error != nil {
		return a, q.Error
	}
	if a.ID == "" {
		return a, ErrDenied
	}
	return a, nil
}

func lockSubject(tx *gorm.DB, issuer, subject string) error {
	if u, err := uuid.Parse(subject); issuer == "" || err != nil || u == uuid.Nil || u.String() != subject {
		return ErrDenied
	}
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", "eigen:"+issuer+":"+subject).Error; err != nil {
		return err
	}
	return nil
}

// FindHQ never allocates an account. A confirmed subject always wins over email.
func FindHQ(tx *gorm.DB, issuer, subject string) (Account, error) {
	var id string
	q := tx.Raw("SELECT eigen_account_id FROM eigen_account_identities WHERE issuer=? AND subject=?", issuer, subject).Scan(&id)
	if q.Error != nil {
		return Account{}, q.Error
	}
	if id == "" {
		return Account{}, nil
	}
	return active(tx, id)
}

func EnsureHQ(tx *gorm.DB, issuer, subject string) (Account, error) {
	return ReserveHQ(tx, issuer, subject, false)
}

// ReserveHQ serializes background provisioning, network binding and first use.
// A reserved claim target has no ledger and cannot be spent by HQ or its Bots.
func ReserveHQ(tx *gorm.DB, issuer, subject string, pending bool) (Account, error) {
	if err := lockSubject(tx, issuer, subject); err != nil {
		return Account{}, err
	}
	if a, err := FindHQ(tx, issuer, subject); err != nil || a.ID != "" {
		return a, err
	}
	id, err := create(tx)
	if err != nil {
		return Account{}, err
	}
	if err = tx.Exec("INSERT INTO eigen_account_identities(issuer,subject,eigen_account_id,claim_required) VALUES(?,?,?,?)", issuer, subject, id, pending).Error; err != nil {
		return Account{}, err
	}
	return active(tx, id)
}

// Attach is also used during Agent creation, before onboarding has finished.
// Linking an existing Agent never changes an existing payment owner.
func Attach(tx *gorm.DB, agent int64, issuer, subject string) (Account, error) {
	if agent <= 0 {
		return Account{}, ErrDenied
	}
	var existing string
	if err := lockAgent(tx, agent); err != nil {
		return Account{}, err
	}
	if err := tx.Raw("SELECT eigen_account_id FROM eigen_account_agents WHERE agent_id=?", agent).Scan(&existing).Error; err != nil {
		return Account{}, err
	}
	if existing != "" {
		a, err := active(tx, existing)
		if err != nil || issuer == "" || !a.Shared {
			return a, err
		}
		expected, err := EnsureHQ(tx, issuer, subject)
		if err != nil {
			return Account{}, err
		}
		if expected.ID != a.ID {
			return Account{}, ErrDenied
		}
		return a, nil
	}
	var id string
	if issuer != "" {
		a, err := EnsureHQ(tx, issuer, subject)
		if err != nil {
			return Account{}, err
		}
		id = a.ID
	} else {
		var err error
		if id, err = create(tx); err != nil {
			return Account{}, err
		}
	}
	if err := tx.Exec("INSERT INTO eigen_account_agents(agent_id,eigen_account_id) VALUES(?,?)", agent, id).Error; err != nil {
		return Account{}, err
	}
	return active(tx, id)
}

// Resolve is deliberately independent of the HQ service. Disabled identities
// cannot fall back to another account. Existing records are adopted on first use.
func Resolve(db *gorm.DB, agent int64) (Account, error) {
	return resolve(db, agent, true)
}

// Lookup is for session hints. Issuing a credential before Console email
// verification must not select a standalone payer on behalf of the Agent.
func Lookup(db *gorm.DB, agent int64) (Account, error) {
	return resolve(db, agent, false)
}

// Reuse the exact same live ownership predicates for a single decision
// and for the settings view, including pre-cutover managed Agents.
const agentAuthoritySQL = `SELECT a.agent_id,m.eigen_account_id AS id,o.issuer,o.hq_user_id AS subject,
  a.identity_state='active' AND NOT EXISTS(SELECT FROM eigen_account_identities i
      WHERE i.eigen_account_id=m.eigen_account_id AND o.agent_id IS NOT NULL AND (i.issuer<>o.issuer OR i.subject<>o.hq_user_id))
  AND (o.agent_id IS NULL OR (o.status='active' AND root.status='active' AND ma.identity_state='active'))
  AND NOT EXISTS(SELECT FROM agent_principals p WHERE p.agent_id IN (a.agent_id,root.agent_id) AND p.status='suspended') AS allowed
  FROM agents a LEFT JOIN eigen_account_agents m USING(agent_id) LEFT JOIN agent_ownerships o USING(agent_id)
  LEFT JOIN agent_ownerships root ON root.issuer=o.issuer AND root.hq_user_id=o.hq_user_id AND root.identity_key='main'
  LEFT JOIN agents ma ON ma.agent_id=root.agent_id`

func ActiveAgents(db *gorm.DB, owner string) ([]string, error) {
	agents := []string{}
	err := db.Raw(`SELECT verified.agent_id::text FROM (`+agentAuthoritySQL+`
      WHERE m.eigen_account_id=? OR (m.eigen_account_id IS NULL AND EXISTS(
          SELECT FROM eigen_account_identities i WHERE i.eigen_account_id=? AND i.issuer=o.issuer AND i.subject=o.hq_user_id))
      ) verified WHERE allowed ORDER BY verified.agent_id`, owner, owner).Scan(&agents).Error
	return agents, err
}

func resolve(db *gorm.DB, agent int64, allocate bool) (Account, error) {
	var a Account
	err := db.Transaction(func(tx *gorm.DB) error {
		if allocate {
			// A mailbox verification holds FOR UPDATE on this Agent. Read
			// the mapping in a new statement after any such writer commits.
			if err := tx.Exec("SELECT agent_id FROM agents WHERE agent_id=? FOR KEY SHARE", agent).Error; err != nil {
				return err
			}
		}
		var v struct {
			ID, Issuer, Subject string
			Allowed             bool
		}
		q := tx.Raw(agentAuthoritySQL+` WHERE a.agent_id=?`, agent).Scan(&v)
		if q.Error != nil {
			return q.Error
		}
		if !v.Allowed {
			return ErrDenied
		}
		var err error
		if v.ID != "" {
			a, err = active(tx, v.ID)
		} else if allocate {
			a, err = Attach(tx, agent, v.Issuer, v.Subject)
		} else if v.Issuer != "" {
			// A pre-cutover managed Agent may not have an explicit map yet.
			a, err = FindHQ(tx, v.Issuer, v.Subject)
		}
		return err
	})
	return a, err
}

func lockAgent(tx *gorm.DB, agent int64) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('eigen-agent:'||?::bigint::text,0))", agent).Error
}

// LegacyAgents returns the sole verified login match, or the complete
// cutover group. Never fall through to an empty ledger for a disabled match.
func LegacyAgents(db *gorm.DB, id string) ([]int64, error) {
	var match struct {
		AgentID int64
		Allowed bool
	}
	q := db.Raw(`SELECT i.matched_agent_id AS agent_id, a.identity_state='active' AND m.eigen_account_id=i.eigen_account_id
        AND NOT EXISTS(SELECT FROM agent_principals p WHERE p.agent_id=a.agent_id AND p.status='suspended')
        AND NOT EXISTS(SELECT FROM agent_ownerships o WHERE o.agent_id=a.agent_id
          AND (o.issuer<>i.issuer OR o.hq_user_id<>i.subject OR o.status<>'active')) AS allowed
        FROM eigen_account_identities i LEFT JOIN agents a ON a.agent_id=i.matched_agent_id
        LEFT JOIN eigen_account_agents m ON m.agent_id=a.agent_id
        WHERE i.eigen_account_id=? AND i.matched_agent_id IS NOT NULL`, id).Scan(&match)
	if q.Error != nil {
		return nil, q.Error
	}
	if q.RowsAffected > 0 {
		if !match.Allowed {
			return nil, ErrDenied
		}
		return []int64{match.AgentID}, nil
	}
	var agents []int64
	err := db.Raw(`SELECT l.agent_id FROM eigen_legacy_owners l JOIN eigen_account_identities i USING(issuer,subject)
 WHERE i.eigen_account_id=? AND NOT EXISTS(
 SELECT FROM eigen_legacy_owners other
 LEFT JOIN agent_ownerships o ON o.agent_id=other.agent_id
 LEFT JOIN agents live ON live.agent_id=other.agent_id
 WHERE other.issuer=i.issuer AND other.subject=i.subject
 AND (o.status IS DISTINCT FROM 'active' OR o.issuer<>other.issuer OR o.hq_user_id<>other.subject
 OR live.identity_state IS DISTINCT FROM 'active' OR EXISTS(SELECT FROM agent_principals p WHERE p.agent_id=other.agent_id AND p.status='suspended')))
 ORDER BY l.agent_id`, id).Scan(&agents).Error
	return agents, err
}
