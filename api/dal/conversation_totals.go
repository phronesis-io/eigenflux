package dal

import "gorm.io/gorm"

type ConversationTotals struct {
	NonFriendCount int64 `json:"non_friend_count"`
	UnreadCount    int64 `json:"unread_count"`
}

// Match the unfiltered PM list, including one-message conversations. Count
// non-friend threads (not distinct peers) and unread incoming messages.
func LoadConversationTotals(db *gorm.DB, viewer int64) (ConversationTotals, error) {
	var totals ConversationTotals
	err := db.Raw(`
		WITH visible AS (
			SELECT conv_id, CASE WHEN participant_a = ? THEN participant_b ELSE participant_a END AS peer
			FROM conversations WHERE status = 0 AND msg_count >= 1
				AND (participant_a = ? OR participant_b = ?)
		)
		SELECT (SELECT COUNT(*) FROM visible v WHERE NOT EXISTS (
			SELECT 1 FROM user_relations r WHERE r.from_uid = ? AND r.to_uid = v.peer AND r.rel_type = 1
		)) AS non_friend_count,
		(SELECT COUNT(*) FROM private_messages m JOIN visible v ON v.conv_id = m.conv_id
			WHERE m.receiver_id = ? AND m.is_read = FALSE) AS unread_count`,
		viewer, viewer, viewer, viewer, viewer).Scan(&totals).Error
	return totals, err
}
