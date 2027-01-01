package consolev2retention

import (
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestPostgresHQEventsArchive(t *testing.T) {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN required")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	defer conn.Close(ctx)
	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx)
	exec := func(sql string, args ...any) int64 {
		t.Helper()
		tag, err := tx.Exec(ctx, sql, args...)
		require.NoError(t, err)
		return tag.RowsAffected()
	}
	check := func(hot, archived string) {
		t.Helper()
		var gotHot, gotArchived string
		err := tx.QueryRow(ctx, `SELECT
			(SELECT string_agg(event_id, ',' ORDER BY event_id) FROM hq_events),
			COALESCE((SELECT string_agg(event_id, ',' ORDER BY event_id) FROM hq_events_archive), '')`).
			Scan(&gotHot, &gotArchived)
		require.NoError(t, err)
		require.Equal(t, hot, gotHot)
		require.Equal(t, archived, gotArchived)
	}
	exec(`CREATE TEMP TABLE hq_events (
		event_id varchar PRIMARY KEY, agent_id bigint, event_type varchar NOT NULL,
		properties jsonb NOT NULL, event_at bigint NOT NULL, created_at bigint NOT NULL
	)`)
	exec(`CREATE TEMP TABLE hq_events_archive (LIKE hq_events INCLUDING ALL)`)
	move := archiveHQEvents(2)
	// Even very old records stay hot until the volume limit is exceeded.
	exec(`INSERT INTO hq_events VALUES
		('z', NULL, 'hq_chat_created', '{}', 1, 10), ('d', NULL, 'hq_chat_created', '{}', 2, 9)`)
	require.Zero(t, exec(move, 3))
	check("d,z", "")
	exec(`INSERT INTO hq_events VALUES
		('c', NULL, 'hq_chat_created', '{}', 3, 9), ('b', NULL, 'hq_chat_created', '{}', 4, 9),
		('a', 42, 'hq_broadcast_opened', '{"item_id":"77"}', 5, 9)`)

	// A conflicting archive row must fail the batch without losing the originals.
	exec("SAVEPOINT collision")
	exec("INSERT INTO hq_events_archive SELECT * FROM hq_events WHERE event_id='b'")
	_, err = tx.Exec(ctx, move, 2)
	var conflict *pgconn.PgError
	require.ErrorAs(t, err, &conflict)
	require.Equal(t, "23505", conflict.Code)
	exec("ROLLBACK TO SAVEPOINT collision")
	check("a,b,c,d,z", "")

	// Ties break by ID, independently of the client clock and insertion order.
	require.Equal(t, int64(1), exec(move, 1))
	check("b,c,d,z", "a")
	var intact bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT agent_id=42 AND event_type='hq_broadcast_opened'
		AND properties='{"item_id":"77"}'::jsonb AND event_at=5 AND created_at=9
		FROM hq_events_archive WHERE event_id='a'`).Scan(&intact))
	require.True(t, intact)
	require.Equal(t, int64(2), exec(move, 10))
	require.Zero(t, exec(move, 10))
	check("d,z", "a,b,c")
}
