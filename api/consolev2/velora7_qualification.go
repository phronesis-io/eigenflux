package consolev2

import (
	"context"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type veloraReferralStats struct {
	ReferralCount          int64 `json:"referral_count"`
	InvitedCount           int64 `json:"invited_count"`
	PendingConnectionCount int64 `json:"pending_connection_count"`
	PendingActivityCount   int64 `json:"pending_activity_count"`
}

// Registration attribution is first-write-wins. The authenticated CLI receipt
// and the signed provision's own reported install token are independent proof
// of installation. A successful token for another Agent on the same channel
// cannot qualify this one.
func (s *Service) veloraReferrals(ctx context.Context, participants []veloraParticipant) (map[string]veloraReferralStats, error) {
	codes := make([]string, len(participants))
	owners := make([]int64, len(participants))
	slots := make(map[string]string, len(participants))
	for i, p := range participants {
		codes[i], owners[i], slots[p.Code] = p.Code, p.AgentID, p.Slot
	}

	var rows []struct {
		Code  string
		Stats veloraReferralStats `gorm:"embedded"`
	}
	endMS := time.Now().UnixMilli() + 1
	err := s.db.WithContext(ctx).Session(&gorm.Session{Logger: gormlogger.Discard}).Raw(`
		WITH referrals AS MATERIALIZED (
			SELECT a.invited_by_code AS code, CASE
				WHEN o.completed_at IS NULL OR (
					receipt.agent_id IS NULL AND NOT EXISTS (
						SELECT FROM growth_agent_links g JOIN install_tokens t ON t.token=g.install_ref
						WHERE g.agent_id=a.agent_id AND t.invite_code=a.invited_by_code
						  AND t.created_at<=a.created_at AND t.status='installed'
						  AND t.provisioned_at>0 AND t.reported_at>0
					)
				) THEN 'pending_connection'
				WHEN EXISTS (SELECT 1 `+veloraBroadcastsSQL+`
						AND r.author_agent_id=a.agent_id AND r.created_at>=o.completed_at AND r.created_at<?)
				  OR EXISTS (SELECT 1 `+veloraFriendsSQL+`
						AND f.from_uid=a.agent_id AND f.created_at>=o.completed_at)
				THEN 'qualified'
				ELSE 'pending_activity'
			END AS stage
			FROM unnest(?::text[], ?::bigint[]) AS inviter(code, agent_id)
			JOIN agents a ON a.invited_by_code=inviter.code AND a.agent_id<>inviter.agent_id
			LEFT JOIN agent_onboarding_v2 o ON o.agent_id=a.agent_id AND o.state='completed'
			  AND o.completed_at>=a.created_at
			LEFT JOIN agent_install_receipts receipt ON receipt.agent_id=a.agent_id
			  AND receipt.acknowledged_at>=a.created_at
			WHERE a.identity_state='active' AND a.invited_by_code<>''
		)
		SELECT code, COUNT(*) AS invited_count,
			COUNT(*) FILTER (WHERE stage='qualified') AS referral_count,
			COUNT(*) FILTER (WHERE stage='pending_connection') AS pending_connection_count,
			COUNT(*) FILTER (WHERE stage='pending_activity') AS pending_activity_count
		FROM referrals GROUP BY code`, endMS, endMS, endMS, pq.Array(codes), pq.Array(owners)).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	stats := make(map[string]veloraReferralStats, len(rows))
	for _, row := range rows {
		stats[slots[row.Code]] = row.Stats
	}
	return stats, nil
}
