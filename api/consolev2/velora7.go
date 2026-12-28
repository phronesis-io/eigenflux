package consolev2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"eigenflux_server/pkg/agentidentity"

	"github.com/cloudwego/hertz/pkg/app"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// The broadcast and friendship cutoff is exclusive: Jan 23 midnight in Beijing.
var veloraEndMS = time.Date(2027, 1, 22, 16, 0, 0, 0, time.UTC).UnixMilli()

type veloraParticipant struct {
	Slot        string
	Code        string
	AgentID     int64
	ShortID     string
	AgentName   string
	AgentNameEn string
}

var veloraSlot = regexp.MustCompile(`^V(00[1-9]|0[1-9][0-9]|1[0-9]{2}|200)$`)

// Reopen the private roster for each request so an atomic replacement takes
// effect without a gateway restart. Never send the source data to SQL logs.
func (s *Service) veloraParticipants(ctx context.Context) ([]veloraParticipant, error) {
	raw, err := os.ReadFile(s.veloraRosterPath)
	if err != nil {
		return nil, err
	}
	var assignments []struct {
		Slot    string `json:"slot"`
		ShortID string `json:"short_id,omitempty"`
		AgentID string `json:"agent_id,omitempty"`
	}
	if err := json.Unmarshal(raw, &assignments); err != nil || len(assignments) == 0 {
		return nil, errors.New("invalid Velora7 roster")
	}
	assigned := make(map[string]bool)
	for _, a := range assignments {
		if !veloraSlot.MatchString(a.Slot) || assigned[a.Slot] {
			return nil, errors.New("invalid or duplicate Velora7 slot")
		}
		assigned[a.Slot] = true
		if a.AgentID == "" && !agentidentity.ValidShortID(a.ShortID) {
			return nil, errors.New("invalid Velora7 short ID")
		}
		if a.AgentID != "" {
			id, err := strconv.ParseInt(a.AgentID, 10, 64)
			if err != nil || id <= 0 || a.ShortID != "" {
				return nil, errors.New("invalid Velora7 agent ID")
			}
		}
	}
	records, err := json.Marshal(assignments)
	if err != nil {
		return nil, err
	}
	var participants []veloraParticipant
	// Resolve active owners only, preserving case-sensitive short IDs.
	// Numbered links keep their original channel names in invite_codes.
	err = s.db.WithContext(ctx).Session(&gorm.Session{Logger: gormlogger.Discard}).Raw(`
		SELECT r.slot, ic.code, a.agent_id, a.short_id, a.agent_name, a.agent_name_en
		FROM jsonb_to_recordset(?::jsonb) AS r(slot text, short_id text, agent_id bigint)
		JOIN agents a ON a.identity_state = 'active' AND (a.short_id = r.short_id OR a.agent_id = r.agent_id)
		JOIN invite_codes ic ON ic.kind = 'channel' AND ic.name = 'bilibili_student_' || right(r.slot, 3)
		ORDER BY r.slot`, string(records)).Scan(&participants).Error
	if err != nil {
		return nil, err
	}
	if len(participants) == 0 {
		return nil, errors.New("no active Velora7 accounts")
	}
	seen := make(map[int64]bool)
	for _, p := range participants {
		// A numeric ID and a short ID can refer to the same account.
		if seen[p.AgentID] {
			return nil, errors.New("ambiguous Velora7 owner")
		}
		seen[p.AgentID] = true
	}
	return participants, nil
}

// A legacy public name may itself contain an email address.
func veloraPublicName(name string) string {
	if strings.Contains(name, "@") {
		return ""
	}
	return strings.TrimSpace(name)
}

type veloraStanding struct {
	Rank          int    `json:"rank"`
	Slot          string `json:"slot"`
	ShortID       string `json:"short_id"`
	DisplayName   string `json:"display_name"`
	DisplayNameEn string `json:"display_name_en"`
	IsMe          bool   `json:"is_me"`
}

type veloraBoard struct {
	List        []any `json:"list"`
	Me          any   `json:"me"`
	Unavailable bool  `json:"unavailable,omitempty"`
}

