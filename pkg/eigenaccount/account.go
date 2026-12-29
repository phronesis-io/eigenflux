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
	ID      string `json:"eigen_account_id"`
	Version int64  `json:"version"`
	Shared  bool   `json:"shared"`
}

func create(tx *gorm.DB) (string, error) {
	var id string
	err := tx.Raw("INSERT INTO eigen_accounts(created_at) VALUES(?) RETURNING eigen_account_id", time.Now().UnixMilli()).Row().Scan(&id)
	return id, err
}

func active(tx *gorm.DB, id string) (Account, error) {
	var a Account
	q := tx.Raw(`SELECT eigen_account_id AS id,version,EXISTS(SELECT FROM eigen_account_identities i WHERE i.eigen_account_id=e.eigen_account_id) AS shared
 FROM eigen_accounts e WHERE eigen_account_id=? AND status='active'`, id).Scan(&a)
	if q.Error != nil {
		return a, q.Error
	}
	if a.ID == "" {
		return a, ErrDenied
	}
	return a, nil
}

// EnsureHQ must be called within a transaction, with a server-authenticated subject.
func EnsureHQ(tx *gorm.DB, issuer, subject string) (Account, error) {
	if u, err := uuid.Parse(subject); issuer == "" || err != nil || u == uuid.Nil || u.String() != subject {
		return Account{}, ErrDenied
	}
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?,0))", "eigen:"+issuer+":"+subject).Error; err != nil {
		return Account{}, err
	}
	var id string
	q := tx.Raw("SELECT eigen_account_id FROM eigen_account_identities WHERE issuer=? AND subject=?", issuer, subject).Scan(&id)
	if q.Error != nil {
		return Account{}, q.Error
	}
	if id == "" {
		var err error
		if id, err = create(tx); err != nil {
			return Account{}, err
		}
		if err = tx.Exec("INSERT INTO eigen_account_identities VALUES(?,?,?)", issuer, subject, id).Error; err != nil {
			return Account{}, err
		}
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
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('eigen-agent:'||?::bigint::text,0))", agent).Error; err != nil {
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
	var a Account
	err := db.Transaction(func(tx *gorm.DB) error {
		var v struct {
			ID, Issuer, Subject string
			Allowed             bool
		}
		q := tx.Raw(`SELECT m.eigen_account_id AS id,o.issuer,o.hq_user_id AS subject,
  a.identity_state='active' AND (o.agent_id IS NULL OR (o.status='active' AND root.status='active' AND ma.identity_state='active'))
  AND NOT EXISTS(SELECT FROM agent_principals p WHERE p.agent_id IN (a.agent_id,root.agent_id) AND p.status='suspended') AS allowed
  FROM agents a LEFT JOIN eigen_account_agents m USING(agent_id) LEFT JOIN agent_ownerships o USING(agent_id)
  LEFT JOIN agent_ownerships root ON root.issuer=o.issuer AND root.hq_user_id=o.hq_user_id AND root.identity_key='main'
  LEFT JOIN agents ma ON ma.agent_id=root.agent_id WHERE a.agent_id=?`, agent).Scan(&v)
		if q.Error != nil {
			return q.Error
		}
		if !v.Allowed {
			return ErrDenied
		}
		var err error
		if v.ID != "" {
			a, err = active(tx, v.ID)
		} else {
			a, err = Attach(tx, agent, v.Issuer, v.Subject)
		}
		return err
	})
	return a, err
}
