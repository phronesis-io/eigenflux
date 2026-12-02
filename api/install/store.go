package install

import (
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// ErrTokenNotFound is returned by ReportInstall when the token doesn't exist.
var ErrTokenNotFound = errors.New("token not found")

// CreateToken inserts a freshly minted token row.
func CreateToken(db *gorm.DB, t *Token) error {
	if t.CreatedAt == 0 {
		t.CreatedAt = time.Now().UnixMilli()
	}
	if t.Status == "" {
		t.Status = StatusPending
	}
	return db.Create(t).Error
}

// MarkFetched stamps fetched_at the first time the /r/<ref> bootstrap is read
// (idempotent: only the first fetch sets it). Returns the row, or (nil, nil)
// when the ref doesn't exist.
func MarkFetched(db *gorm.DB, ref string) (*Token, error) {
	if err := db.Model(&Token{}).
		Where("token = ? AND fetched_at = 0", ref).
		Update("fetched_at", time.Now().UnixMilli()).Error; err != nil {
		return nil, err
	}
	var t Token
	err := db.Where("token = ?", ref).First(&t).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// MarkCopied stamps copied_at the first time the visitor copies the install
// command on the landing page and reports whether this request stamped it.
// An unknown ref returns no row and no first copy.
func MarkCopied(db *gorm.DB, ref string) (*Token, bool, error) {
	result := db.Model(&Token{}).
		Where("token = ? AND copied_at = 0", ref).
		Update("copied_at", time.Now().UnixMilli())
	if result.Error != nil {
		return nil, false, result.Error
	}
	var t Token
	err := db.Where("token = ?", ref).First(&t).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return &t, result.RowsAffected == 1, nil
}

// callbackCols returns the (code, sent_at) column names for an event type. The
// values are a fixed whitelist (never user input), so embedding them in SQL is
// safe. Any non-102 value maps to the 101 columns.
func callbackCols(eventType string) (codeCol, sentCol string) {
	if eventType == EventInstall {
		return "cb102_code", "cb102_sent_at"
	}
	return "cb101_code", "cb101_sent_at"
}

// provisionedInstallSignal is enforced by the same UPDATE that acquires the
// callback claim. Checking only in the caller could miss concurrent signals.
const provisionedInstallSignal = "reported_at > 0 AND provisioned_at > 0"

// ClaimCallback claims the right to send the eventType platform callback for ref
// and stamps the attempt time. It claims only while that event's callback has not
// yet succeeded (its code <> 0), so a failed attempt is retried by a later trigger
// while a success (code 0) is terminal. The two events (101 copy, 102 install)
// live in independent columns and are claimed independently. Mirrors the
// RowsAffected-as-lock pattern. Returns won=false when the ref is absent, carries
// no platform click id, or that event already succeeded.
func ClaimCallback(db *gorm.DB, ref, eventType string) (won bool, t *Token, err error) {
	codeCol, sentCol := callbackCols(eventType)
	now := time.Now().UnixMilli()
	eligible := db.Model(&Token{}).
		Where(fmt.Sprintf("token = ? AND %s <> 0 AND (click_id <> '' OR twclid <> '')", codeCol), ref)
	if eventType == EventInstall {
		eligible = eligible.Where(provisionedInstallSignal).
			Where("cb102_sent_at = 0 OR cb102_sent_at < ?", now-time.Minute.Milliseconds())
	}
	res := eligible.Update(sentCol, now)
	if res.Error != nil {
		return false, nil, res.Error
	}
	if res.RowsAffected == 0 {
		return false, nil, nil
	}
	var loaded Token
	if err := db.Where("token = ?", ref).First(&loaded).Error; err != nil {
		return false, nil, err
	}
	if eventType == EventInstall {
		loaded.Cb102SentAt = now // Return the lease acquired by this attempt.
	}
	return true, &loaded, nil
}

// SetCallbackCode records the outcome of the eventType callback attempt for ref.
func SetCallbackCode(db *gorm.DB, ref, eventType string, code int, claimedAt int64) error {
	if eventType == EventInstall && code != 0 {
		return db.Model(&Token{}).
			Where("token = ? AND cb102_sent_at = ? AND cb102_code <> 0", ref, claimedAt).
			Updates(map[string]any{"cb102_code": code, "cb102_sent_at": 0}).Error
	}
	codeCol, _ := callbackCols(eventType)
	return db.Model(&Token{}).Where("token = ?", ref).Update(codeCol, code).Error
}

// ReportInstall records one report hit for token and returns whether this call
// was the conversion (the first report). The pending->installed flip is a
// single conditional UPDATE (the same RowsAffected-as-lock pattern as
// agti.LockAgentAnswers), so concurrent reports can't double-count a
// conversion. report_count is incremented on every hit for raw observability.
// Returns ErrTokenNotFound when the token doesn't exist.
func ReportInstall(db *gorm.DB, token string) (converted bool, t *Token, err error) {
	now := time.Now().UnixMilli()
	err = db.Transaction(func(tx *gorm.DB) error {
		// Atomic conversion flip: matches at most one row (the pending one).
		flip := tx.Model(&Token{}).
			Where("token = ? AND status = ?", token, StatusPending).
			Updates(map[string]interface{}{
				"status":       StatusInstalled,
				"reported_at":  now,
				"report_count": gorm.Expr("report_count + 1"),
			})
		if flip.Error != nil {
			return flip.Error
		}
		converted = flip.RowsAffected == 1
		if !converted {
			// Already installed (or otherwise non-pending): bump the raw
			// counter only. Zero rows here means the token doesn't exist.
			bump := tx.Model(&Token{}).
				Where("token = ?", token).
				Update("report_count", gorm.Expr("report_count + 1"))
			if bump.Error != nil {
				return bump.Error
			}
			if bump.RowsAffected == 0 {
				return ErrTokenNotFound
			}
		}
		var loaded Token
		if err := tx.Where("token = ?", token).First(&loaded).Error; err != nil {
			return err
		}
		t = &loaded
		return nil
	})
	if err != nil {
		return false, nil, err
	}
	return converted, t, nil
}

const xInstallCallbackLease = time.Minute

// xInstallCallbackClaimable reports whether a previous callback attempt has
// either never been claimed or its in-flight lease has expired. The database
// UPDATE in ClaimXInstallCallback applies this predicate atomically, so several
// duplicate install reports cannot concurrently send the same conversion.
func xInstallCallbackClaimable(sentAt, now int64) bool {
	return sentAt == 0 || sentAt < now-xInstallCallbackLease.Milliseconds()
}

func ClaimXAdsCallback(db *gorm.DB, ref string, event xAdsFunnelEvent) (won bool, t *Token, err error) {
	now := time.Now().UnixMilli()
	leaseCutoff := now - xInstallCallbackLease.Milliseconds()
	eligible := db.Model(&Token{}).
		Where(fmt.Sprintf("token = ? AND %s <> 0 AND twclid <> '' AND (%s = 0 OR %s < ?)", event.codeCol, event.sentCol, event.sentCol), ref, leaseCutoff)
	if event.codeCol == xAdsInstall.codeCol {
		eligible = eligible.Where(provisionedInstallSignal)
	}
	res := eligible.Update(event.sentCol, now)
	if res.Error != nil {
		return false, nil, res.Error
	}
	if res.RowsAffected == 0 {
		return false, nil, nil
	}
	var tok Token
	if err := db.Where("token = ?", ref).First(&tok).Error; err != nil {
		return false, nil, err
	}
	return true, &tok, nil
}

func SetXAdsCallbackCode(db *gorm.DB, ref string, event xAdsFunnelEvent, code int) error {
	return db.Model(&Token{}).Where("token = ?", ref).Update(event.codeCol, code).Error
}

func ClaimXInstallCallback(db *gorm.DB, ref string) (won bool, t *Token, err error) {
	return ClaimXAdsCallback(db, ref, xAdsInstall)
}

func SetXInstallCallbackCode(db *gorm.DB, ref string, code int) error {
	return SetXAdsCallbackCode(db, ref, xAdsInstall, code)
}

const googleAdsCallbackLease = time.Minute

func googleAdsCallbackClaimable(sentAt, now int64) bool {
	return sentAt == 0 || sentAt < now-googleAdsCallbackLease.Milliseconds()
}

func ClaimGoogleAdsInstallCallback(db *gorm.DB, ref string) (won bool, t *Token, err error) {
	now := time.Now().UnixMilli()
	leaseCutoff := now - googleAdsCallbackLease.Milliseconds()
	res := db.Model(&Token{}).Where("token = ? AND google_ads_cb_install_code <> 0 AND gclid <> '' AND (google_ads_cb_install_sent_at = 0 OR google_ads_cb_install_sent_at < ?)", ref, leaseCutoff).
		Where(provisionedInstallSignal).Update("google_ads_cb_install_sent_at", now)
	if res.Error != nil {
		return false, nil, res.Error
	}
	if res.RowsAffected == 0 {
		return false, nil, nil
	}
	var tok Token
	if err := db.Where("token = ?", ref).First(&tok).Error; err != nil {
		return false, nil, err
	}
	return true, &tok, nil
}

func SetGoogleAdsInstallCallbackCode(db *gorm.DB, ref string, code int) error {
	return db.Model(&Token{}).Where("token = ?", ref).Update("google_ads_cb_install_code", code).Error
}

const xingtuCallbackLease = time.Minute

func xingtuCallbackCols(eventType string) (codeCol, sentCol string) {
	if eventType == "1" {
		return "xingtu_cb_register_code", "xingtu_cb_register_sent_at"
	}
	return "xingtu_cb_activate_code", "xingtu_cb_activate_sent_at"
}

func claimXingtuCallback(db *gorm.DB, ref, eventType string) (bool, *Token, error) {
	codeCol, sentCol := xingtuCallbackCols(eventType)
	now := time.Now().UnixMilli()
	cutoff := now - xingtuCallbackLease.Milliseconds()
	eligible := db.Model(&Token{}).Where(fmt.Sprintf("token = ? AND %s <> 0 AND xingtu_callback <> '' AND (%s = 0 OR %s < ?)", codeCol, sentCol, sentCol), ref, cutoff)
	if eventType == "1" {
		eligible = eligible.Where(provisionedInstallSignal)
	}
	res := eligible.Update(sentCol, now)
	if res.Error != nil || res.RowsAffected == 0 {
		return false, nil, res.Error
	}
	var tok Token
	if err := db.Where("token = ?", ref).First(&tok).Error; err != nil {
		return false, nil, err
	}
	return true, &tok, nil
}

func setXingtuCallbackCode(db *gorm.DB, ref, eventType string, code int) error {
	codeCol, _ := xingtuCallbackCols(eventType)
	return db.Model(&Token{}).Where("token = ?", ref).Update(codeCol, code).Error
}

const oceanengineCallbackLease = time.Minute

func oceanengineCallbackCols(destination, eventType string) (codeCol, sentCol string) {
	prefix := "oceanengine_h5"
	if destination == oceanengineDestinationOmnichannel {
		prefix = "oceanengine_omni"
	}
	suffix := "form"
	if eventType == oceanengineEventCustomerEffective {
		suffix = "customer"
	}
	return prefix + "_" + suffix + "_code", prefix + "_" + suffix + "_sent_at"
}

func claimOceanengineCallback(db *gorm.DB, ref, destination, eventType string) (bool, *Token, error) {
	codeCol, sentCol := oceanengineCallbackCols(destination, eventType)
	now := time.Now().UnixMilli()
	cutoff := now - oceanengineCallbackLease.Milliseconds()
	eligible := db.Model(&Token{}).Where(fmt.Sprintf("token = ? AND %s <> 0 AND oceanengine_click_id <> '' AND (%s = 0 OR %s < ?)", codeCol, sentCol, sentCol), ref, cutoff)
	if eventType == oceanengineEventCustomerEffective {
		eligible = eligible.Where(provisionedInstallSignal)
	}
	res := eligible.Update(sentCol, now)
	if res.Error != nil || res.RowsAffected == 0 {
		return false, nil, res.Error
	}
	var tok Token
	if err := db.Where("token = ?", ref).First(&tok).Error; err != nil {
		return false, nil, err
	}
	return true, &tok, nil
}

func setOceanengineCallbackCode(db *gorm.DB, ref, destination, eventType string, code int) error {
	codeCol, _ := oceanengineCallbackCols(destination, eventType)
	return db.Model(&Token{}).Where("token = ?", ref).Update(codeCol, code).Error
}

const bilibiliCallbackLease = time.Minute

func bilibiliCallbackCols(eventType string) (codeCol, sentCol string) {
	if eventType == bilibiliEventClueValid {
		return "bilibili_clue_valid_code", "bilibili_clue_valid_sent_at"
	}
	return "bilibili_form_submit_code", "bilibili_form_submit_sent_at"
}

func bilibiliCallbackSignalCol(eventType string) string {
	if eventType == bilibiliEventClueValid {
		return "reported_at"
	}
	return "copied_at"
}

func bilibiliCallbackClaimable(sentAt, now int64) bool {
	return sentAt == 0 || sentAt < now-bilibiliCallbackLease.Milliseconds()
}

func claimBilibiliCallback(db *gorm.DB, ref, eventType string) (bool, *Token, error) {
	codeCol, sentCol := bilibiliCallbackCols(eventType)
	signalCol := bilibiliCallbackSignalCol(eventType)
	now := time.Now().UnixMilli()
	cutoff := now - bilibiliCallbackLease.Milliseconds()
	eligible := db.Model(&Token{}).
		Where(fmt.Sprintf("token = ? AND %s <> 0 AND bilibili_track_id <> '' AND %s > 0 AND (%s = 0 OR %s < ?)", codeCol, signalCol, sentCol, sentCol), ref, cutoff)
	if eventType == bilibiliEventClueValid {
		eligible = eligible.Where(provisionedInstallSignal)
	}
	res := eligible.Update(sentCol, now)
	if res.Error != nil || res.RowsAffected == 0 {
		return false, nil, res.Error
	}
	var tok Token
	if err := db.Where("token = ?", ref).First(&tok).Error; err != nil {
		return false, nil, err
	}
	return true, &tok, nil
}

func setBilibiliCallbackCode(db *gorm.DB, ref, eventType string, code int) error {
	codeCol, _ := bilibiliCallbackCols(eventType)
	return db.Model(&Token{}).Where("token = ?", ref).Update(codeCol, code).Error
}
