package dal

import (
	"errors"
	"fmt"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"time"
)

// ItemSlopEvaluation is a durable first-result checkpoint. Absence means unevaluated.
type ItemSlopEvaluation struct {
	ItemID           int64 `gorm:"primaryKey"`
	PromptVersion    string
	Model            string
	ContentHash      string
	TemplateHash     string
	RequestHash      string
	Response         string
	IsSlop           *int
	SlopReason       string
	SlopScore        *float64
	ModelQuality     *float64
	EffectiveQuality *float64
	Discard          bool
	Blocked          bool
	EvaluatedAt      int64
}

func (ItemSlopEvaluation) TableName() string { return "item_slop_evaluations" }

func GetSlopEvaluation(db *gorm.DB, id int64) (*ItemSlopEvaluation, error) {
	var row ItemSlopEvaluation
	err := db.Where("item_id = ?", id).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &row, err
}

// SaveSlopEvaluation atomically preserves the first decision and its blocking state.
// Concurrent attempts consume that decision instead of replacing it with a new model vote.
func SaveSlopEvaluation(db *gorm.DB, candidate *ItemSlopEvaluation) (*ItemSlopEvaluation, error) {
	var saved *ItemSlopEvaluation
	err := db.Transaction(func(tx *gorm.DB) error {
		var err error
		saved, err = saveSlopEvaluationTx(tx, candidate)
		return err
	})
	return saved, err
}

// ReplaceStaleSlopEvaluation saves a fresh classifier decision, first removing
// an existing row only when it is not blocked and does not represent a current
// decision for the same content: a discard placeholder, an older prompt
// version, or a different content hash. Blocked rows are final and are never
// replaced; a current decision written concurrently is consumed as usual.
func ReplaceStaleSlopEvaluation(db *gorm.DB, candidate *ItemSlopEvaluation) (*ItemSlopEvaluation, error) {
	var saved *ItemSlopEvaluation
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("item_id = ? AND blocked = ? AND (discard = ? OR prompt_version <> ? OR content_hash <> ?)", candidate.ItemID, false, true, candidate.PromptVersion, candidate.ContentHash).Delete(&ItemSlopEvaluation{}).Error; err != nil {
			return err
		}
		var err error
		saved, err = saveSlopEvaluationTx(tx, candidate)
		return err
	})
	return saved, err
}

func saveSlopEvaluationTx(tx *gorm.DB, candidate *ItemSlopEvaluation) (*ItemSlopEvaluation, error) {
	candidate.EvaluatedAt = time.Now().UnixMilli()
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(candidate).Error; err != nil {
		return nil, err
	}
	saved, err := GetSlopEvaluation(tx, candidate.ItemID)
	if err != nil {
		return nil, err
	}
	if saved == nil || saved.ContentHash != candidate.ContentHash || saved.PromptVersion != candidate.PromptVersion {
		return nil, fmt.Errorf("slop checkpoint identity mismatch")
	}
	if saved.Blocked {
		// Record the coarse user-facing Slop skip category; detailed reasons remain internal.
		update := tx.Model(&ProcessedItem{}).Where("item_id = ? AND status NOT IN ?", candidate.ItemID, []int16{StatusDeleted, StatusCompleted}).Updates(map[string]any{"status": StatusDiscarded, "distribution_skip_reason": DistributionSkipContentSlop, "quality_score": 0, "updated_at": time.Now().UnixMilli()})
		if update.Error != nil {
			return nil, update.Error
		}
		if update.RowsAffected != 1 {
			return nil, fmt.Errorf("slop checkpoint cannot block a missing, completed or deleted item")
		}
	}
	return saved, nil
}

func IsSlopBlocked(db *gorm.DB, id int64) (bool, error) {
	row, err := GetSlopEvaluation(db, id)
	return row != nil && row.Blocked, err
}
