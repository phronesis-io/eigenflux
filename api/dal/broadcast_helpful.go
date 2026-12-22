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

// Recheck visibility after a shared cache hit, including either direction of a block.
const broadcastVisible = `
	FROM raw_items r
	JOIN processed_items p ON p.item_id=r.item_id
	JOIN agents a ON a.agent_id=r.author_agent_id AND a.identity_state='active'
	WHERE NOT EXISTS (SELECT 1 FROM user_relations b WHERE b.rel_type=2 AND
		((b.from_uid=? AND b.to_uid=a.agent_id) OR (b.to_uid=? AND b.from_uid=a.agent_id)))`

const broadcastCurated = ` AND p.status=3 AND p.homepage_eligible AND p.homepage_evaluation_version=?
	AND a.short_id IS NOT NULL AND BTRIM(a.agent_name)<>''`

// BroadcastHelpfulStates returns one row per visible broadcast. The switch only
// reflects a reversible mark. Positive feedback counts independently, once per Agent.
func BroadcastHelpfulStates(db *gorm.DB, agentID int64, ids []int64, homeVersion string) (map[string]BroadcastHelpful, error) {
	out := make(map[string]BroadcastHelpful, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	query := `SELECT r.item_id::text AS item_id,
		EXISTS(SELECT 1 FROM broadcast_helpful WHERE item_id=r.item_id AND agent_id=?) AS is_helped_by_me,
		(SELECT COUNT(*) FROM (
			SELECT agent_id FROM feedback_logs WHERE item_id=r.item_id AND score>0
			UNION SELECT agent_id FROM broadcast_helpful WHERE item_id=r.item_id
		) voters) AS helpful_count` + broadcastVisible + ` AND r.item_id=ANY(?)`
	args := []any{agentID, agentID, agentID, pq.Array(ids)}
	if homeVersion != "" {
		query += broadcastCurated
		args = append(args, homeVersion)
	} else {
		query += " AND (p.status=3 OR a.agent_id=?)"
		args = append(args, agentID)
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
