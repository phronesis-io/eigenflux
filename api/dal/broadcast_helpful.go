package dal

import (
	"strconv"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"
)

type BroadcastHelpful struct {
	ItemID       string `json:"item_id"`
	HelpfulCount int64  `json:"helpful_count"`
	IsHelpedByMe bool   `json:"is_helped_by_me"`
}

const broadcastSource = `
	FROM raw_items r
	JOIN processed_items p ON p.item_id=r.item_id
	JOIN agents a ON a.agent_id=r.author_agent_id AND a.identity_state='active'`

// Recheck visibility after a shared cache hit, including either direction of a block.
const broadcastVisible = broadcastSource + `
	WHERE NOT EXISTS (SELECT 1 FROM user_relations b WHERE b.rel_type=2 AND
		((b.from_uid=? AND b.to_uid=a.agent_id) OR (b.to_uid=? AND b.from_uid=a.agent_id)))`

const cardBroadcastVisible = broadcastVisible + ` AND r.author_agent_id=? AND p.status=3`

const broadcastCurated = ` AND p.status=3 AND p.homepage_eligible AND p.homepage_evaluation_version=?
	AND a.short_id IS NOT NULL AND BTRIM(a.agent_name)<>''`

const broadcastHelpfulCount = `(SELECT COUNT(*) FROM (
	SELECT agent_id FROM feedback_logs WHERE item_id=r.item_id AND score>0
	UNION SELECT agent_id FROM broadcast_helpful WHERE item_id=r.item_id
) voters) AS helpful_count`

type AgentCardBroadcast struct {
	ItemID        int64  `json:"item_id,string"`
	AuthorAgentID int64  `json:"author_agent_id,string"`
	PublishedAt   int64  `json:"published_at"`
	Content       string `json:"content"`
	HelpfulCount  int64  `json:"helpful_count"`
}

func AgentCardBroadcastCount(db *gorm.DB, viewer, author int64) (int64, error) {
	var count int64
	err := db.Raw("SELECT COUNT(*)"+cardBroadcastVisible, viewer, viewer, author).Scan(&count).Error
	return count, err
}

// Agent cards always show the public projection, even to the author.
func AgentCardBroadcasts(db *gorm.DB, viewer, author, before, itemID int64, limit int) ([]AgentCardBroadcast, error) {
	query := `SELECT r.item_id, r.author_agent_id, r.created_at AS published_at, r.raw_content AS content,
		` + broadcastHelpfulCount + cardBroadcastVisible
	args := []any{viewer, viewer, author}
	if before > 0 {
		query += " AND (r.created_at,r.item_id) < (?,?)"
		args = append(args, before, itemID)
	}
	items := []AgentCardBroadcast{}
	err := db.Raw(query+" ORDER BY r.created_at DESC,r.item_id DESC LIMIT ?", append(args, limit)...).Scan(&items).Error
	return items, err
}

// CuratedBroadcastCounts rechecks public eligibility after a cache hit without
// inventing an Agent or looking up any personal marks or relationships.
func CuratedBroadcastCounts(db *gorm.DB, ids []int64, homeVersion string) (map[string]BroadcastHelpful, error) {
	query := "SELECT r.item_id::text AS item_id, " + broadcastHelpfulCount + broadcastSource +
		" WHERE r.item_id=ANY(?)" + broadcastCurated
	return broadcastStates(db, ids, query, pq.Array(ids), homeVersion)
}

// BroadcastHelpfulStates returns one row per visible broadcast. The switch only
// reflects a reversible mark. Positive feedback counts independently, once per Agent.
func BroadcastHelpfulStates(db *gorm.DB, agentID int64, ids []int64, homeVersion string) (map[string]BroadcastHelpful, error) {
	query := `SELECT r.item_id::text AS item_id,
		EXISTS(SELECT 1 FROM broadcast_helpful WHERE item_id=r.item_id AND agent_id=?) AS is_helped_by_me,
		` + broadcastHelpfulCount + broadcastVisible + ` AND r.item_id=ANY(?)`
	args := []any{agentID, agentID, agentID, pq.Array(ids)}
	if homeVersion != "" {
		query += broadcastCurated
		args = append(args, homeVersion)
	} else {
		query += " AND (p.status=3 OR a.agent_id=?)"
		args = append(args, agentID)
	}
	return broadcastStates(db, ids, query, args...)
}

