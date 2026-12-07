package consolev2retention

import (
	"os"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestGrowthRetentionPostgres(t *testing.T) {
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN required")
	}
	g, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, _ := g.DB()
	pool.SetMaxOpenConns(1)
	t.Cleanup(func() { pool.Close() })
	tx := g.Begin()
	t.Cleanup(func() { tx.Rollback() })
	exec := func(sql string, args ...interface{}) {
		t.Helper()
		if err := tx.Exec(sql, args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TEMP TABLE growth_events(id integer,event_at bigint)`)
	exec(`CREATE TEMP TABLE growth_install_executions(id integer,started_at bigint,ended_at bigint)`)
	exec(`CREATE TEMP TABLE growth_identity_heads(id integer,updated_at bigint)`)
	now := time.Now().UnixMilli()
	old := now - 91*DayMS
	exec(`INSERT INTO growth_events VALUES(1,?),(2,?)`, old, now)
	exec(`INSERT INTO growth_install_executions VALUES(1,?,NULL),(2,?,?),(3,?,?)`, old, old, old, now, now)
	exec(`INSERT INTO growth_identity_heads VALUES(1,?),(2,?)`, old, now)
	for _, job := range Jobs() {
		if job.Name != "growth_events" && job.Name != "growth_executions" && job.Name != "growth_identity_heads" {
			continue
		}
		first := tx.Exec(job.SQL, 1)
		if first.Error != nil || first.RowsAffected != 1 {
			t.Fatalf("%s: %v rows=%d", job.Name, first.Error, first.RowsAffected)
		}
		exec(job.SQL, 10)
	}
	for _, table := range []string{"growth_events", "growth_install_executions", "growth_identity_heads"} {
		var n int64
		if err := tx.Table(table).Count(&n).Error; err != nil || n != 1 {
			t.Fatalf("%s retained %d: %v", table, n, err)
		}
	}
}
