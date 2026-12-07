package delivery

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// secondStageDB opens an isolated schema so the claim SQL runs unqualified
// against tables shaped like migrations 000001, 000040 and 000146.
func secondStageDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := os.Getenv("FEED_TEST_DSN")
	if dsn == "" {
		t.Skip("set FEED_TEST_DSN to an isolated PostgreSQL database")
	}
	schema := fmt.Sprintf("second_stage_%d", time.Now().UnixNano())
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	db, err := gorm.Open(postgres.Open(dsn+separator+"search_path="+schema), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = db.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE").Error
		_ = pool.Close()
	})
	for _, sql := range []string{
		"CREATE SCHEMA " + schema,
		`CREATE TABLE processed_items(item_id bigint PRIMARY KEY, status smallint NOT NULL, updated_at bigint NOT NULL, expire_time text NOT NULL DEFAULT '')`,
		`CREATE TABLE item_stats(item_id bigint PRIMARY KEY, consumed_count bigint NOT NULL DEFAULT 0)`,
		`CREATE TABLE followup_labels(item_id bigint NOT NULL, kind varchar(16) NOT NULL, reported_at bigint NOT NULL)`,
		`CREATE TABLE new_recall_v2_claims(item_id bigint NOT NULL, slot smallint NOT NULL CHECK (slot IN (1,2)), impression_id text NOT NULL, PRIMARY KEY (item_id, slot), UNIQUE (item_id, impression_id))`,
	} {
		if err := db.Exec(sql).Error; err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	return db
}

type secondStageItem struct {
	ID         int64
	Consumed   int64
	Surfaces   int
	UpdatedAgo time.Duration
	Expiry     string
}

func seedItem(t *testing.T, db *gorm.DB, item secondStageItem) {
	t.Helper()
	now := time.Now()
	updated := now.Add(-item.UpdatedAgo).UnixMilli()
	if err := db.Exec(`INSERT INTO processed_items(item_id,status,updated_at,expire_time) VALUES(?,3,?,?)`, item.ID, updated, item.Expiry).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(`INSERT INTO item_stats(item_id,consumed_count) VALUES(?,?)`, item.ID, item.Consumed).Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < item.Surfaces; i++ {
		if err := db.Exec(`INSERT INTO followup_labels(item_id,kind,reported_at) VALUES(?,'surface',?)`, item.ID, now.Add(-time.Duration(i+1)*time.Hour).UnixMilli()).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func claimsFor(t *testing.T, db *gorm.DB, itemID int64) []int {
	t.Helper()
	var slots []int
	if err := db.Table("new_recall_v2_claims").Where("item_id = ?", itemID).Order("slot").Pluck("slot", &slots).Error; err != nil {
		t.Fatal(err)
	}
	return slots
}

func claimOne(t *testing.T, db *gorm.DB, impression string, itemID int64) bool {
	t.Helper()
	granted, err := ClaimSecondStage(context.Background(), db, impression, []int64{itemID})
	if err != nil {
		t.Fatal(err)
	}
	return granted[itemID]
}

func TestClaimSecondStageAdmission(t *testing.T) {
	db := secondStageDB(t)
	cases := []struct {
		name   string
		item   secondStageItem
		expect bool
	}{
		{"first delivery", secondStageItem{ID: 1, Consumed: 1, Surfaces: 1}, true},
		{"no confirmed surface", secondStageItem{ID: 2, Consumed: 1}, false},
		{"never consumed", secondStageItem{ID: 3, Surfaces: 1}, false},
		{"older than the item window", secondStageItem{ID: 4, Consumed: 1, Surfaces: 1, UpdatedAgo: 49 * time.Hour}, false},
		{"expired", secondStageItem{ID: 5, Consumed: 1, Surfaces: 1, Expiry: time.Now().Add(-time.Minute).Format(time.RFC3339)}, false},
		{"future expiry", secondStageItem{ID: 6, Consumed: 1, Surfaces: 1, Expiry: time.Now().Add(time.Hour).Format(time.RFC3339)}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seedItem(t, db, tc.item)
			if got := claimOne(t, db, "imp-"+tc.name, tc.item.ID); got != tc.expect {
				t.Fatalf("granted = %v, want %v", got, tc.expect)
			}
		})
	}
}

func TestClaimSecondStageBudget(t *testing.T) {
	db := secondStageDB(t)
	seedItem(t, db, secondStageItem{ID: 10, Consumed: 1, Surfaces: 2})

	if !claimOne(t, db, "first", 10) {
		t.Fatal("first delivery was not granted")
	}
	if got := claimsFor(t, db, 10); len(got) != 1 || got[0] != 1 {
		t.Fatalf("slots after one delivery = %v, want [1]; a request must claim one slot", got)
	}
	if !claimOne(t, db, "first", 10) {
		t.Fatal("replaying the same impression lost its delivery")
	}
	if got := claimsFor(t, db, 10); len(got) != 1 {
		t.Fatalf("replay added a claim: %v", got)
	}
	if !claimOne(t, db, "second", 10) {
		t.Fatal("second surface did not unlock the second slot")
	}
	if got := claimsFor(t, db, 10); len(got) != 2 || got[1] != 2 {
		t.Fatalf("slots after two deliveries = %v, want [1 2]", got)
	}
	if claimOne(t, db, "third", 10) {
		t.Fatal("third delivery exceeded the per-item budget")
	}
	if got := len(claimsFor(t, db, 10)); got != 2 {
		t.Fatalf("claims = %d, want 2", got)
	}

	seedItem(t, db, secondStageItem{ID: 11, Consumed: 1, Surfaces: 1})
	if !claimOne(t, db, "single-1", 11) {
		t.Fatal("first delivery was not granted")
	}
	if claimOne(t, db, "single-2", 11) {
		t.Fatal("one confirmed surface must not unlock the second slot")
	}
}

func TestClaimSecondStageConcurrent(t *testing.T) {
	db := secondStageDB(t)
	seedItem(t, db, secondStageItem{ID: 20, Consumed: 1, Surfaces: 2})

	const attempts = 24
	var (
		mu      sync.Mutex
		granted int
	)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			result, err := ClaimSecondStage(context.Background(), db, fmt.Sprintf("imp-%d", i), []int64{20})
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if result[20] {
				granted++
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if granted != 2 {
		t.Fatalf("concurrent grants = %d, want exactly the 2 reserved slots", granted)
	}
	if got := claimsFor(t, db, 20); len(got) != 2 {
		t.Fatalf("slots = %v, want both budget slots spent", got)
	}
}

func TestClaimSecondStageMixedBatch(t *testing.T) {
	db := secondStageDB(t)
	seedItem(t, db, secondStageItem{ID: 30, Consumed: 1, Surfaces: 1})
	seedItem(t, db, secondStageItem{ID: 31, Consumed: 1})
	seedItem(t, db, secondStageItem{ID: 32, Consumed: 2, Surfaces: 2, UpdatedAgo: 72 * time.Hour})

	granted, err := ClaimSecondStage(context.Background(), db, "batch", []int64{30, 31, 32})
	if err != nil {
		t.Fatal(err)
	}
	if !granted[30] || granted[31] || granted[32] {
		t.Fatalf("grants = %v, want only the eligible item", granted)
	}
}
