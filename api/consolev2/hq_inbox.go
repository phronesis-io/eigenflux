package consolev2

import (
	"context"
	"github.com/cloudwego/hertz/pkg/app"
	"strconv"

	"eigenflux_server/pkg/inboxowner"
	"gorm.io/gorm"
)

func inboxMutation(action string) bool {
	switch action {
	case "inbox_takeover", "inbox_transfer", "inbox_release", "inbox_cancel", "inbox_receipt":
		return true
	}
	return false
}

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
		Session, Claim            string
		Live                      bool
	}
	q := tx.Raw(`SELECT p.principal_id AS principal, COALESCE(o.consumer_principal_id,0) AS owner, o.consumer_version AS version, p.hq_session_id AS session, COALESCE(o.consumer_request_id::text,'') AS claim,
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
	if r.Action == "inbox_receipt" {
		if len(r.ProcessedIDs) == 0 || len(r.ProcessedIDs) > 100 || row.Version < *r.ConsumerVersion {
			return errConflict
		}
		if row.Version == *r.ConsumerVersion {
			if row.Owner != row.Principal {
				return errConflict
			}
			ids := make([]int64, len(r.ProcessedIDs))
			for i, raw := range r.ProcessedIDs {
				id, err := strconv.ParseInt(raw, 10, 64)
				if err != nil || id <= 0 {
					return errConflict
				}
				ids[i] = id
			}
			if err := tx.Exec("UPDATE private_messages SET hq_processed_at=? WHERE receiver_id=? AND msg_id IN ? AND hq_processed_at IS NULL", now, target.ID, ids).Error; err != nil {
				return err
			}
		}
		out["state"] = "recorded"
		return nil
	}
	if r.Action == "inbox_release" || r.Action == "inbox_cancel" {
		// Never revoke a newer session, even if the physical device reused its key.
		if row.Version < *r.ConsumerVersion {
			return errConflict
		}
		// An interrupted claim may already have committed the next version.
		// If it has not, revoking this device fences its late claim.
		if row.Version == *r.ConsumerVersion || (r.Action == "inbox_cancel" && row.Version-1 == *r.ConsumerVersion && row.Owner == row.Principal && row.Claim == r.RequestID) {
			if row.Owner == row.Principal {
				if err := tx.Exec("UPDATE agent_ownerships SET consumer_principal_id=NULL,consumer_request_id=NULL,consumer_version=consumer_version+1,updated_at=? WHERE agent_id=?", now, target.ID).Error; err != nil {
					return err
				}
				out["consumer_version"] = row.Version + 1
			}
			// Re-authentication may use a different session. Revoke the exact
			// device verified above, including its original dashboard grants.
			r.Session = row.Session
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
		if row.Owner != 0 {
			if err := revokeHQDevice(tx, row.Owner, now); err != nil {
				return err
			}
		}
		if err := tx.Exec("UPDATE agent_ownerships SET consumer_principal_id=?,consumer_request_id=?,consumer_version=consumer_version+1,updated_at=? WHERE agent_id=?", row.Principal, r.RequestID, now, target.ID).Error; err != nil {
			return err
		}
		out["consumer_version"] = row.Version + 1
	}
	out["state"] = "receiving"
	return nil
}

// An ordinary Agent credential has no HQ session and keeps its existing scopes.
func displacedDevice(tx *gorm.DB, principal int64) (bool, error) {
	var displaced bool
	err := tx.Raw(`SELECT EXISTS(SELECT FROM agent_principals p JOIN agent_ownerships o USING(agent_id)
 WHERE p.principal_id=? AND p.hq_session_id IS NOT NULL AND o.consumer_principal_id IS NOT NULL
 AND o.consumer_principal_id<>p.principal_id)`, principal).Scan(&displaced).Error
	return displaced, err
}

// The version-fenced handoff snapshot never calls FetchPM or changes human unread state.
func (s *Service) hqUnread(ctx context.Context, c *app.RequestContext) {
	agent, _ := agentID(c)
	cursor := int64(0)
	if raw := c.Query("cursor"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id < 0 {
			fail(c, 400, "INVALID_CURSOR", "Invalid message cursor", nil)
			return
		}
		cursor = id
	}
	type message struct {
		ID      string `json:"msg_id"`
		Thread  string `json:"conv_id"`
		Sender  string `json:"sender_id"`
		Name    string `json:"sender_name"`
		Content string `json:"content"`
		Created int64  `json:"created_at"`
	}
	rows := []message{}
	if err := s.db.WithContext(ctx).Raw(`SELECT msg_id::text AS id,conv_id::text AS thread,sender_id::text AS sender,
 sender_name AS name,left(content,500) AS content,created_at AS created
 FROM private_messages WHERE receiver_id=? AND NOT is_read AND sender_id<>receiver_id
 AND hq_processed_at IS NULL AND msg_id>? ORDER BY msg_id LIMIT 51`, agent, cursor).Scan(&rows).Error; err != nil {
		fail(c, 503, "INBOX_UNAVAILABLE", "Cannot read inbox", nil)
		return
	}
	var next string
	if len(rows) > 50 {
		rows = rows[:50]
		next = rows[49].ID
	}
	reply(c, 200, map[string]any{"messages": rows, "next_cursor": next})
}