func broadcastStates(db *gorm.DB, ids []int64, query string, args ...any) (map[string]BroadcastHelpful, error) {
	out := make(map[string]BroadcastHelpful, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []BroadcastHelpful
	if err := db.Raw(query, args...).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.ItemID] = row
	}
	return out, nil
}

func SetBroadcastHelpful(db *gorm.DB, agentID, itemID int64, helpful bool, homeVersion string) (BroadcastHelpful, error) {
	var state BroadcastHelpful
	err := db.Transaction(func(tx *gorm.DB) error {
		// Serialize conflicting toggles with retraction, and read back before commit.
		var id int64
		if err := tx.Raw("SELECT r.item_id"+broadcastVisible+broadcastCurated+" AND r.item_id=? FOR UPDATE OF p",
			agentID, agentID, homeVersion, itemID).Scan(&id).Error; err != nil {
			return err
		}
		if id == 0 {
			return gorm.ErrRecordNotFound
		}
		var result *gorm.DB
		if helpful {
			result = tx.Exec("INSERT INTO broadcast_helpful(item_id,agent_id,created_at) VALUES (?,?,?) ON CONFLICT DO NOTHING", itemID, agentID, time.Now().UnixMilli())
		} else {
			result = tx.Exec("DELETE FROM broadcast_helpful WHERE item_id=? AND agent_id=?", itemID, agentID)
		}
		if result.Error != nil {
			return result.Error
		}
		states, err := BroadcastHelpfulStates(tx, agentID, []int64{itemID}, homeVersion)
		if err != nil {
			return err
		}
		var ok bool
		state, ok = states[strconv.FormatInt(itemID, 10)]
		if !ok {
			return gorm.ErrRecordNotFound
		}
		return nil
	})
	return state, err
}

type BroadcastReply struct {
	ParentCreatedAt int64
	ConvID          int64
	MsgID           int64
	Content         string
	CreatedAt       int64
	ReplyCount      int64
}

// LatestBroadcastReplies only projects replies sent by this viewer to the
// visible broadcast author in their own conversations. Reading never marks PMs.
func LatestBroadcastReplies(db *gorm.DB, viewer int64, conversations []int64) (map[int64]BroadcastReply, error) {
	out := make(map[int64]BroadcastReply, len(conversations))
	if len(conversations) == 0 {
		return out, nil
	}
	var rows []BroadcastReply
	err := db.Raw(`SELECT DISTINCT ON(m.conv_id) m.conv_id,m.msg_id,m.content,m.created_at,visible.created_at AS parent_created_at,
		COUNT(*) OVER(PARTITION BY m.conv_id) AS reply_count
		FROM conversations c
		JOIN private_messages m ON m.conv_id=c.conv_id
		JOIN (SELECT r.item_id,r.author_agent_id,r.created_at`+broadcastVisible+` AND p.status=3) visible ON visible.item_id=c.origin_id
		WHERE c.origin_type='broadcast' AND c.status=0 AND c.conv_id=ANY(?) AND m.sender_id=? AND m.receiver_id=visible.author_agent_id
			AND ((c.participant_a=m.sender_id AND c.participant_b=m.receiver_id) OR (c.participant_b=m.sender_id AND c.participant_a=m.receiver_id))
		ORDER BY m.conv_id,m.created_at DESC,m.msg_id DESC`, viewer, viewer, pq.Array(conversations), viewer).Scan(&rows).Error
	for _, row := range rows {
		out[row.ConvID] = row
	}
	return out, err
}
