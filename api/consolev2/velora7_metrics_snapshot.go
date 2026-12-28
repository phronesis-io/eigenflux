package consolev2

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"time"

	"eigenflux_server/pkg/config"

	"github.com/lib/pq"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

var errVeloraSnapshotUnavailable = errors.New("Velora7 closing snapshot unavailable")

// Both maps include zero scores and rows beyond the public top 20. Each
// metric row records the ambassador ID so future roster changes cannot
// reassign a historical personal row to the new owner of the same slot.
type veloraResults struct {
	Referrals map[string]veloraReferralStats `json:"referrals"`
	Metrics   map[string]veloraMetricStats   `json:"metrics"`
}

func veloraLive(db *gorm.DB, path string, startMS, endMS int64) ([]veloraParticipant, veloraResults, error) {
	participants, err := veloraParticipants(db, path)
	if err != nil {
		return nil, veloraResults{}, err
	}
	refs, metrics, err := veloraLiveResults(db, participants, startMS, endMS)
	if err != nil {
		return nil, veloraResults{}, err
	}
	for _, p := range participants {
		if _, ok := refs[p.Slot]; !ok || metrics[p.Slot].AgentID != p.AgentID {
			return nil, veloraResults{}, errVeloraSnapshotUnavailable
		}
	}
	return participants, veloraResults{Referrals: refs, Metrics: metrics}, nil
}

func veloraHistory(db *gorm.DB, period veloraPeriod) ([]veloraParticipant, veloraResults, error) {
	var results veloraResults
	var raw string
	err := db.Raw("SELECT results::text FROM velora7_snapshots WHERE period_number=?", period.Number).Row().Scan(&raw)
	if err != nil {
		return nil, results, err
	}
	if json.Unmarshal([]byte(raw), &results) != nil || len(results.Metrics) == 0 || len(results.Metrics) != len(results.Referrals) {
		return nil, results, errVeloraSnapshotUnavailable
	}
	ids := make([]int64, 0, len(results.Metrics))
	slots := make(map[int64]string, len(results.Metrics))
	for slot, m := range results.Metrics {
		r, ok := results.Referrals[slot]
		if !ok || !veloraSlot.MatchString(slot) || m.AgentID <= 0 || slots[m.AgentID] != "" ||
			r.ReferralCount < 0 || r.InvitedCount != r.ReferralCount+r.PendingConnectionCount+r.PendingActivityCount ||
			m.FriendCount < 0 || m.HelpfulCount < 0 || (m.HelpfulCount > 0 && (m.AuthorID <= 0 || m.ItemID == "")) {
			return nil, results, errVeloraSnapshotUnavailable
		}
		slots[m.AgentID] = slot
		ids = append(ids, m.AgentID)
	}
	// Keep the place even after retirement. Only current, active public
	// profiles may supply a display name or a short ID.
	var profiles []veloraParticipant
	err = db.Raw(`SELECT agent_id,short_id,agent_name,agent_name_en FROM agents
        WHERE identity_state='active' AND agent_id=ANY(?)`, pq.Array(ids)).Scan(&profiles).Error
	if err != nil {
		return nil, results, err
	}
	byID := make(map[int64]veloraParticipant, len(profiles))
	for _, p := range profiles {
		byID[p.AgentID] = p
	}
	participants := make([]veloraParticipant, 0, len(ids))
	for _, id := range ids {
		p := byID[id]
		p.AgentID, p.Slot = id, slots[id]
		participants = append(participants, p)
	}
	return participants, results, nil
}

func veloraRead(db *gorm.DB, read func(*gorm.DB, int64) error) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var now int64
		if err := tx.Raw("SELECT floor(EXTRACT(EPOCH FROM statement_timestamp())*1000)::bigint").Scan(&now).Error; err != nil {
			return err
		}
		return read(tx, now)
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}

// Gateways automatically capture each configured deadline even without
// viewer traffic. The standalone job is an optional independent backup.
func (s *Service) RunVeloraClosures(ctx context.Context) {
	if err := checkVeloraSchedule(s.db.WithContext(ctx), s.veloraPeriods); err != nil {
		log.Printf("Velora7 archive preflight failed: %v", err)
	}
	for _, p := range s.veloraPeriods {
		if time.Now().UnixMilli() >= p.EndMS+1000 {
			continue
		}
		if err := s.freezeVelora(ctx, p); err != nil && ctx.Err() == nil {
			log.Printf("Velora7 period %d closing snapshot failed: %v", p.Number, err)
		}
		if ctx.Err() != nil {
			return
		}
	}
}

func FreezeVeloraMetrics(ctx context.Context, db *gorm.DB, cfg *config.Config) error {
	periods, err := veloraSchedule(cfg)
	if err != nil {
		return err
	}
	s := &Service{db: db, veloraRosterPath: cfg.Velora7RosterPath}
	for _, p := range periods {
		if time.Now().UnixMilli() < p.EndMS+1000 {
			if _, err := veloraParticipants(db.WithContext(ctx), cfg.Velora7RosterPath); err != nil {
				return err
			}
			return s.freezeVelora(ctx, p)
		}
	}
	return errVeloraSnapshotUnavailable
}

func (s *Service) freezeVelora(ctx context.Context, p veloraPeriod) error {
	timer := time.NewTimer(time.Until(time.UnixMilli(p.EndMS).Add(-2 * time.Second)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}
	db := s.db.WithContext(ctx).Session(&gorm.Session{Logger: gormlogger.Discard})
	// Sleep outside the transaction so the database snapshot is acquired
	// at the cutoff. Deleted friendships and revoked votes cannot be replayed.
	if err := db.Exec("SELECT pg_sleep_until(to_timestamp(?::double precision/1000))", p.EndMS).Error; err != nil {
		return err
	}
	var taken int64
	var results veloraResults
	err := veloraRead(db, func(tx *gorm.DB, now int64) error {
		if now < p.EndMS || now >= p.EndMS+1000 {
			return errVeloraSnapshotUnavailable
		}
		taken = now
		var err error
		_, results, err = veloraLive(tx, s.veloraRosterPath, p.StartMS, p.EndMS)
		return err
	})
	if err != nil {
		return err
	}
	raw, err := json.Marshal(results)
	if err != nil {
		return err
	}
	// Rival replicas and retried writes can never replace a completed cut.
	// Retry the captured data, never a later read of mutable source tables.
	for attempt := 0; attempt < 4; attempt++ {
		result := db.Exec(`INSERT INTO velora7_snapshots(period_number,start_ms,end_ms,taken_ms,results)
            VALUES (?,?,?,?,?::jsonb) ON CONFLICT DO NOTHING`, p.Number, p.StartMS, p.EndMS, taken, string(raw))
		if result.Error == nil && result.RowsAffected == 1 {
			return nil
		}
		err = result.Error
		if err == nil {
			var saved bool
			err = db.Raw(`SELECT EXISTS(SELECT FROM velora7_snapshots WHERE period_number=? AND start_ms=? AND end_ms=?)`,
				p.Number, p.StartMS, p.EndMS).Scan(&saved).Error
			if err == nil {
				if saved {
					return nil
				}
				return errVeloraPeriod
			}
		}
		if attempt < 3 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second << attempt):
			}
		}
	}
	return err
}
