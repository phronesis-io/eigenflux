package consolev2

import (
	"context"
	"strconv"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"
)

// Both the leaderboard and referral qualification use the same definitions.
// PM writes a directed row in each direction and removes both on unfriend.
// The automatically added official contact is not a referral action.
const veloraFriendsSQL = `
	FROM user_relations f
	JOIN agents peer ON peer.agent_id=f.to_uid AND peer.identity_state='active' AND NOT peer.is_official
	WHERE f.rel_type=1 AND f.from_uid<>f.to_uid AND f.created_at<?
	  AND NOT EXISTS (
		SELECT 1 FROM user_relations b WHERE b.rel_type=2 AND b.created_at<?
		  AND ((b.from_uid=f.from_uid AND b.to_uid=f.to_uid)
		    OR (b.from_uid=f.to_uid AND b.to_uid=f.from_uid)))`

const veloraBroadcastsSQL = `
	FROM raw_items r JOIN processed_items p ON p.item_id=r.item_id
	WHERE p.status=3`

type veloraMetricStats struct {
	AgentID          int64  `json:"agent_id,string"`
	FriendCount      int64  `json:"friend_count"`
	HelpfulCount     int64  `json:"helpful_count"`
	ItemID           string `json:"item_id"`
	BroadcastSummary string `json:"-"`
}

// Restrict both indexed feedback lookups to the participant's eligible items.
// UNION implements the Agent Card's one-vote rule across marks and ratings.
// The earliest publication breaks a tie between two posts by the same author.
func veloraLiveMetrics(db *gorm.DB, participants []veloraParticipant, startMS, endMS int64) (map[string]veloraMetricStats, error) {
	slots := make(map[int64]string)
	var ids []int64
	for _, p := range participants {
		if p.AgentID != 0 {
			slots[p.AgentID] = p.Slot
			ids = append(ids, p.AgentID)
		}
	}
	var rows []veloraMetricStats
	err := db.Raw(`
		SELECT a.agent_id, (SELECT COUNT(DISTINCT f.to_uid) `+veloraFriendsSQL+`
		  AND f.from_uid=a.agent_id) AS friend_count,
		  COALESCE(best.item_id::text,'') AS item_id, COALESCE(best.helpful_count,0) AS helpful_count
		FROM agents a
		LEFT JOIN LATERAL (
			SELECT r.item_id, (SELECT COUNT(*) FROM (
				SELECT agent_id FROM feedback_logs
				WHERE item_id=r.item_id AND score>0
				  AND COALESCE(NULLIF(accepted_at,0),feedback_at)>=r.created_at
				  AND COALESCE(NULLIF(accepted_at,0),feedback_at)<?
				UNION
				SELECT agent_id FROM broadcast_helpful
				WHERE item_id=r.item_id AND created_at>=r.created_at AND created_at<?
			) voters WHERE voters.agent_id<>a.agent_id) AS helpful_count
			`+veloraBroadcastsSQL+`
			  AND r.author_agent_id=a.agent_id AND r.created_at>=? AND r.created_at<?
			ORDER BY helpful_count DESC, r.created_at, r.item_id LIMIT 1
		) best ON TRUE
		WHERE a.agent_id=ANY(?) AND a.identity_state='active'`,
		endMS, endMS, endMS, endMS, startMS, endMS, pq.Array(ids)).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	stats := make(map[string]veloraMetricStats, len(rows))
	for _, row := range rows {
		stats[slots[row.AgentID]] = row
	}
	return stats, nil
}

func (s *Service) veloraMetrics(ctx context.Context, participants []veloraParticipant, viewerID, startMS, endMS int64) (map[string]veloraMetricStats, error) {
	db := s.db.WithContext(ctx)
	now := time.Now().UnixMilli()
	var stats map[string]veloraMetricStats
	var err error
	if now >= endMS {
		stats, err = readVeloraSnapshot(s.veloraRosterPath, participants, startMS, endMS)
	} else {
		stats, err = veloraLiveMetrics(db, participants, startMS, now+1)
	}
	if err != nil {
		return nil, err
	}

	// A frozen score must never restore the content or identifier of a
	// retracted post, a retired account, or an author blocked in either direction.
	var ids []int64
	for _, row := range stats {
		if row.ItemID != "" {
			id, err := strconv.ParseInt(row.ItemID, 10, 64)
			if err != nil || id <= 0 {
				return nil, errVeloraSnapshotUnavailable
			}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return stats, nil
	}
	var visible []veloraMetricStats
	if err := db.Raw(`
		SELECT r.author_agent_id AS agent_id, r.item_id::text AS item_id,
		       LEFT(COALESCE(NULLIF(BTRIM(p.summary),''),r.raw_content),100) AS broadcast_summary
		`+veloraBroadcastsSQL+`
		  AND r.item_id=ANY(?) AND EXISTS (
			SELECT 1 FROM agents a WHERE a.agent_id=r.author_agent_id AND a.identity_state='active')
		  AND NOT EXISTS (
			SELECT 1 FROM user_relations b WHERE b.rel_type=2
			  AND ((b.from_uid=r.author_agent_id AND b.to_uid=?) OR (b.to_uid=r.author_agent_id AND b.from_uid=?)))`,
		pq.Array(ids), viewerID, viewerID).Scan(&visible).Error; err != nil {
		return nil, err
	}
	byAuthor := make(map[int64]veloraMetricStats, len(visible))
	for _, row := range visible {
		byAuthor[row.AgentID] = row
	}
	for slot, row := range stats {
		post := byAuthor[row.AgentID]
		if row.ItemID == post.ItemID {
			row.BroadcastSummary = post.BroadcastSummary
		} else {
			row.ItemID = ""
		}
		stats[slot] = row
	}
	return stats, nil
}
