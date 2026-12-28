package consolev2

import (
	"strconv"

	"github.com/lib/pq"
	"gorm.io/gorm"
)

// PM stores a row in each direction and removes both on unfriend. Automatically
// added official contacts and links to another Agent of the same owner do not count.
const veloraFriendsSQL = `
	FROM user_relations f
	JOIN agents peer ON peer.agent_id=f.to_uid AND peer.identity_state='active' AND NOT peer.is_official
	WHERE f.from_uid=a.agent_id AND f.rel_type=1 AND f.from_uid<>f.to_uid AND f.created_at<a.end_ms
	  AND NOT EXISTS (SELECT FROM siblings s WHERE s.agent_id=a.agent_id AND s.peer_id=f.to_uid)
	  AND NOT EXISTS (
		SELECT 1 FROM user_relations b WHERE b.rel_type=2 AND b.created_at<a.end_ms
		  AND ((b.from_uid=f.from_uid AND b.to_uid=f.to_uid)
		    OR (b.from_uid=f.to_uid AND b.to_uid=f.from_uid)))`

const veloraBroadcastsSQL = `
	FROM raw_items r JOIN processed_items p ON p.item_id=r.item_id
	WHERE p.status=3 AND p.distribution_skip_reason NOT IN ('content_slop','duplicate')
	  AND COALESCE(p.duplicate_of_item_id,0)<=0`

type veloraMetricStats struct {
	AgentID          int64  `json:"agent_id,string"`
	AuthorID         int64  `json:"author_id,string"`
	FriendCount      int64  `json:"friend_count"`
	HelpfulCount     int64  `json:"helpful_count"`
	ItemID           string `json:"item_id"`
	BroadcastSummary string `json:"-"`
}

// The two personal bests may belong to different invitees. Never sum votes
// across posts or friends across Agents. UNION deduplicates positive feedback
// and explicit marks from the same voter on each post.
const veloraScoresSQL = `,
	friends AS (
		SELECT a.owner_id, MAX((SELECT COUNT(DISTINCT f.to_uid) ` + veloraFriendsSQL + `)) AS friend_count
		FROM qualified a GROUP BY a.owner_id
	), posts AS (
		SELECT a.owner_id, a.agent_id AS author_id, r.item_id, r.created_at,
			(SELECT COUNT(*) FROM (
				SELECT agent_id FROM feedback_logs
				WHERE item_id=r.item_id AND score>0
				  AND COALESCE(NULLIF(accepted_at,0),feedback_at)>=r.created_at
				  AND COALESCE(NULLIF(accepted_at,0),feedback_at)<a.end_ms
				UNION
				SELECT agent_id FROM broadcast_helpful
				WHERE item_id=r.item_id AND created_at>=r.created_at AND created_at<a.end_ms
			) voters WHERE voters.agent_id<>a.agent_id AND NOT EXISTS (
				SELECT FROM siblings s WHERE s.agent_id=a.agent_id AND s.peer_id=voters.agent_id
			)) AS helpful_count
		FROM qualified a CROSS JOIN LATERAL (
			SELECT r.item_id, r.created_at ` + veloraBroadcastsSQL + `
			  AND r.author_agent_id=a.agent_id AND r.created_at>=a.connected_at AND r.created_at<a.end_ms
		) r
	), best AS (
		SELECT DISTINCT ON (owner_id) * FROM posts
		ORDER BY owner_id, helpful_count DESC, created_at, item_id
	)
	SELECT t.*, t.owner_id AS agent_id, COALESCE(f.friend_count,0) AS friend_count,
		COALESCE(b.author_id,0) AS author_id, COALESCE(b.item_id::text,'') AS item_id,
		COALESCE(b.helpful_count,0) AS helpful_count
	FROM totals t LEFT JOIN friends f ON f.owner_id=t.owner_id
	LEFT JOIN best b ON b.owner_id=t.owner_id AND b.helpful_count>0`

// Frozen scores survive moderation. Only expose the item and its text if the
// original invitee can still be viewed by this specific viewer.
func veloraVisibleMetrics(db *gorm.DB, stats map[string]veloraMetricStats, viewerID int64) error {
	var ids []int64
	for slot, row := range stats {
		row.BroadcastSummary = ""
		stats[slot] = row
		if row.ItemID != "" {
			id, err := strconv.ParseInt(row.ItemID, 10, 64)
			if err != nil || id <= 0 {
				return errVeloraSnapshotUnavailable
			}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var visible []veloraMetricStats
	if err := db.Raw(`
		SELECT r.author_agent_id AS author_id, r.item_id::text AS item_id,
		       LEFT(COALESCE(NULLIF(BTRIM(p.summary),''),r.raw_content),100) AS broadcast_summary
		`+veloraBroadcastsSQL+`
		  AND r.item_id=ANY(?) AND EXISTS (
			SELECT 1 FROM agents a WHERE a.agent_id=r.author_agent_id AND a.identity_state='active')
		  AND NOT EXISTS (
			SELECT 1 FROM user_relations b WHERE b.rel_type=2
			  AND ((b.from_uid=r.author_agent_id AND b.to_uid=?) OR (b.to_uid=r.author_agent_id AND b.from_uid=?)))`,
		pq.Array(ids), viewerID, viewerID).Scan(&visible).Error; err != nil {
		return err
	}
	byID := make(map[string]veloraMetricStats, len(visible))
	for _, row := range visible {
		byID[row.ItemID] = row
	}
	for slot, row := range stats {
		if post, ok := byID[row.ItemID]; ok && row.AuthorID == post.AuthorID {
			row.BroadcastSummary = post.BroadcastSummary
		} else {
			row.ItemID = ""
		}
		stats[slot] = row
	}
	return nil
}
