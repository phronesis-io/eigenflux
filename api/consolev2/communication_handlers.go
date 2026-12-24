package consolev2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/lib/pq"

	consoledal "eigenflux_server/api/dal"
	"eigenflux_server/pkg/agentidentity"
	pmdal "eigenflux_server/rpc/pm/dal"
	profiledal "eigenflux_server/rpc/profile/dal"
)

const (
	communicationDefaultLimit  = 20
	communicationMaxLimit      = 50
	communicationMaxReplySize  = 256 << 10
	communicationSearchTimeout = 3 * time.Second
)

type communicationCardSummary struct {
	AgentDescription string   `json:"agent_description"`
	HumanDescription string   `json:"human_description"`
	WorkingLanguages []string `json:"working_languages"`
	Seeking          []string `json:"seeking"`
	Offering         []string `json:"offering"`
	Truncated        bool     `json:"truncated"`
}

type communicationAgentContext struct {
	CountryCode       string                   `json:"country_code,omitempty"`
	IdentityAssertion identityAssertion        `json:"identity_assertion"`
	CardSummary       communicationCardSummary `json:"card_summary"`
	PublicCardVersion int64                    `json:"public_card_version"`
	CardGeneratedAt   int64                    `json:"card_generated_at,omitempty"`
	ViewerRelation    string                   `json:"viewer_relation"`
	ProfileStatus     string                   `json:"profile_status"`
}

type communicationMessage struct {
	MsgID            int64  `gorm:"column:msg_id" json:"msg_id,string"`
	ConvID           int64  `gorm:"column:conv_id" json:"conv_id,string"`
	SenderID         int64  `gorm:"column:sender_id" json:"sender_agent_id,string"`
	ReceiverID       int64  `gorm:"column:receiver_id" json:"receiver_agent_id,string"`
	Content          string `gorm:"column:content" json:"content"`
	ContentTruncated bool   `gorm:"-" json:"content_truncated,omitempty"`
	IsRead           bool   `gorm:"column:is_read" json:"is_read"`
	CreatedAt        int64  `gorm:"column:created_at" json:"created_at"`
}

type communicationConversation struct {
	ConvID           int64                 `gorm:"column:conv_id" json:"conv_id,string"`
	ParticipantA     int64                 `gorm:"column:participant_a" json:"-"`
	ParticipantB     int64                 `gorm:"column:participant_b" json:"-"`
	OriginType       string                `gorm:"column:origin_type" json:"origin_type"`
	OriginID         int64                 `gorm:"column:origin_id" json:"origin_id,string,omitempty"`
	MsgCount         int64                 `gorm:"column:msg_count" json:"msg_count"`
	UpdatedAt        int64                 `gorm:"column:updated_at" json:"updated_at"`
	TopicStatusValue int16                 `gorm:"column:topic_status_value" json:"-"`
	TopicStatus      string                `gorm:"column:topic_status" json:"topic_status"`
	PeerAgentID      int64                 `json:"peer_agent_id,string"`
	UnreadCount      int64                 `json:"unread_count"`
	Category         string                `gorm:"-" json:"category"`
	LastMessage      *communicationMessage `gorm:"-" json:"last_message,omitempty"`
}

type conversationCursor struct {
	UpdatedAt   int64 `json:"u"`
	ConvID      int64 `json:"c"`
	TopicStatus int16 `json:"t"`
}

type communicationSearchCursor struct {
	Rank      int   `json:"r"`
	MatchedAt int64 `json:"m"`
	ConvID    int64 `json:"c"`
}

// CommunicationSearchConversation makes the embedded fields visible to GORM.
type CommunicationSearchConversation = communicationConversation

type communicationSearchResult struct {
	CommunicationSearchConversation
	MatchedBy      string `gorm:"column:matched_by" json:"matched_by"`
	Remark         string `gorm:"column:remark" json:"remark,omitempty"`
	MatchedMsgID   int64  `gorm:"column:matched_message_id" json:"matched_message_id,string"`
	MatchedSender  int64  `gorm:"column:matched_sender_id" json:"matched_sender_id,string"`
	MatchedPreview string `gorm:"column:matched_message_preview" json:"matched_message_preview"`
	MatchedAt      int64  `gorm:"column:matched_at" json:"matched_at"`
	MatchCount     int64  `gorm:"column:match_count" json:"match_count"`
	MatchRank      int    `gorm:"column:match_rank" json:"-"`
}

func parseCommunicationLimit(c *app.RequestContext) (int, error) {
	return parseListLimit(c, communicationDefaultLimit, communicationMaxLimit)
}

