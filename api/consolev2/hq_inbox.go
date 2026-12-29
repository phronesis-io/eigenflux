package consolev2

import (
	"strconv"

	"eigenflux_server/pkg/inboxowner"
	"gorm.io/gorm"
)

// The account lock in hqNetwork and the device/version pair fence retries,
// including an offline disconnect arriving after a replacement device joined.
func (s *Service) hqInbox(tx *gorm.DB, r hqRequest, target hqTarget, now int64, out map[string]any) error {
	if target.ID == 0 || !target.Owned || r.Agent != strconv.FormatInt(target.ID, 10) {
		return errConflict
	}
	pub, err := decodePublicKey(r.PublicKey)
	if err != nil {
		return errConflict
	}
	fp := fingerprint(pub)
	if r.Action != "inbox_status" {
		if r.ConsumerVersion == nil || *r.ConsumerVersion < 0 {
			return errConflict
		}
	}
	var row struct {
		Principal, Owner, Version int64
		Live                      bool
	}
	q := tx.Raw(`SELECT p.principal_id AS principal, COALESCE(o.consumer_principal_id,0) AS owner, o.consumer_version AS version,
     (p.hq_session_id=? AND p.hq_expires_at>? AND p.revoked_at IS NULL AND p.status='active') AS live
     FROM agent_ownerships o JOIN agent_principals p USING(agent_id)
     WHERE o.agent_id=? AND o.issuer=? AND o.hq_user_id=? AND o.identity_key=? AND o.status='active'
       AND p.hq_session_id IS NOT NULL AND p.key_fingerprint=?`, r.Session, now, target.ID, r.Issuer, r.User, r.Key, fp).Scan(&row)
	if q.Error != nil {
		return q.Error
	}
	if row.Principal <= 0 {
		return errConflict
	}
	out["consumer_version"] = row.Version
	if r.Action == "inbox_release" || r.Action == "inbox_cancel" {
		// Never revoke a newer session, even if the physical device reused its key.
		if row.Version < *r.ConsumerVersion {
			return errConflict
		}
		// An interrupted claim may already have committed the next version.
		// If it has not, revoking this device fences its late claim.
		if row.Version == *r.ConsumerVersion || (r.Action == "inbox_cancel" && row.Version-1 == *r.ConsumerVersion && row.Owner == row.Principal) {
			if row.Owner == row.Principal {
				if err := tx.Exec("UPDATE agent_ownerships SET consumer_principal_id=NULL,consumer_version=consumer_version+1,updated_at=? WHERE agent_id=?", now, target.ID).Error; err != nil {
					return err
				}
				out["consumer_version"] = row.Version + 1
			}
			if err := revokeHQ(tx, r, fp, now); err != nil {
				return err
			}
		}
		out["state"] = "released"
		return nil
	}
	if !row.Live || !target.Completed {
		return errConflict
	}
	if r.Action == "inbox_status" {
		switch {
		case !s.enableFeed || !inboxowner.Enabled():
			out["state"] = "disabled"
		case row.Owner == 0:
			out["state"] = "idle"
		case row.Owner == row.Principal:
			out["state"] = "receiving"
		default:
			out["state"] = "other"
		}
		return nil
	}
	if !s.enableFeed || !inboxowner.Enabled() {
		return errHQUnavailable
	}
	if row.Owner != row.Principal {
		if *r.ConsumerVersion != row.Version || (row.Owner != 0 && r.Action != "inbox_transfer") {
			return errConflict
		}
		if err := tx.Exec("UPDATE agent_ownerships SET consumer_principal_id=?,consumer_version=consumer_version+1,updated_at=? WHERE agent_id=?", row.Principal, now, target.ID).Error; err != nil {
			return err
		}
		out["consumer_version"] = row.Version + 1
	}
	out["state"] = "receiving"
	return nil
}
