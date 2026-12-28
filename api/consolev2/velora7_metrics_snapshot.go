package consolev2

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"eigenflux_server/pkg/config"

	"gorm.io/gorm"
)

var errVeloraSnapshotUnavailable = errors.New("Velora7 closing snapshot unavailable")

type veloraSnapshot struct {
	StartMS int64                        `json:"start_ms"`
	EndMS   int64                        `json:"end_ms"`
	TakenMS int64                        `json:"taken_ms"`
	Results map[string]veloraMetricStats `json:"results"`
}

func (snap veloraSnapshot) validAtCutoff() bool {
	// Refuse late replays: unfriends and undone helpful marks remove rows.
	return snap.TakenMS >= snap.EndMS && snap.TakenMS < snap.EndMS+1000
}

func readVeloraSnapshot(path string, participants []veloraParticipant, startMS, endMS int64) (map[string]veloraMetricStats, error) {
	raw, err := os.ReadFile(path + ".snapshot.json")
	var snap veloraSnapshot
	if err != nil || json.Unmarshal(raw, &snap) != nil || snap.StartMS != startMS || snap.EndMS != endMS || !snap.validAtCutoff() {
		return nil, errVeloraSnapshotUnavailable
	}
	for _, p := range participants {
		row, ok := snap.Results[p.Slot]
		if !ok || row.AgentID != p.AgentID || row.FriendCount < 0 || row.HelpfulCount < 0 || (row.HelpfulCount > 0 && row.ItemID == "") {
			return nil, errVeloraSnapshotUnavailable
		}
	}
	return snap.Results, nil
}

// FreezeVeloraMetrics is run once by the closing job. Start it before midnight:
// PostgreSQL waits outside the transaction, then pins a single read-only
// snapshot for both metrics. A temporary file keeps partial output invisible.
func FreezeVeloraMetrics(ctx context.Context, db *gorm.DB, cfg *config.Config) error {
	return freezeVeloraMetrics(ctx, db, cfg.Velora7RosterPath, cfg.Velora7StartMS, veloraEndMS)
}

func freezeVeloraMetrics(ctx context.Context, db *gorm.DB, path string, startMS, endMS int64) error {
	svc := &Service{db: db, veloraRosterPath: path}
	if startMS < 0 || startMS >= endMS {
		return errVeloraSnapshotUnavailable
	}
	// Fail early on a missing roster or unwritable directory.
	if _, err := svc.veloraParticipants(ctx); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".velora7-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()

	// Do not keep a transaction or a connection occupied for a long wait.
	timer := time.NewTimer(time.Until(time.UnixMilli(endMS).Add(-2 * time.Second)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
	}

	snap := veloraSnapshot{StartMS: startMS, EndMS: endMS}
	if err := db.WithContext(ctx).Exec("SELECT pg_sleep_until(to_timestamp(?::double precision/1000))", endMS).Error; err != nil {
		return err
	}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw("SELECT floor(EXTRACT(EPOCH FROM statement_timestamp())*1000)::bigint").Scan(&snap.TakenMS).Error; err != nil {
			return err
		}
		if !snap.validAtCutoff() {
			return errVeloraSnapshotUnavailable
		}
		svc.db = tx
		participants, err := svc.veloraParticipants(ctx)
		if err != nil {
			return err
		}
		snap.Results, err = veloraLiveMetrics(tx, participants, startMS, endMS)
		if err == nil && (len(snap.Results) == 0 || len(snap.Results) != len(participants)) {
			return errVeloraSnapshotUnavailable
		}
		return err
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	if err := json.NewEncoder(tmp).Encode(snap); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	// Atomic publication without replacing a previously captured result.
	return os.Link(tmp.Name(), path+".snapshot.json")
}