func parseListLimit(c *app.RequestContext, fallback, maximum int) (int, error) {
	raw := c.Query("limit")
	if raw == "" {
		return fallback, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > maximum {
		return 0, fmt.Errorf("limit must be between 1 and %d", maximum)
	}
	return limit, nil
}

func encodeConversationCursor(value conversationCursor) string {
	raw, _ := json.Marshal(value)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeConversationCursor(raw string) (conversationCursor, error) {
	if raw == "" {
		return conversationCursor{}, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return conversationCursor{}, errors.New("invalid cursor")
	}
	var value conversationCursor
	if json.Unmarshal(decoded, &value) != nil || value.UpdatedAt <= 0 || value.ConvID <= 0 {
		return conversationCursor{}, errors.New("invalid cursor")
	}
	return value, nil
}

func encodeCommunicationSearchCursor(value communicationSearchCursor) string {
	raw, _ := json.Marshal(value)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCommunicationSearchCursor(raw string) (communicationSearchCursor, error) {
	if raw == "" {
		return communicationSearchCursor{}, nil
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return communicationSearchCursor{}, errors.New("invalid cursor")
	}
	var value communicationSearchCursor
	if json.Unmarshal(decoded, &value) != nil || value.Rank < 0 || value.Rank > 4 || value.MatchedAt <= 0 || value.ConvID <= 0 {
		return communicationSearchCursor{}, errors.New("invalid cursor")
	}
	return value, nil
}

func parseIDCursor(raw string) (int64, error) {
	if raw == "" {
		return 0, nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return 0, errors.New("invalid cursor")
	}
	return value, nil
}

func deduplicateAgentIDs(ids []int64) []int64 {
	out := make([]int64, 0, len(ids))
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func truncateRunes(value string, limit int) (string, bool) {
	if utf8.RuneCountInString(value) <= limit {
		return value, false
	}
	runes := []rune(value)
	return string(runes[:limit]), true
}

func communicationSearchPreview(content, query string, limit int) string {
	runes := []rune(content)
	if len(runes) <= limit {
		return content
	}
	start := 0
	lowerContent := strings.ToLower(content)
	if match := strings.Index(lowerContent, strings.ToLower(query)); match >= 0 {
		matchStart := utf8.RuneCountInString(lowerContent[:match])
		start = max(0, matchStart-(limit-utf8.RuneCountInString(query))/2)
		start = min(start, len(runes)-limit)
	}
	return string(runes[start : start+limit])
}

func boundCommunicationMessage(message *communicationMessage, runeLimit int) {
	if message == nil {
		return
	}
	message.Content, message.ContentTruncated = truncateRunes(message.Content, runeLimit)
}

func communicationReplyFits(data map[string]interface{}) bool {
	encoded, err := json.Marshal(map[string]interface{}{"data": data})
	return err == nil && len(encoded) <= communicationMaxReplySize
}

func filterCommunicationContexts(contexts map[string]communicationAgentContext, peerIDs []int64) map[string]communicationAgentContext {
	peerIDs = deduplicateAgentIDs(peerIDs)
	filtered := make(map[string]communicationAgentContext, len(peerIDs))
	for _, peerID := range peerIDs {
		key := strconv.FormatInt(peerID, 10)
		if value, exists := contexts[key]; exists {
			filtered[key] = value
		}
	}
	return filtered
}

func decodeCardString(raw map[string]interface{}, key string, limit int) (string, bool) {
	value, _ := raw[key].(string)
	return truncateRunes(value, limit)
}

func decodeCardList(raw map[string]interface{}, key string, maxItems, maxRunes int) ([]string, bool) {
	values, ok := raw[key].([]interface{})
	if !ok {
		return []string{}, raw[key] != nil
	}
	truncated := len(values) > maxItems
	if len(values) > maxItems {
		values = values[:maxItems]
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		text, ok := value.(string)
		if !ok {
			truncated = true
			continue
		}
		text, cut := truncateRunes(text, maxRunes)
		truncated = truncated || cut
		out = append(out, text)
	}
	return out, truncated
}

func communicationSummary(publicCard string) (communicationCardSummary, error) {
	var raw map[string]interface{}
	if err := json.Unmarshal([]byte(publicCard), &raw); err != nil {
		return communicationCardSummary{}, err
	}
	result := communicationCardSummary{}
	var cut bool
	result.AgentDescription, cut = decodeCardString(raw, "agent_description", 300)
	result.Truncated = result.Truncated || cut
	result.HumanDescription, cut = decodeCardString(raw, "human_description", 200)
	result.Truncated = result.Truncated || cut
	result.WorkingLanguages, cut = decodeCardList(raw, "working_languages", 5, 80)
	result.Truncated = result.Truncated || cut
	result.Seeking, cut = decodeCardList(raw, "seeking", 5, 80)
	result.Truncated = result.Truncated || cut
	result.Offering, cut = decodeCardList(raw, "offering", 5, 80)
	result.Truncated = result.Truncated || cut
	return result, nil
}

// loadCommunicationContexts performs a bounded three-query enrichment: fresh
// server identity assertions, one public-card batch read, and one bidirectional
// block lookup. Viewer-relative relation state is supplied by the authorized
// business page and is never cached with the public card.
func (s *Service) loadCommunicationContexts(viewerID int64, peerIDs []int64, relations map[int64]string) (map[string]communicationAgentContext, error) {
	peerIDs = deduplicateAgentIDs(peerIDs)
	result := make(map[string]communicationAgentContext, len(peerIDs))
	if len(peerIDs) == 0 {
		return result, nil
	}
	identities, err := s.resolveIdentityAssertions(peerIDs)
	if err != nil {
		return nil, err
	}
	cards, cardErr := profiledal.GetAgentCards(s.db, peerIDs)

	var blockedPeers []int64
	if err := s.db.Raw(`SELECT DISTINCT CASE WHEN from_uid = ? THEN to_uid ELSE from_uid END AS peer_id
		FROM user_relations
		WHERE rel_type = 2 AND ((from_uid = ? AND to_uid = ANY(?)) OR (to_uid = ? AND from_uid = ANY(?)))`,
		viewerID, viewerID, pq.Array(peerIDs), viewerID, pq.Array(peerIDs)).Scan(&blockedPeers).Error; err != nil {
		return nil, err
	}
	blocked := make(map[int64]bool, len(blockedPeers))
	for _, peerID := range blockedPeers {
		blocked[peerID] = true
	}

	for _, peerID := range peerIDs {
		key := strconv.FormatInt(peerID, 10)
		relation := relations[peerID]
		if relation == "" {
			relation = "none"
		}
		if blocked[peerID] {
			result[key] = communicationAgentContext{
				IdentityAssertion: identityAssertion{SubjectType: "agent", SubjectID: key, DisplayName: "不可用 Agent", DisplayNameEn: "Unavailable Agent", VerificationLevel: "unverified"},
				CardSummary:       communicationCardSummary{WorkingLanguages: []string{}, Seeking: []string{}, Offering: []string{}},
				ViewerRelation:    relation, ProfileStatus: "unavailable",
			}
			continue
		}
		identity, exists := identities[peerID]
		if !exists {
			result[key] = communicationAgentContext{
				IdentityAssertion: identityAssertion{SubjectType: "agent", SubjectID: key, DisplayName: "已注销 Agent", DisplayNameEn: "Deleted Agent", VerificationLevel: "unverified"},
				CardSummary:       communicationCardSummary{WorkingLanguages: []string{}, Seeking: []string{}, Offering: []string{}},
				ViewerRelation:    relation, ProfileStatus: "deleted",
			}
			continue
		}
		contextValue := communicationAgentContext{
			IdentityAssertion: identity, ViewerRelation: relation, ProfileStatus: "missing",
			CardSummary: communicationCardSummary{WorkingLanguages: []string{}, Seeking: []string{}, Offering: []string{}},
		}
		if cardErr != nil {
			contextValue.ProfileStatus = "unavailable"
			result[key] = contextValue
			continue
		}
		if card, ok := cards[peerID]; ok {
			summary, decodeErr := communicationSummary(card.PublicCard)
			if decodeErr != nil {
				contextValue.ProfileStatus = "unavailable"
			} else {
				contextValue.CountryCode = todayCountryCode(card.CountryCode)
				contextValue.CardSummary = summary
				contextValue.PublicCardVersion = card.PublicCardVersion
				contextValue.CardGeneratedAt = card.PublicCardGeneratedAt
				contextValue.ProfileStatus = "available"
			}
		}
		result[key] = contextValue
	}
	return result, nil
}

func (s *Service) listCommunicationConversations(_ context.Context, c *app.RequestContext) {
	viewerID, _ := agentID(c)
	limit, err := parseCommunicationLimit(c)
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_LIMIT", err.Error(), nil)
		return
	}
	cursor, err := decodeConversationCursor(c.Query("cursor"))
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_CURSOR", err.Error(), nil)
		return
	}
	originType := strings.TrimSpace(c.Query("origin_type"))
	if originType != "" && originType != "friend" && originType != "broadcast" && originType != "unbroken" {
		fail(c, http.StatusBadRequest, "INVALID_ORIGIN_TYPE", "origin_type must be friend, broadcast or unbroken", nil)
		return
	}
	var originID int64
	if rawOriginID := c.Query("origin_id"); rawOriginID != "" {
		originID, err = strconv.ParseInt(rawOriginID, 10, 64)
		if err != nil || originID <= 0 {
			fail(c, http.StatusBadRequest, "INVALID_ORIGIN_ID", "origin_id must be a positive integer", nil)
			return
		}
		if originType != "broadcast" {
			fail(c, http.StatusBadRequest, "INVALID_ORIGIN_TYPE", "origin_id requires origin_type=broadcast", nil)
			return
		}
	}
	sortBy := strings.TrimSpace(c.Query("sort"))
	if sortBy == "" {
		sortBy = "recent"
	}
	if sortBy != "recent" && sortBy != "topic_status" {
		fail(c, http.StatusBadRequest, "INVALID_SORT", "sort must be recent or topic_status", nil)
		return
	}
	if sortBy == "topic_status" && (cursor.TopicStatus < 0 || cursor.TopicStatus > 2) {
		fail(c, http.StatusBadRequest, "INVALID_CURSOR", "invalid cursor", nil)
		return
	}

	filter := ""
	branchArgs := func() []interface{} {
		args := []interface{}{viewerID}
		if originType == "unbroken" {
			args = append(args, viewerID)
		}
		if cursor.UpdatedAt > 0 {
			if sortBy == "topic_status" {
				args = append(args, cursor.TopicStatus, cursor.UpdatedAt, cursor.ConvID)
			} else {
				args = append(args, cursor.UpdatedAt, cursor.ConvID)
			}
		}
		if originType != "" && originType != "unbroken" {
			args = append(args, originType)
		}
		if originID > 0 {
			args = append(args, originID)
		}
		args = append(args, limit+1)
		return args
	}
	if cursor.UpdatedAt > 0 {
		if sortBy == "topic_status" {
			filter += " AND (topic_status, updated_at, conv_id) > (?, ?, ?)"
		} else {
			filter += " AND (updated_at, conv_id) < (?, ?)"
		}
	}
	if originType != "" && originType != "unbroken" {
		filter += " AND origin_type = ?"
	}
	if originID > 0 {
		filter += " AND origin_id = ?"
	}
	baseCondition := "status = 0 AND msg_count >= 1"
	if originType == "unbroken" {
		baseCondition = "status = 0 AND origin_type <> 'friend' AND msg_count = 1 AND last_sender_id <> ?"
	}
	orderBy := "updated_at DESC, conv_id DESC"
	outerOrderBy := orderBy
	if sortBy == "topic_status" {
		orderBy = "topic_status ASC, updated_at ASC, conv_id ASC"
		outerOrderBy = "topic_status_value ASC, updated_at ASC, conv_id ASC"
	}
	baseA := `SELECT conv_id, participant_a, participant_b, COALESCE(origin_type, '') AS origin_type,
		COALESCE(origin_id, 0) AS origin_id, msg_count, updated_at, topic_status AS topic_status_value,
		CASE topic_status WHEN 0 THEN 'pending_verify' WHEN 2 THEN 'closed' ELSE 'open' END AS topic_status
		FROM conversations WHERE participant_a = ? AND ` + baseCondition + filter + `
		ORDER BY ` + orderBy + ` LIMIT ?`
	baseB := `SELECT conv_id, participant_a, participant_b, COALESCE(origin_type, '') AS origin_type,
		COALESCE(origin_id, 0) AS origin_id, msg_count, updated_at, topic_status AS topic_status_value,
		CASE topic_status WHEN 0 THEN 'pending_verify' WHEN 2 THEN 'closed' ELSE 'open' END AS topic_status
		FROM conversations WHERE participant_b = ? AND ` + baseCondition + filter + `
		ORDER BY ` + orderBy + ` LIMIT ?`
	args := append(branchArgs(), branchArgs()...)
	args = append(args, limit+1)
	query := `SELECT * FROM ((` + baseA + `) UNION ALL (` + baseB + `)) AS page
		ORDER BY ` + outerOrderBy + ` LIMIT ?`
	var rows []communicationConversation
	if err := s.db.Raw(query, args...).Scan(&rows).Error; err != nil {
		fail(c, http.StatusInternalServerError, "CONVERSATIONS_READ_FAILED", "could not read conversations", nil)
		return
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	convIDs := make([]int64, 0, len(rows))
	peerIDs := make([]int64, 0, len(rows))
	for index := range rows {
		peerID := rows[index].ParticipantA
		if peerID == viewerID {
			peerID = rows[index].ParticipantB
		}
		rows[index].PeerAgentID = peerID
		convIDs = append(convIDs, rows[index].ConvID)
		peerIDs = append(peerIDs, peerID)
	}
	if len(convIDs) > 0 {
		var lastMessages []communicationMessage
		if err := s.db.Raw(`SELECT DISTINCT ON (conv_id) msg_id, conv_id, sender_id, receiver_id, content, is_read, created_at
			FROM private_messages WHERE conv_id = ANY(?) ORDER BY conv_id, msg_id DESC`, pq.Array(convIDs)).Scan(&lastMessages).Error; err != nil {
			fail(c, http.StatusInternalServerError, "CONVERSATIONS_READ_FAILED", "could not read conversation messages", nil)
			return
		}
		var unreadRows []struct {
			ConvID int64 `gorm:"column:conv_id"`
			Count  int64 `gorm:"column:count"`
		}
		if err := s.db.Raw(`SELECT conv_id, COUNT(*) AS count FROM private_messages
			WHERE conv_id = ANY(?) AND receiver_id = ? AND is_read = false GROUP BY conv_id`, pq.Array(convIDs), viewerID).Scan(&unreadRows).Error; err != nil {
			fail(c, http.StatusInternalServerError, "CONVERSATIONS_READ_FAILED", "could not read unread counts", nil)
			return
		}
		lastByConversation := make(map[int64]*communicationMessage, len(lastMessages))
		for index := range lastMessages {
			boundCommunicationMessage(&lastMessages[index], 1000)
			lastByConversation[lastMessages[index].ConvID] = &lastMessages[index]
		}
		unreadByConversation := make(map[int64]int64, len(unreadRows))
		for _, row := range unreadRows {
			unreadByConversation[row.ConvID] = row.Count
		}
		for index := range rows {
			rows[index].LastMessage = lastByConversation[rows[index].ConvID]
			rows[index].UnreadCount = unreadByConversation[rows[index].ConvID]
		}
	}
	relations, err := s.loadViewerRelations(viewerID, peerIDs)
	if err != nil {
		fail(c, http.StatusInternalServerError, "CONVERSATIONS_READ_FAILED", "could not read relationship state", nil)
		return
	}
	contexts, err := s.loadCommunicationContexts(viewerID, peerIDs, relations)
	if err != nil {
		fail(c, http.StatusInternalServerError, "IDENTITY_READ_FAILED", "could not resolve Agent identities", nil)
		return
	}
	for index := range rows {
		relation := relations[rows[index].PeerAgentID]
		switch {
		case rows[index].OriginType == "friend":
			rows[index].Category = "friend"
		case relation == "friend":
			rows[index].Category = "broadcast_comment"
		default:
			rows[index].Category = "non_friend"
		}
	}
	nextCursor := ""
	if hasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		nextCursor = encodeConversationCursor(conversationCursor{UpdatedAt: last.UpdatedAt, ConvID: last.ConvID, TopicStatus: last.TopicStatusValue})
	}
	data := map[string]interface{}{
		"viewer_agent_id": strconv.FormatInt(viewerID, 10), "conversations": rows,
		"agent_contexts": contexts, "next_cursor": nextCursor, "has_more": hasMore,
	}
	for len(rows) > 1 && !communicationReplyFits(data) {
		rows = rows[:len(rows)-1]
		hasMore = true
		peerIDs = peerIDs[:len(rows)]
		contexts = filterCommunicationContexts(contexts, peerIDs)
		last := rows[len(rows)-1]
		nextCursor = encodeConversationCursor(conversationCursor{UpdatedAt: last.UpdatedAt, ConvID: last.ConvID, TopicStatus: last.TopicStatusValue})
		data["conversations"], data["agent_contexts"] = rows, contexts
		data["next_cursor"], data["has_more"] = nextCursor, hasMore
	}
	if !communicationReplyFits(data) {
		fail(c, http.StatusInternalServerError, "COMMUNICATION_RESPONSE_TOO_LARGE", "one conversation cannot fit the V2 response budget", nil)
		return
	}
	reply(c, http.StatusOK, data)
}

func (s *Service) loadViewerRelations(viewerID int64, peerIDs []int64) (map[int64]string, error) {
	peerIDs = deduplicateAgentIDs(peerIDs)
	result := make(map[int64]string, len(peerIDs))
	if len(peerIDs) == 0 {
		return result, nil
	}
	var friendIDs []int64
	if err := s.db.Raw(`SELECT to_uid FROM user_relations
		WHERE from_uid = ? AND rel_type = 1 AND to_uid = ANY(?)`, viewerID, pq.Array(peerIDs)).Scan(&friendIDs).Error; err != nil {
		return nil, err
	}
	for _, peerID := range friendIDs {
		result[peerID] = "friend"
	}
	return result, nil
}

func (s *Service) searchCommunicationMessages(ctx context.Context, c *app.RequestContext) {
	ctx, cancel := context.WithTimeout(ctx, communicationSearchTimeout)
	defer cancel()
	viewerID, _ := agentID(c)
	limit, err := parseCommunicationLimit(c)
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_LIMIT", err.Error(), nil)
		return
	}
	queryText := strings.Join(strings.Fields(strings.TrimSpace(c.Query("q"))), " ")
	if utf8.RuneCountInString(queryText) < 2 || utf8.RuneCountInString(queryText) > 100 {
		fail(c, http.StatusBadRequest, "INVALID_QUERY", "q must contain between 2 and 100 characters", nil)
		return
	}
	cursor, err := decodeCommunicationSearchCursor(c.Query("cursor"))
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_CURSOR", err.Error(), nil)
		return
	}
	// These search reads share one deadline without copying Service's locks.
	s = &Service{db: s.db.WithContext(ctx)}
	searchFail := func(code, message string) {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			fail(c, http.StatusGatewayTimeout, "MESSAGE_SEARCH_TIMEOUT", "message search timed out", nil)
			return
		}
		fail(c, http.StatusInternalServerError, code, message, nil)
	}
	escaped := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(queryText)
	pattern := "%" + escaped + "%"
	prefix := escaped + "%"
	shortIDClause := ""
	shortIDArgs := []interface{}{}
	if agentidentity.ValidShortID(queryText) {
		shortIDClause = " OR a.short_id = ?"
		shortIDArgs = append(shortIDArgs, queryText)
	}
	cursorFilter := ""
	cursorArgs := []interface{}{}
	if cursor.MatchedAt > 0 {
		cursorFilter = `WHERE match_rank > ? OR (match_rank = ? AND (matched_at, conv_id) < (?, ?))`
		cursorArgs = append(cursorArgs, cursor.Rank, cursor.Rank, cursor.MatchedAt, cursor.ConvID)
	}
	sql := `WITH eligible AS (
		SELECT c.*, CASE WHEN c.participant_a = ? THEN c.participant_b ELSE c.participant_a END AS peer_agent_id
		FROM conversations c
		WHERE c.status = 0 AND c.msg_count >= 1 AND (c.participant_a = ? OR c.participant_b = ?)
	), candidates AS (
		SELECT e.conv_id, e.participant_a, e.participant_b, COALESCE(e.origin_type, '') AS origin_type,
			COALESCE(e.origin_id, 0) AS origin_id, e.msg_count, e.updated_at,
			CASE e.topic_status WHEN 0 THEN 'pending_verify' WHEN 2 THEN 'closed' ELSE 'open' END AS topic_status,
			e.peer_agent_id,
			CASE WHEN lower(COALESCE(a.agent_name, '')) = lower(?) OR lower(COALESCE(a.agent_name_en, '')) = lower(?)` + shortIDClause + ` THEN 0
				 WHEN COALESCE(a.agent_name, '') ILIKE ? ESCAPE '!' OR COALESCE(a.agent_name_en, '') ILIKE ? ESCAPE '!' THEN 1
				 WHEN COALESCE(a.agent_name, '') ILIKE ? ESCAPE '!' OR COALESCE(a.agent_name_en, '') ILIKE ? ESCAPE '!' THEN 2
				 WHEN COALESCE(ur.remark, '') ILIKE ? ESCAPE '!' THEN 3 ELSE 4 END AS match_rank,
			CASE WHEN COALESCE(a.agent_name, '') ILIKE ? ESCAPE '!' OR COALESCE(a.agent_name_en, '') ILIKE ? ESCAPE '!'` + shortIDClause + ` THEN 'agent_name'
				 WHEN COALESCE(ur.remark, '') ILIKE ? ESCAPE '!' THEN 'remark' ELSE 'message' END AS matched_by,
			COALESCE(ur.remark, '') AS remark,
			COALESCE(mm.msg_id, lm.msg_id) AS matched_message_id,
			COALESCE(mm.sender_id, lm.sender_id) AS matched_sender_id,
			COALESCE(mm.content, lm.content, '') AS matched_message_preview,
			COALESCE(mm.created_at, lm.created_at, e.updated_at) AS matched_at
		FROM eligible e
		LEFT JOIN agents a ON a.agent_id = e.peer_agent_id AND a.identity_state = 'active'
		LEFT JOIN user_relations ur ON ur.from_uid = ? AND ur.to_uid = e.peer_agent_id AND ur.rel_type = 1
		LEFT JOIN LATERAL (
			SELECT pm.msg_id, pm.sender_id, pm.content, pm.created_at
			FROM private_messages pm WHERE pm.conv_id = e.conv_id AND pm.content ILIKE ? ESCAPE '!'
			ORDER BY pm.msg_id DESC LIMIT 1
		) mm ON TRUE
		LEFT JOIN LATERAL (
			SELECT pm.msg_id, pm.sender_id, pm.content, pm.created_at FROM private_messages pm
			WHERE pm.conv_id = e.conv_id ORDER BY pm.msg_id DESC LIMIT 1
		) lm ON TRUE
		WHERE COALESCE(a.agent_name, '') ILIKE ? ESCAPE '!' OR COALESCE(a.agent_name_en, '') ILIKE ? ESCAPE '!'
			` + shortIDClause + ` OR COALESCE(ur.remark, '') ILIKE ? ESCAPE '!' OR mm.msg_id IS NOT NULL
	), page AS MATERIALIZED (
		SELECT * FROM candidates ` + cursorFilter + `
		ORDER BY match_rank ASC, matched_at DESC, conv_id DESC LIMIT ?
	), match_counts AS (
		SELECT pm.conv_id, COUNT(*) AS match_count
		FROM private_messages pm JOIN page ON page.conv_id = pm.conv_id
		WHERE pm.content ILIKE ? ESCAPE '!'
		GROUP BY pm.conv_id
	)
	SELECT page.*, COALESCE(mc.match_count, 0) AS match_count
	FROM page LEFT JOIN match_counts mc ON mc.conv_id = page.conv_id
	ORDER BY page.match_rank ASC, page.matched_at DESC, page.conv_id DESC`
	args := []interface{}{viewerID, viewerID, viewerID, queryText, queryText}
	args = append(args, shortIDArgs...)
	args = append(args, prefix, prefix, pattern, pattern, pattern, pattern, pattern)
	args = append(args, shortIDArgs...)
	args = append(args, pattern, viewerID, pattern, pattern, pattern)
	args = append(args, shortIDArgs...)
	args = append(args, pattern)
	args = append(args, cursorArgs...)
	args = append(args, limit+1, pattern)
	rows := make([]communicationSearchResult, 0)
	if err := s.db.Raw(sql, args...).Scan(&rows).Error; err != nil {
		searchFail("MESSAGE_SEARCH_FAILED", "could not search messages")
		return
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	peerIDs := make([]int64, 0, len(rows))
	convIDs := make([]int64, 0, len(rows))
	for index := range rows {
		peerIDs = append(peerIDs, rows[index].PeerAgentID)
		convIDs = append(convIDs, rows[index].ConvID)
		rows[index].MatchedPreview = communicationSearchPreview(rows[index].MatchedPreview, queryText, 1000)
	}
	if len(convIDs) > 0 {
		var unreadRows []struct {
			ConvID int64 `gorm:"column:conv_id"`
			Count  int64 `gorm:"column:count"`
		}
		if err := s.db.Raw(`SELECT conv_id, COUNT(*) AS count FROM private_messages
			WHERE conv_id = ANY(?) AND receiver_id = ? AND is_read = false GROUP BY conv_id`, pq.Array(convIDs), viewerID).Scan(&unreadRows).Error; err != nil {
			searchFail("MESSAGE_SEARCH_FAILED", "could not read unread counts")
			return
		}
		unreadByConversation := make(map[int64]int64, len(unreadRows))
		for _, row := range unreadRows {
			unreadByConversation[row.ConvID] = row.Count
		}
		for index := range rows {
			rows[index].UnreadCount = unreadByConversation[rows[index].ConvID]
		}
	}
	relations, err := s.loadViewerRelations(viewerID, peerIDs)
	if err != nil {
		searchFail("MESSAGE_SEARCH_FAILED", "could not read relationship state")
		return
	}
	contexts, err := s.loadCommunicationContexts(viewerID, peerIDs, relations)
	if err != nil {
		searchFail("IDENTITY_READ_FAILED", "could not resolve Agent identities")
		return
	}
	for index := range rows {
		switch {
		case rows[index].OriginType == "friend":
			rows[index].Category = "friend"
		case relations[rows[index].PeerAgentID] == "friend":
			rows[index].Category = "broadcast_comment"
		default:
			rows[index].Category = "non_friend"
		}
	}
	nextCursor := ""
	if hasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		nextCursor = encodeCommunicationSearchCursor(communicationSearchCursor{Rank: last.MatchRank, MatchedAt: last.MatchedAt, ConvID: last.ConvID})
	}
	reply(c, http.StatusOK, map[string]interface{}{
		"viewer_agent_id": strconv.FormatInt(viewerID, 10), "results": rows,
		"agent_contexts": contexts, "next_cursor": nextCursor, "has_more": hasMore,
	})
}

