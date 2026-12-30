package eigenaccount

import (
	"errors"

	"gorm.io/gorm"
)

// ReuseVerified is only called for a single, independently verified EF
// mailbox owner under the email lock and FOR UPDATE on its Agent row. A
// historical UUID may be an unused allocation made before email enrollment.
// The Commission check must reject a live or in-flight independent ledger.
func ReuseVerified(tx *gorm.DB, issuer, subject string, agent int64, unused func() (bool, error)) error {
	if err := lockAgent(tx, agent); err != nil {
		return err
	}
	if err := lockSubject(tx, issuer, subject); err != nil {
		return err
	}
	target, err := FindHQ(tx, issuer, subject)
	if err != nil || target.ID == "" || target.ClaimRequired {
		return err
	}
	var old string
	if err := tx.Raw("SELECT eigen_account_id FROM eigen_account_agents WHERE agent_id=?", agent).Scan(&old).Error; err != nil {
		return err
	}
	if old == target.ID {
		return nil
	}
	if old != "" {
		a, err := active(tx, old)
		if errors.Is(err, ErrDenied) || a.Shared {
			return nil
		}
		if err != nil {
			return err
		}
	}

	safe, err := unused()
	if err != nil || !safe {
		return err
	}
	if old == "" {
		return tx.Exec("INSERT INTO eigen_account_agents(agent_id,eigen_account_id) VALUES(?,?)", agent, target.ID).Error
	}
	// Invalidate unused offers and keep the old UUID as an audit record.
	retired := tx.Exec(`UPDATE eigen_accounts e SET status='closed',version=version+1
        WHERE e.eigen_account_id=? AND status='active'
        AND NOT EXISTS(SELECT FROM eigen_account_identities i WHERE i.eigen_account_id=e.eigen_account_id)
        AND NOT EXISTS(SELECT FROM eigen_account_agents a WHERE a.eigen_account_id=e.eigen_account_id AND a.agent_id<>?)
        AND NOT EXISTS(SELECT FROM eigen_account_merges m WHERE m.source_id=e.eigen_account_id AND m.state='committing')`, old, agent)
	if retired.Error != nil || retired.RowsAffected == 0 {
		return retired.Error
	}
	changed := tx.Exec("UPDATE eigen_account_agents SET eigen_account_id=? WHERE agent_id=? AND eigen_account_id=?", target.ID, agent, old)
	if changed.Error != nil {
		return changed.Error
	}
	if changed.RowsAffected != 1 {
		return ErrDenied
	}
	return nil
}
