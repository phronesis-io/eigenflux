package eigenaccount

import "gorm.io/gorm"

// BindVerified runs only after the caller has locked and verified the single
// email owner. Preserve the standalone account ID. Never combine two ledgers.
func BindVerified(tx *gorm.DB, issuer, subject string, agent int64) (Account, error) {
	if current, err := FindHQ(tx, issuer, subject); err != nil || current.ID != "" && !current.ClaimRequired {
		return current, err
	}
	// Use the same agent -> subject order as Attach on the network path.
	source, err := Attach(tx, agent, "", "")
	if err != nil {
		return Account{}, err
	}
	if err = lockSubject(tx, issuer, subject); err != nil {
		return Account{}, err
	}
	target, err := FindHQ(tx, issuer, subject)
	if err != nil || target.ID != "" && !target.ClaimRequired {
		return target, err
	}
	if source.Shared && source.ID != target.ID {
		return ReserveHQ(tx, issuer, subject, true)
	}
	if target.ID == "" {
		if err = tx.Exec(`INSERT INTO eigen_account_identities(issuer,subject,eigen_account_id,matched_agent_id)
            VALUES(?,?,?,?)`, issuer, subject, source.ID, agent).Error; err != nil {
			return Account{}, err
		}
	} else {
		// A later login may supply a fresh proof after discovery. Replace
		// only an unused claim reservation and invalidate its stale offers.
		if err = tx.Exec("SELECT eigen_account_id FROM eigen_accounts WHERE eigen_account_id=? FOR UPDATE", target.ID).Error; err != nil {
			return Account{}, err
		}
		var busy bool
		if err = tx.Raw(`SELECT EXISTS(SELECT FROM eigen_account_merges WHERE target_id=? AND state IN ('committing','committed'))
          OR EXISTS(SELECT FROM eigen_account_agents WHERE eigen_account_id=? AND eigen_account_id<>?)`,
			target.ID, target.ID, source.ID).Row().Scan(&busy); err != nil {
			return Account{}, err
		}
		if busy {
			return active(tx, target.ID)
		}
		q := tx.Exec(`UPDATE eigen_account_identities SET claim_required=false, matched_agent_id=?,eigen_account_id=?
            WHERE eigen_account_id=? AND claim_required`, agent, source.ID, target.ID)
		if q.Error != nil {
			return Account{}, q.Error
		}
		if q.RowsAffected != 1 {
			return Account{}, ErrDenied
		}
		if target.ID != source.ID {
			if err = tx.Exec("UPDATE eigen_accounts SET status='closed',version=version+1 WHERE eigen_account_id=?", target.ID).Error; err != nil {
				return Account{}, err
			}
		}
	}
	if err = tx.Exec("UPDATE eigen_accounts SET version=version+1 WHERE eigen_account_id=?", source.ID).Error; err != nil {
		return Account{}, err
	}
	return active(tx, source.ID)
}