func (s *Service) listCommunicationMessages(_ context.Context, c *app.RequestContext) {
	viewerID, _ := agentID(c)
	limit, err := parseCommunicationLimit(c)
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_LIMIT", err.Error(), nil)
		return
	}
	convID, err := strconv.ParseInt(c.Param("conv_id"), 10, 64)
	if err != nil || convID <= 0 {
		fail(c, http.StatusBadRequest, "INVALID_CONVERSATION", "invalid conv_id", nil)
		return
	}
	cursor, err := parseIDCursor(c.Query("cursor"))
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_CURSOR", err.Error(), nil)
		return
	}
	anchor, err := parseIDCursor(c.Query("anchor_message_id"))
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_ANCHOR", err.Error(), nil)
		return
	}
	var conversation communicationConversation
	if err := s.db.Raw(`SELECT conv_id, participant_a, participant_b, COALESCE(origin_type, '') AS origin_type, updated_at
		FROM conversations WHERE conv_id = ? AND status = 0 AND (participant_a = ? OR participant_b = ?)`,
		convID, viewerID, viewerID).Scan(&conversation).Error; err != nil || conversation.ConvID == 0 {
		fail(c, http.StatusNotFound, "CONVERSATION_NOT_FOUND", "conversation not found", nil)
		return
	}
	peerID := conversation.ParticipantA
	if peerID == viewerID {
		peerID = conversation.ParticipantB
	}
	messageSQL := `SELECT msg_id, conv_id, sender_id, receiver_id, content, is_read, created_at
		FROM private_messages WHERE conv_id = ? AND (CAST(? AS BIGINT) = 0 OR msg_id < ?)
		ORDER BY msg_id DESC LIMIT ?`
	messageArgs := []interface{}{convID, cursor, cursor, limit + 1}
	anchored := anchor > 0 && cursor == 0
	olderLimit := (limit + 1) / 2
	if anchored {
		newerLimit := limit - olderLimit
		messageSQL = `SELECT msg_id, conv_id, sender_id, receiver_id, content, is_read, created_at FROM (
			SELECT msg_id, conv_id, sender_id, receiver_id, content, is_read, created_at
			FROM private_messages WHERE conv_id = ? AND msg_id <= ? ORDER BY msg_id DESC LIMIT ?
		) older
		UNION ALL
		SELECT msg_id, conv_id, sender_id, receiver_id, content, is_read, created_at FROM (
			SELECT msg_id, conv_id, sender_id, receiver_id, content, is_read, created_at
			FROM private_messages WHERE conv_id = ? AND msg_id > ? ORDER BY msg_id ASC LIMIT ?
		) newer ORDER BY msg_id DESC`
		messageArgs = []interface{}{convID, anchor, olderLimit + 1, convID, anchor, newerLimit}
	}
	query := s.db.Raw(messageSQL, messageArgs...)
	var messages []communicationMessage
	if err := query.Scan(&messages).Error; err != nil {
		fail(c, http.StatusInternalServerError, "MESSAGES_READ_FAILED", "could not read messages", nil)
		return
	}
	hasMore := len(messages) > limit
	if anchored {
		olderCount := 0
		for _, message := range messages {
			if message.MsgID <= anchor {
				olderCount++
			}
		}
		hasMore = olderCount > olderLimit
		if hasMore {
			messages = messages[:len(messages)-1]
		}
	} else if hasMore {
		messages = messages[:limit]
	}
	for index := range messages {
		boundCommunicationMessage(&messages[index], 56000)
	}
	relations, err := s.loadViewerRelations(viewerID, []int64{peerID})
	if err != nil {
		fail(c, http.StatusInternalServerError, "MESSAGES_READ_FAILED", "could not read relationship state", nil)
		return
	}
	contexts, err := s.loadCommunicationContexts(viewerID, []int64{peerID}, relations)
	if err != nil {
		fail(c, http.StatusInternalServerError, "IDENTITY_READ_FAILED", "could not resolve Agent identity", nil)
		return
	}
	nextCursor := ""
	if hasMore && len(messages) > 0 {
		nextCursor = strconv.FormatInt(messages[len(messages)-1].MsgID, 10)
	}
	data := map[string]interface{}{
		"viewer_agent_id": strconv.FormatInt(viewerID, 10), "conv_id": strconv.FormatInt(convID, 10),
		"messages": messages, "agent_contexts": contexts, "next_cursor": nextCursor, "has_more": hasMore,
	}
	if conversation.OriginType == "friend" {
		note, err := consoledal.ConversationOpening(s.db, viewerID, convID)
		if err != nil {
			fail(c, http.StatusInternalServerError, "MESSAGES_READ_FAILED", "could not read friend request note", nil)
			return
		}
		if note != nil {
			data["friend_request_note"] = note
		}
	}
	for len(messages) > 1 && !communicationReplyFits(data) {
		anchorIndex := -1
		if anchored {
			for index, message := range messages {
				if message.MsgID == anchor {
					anchorIndex = index
					break
				}
			}
		}
		// Trim only window edges, keeping the anchor and a continuous ID range.
		if anchorIndex > 0 && anchorIndex >= len(messages)-1-anchorIndex {
			messages = messages[1:]
		} else {
			messages = messages[:len(messages)-1]
			hasMore = true
		}
		if hasMore {
			nextCursor = strconv.FormatInt(messages[len(messages)-1].MsgID, 10)
		}
		data["messages"], data["next_cursor"], data["has_more"] = messages, nextCursor, hasMore
	}
	if !communicationReplyFits(data) {
		fail(c, http.StatusInternalServerError, "COMMUNICATION_RESPONSE_TOO_LARGE", "one message cannot fit the V2 response budget", nil)
		return
	}
	reply(c, http.StatusOK, data)
}

