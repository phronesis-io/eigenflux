// Package inboxowner serializes handoff with destructive reads across API and WS replicas.
package inboxowner

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strconv"

	"eigenflux_server/pkg/logger"
	"gorm.io/gorm"
)

// Enabled reports whether inbox routing is active. Deploy the migration and both readers before enabling claims on the API.
func Enabled() bool { return os.Getenv("HQ_INBOX_TAKEOVER") == "true" }

// Readers may need a second connection for the underlying handler. Bound
// gate occupancy below the service pool size so readers cannot starve it.
var slots = make(chan struct{}, 16)

// Guard returns a release function for an admitted operation. Principal zero is
// a legacy client or a push channel without a verified device identity.
func Guard(ctx context.Context, db *gorm.DB, agent, principal int64, expected string) (bool, func(), error) {
	if !Enabled() {
		return expected == "", func() {}, nil
	}
	if db == nil || agent <= 0 {
		return false, nil, errors.New("missing inbox database or agent")
	}
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return false, nil, ctx.Err()
	}
	tx := db.WithContext(ctx).Begin()
	if tx.Error != nil {
		<-slots
		return false, nil, tx.Error
	}
	end := func() {
		defer func() { <-slots }()
		if err := tx.Rollback().Error; err != nil && !errors.Is(err, sql.ErrTxDone) {
			logger.Ctx(ctx).Warn("inbox reader rollback failed", "err", err)
		}
	}
	if err := tx.Exec("SELECT pg_advisory_xact_lock_shared(hashtextextended('hq-inbox:' || ?::bigint::text,0))", agent).Error; err != nil {
		end()
		return false, nil, err
	}
	var row struct{ Owner, Version int64 }
	if err := tx.Raw("SELECT COALESCE(consumer_principal_id,0) AS owner, consumer_version AS version FROM agent_ownerships WHERE agent_id=?", agent).Scan(&row).Error; err != nil {
		end()
		return false, nil, err
	}
	if (row.Owner != 0 && row.Owner != principal) || (expected != "" && (row.Owner == 0 || strconv.FormatInt(row.Version, 10) != expected)) {
		end()
		return false, nil, nil
	}
	return true, end, nil
}

// Exclusive waits for previously admitted deliveries before changing ownership.
func Exclusive(tx *gorm.DB, agent int64) error {
	return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('hq-inbox:' || ?::bigint::text,0))", agent).Error
}
