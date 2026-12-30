package eigenaccount

import (
	"errors"
	"time"

	"gorm.io/gorm"
)

type Merge struct {
	MergeID   string `json:"merge_id"`
	AgentID   int64  `json:"agent_id,string"`
	SourceID  string `json:"-"`
	TargetID  string `json:"target_id"`
	State     string `json:"state"`
	ExpiresAt int64  `json:"expires_at"`
}

// Offer is reached only through a recent, independent Console email challenge
// or a fresh HQ session managing this same verified Agent. Never match email.
func Offer(db *gorm.DB, agent int64, target string, managed bool, proof string) (Merge, error) {
	var out Merge
	if proof == "" {
		return out, ErrDenied
	}
	a, err := Resolve(db, agent)
	if err != nil {
		return out, err
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		var ok bool
		if err := tx.Raw(`SELECT EXISTS(SELECT FROM eigen_account_identities i JOIN eigen_accounts e USING(eigen_account_id)
 JOIN eigen_account_agents m ON m.agent_id=? AND m.eigen_account_id=?
 LEFT JOIN agent_ownerships o ON o.agent_id=m.agent_id
 WHERE i.eigen_account_id=? AND e.status='active'
 AND ((o.agent_id IS NULL AND NOT ?::boolean) OR (o.issuer=i.issuer AND o.hq_user_id=i.subject AND o.status='active')))`, agent, a.ID, target, managed).Row().Scan(&ok); err != nil {
			return err
		}
		if !ok || a.Shared && a.ID != target {
			return ErrDenied
		}
		dest, err := active(tx, target)
		if err != nil {
			return err
		}
		now := time.Now()
		return tx.Raw(`INSERT INTO eigen_account_merges(agent_id,source_id,target_id,source_version,target_version,proof_ref,managed,state,expires_at,created_at,updated_at)
 VALUES(?,?,?,?,?,?,?,'offered',?,?,?) RETURNING *`, agent, a.ID, target, a.Version, dest.Version, proof, managed, now.Add(5*time.Minute).UnixMilli(), now.UnixMilli(), now.UnixMilli()).Scan(&out).Error
	})
	return out, err
}

type Commit func(Merge) (conflict bool, err error)

// Confirm records consent before sending a recoverable idempotent command.
// A lost acknowledgement leaves the source fenced until the same ID succeeds.
func Confirm(db *gorm.DB, target, merge string, agent int64, commit Commit) (Merge, error) {
	var m Merge
	err := db.Transaction(func(tx *gorm.DB) error {
		q := tx.Raw("SELECT * FROM eigen_account_merges WHERE target_id=? AND merge_id=? AND agent_id=? FOR UPDATE", target, merge, agent).Scan(&m)
		if q.Error != nil {
			return q.Error
		}
		if q.RowsAffected == 0 || m.State == "cancelled" {
			return ErrDenied
		}
		if m.State != "offered" {
			return nil
		}
		if m.ExpiresAt <= time.Now().UnixMilli() {
			return ErrDenied
		}
		// Use the same lock ordering as network binding before rechecking ownership.
		if err := tx.Exec("SELECT agent_id FROM agents WHERE agent_id=? FOR UPDATE", agent).Error; err != nil {
			return err
		}
		if err := lockAgent(tx, agent); err != nil {
			return err
		}
		if err := tx.Exec("SELECT eigen_account_id FROM eigen_accounts WHERE eigen_account_id IN (?,?) ORDER BY eigen_account_id FOR UPDATE", m.SourceID, target).Error; err != nil {
			return err
		}
		var valid bool
		if err := tx.Raw(`SELECT EXISTS(SELECT FROM eigen_account_agents a
 JOIN agents live USING(agent_id) JOIN eigen_account_identities i ON i.eigen_account_id=?
 JOIN eigen_account_merges proposal ON proposal.merge_id=?
 JOIN eigen_accounts src ON src.eigen_account_id=a.eigen_account_id AND src.version=proposal.source_version AND src.status='active'
 JOIN eigen_accounts t ON t.eigen_account_id=i.eigen_account_id
 LEFT JOIN agent_ownerships o ON o.agent_id=a.agent_id
 WHERE a.agent_id=? AND a.eigen_account_id=? AND t.status='active' AND t.version=proposal.target_version AND live.identity_state='active'
 AND NOT EXISTS(SELECT FROM agent_principals p WHERE p.agent_id=a.agent_id AND p.status='suspended')
 AND (o.agent_id IS NULL OR (o.issuer=i.issuer AND o.hq_user_id=i.subject AND o.status='active')))`, target, merge, agent, m.SourceID).Row().Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return ErrDenied
		}
		if m.SourceID != target {
			q = tx.Exec(`UPDATE eigen_accounts e SET status='merging',version=version+1 WHERE eigen_account_id=? AND status='active'
 AND NOT EXISTS(SELECT FROM eigen_account_identities i WHERE i.eigen_account_id=e.eigen_account_id)
 AND NOT EXISTS(SELECT FROM eigen_account_agents a WHERE a.eigen_account_id=e.eigen_account_id AND agent_id<>?)`, m.SourceID, agent)
			if q.Error != nil {
				return q.Error
			}
			if q.RowsAffected != 1 {
				return ErrDenied
			}
		}
		m.State = "committing"
		return tx.Exec("UPDATE eigen_account_merges SET state='committing',updated_at=? WHERE merge_id=?", time.Now().UnixMilli(), merge).Error
	})
	if err != nil || m.State == "committed" {
		return m, err
	}
	err = db.Transaction(func(tx *gorm.DB) error {
		var state string
		if err := tx.Raw("SELECT state FROM eigen_account_merges WHERE merge_id=? FOR UPDATE", merge).Row().Scan(&state); err != nil {
			return err
		}
		if state != "committing" {
			m.State = state
			return nil
		}
		// Serialize the interactive retry and recovery worker on this merge,
		// never the user's balance row. The remote request has a hard timeout.
		conflict, err := commit(m)
		if err != nil {
			return err
		}
		m.State = "committed"
		if conflict {
			m.State = "cancelled"
		}
		if m.SourceID != target {
			if conflict {
				if err := tx.Exec("UPDATE eigen_accounts SET status='active',version=version+1 WHERE eigen_account_id=? AND status='merging'", m.SourceID).Error; err != nil {
					return err
				}
			} else {
				q := tx.Exec("UPDATE eigen_account_agents SET eigen_account_id=? WHERE agent_id=? AND eigen_account_id=?", target, agent, m.SourceID)
				if q.Error != nil {
					return q.Error
				}
				if q.RowsAffected != 1 {
					return errors.New("merge binding changed")
				}
				if err := tx.Exec("UPDATE eigen_accounts SET status='merged',merged_into=?,version=version+1 WHERE eigen_account_id=?", target, m.SourceID).Error; err != nil {
					return err
				}
			}
		}
		if !conflict {
			if err := tx.Exec("UPDATE eigen_account_identities SET claim_required=false WHERE eigen_account_id=? AND claim_required", target).Error; err != nil {
				return err
			}
			if err := tx.Exec("UPDATE eigen_accounts SET version=version+1 WHERE eigen_account_id=?", target).Error; err != nil {
				return err
			}
		}
		return tx.Exec("UPDATE eigen_account_merges SET state=?,updated_at=? WHERE merge_id=?", m.State, time.Now().UnixMilli(), merge).Error
	})
	if err == nil && m.State == "cancelled" {
		err = ErrDenied
	}
	return m, err
}