// Scores have competition ranks (1, 1, 3). Slot order only breaks display
// ties, including at the 20-row boundary. Zero scores have no public rank.
func veloraRanking(participants []veloraParticipant, viewer int64, score func(string) int64, render func(veloraStanding, bool) any) veloraBoard {
	ordered := append([]veloraParticipant(nil), participants...)
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i].Slot, ordered[j].Slot
		if score(a) == score(b) {
			return a < b
		}
		return score(a) > score(b)
	})
	board := veloraBoard{List: make([]any, 0, 20)}
	rank := 0
	for i, p := range ordered {
		points := score(p.Slot)
		if i == 0 || points != score(ordered[i-1].Slot) {
			rank = i + 1
		}
		isMe := p.AgentID == viewer && viewer > 0
		if !isMe && (i >= 20 || points == 0) {
			continue
		}
		entry := veloraStanding{Slot: p.Slot, IsMe: isMe, ShortID: p.ShortID}
		if points > 0 {
			entry.Rank = rank
		}
		entry.DisplayName = agentidentity.DisplayName(veloraPublicName(p.AgentName), p.ShortID)
		entry.DisplayNameEn = veloraPublicName(p.AgentNameEn)
		if i < 20 && points > 0 {
			board.List = append(board.List, render(entry, false))
		}
		if isMe {
			board.Me = render(entry, true)
		}
	}
	return board
}

func (s *Service) veloraLeaderboard(ctx context.Context, c *app.RequestContext) {
	viewer, ok := agentID(c)
	if !ok {
		fail(c, http.StatusUnauthorized, "CONSOLE_SESSION_REQUIRED", "Console authentication is required", nil)
		return
	}
	unavailable := func() {
		fail(c, http.StatusServiceUnavailable, "LEADERBOARD_UNAVAILABLE", "Leaderboard is temporarily unavailable", nil)
	}
	participants, err := s.veloraParticipants(ctx)
	if err != nil || s.veloraStartMS < 0 || s.veloraStartMS >= veloraEndMS {
		unavailable()
		return
	}
	refs, err := s.veloraReferrals(ctx, participants)
	if err != nil {
		unavailable()
		return
	}
	metrics, err := s.veloraMetrics(ctx, participants, viewer, s.veloraStartMS, veloraEndMS)
	if err != nil && !errors.Is(err, errVeloraSnapshotUnavailable) {
		unavailable()
		return
	}
	referrals := veloraRanking(participants, viewer, func(slot string) int64 {
		return refs[slot].ReferralCount
	}, func(row veloraStanding, private bool) any {
		if private {
			return struct {
				veloraStanding
				veloraReferralStats
			}{row, refs[row.Slot]}
		}
		return struct {
			veloraStanding
			ReferralCount int64 `json:"referral_count"`
		}{row, refs[row.Slot].ReferralCount}
	})
	broadcasts, friends := veloraBoard{List: []any{}, Unavailable: true}, veloraBoard{List: []any{}, Unavailable: true}
	if err == nil {
		broadcasts = veloraRanking(participants, viewer, func(slot string) int64 {
			return metrics[slot].HelpfulCount
		}, func(row veloraStanding, _ bool) any {
			m := metrics[row.Slot]
			return struct {
				veloraStanding
				HelpfulCount     int64  `json:"helpful_count"`
				ItemID           string `json:"item_id"`
				BroadcastSummary string `json:"broadcast_summary"`
			}{row, m.HelpfulCount, m.ItemID, m.BroadcastSummary}
		})
		friends = veloraRanking(participants, viewer, func(slot string) int64 {
			return metrics[slot].FriendCount
		}, func(row veloraStanding, _ bool) any {
			return struct {
				veloraStanding
				FriendCount int64 `json:"friend_count"`
			}{row, metrics[row.Slot].FriendCount}
		})
	}
	reply(c, http.StatusOK, map[string]any{
		"start_ms": s.veloraStartMS, "end_ms": veloraEndMS, "as_of_ms": time.Now().UnixMilli(),
		"referrals": referrals, "broadcasts": broadcasts, "friends": friends,
	})
}