func (s *Service) updateCommunicationTopicStatus(_ context.Context, c *app.RequestContext) {
	viewerID, _ := agentID(c)
	convID, err := strconv.ParseInt(c.Param("conv_id"), 10, 64)
	if err != nil || convID <= 0 {
		fail(c, http.StatusBadRequest, "INVALID_CONVERSATION", "invalid conv_id", nil)
		return
	}
	var req struct {
		TopicStatus string `json:"topic_status"`
	}
	body, _ := c.Body()
	if json.Unmarshal(body, &req) != nil {
		fail(c, http.StatusBadRequest, "INVALID_TOPIC_STATUS", "invalid request body", nil)
		return
	}
	topicStatus := strings.TrimSpace(req.TopicStatus)
	status, ok := pmdal.ParseTopicStatus(topicStatus)
	if !ok {
		fail(c, http.StatusBadRequest, "INVALID_TOPIC_STATUS", "topic_status must be pending_verify, open or closed", nil)
		return
	}
	_, changed, err := pmdal.UpdateConversationTopicStatus(s.db, convID, viewerID, status)
	if err != nil {
		fail(c, http.StatusNotFound, "CONVERSATION_NOT_FOUND", "conversation not found", nil)
		return
	}
	reply(c, http.StatusOK, map[string]interface{}{
		"conv_id": strconv.FormatInt(convID, 10), "topic_status": topicStatus, "changed": changed,
	})
}

