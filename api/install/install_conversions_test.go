package install

import (
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestDeepConversionClaimsRequireInstallAndNewAgent(t *testing.T) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := gdb.AutoMigrate(&Token{}); err != nil {
		t.Fatal(err)
	}
	if err := gdb.Exec("CREATE TABLE agents (agent_id BIGINT PRIMARY KEY, acquisition_channel TEXT DEFAULT '', created_at BIGINT NOT NULL)").Error; err != nil {
		t.Fatal(err)
	}

	type claim func(*gorm.DB, string) (bool, *Token, error)
	claims := []struct {
		media string
		claim claim
	}{
		{"Bilibili", func(db *gorm.DB, ref string) (bool, *Token, error) {
			return claimBilibiliCallback(db, ref, bilibiliEventClueValid)
		}},
		{"Xiaohongshu", func(db *gorm.DB, ref string) (bool, *Token, error) {
			return ClaimCallback(db, ref, EventInstall)
		}},
		{"Xingtu", func(db *gorm.DB, ref string) (bool, *Token, error) {
			return claimXingtuCallback(db, ref, "1")
		}},
		{"Ocean Engine H5", func(db *gorm.DB, ref string) (bool, *Token, error) {
			return claimOceanengineCallback(db, ref, oceanengineDestinationH5, oceanengineEventCustomerEffective)
		}},
		{"Ocean Engine omnichannel", func(db *gorm.DB, ref string) (bool, *Token, error) {
			return claimOceanengineCallback(db, ref, oceanengineDestinationOmnichannel, oceanengineEventCustomerEffective)
		}},
		{"X", ClaimXInstallCallback},
		{"Google Ads", ClaimGoogleAdsInstallCallback},
		{"Meta", func(db *gorm.DB, ref string) (bool, *Token, error) {
			tok, _, err := claimMetaCallback(db, ref, metaInstallEvent)
			return tok != nil, tok, err
		}},
	}
	for i, first := range []string{"install", "provision"} {
		t.Run(first+" first", func(t *testing.T) {
			ref := NewToken()
			now := time.Now().UnixMilli()
			tok := &Token{Token: ref, Channel: "facebook", CreatedAt: now - 60_000,
				ClickID: "xhs", Twclid: "x", Gclid: "google", BilibiliTrackID: "bili",
				XingtuClickID: "xingtu", OceanengineClickID: "ocean", MetaFbp: "fb.1.1.1"}
			if err := CreateToken(gdb, tok); err != nil {
				t.Fatal(err)
			}
			install := func() {
				t.Helper()
				if converted, _, err := ReportInstall(gdb, ref); err != nil || !converted {
					t.Fatalf("report converted=%v: %v", converted, err)
				}
			}
			provision := func() {
				t.Helper()
				if err := gdb.Transaction(func(tx *gorm.DB) error {
					agentID := int64(i + 1)
					if err := tx.Exec("INSERT INTO agents (agent_id, created_at) VALUES (?, ?)", agentID, now).Error; err != nil {
						return err
					}
					_, err := BindProvisionedAgent(tx, ref, agentID, now)
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			check := func(want bool) {
				t.Helper()
				for _, provider := range claims {
					won, row, err := provider.claim(gdb, ref)
					if err != nil || won != want {
						t.Errorf("%s claim=%v, want %v: %v", provider.media, won, want, err)
					}
					if won && (row == nil || row.ReportedAt <= 0 || row.ProvisionedAt != now) {
						t.Errorf("%s claimed without both stored signals: %+v", provider.media, row)
					}
				}
			}

			check(false)
			if first == "install" {
				install()
				check(false)
				provision()
			} else {
				provision()
				check(false)
				install()
			}
			check(true)
			check(false)
		})
	}
}

func TestXHSInstallFailureReleasesOnlyCurrentLease(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&Token{}); err != nil {
		t.Fatal(err)
	}
	ref := NewToken()
	if err := CreateToken(db, &Token{Token: ref, ClickID: "click", ReportedAt: 1, ProvisionedAt: 2}); err != nil {
		t.Fatal(err)
	}
	claim := func(want bool) *Token {
		t.Helper()
		won, tok, err := ClaimCallback(db, ref, EventInstall)
		if err != nil || won != want {
			t.Fatalf("claim = %v, want %v, err = %v", won, want, err)
		}
		return tok
	}
	record := func(code int, at int64) {
		t.Helper()
		if err := SetCallbackCode(db, ref, EventInstall, code, at); err != nil {
			t.Fatal(err)
		}
	}
	first := claim(true)
	record(-2, first.Cb102SentAt-1)
	claim(false)
	record(-2, first.Cb102SentAt)
	retry := claim(true)
	record(0, retry.Cb102SentAt)
	record(-2, retry.Cb102SentAt)
	claim(false)
}
