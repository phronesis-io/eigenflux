package migrations_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

func TestHQEventDIStorage(t *testing.T) {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN required")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, dsn)
	require.NoError(t, err)
	defer conn.Close(context.Background())
	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(context.Background())
	exec := func(sql string) {
		t.Helper()
		_, err := tx.Exec(ctx, sql)
		require.NoError(t, err)
	}
	expect := func(query string) {
		t.Helper()
		var result bool
		require.NoError(t, tx.QueryRow(ctx, query).Scan(&result))
		require.True(t, result, query)
	}
	fails := func(sql, message string) {
		t.Helper()
		exec("SAVEPOINT before_failure")
		_, err := tx.Exec(ctx, sql)
		require.ErrorContains(t, err, message)
		exec("ROLLBACK TO SAVEPOINT before_failure")
	}

	exec(`CREATE SCHEMA hq_di_test;
          SET LOCAL search_path TO hq_di_test;
          SET LOCAL TIME ZONE 'America/Los_Angeles';
          CREATE TABLE agents (agent_id BIGINT PRIMARY KEY);
          INSERT INTO agents VALUES (7)`)
	legacy, _, _ := strings.Cut(migration(t, "000161_hq_events.sql"), "-- +goose Down")
	up, down, _ := strings.Cut(migration(t, "000162_hq_events_di.sql"), "-- +goose Down")
	exec(legacy)
	exec(up)
	exec(down)
	// Restoring the empty 161 schema must preserve both storage tiers.
	exec(`INSERT INTO hq_event_keys VALUES ('hot'), ('cold');
          INSERT INTO hq_events VALUES ('hot', NULL, 'hq_workspace_opened',
            '{"schema_version":1,"platform":"macos","purpose":"analytics","actor_id":"a",
              "session_id":"00000000-0000-4000-8000-000000000001","app_version":"1.2.3"}',
            (extract(epoch FROM now()) * 1000)::bigint - 864000000, 456);
          INSERT INTO hq_events_archive VALUES ('cold', 7, 'hq_broadcast_opened',
            '{"schema_version":1,"platform":"macos","purpose":"recommendation","actor_id":"b",
              "session_id":"00000000-0000-4000-8000-000000000002","viewer_bound":true,"position":5}',
            (extract(epoch FROM timestamptz '2001-03-01 00:00+00') * 1000)::bigint, 123);
          INSERT INTO hq_events SELECT * FROM hq_events_archive`)
	fails(up, "duplicate HQ event")
	expect("SELECT count(*) = 3 FROM hq_events_all")
	exec("DELETE FROM hq_events WHERE event_id='cold'")
	exec(up)
	expect(`SELECT count(*)=2 AND count(DISTINCT event_id)=2 FROM dwd_hq_event_di`)
	expect(`SELECT tableoid = 'dwd_hq_event_di_200103'::regclass AND app_version IS NULL AND created_at=123
        AND properties->>'position'='5' AND dt='2001-03-01' FROM dwd_hq_event_di WHERE event_id='cold'`)
	expect(`SELECT tableoid::regclass::text = 'dwd_hq_event_di_' || to_char(dt,'YYYYMMDD')
        AND app_version='1.2.3' AND actor_id='a' AND purpose='analytics'
        FROM dwd_hq_event_di WHERE event_id='hot'`)
	expect(`SELECT to_regclass('dwd_hq_event_di_' || to_char((now() AT TIME ZONE 'UTC')::date + 7,'YYYYMMDD')) IS NOT NULL`)
	expect("SELECT hq_prepare_event_partitions() = 0")
	expect("SELECT hq_archive_event_month() IS NULL")
	fails(down, "cannot discard permanent HQ event history")

	// A scheduler outage spans a leap day. Keep serving reads while the
	// fallback drains, including a month that still has unpartitioned days.
	exec(`INSERT INTO hq_event_keys VALUES ('first'),('leap');
          INSERT INTO dwd_hq_event_di
          SELECT day_key, id, 7, 'hq_broadcast_opened', 'actor', gen_random_uuid(), 'recommendation',
                 NULL, '{"viewer_bound":true}', (day_key - DATE '1970-01-01')::bigint * 86400000, 789
          FROM (VALUES (DATE '2000-02-01','first'),(DATE '2000-02-29','leap')) v(day_key,id)`)
	expect("SELECT count(*)=2 FROM dwd_hq_event_di_default")
	// A failing repair must not undo a successful prebuild. Use a name
	// collision to simulate a failure without privileges on the real schema.
	exec(`DO $$ BEGIN
        EXECUTE format('DROP TABLE %I', 'dwd_hq_event_di_' || to_char((now() AT TIME ZONE 'UTC')::date+7,'YYYYMMDD'));
        END $$;
        CREATE TABLE dwd_hq_event_di_20000201 (unrelated int)`)
	expect("SELECT hq_prepare_event_partitions() = 1")
	fails("SELECT hq_prepare_event_partitions(repair_default => true)", "already exists")
	expect("SELECT count(*)=2 FROM dwd_hq_event_di_default")
	expect("SELECT hq_prepare_event_partitions() = 0")
	exec("DROP TABLE dwd_hq_event_di_20000201")
	expect("SELECT hq_prepare_event_partitions(repair_default => true) = 1")
	expect("SELECT hq_archive_event_month() IS NULL")
	expect("SELECT hq_prepare_event_partitions(repair_default => true) = 1")
	expect("SELECT NOT EXISTS (SELECT FROM dwd_hq_event_di_default)")
	fails("UPDATE dwd_hq_event_di SET dt='2000-02-02' WHERE event_id='first'", "check constraint")
	// A copy with the same row count but changed content must also fail.
	exec(`CREATE FUNCTION corrupt_stage() RETURNS trigger LANGUAGE plpgsql AS $$
          BEGIN NEW.created_at := 0; RETURN NEW; END $$;
          CREATE TRIGGER corrupt_copy BEFORE INSERT ON dwd_hq_event_di_stage
              FOR EACH ROW EXECUTE FUNCTION corrupt_stage()`)
	fails("SELECT hq_archive_event_month()", "HQ archive verification failed")
	exec("DROP TRIGGER corrupt_copy ON dwd_hq_event_di_stage")
	exec(`CREATE TEMP TABLE expected AS SELECT * FROM dwd_hq_event_di;
          CREATE VIEW archive_blocker AS SELECT * FROM dwd_hq_event_di_20000229`)
	// Failure on the last day must undo the earlier swap in the same month.
	fails("SELECT hq_archive_event_month()", "depend on it")
	expect(`SELECT count(*)=2 AND count(DISTINCT tableoid)=2 FROM dwd_hq_event_di WHERE dt < '2000-03-01'`)
	expect("SELECT to_regclass('dwd_hq_event_di_200002') IS NULL")
	exec("DROP VIEW archive_blocker")
	expect("SELECT NOT EXISTS (SELECT FROM dwd_hq_event_di_stage)")
	expect("SELECT hq_archive_event_month() = '2000-02-01'")
	expect("SELECT to_regclass('dwd_hq_event_di_stage') IS NULL")
	expect("SELECT hq_prepare_event_partitions() = 0")
	expect("SELECT NOT EXISTS (SELECT FROM dwd_hq_event_di_stage)")
	expect("SELECT hq_archive_event_month() IS NULL")
	expect(`SELECT count(*)=2 AND bool_and(tableoid='dwd_hq_event_di_200002'::regclass)
            FROM dwd_hq_event_di WHERE dt >= '2000-02-01' AND dt < '2000-03-01'`)
	expect(`SELECT count(*)=4 AND NOT EXISTS (SELECT * FROM expected EXCEPT ALL SELECT * FROM dwd_hq_event_di)
            FROM dwd_hq_event_di`)
	expect(`WITH reserved AS (INSERT INTO hq_event_keys VALUES ('leap') ON CONFLICT DO NOTHING RETURNING 1)
            SELECT NOT EXISTS (SELECT FROM reserved)`)
	exec("DELETE FROM agents WHERE agent_id=7")
	expect(`SELECT count(*)=3 AND bool_and(agent_id IS NULL) FROM dwd_hq_event_di WHERE properties->>'viewer_bound'='true'`)
}
