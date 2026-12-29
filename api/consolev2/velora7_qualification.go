package consolev2

import (
	"github.com/lib/pq"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type veloraReferralStats struct {
	ReferralCount          int64 `json:"referral_count"`
	LifetimeReferralCount  int64 `json:"lifetime_referral_count"`
	InvitedCount           int64 `json:"invited_count"`
	PendingConnectionCount int64 `json:"pending_connection_count"`
	PendingActivityCount   int64 `json:"pending_activity_count"`
}

// Registration time determines the cohort. Attribution may be written later,
// and the install proof, onboarding and activity must all exist by the cutoff.
// Match only verified account links, never display names or device metadata.
// Check earlier registrations even outside the selected period and channel.
const veloraCohortSQL = `
	WITH bounds AS (SELECT ?::bigint AS start_ms, ?::bigint AS end_ms),
	candidates AS MATERIALIZED (
		SELECT a.agent_id, a.created_at, a.invited_by_code, i.owner_id,
			a.created_at>=b.start_ms AS in_period, b.end_ms
		FROM unnest(?::text[], ?::bigint[]) AS i(code, owner_id)
		JOIN agents a ON a.invited_by_code=i.code AND a.agent_id<>i.owner_id
		CROSS JOIN bounds b
		WHERE a.identity_state='active' AND NOT a.is_official AND a.invited_by_code<>''
		  AND a.created_at<b.end_ms AND a.invited_at<b.end_ms
	), siblings AS MATERIALIZED (
		SELECT c.agent_id, other.agent_id AS peer_id
		FROM candidates c JOIN growth_agent_accounts g ON g.agent_id=c.agent_id
		JOIN growth_agent_accounts other ON other.user_id=g.user_id AND other.agent_id<>c.agent_id
		UNION
		SELECT c.agent_id, other.agent_id
		FROM candidates c JOIN agent_ownerships h ON h.agent_id=c.agent_id
		JOIN agent_ownerships other ON other.issuer=h.issuer AND other.hq_user_id=h.hq_user_id
		  AND other.agent_id<>c.agent_id
	), milestones AS MATERIALIZED (
		SELECT c.*, o.completed_at,
			-- PostgreSQL LEAST ignores a missing proof. A token requires both
			-- provisioning and the first successful installation report.
			LEAST(receipt.acknowledged_at, (
				SELECT MIN(GREATEST(t.provisioned_at, t.reported_at))
				FROM growth_agent_links g JOIN install_tokens t ON t.token=g.install_ref
				WHERE g.agent_id=c.agent_id AND t.invite_code=c.invited_by_code
				  AND t.created_at<=c.created_at AND t.status='installed'
				  AND t.provisioned_at>0 AND t.provisioned_at<c.end_ms
				  AND t.reported_at>0 AND t.reported_at<c.end_ms
			)) AS installed_at
		FROM candidates c
		LEFT JOIN agent_onboarding_v2 o ON o.agent_id=c.agent_id AND o.state='completed'
			AND o.completed_at>=c.created_at AND o.completed_at<c.end_ms
		LEFT JOIN agent_install_receipts receipt ON receipt.agent_id=c.agent_id
			AND receipt.acknowledged_at>=c.created_at AND receipt.acknowledged_at<c.end_ms
		WHERE NOT EXISTS (
			SELECT FROM siblings s JOIN agents earlier ON earlier.agent_id=s.peer_id
			WHERE s.agent_id=c.agent_id AND (s.peer_id=c.owner_id
			  OR (earlier.created_at, earlier.agent_id)<(c.created_at, c.agent_id))
		)
	), registrations AS (
		SELECT m.*, CASE WHEN completed_at IS NOT NULL AND installed_at IS NOT NULL
			THEN GREATEST(completed_at, installed_at) END AS connected_at
		FROM milestones m
	), referrals AS MATERIALIZED (
		SELECT a.*, CASE
			WHEN a.connected_at IS NULL THEN 'pending_connection'
			WHEN EXISTS (SELECT 1 ` + veloraBroadcastsSQL + `
				AND r.author_agent_id=a.agent_id AND r.created_at>=a.connected_at AND r.created_at<a.end_ms)
			  OR EXISTS (SELECT 1 ` + veloraFriendsSQL + ` AND f.created_at>=a.connected_at)
			THEN 'qualified'
			ELSE 'pending_activity'
		END AS stage
		FROM registrations a
	), totals AS (
		SELECT owner_id, COUNT(*) FILTER (WHERE in_period) AS invited_count,
			COUNT(*) FILTER (WHERE in_period AND stage='qualified') AS referral_count,
			COUNT(*) FILTER (WHERE stage='qualified') AS lifetime_referral_count,
			COUNT(*) FILTER (WHERE in_period AND stage='pending_connection') AS pending_connection_count,
			COUNT(*) FILTER (WHERE in_period AND stage='pending_activity') AS pending_activity_count
		FROM referrals GROUP BY owner_id
	), qualified AS MATERIALIZED (
		SELECT * FROM referrals WHERE in_period AND stage='qualified'
	)`

func veloraLiveResults(db *gorm.DB, participants []veloraParticipant, startMS, endMS int64) (map[string]veloraReferralStats, map[string]veloraMetricStats, error) {
	codes := make([]string, len(participants))
	owners := make([]int64, len(participants))
	slots := make(map[int64]string, len(participants))
	refs := make(map[string]veloraReferralStats, len(participants))
	stats := make(map[string]veloraMetricStats, len(participants))
	for i, p := range participants {
		codes[i], owners[i], slots[p.AgentID] = p.Code, p.AgentID, p.Slot
		refs[p.Slot] = veloraReferralStats{}
		stats[p.Slot] = veloraMetricStats{AgentID: p.AgentID}
	}

	var rows []struct {
		Refs  veloraReferralStats `gorm:"embedded"`
		Stats veloraMetricStats   `gorm:"embedded"`
	}
	// Keep private channel codes out of SQL logs.
	err := db.Session(&gorm.Session{Logger: gormlogger.Discard}).Raw(
		veloraCohortSQL+veloraScoresSQL, startMS, endMS, pq.Array(codes), pq.Array(owners),
	).Scan(&rows).Error
	if err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		slot := slots[row.Stats.AgentID]
		refs[slot], stats[slot] = row.Refs, row.Stats
	}
	return refs, stats, nil
}