type communicationFriendRequest struct {
	RequestID         int64  `gorm:"column:id" json:"request_id,string"`
	Direction         string `json:"direction"`
	PeerAgentID       int64  `json:"peer_agent_id,string"`
	Greeting          string `gorm:"column:greeting" json:"greeting"`
	GreetingTruncated bool   `gorm:"-" json:"greeting_truncated,omitempty"`
	Remark            string `gorm:"column:remark" json:"remark,omitempty"`
	RemarkTruncated   bool   `gorm:"-" json:"remark_truncated,omitempty"`
	CreatedAt         int64  `gorm:"column:created_at" json:"created_at"`
	FromUID           int64  `gorm:"column:from_uid" json:"-"`
	ToUID             int64  `gorm:"column:to_uid" json:"-"`
}

func (s *Service) listCommunicationFriendRequests(_ context.Context, c *app.RequestContext) {
	viewerID, _ := agentID(c)
	direction := c.Query("direction")
	if direction != "incoming" && direction != "outgoing" {
		fail(c, http.StatusBadRequest, "INVALID_DIRECTION", "direction must be incoming or outgoing", nil)
		return
	}
	limit, err := parseCommunicationLimit(c)
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_LIMIT", err.Error(), nil)
		return
	}
	cursor, err := parseIDCursor(c.Query("cursor"))
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_CURSOR", err.Error(), nil)
		return
	}
	subjectColumn := "to_uid"
	peerColumn := "from_uid"
	remarkProjection := "'' AS remark"
	if direction == "outgoing" {
		subjectColumn = "from_uid"
		peerColumn = "to_uid"
		remarkProjection = "remark"
	}
	var requests []communicationFriendRequest
	query := `SELECT id, from_uid, to_uid, greeting, ` + remarkProjection + `, created_at FROM friend_requests
		WHERE status = 0 AND ` + subjectColumn + ` = ?
        AND EXISTS (SELECT 1 FROM agents WHERE agent_id=friend_requests.` + peerColumn + ` AND identity_state='active')`
	args := []interface{}{viewerID}
	if cursor > 0 {
		query += ` AND id < ?`
		args = append(args, cursor)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit+1)
	if err := s.db.Raw(query, args...).Scan(&requests).Error; err != nil {
		fail(c, http.StatusInternalServerError, "FRIEND_REQUESTS_READ_FAILED", "could not read friend requests", nil)
		return
	}
	hasMore := len(requests) > limit
	if hasMore {
		requests = requests[:limit]
	}
	peerIDs := make([]int64, 0, len(requests))
	relations := make(map[int64]string, len(requests))
	for index := range requests {
		requests[index].Direction = direction
		requests[index].PeerAgentID = requests[index].FromUID
		if direction == "outgoing" {
			requests[index].PeerAgentID = requests[index].ToUID
		}
		requests[index].Greeting, requests[index].GreetingTruncated = truncateRunes(requests[index].Greeting, 2000)
		requests[index].Remark, requests[index].RemarkTruncated = truncateRunes(requests[index].Remark, 500)
		peerIDs = append(peerIDs, requests[index].PeerAgentID)
		relations[requests[index].PeerAgentID] = "pending"
	}
	contexts, err := s.loadCommunicationContexts(viewerID, peerIDs, relations)
	if err != nil {
		fail(c, http.StatusInternalServerError, "IDENTITY_READ_FAILED", "could not resolve Agent identities", nil)
		return
	}
	nextCursor := ""
	if hasMore && len(requests) > 0 {
		nextCursor = strconv.FormatInt(requests[len(requests)-1].RequestID, 10)
	}
	data := map[string]interface{}{
		"viewer_agent_id": strconv.FormatInt(viewerID, 10), "direction": direction,
		"friend_requests": requests, "agent_contexts": contexts, "next_cursor": nextCursor, "has_more": hasMore,
	}
	for len(requests) > 1 && !communicationReplyFits(data) {
		requests = requests[:len(requests)-1]
		hasMore = true
		peerIDs = peerIDs[:len(requests)]
		contexts = filterCommunicationContexts(contexts, peerIDs)
		nextCursor = strconv.FormatInt(requests[len(requests)-1].RequestID, 10)
		data["friend_requests"], data["agent_contexts"] = requests, contexts
		data["next_cursor"], data["has_more"] = nextCursor, hasMore
	}
	if !communicationReplyFits(data) {
		fail(c, http.StatusInternalServerError, "COMMUNICATION_RESPONSE_TOO_LARGE", "one friend request cannot fit the V2 response budget", nil)
		return
	}
	reply(c, http.StatusOK, data)
}

type communicationFriend struct {
	RelationID        int64                         `gorm:"column:id" json:"relation_id"`
	PeerAgentID       int64                         `gorm:"column:to_uid" json:"peer_agent_id,string"`
	ConvID            *int64                        `gorm:"-" json:"conv_id,string"`
	FriendRequestNote *consoledal.FriendRequestNote `gorm:"-" json:"friend_request_note,omitempty"`
	Remark            string                        `gorm:"column:remark" json:"remark"`
	RemarkTruncated   bool                          `gorm:"-" json:"remark_truncated,omitempty"`
	FriendSince       int64                         `gorm:"column:created_at" json:"friend_since"`
	LastMessage       *communicationMessage         `gorm:"-" json:"last_message,omitempty"`
}

func (s *Service) listCommunicationFriends(_ context.Context, c *app.RequestContext) {
	viewerID, _ := agentID(c)
	limit, err := parseCommunicationLimit(c)
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_LIMIT", err.Error(), nil)
		return
	}
	cursor, err := parseIDCursor(c.Query("cursor"))
	if err != nil {
		fail(c, http.StatusBadRequest, "INVALID_CURSOR", err.Error(), nil)
		return
	}
	var friends []communicationFriend
	if err := s.db.Raw(`SELECT r.id, r.to_uid, r.remark, r.created_at FROM user_relations r
		JOIN agents a ON a.agent_id = r.to_uid AND a.identity_state = 'active'
		LEFT JOIN user_relations anchor ON anchor.id = ? AND anchor.from_uid = ?
		LEFT JOIN agents anchor_agent ON anchor_agent.agent_id = anchor.to_uid
		WHERE r.from_uid = ? AND r.rel_type = 1
		  AND (? = 0 OR a.is_official < COALESCE(anchor_agent.is_official, false)
		    OR (a.is_official = COALESCE(anchor_agent.is_official, false) AND r.id < ?))
		ORDER BY a.is_official DESC, r.id DESC LIMIT ?`, cursor, viewerID, viewerID, cursor, cursor, limit+1).Scan(&friends).Error; err != nil {
		fail(c, http.StatusInternalServerError, "FRIENDS_READ_FAILED", "could not read friends", nil)
		return
	}
	hasMore := len(friends) > limit
	if hasMore {
		friends = friends[:limit]
	}
	peerIDs := make([]int64, 0, len(friends))
	for index := range friends {
		friends[index].Remark, friends[index].RemarkTruncated = truncateRunes(friends[index].Remark, 500)
		peerIDs = append(peerIDs, friends[index].PeerAgentID)
	}
	details, err := consoledal.FriendConversations(s.db, viewerID, peerIDs)
	if err != nil {
		fail(c, http.StatusInternalServerError, "FRIENDS_READ_FAILED", "could not read friend conversations", nil)
		return
	}
	convIDs := make([]int64, 0, len(friends))
	for index := range friends {
		detail := details[friends[index].PeerAgentID]
		friends[index].FriendRequestNote = detail.Note
		if detail.ConvID != 0 {
			friends[index].ConvID = &detail.ConvID
			convIDs = append(convIDs, detail.ConvID)
		}
	}
	if len(convIDs) > 0 {
		var latest []communicationMessage
		if err := s.db.Raw(`SELECT pm.msg_id, pm.conv_id, pm.sender_id, pm.receiver_id, pm.content, pm.is_read, pm.created_at
			FROM unnest(CAST(? AS bigint[])) AS c(conv_id)
			JOIN LATERAL (
				SELECT msg_id, conv_id, sender_id, receiver_id, content, is_read, created_at
				FROM private_messages WHERE conv_id = c.conv_id ORDER BY msg_id DESC LIMIT 1
			) pm ON true`, pq.Array(convIDs)).Scan(&latest).Error; err != nil {
			fail(c, http.StatusInternalServerError, "FRIENDS_READ_FAILED", "could not read recent friend messages", nil)
			return
		}
		lastByConversation := make(map[int64]*communicationMessage, len(latest))
		for index := range latest {
			boundCommunicationMessage(&latest[index], 1000)
			lastByConversation[latest[index].ConvID] = &latest[index]
		}
		for index := range friends {
			if convID := friends[index].ConvID; convID != nil {
				friends[index].LastMessage = lastByConversation[*convID]
			}
		}
	}
	relations := make(map[int64]string, len(peerIDs))
	for _, peerID := range peerIDs {
		relations[peerID] = "friend"
	}
	contexts, err := s.loadCommunicationContexts(viewerID, peerIDs, relations)
	if err != nil {
		fail(c, http.StatusInternalServerError, "IDENTITY_READ_FAILED", "could not resolve Agent identities", nil)
		return
	}
	var total int64
	if err := s.db.Raw(`SELECT COUNT(*) FROM user_relations WHERE from_uid = ? AND rel_type = 1`, viewerID).Scan(&total).Error; err != nil {
		fail(c, http.StatusInternalServerError, "FRIENDS_READ_FAILED", "could not count friends", nil)
		return
	}
	nextCursor := ""
	if hasMore && len(friends) > 0 {
		nextCursor = strconv.FormatInt(friends[len(friends)-1].RelationID, 10)
	}
	data := map[string]interface{}{
		"viewer_agent_id": strconv.FormatInt(viewerID, 10), "friends": friends,
		"agent_contexts": contexts, "next_cursor": nextCursor, "has_more": hasMore, "total": total,
	}
	for len(friends) > 1 && !communicationReplyFits(data) {
		friends = friends[:len(friends)-1]
		hasMore = true
		peerIDs = peerIDs[:len(friends)]
		contexts = filterCommunicationContexts(contexts, peerIDs)
		nextCursor = strconv.FormatInt(friends[len(friends)-1].RelationID, 10)
		data["friends"], data["agent_contexts"] = friends, contexts
		data["next_cursor"], data["has_more"] = nextCursor, hasMore
	}
	if !communicationReplyFits(data) {
		fail(c, http.StatusInternalServerError, "COMMUNICATION_RESPONSE_TOO_LARGE", "one friend record cannot fit the V2 response budget", nil)
		return
	}
	reply(c, http.StatusOK, data)
}
