package dal

import (
	"errors"
	"time"

	"gorm.io/gorm"
)

// ItemSafetyEvaluation records a V3 static safety evaluation or shadow comparison.
type ItemSafetyEvaluation struct {
	ID                 int64  `gorm:"primaryKey;autoIncrement"`
	ItemID             int64  `gorm:"not null;index"`
	Mode               string `gorm:"not null"`
	RuleMode           string `gorm:"not null"`
	ProtocolVersion    string `gorm:"not null"`
	BundleSHA256       string `gorm:"column:bundle_sha256;not null"`
	SystemPromptSHA256 string `gorm:"column:system_prompt_sha256;not null"`
	Model              string `gorm:"not null"`
	InputSHA256        string `gorm:"column:input_sha256;not null"`
	CleanedSHA256      string `gorm:"column:cleaned_sha256;not null"`
	LegacySafe         *bool
	LegacyFlag         string `gorm:"not null;default:''"`
	LegacyError        bool   `gorm:"not null;default:false"`
	Passed             bool   `gorm:"not null"`
	Label              int16  `gorm:"not null"`
	JudgeStatus        string `gorm:"not null"`
	JudgeError         bool   `gorm:"not null;default:false"`
	DecisionSource     string `gorm:"not null"`
	HardBlocked        bool   `gorm:"not null;default:false"`
	RuleWouldHardBlock bool   `gorm:"not null;default:false"`
	RuleDecisions      string `gorm:"column:rule_decisions;type:jsonb;not null;default:'[]'"`
	Reasoning          string `gorm:"not null;default:''"`
	UnsafeEvidence     string `gorm:"column:unsafe_evidence;type:jsonb;not null;default:'[]'"`
	RawResponse        string `gorm:"not null;default:''"`
	LatencyMS          int    `gorm:"column:latency_ms;not null;default:0"`
	EvaluatedAt        int64  `gorm:"not null"`
}

func (ItemSafetyEvaluation) TableName() string { return "item_safety_evaluations" }

func SaveSafetyEvaluation(db *gorm.DB, row *ItemSafetyEvaluation) error {
	if row.EvaluatedAt == 0 {
		row.EvaluatedAt = time.Now().UnixMilli()
	}
	if row.RuleDecisions == "" {
		row.RuleDecisions = "[]"
	}
	if row.UnsafeEvidence == "" {
		row.UnsafeEvidence = "[]"
	}
	return db.Create(row).Error
}

func GetLatestSafetyEvaluation(db *gorm.DB, itemID int64, mode string) (*ItemSafetyEvaluation, error) {
	var row ItemSafetyEvaluation
	q := db.Where("item_id = ?", itemID)
	if mode != "" {
		q = q.Where("mode = ?", mode)
	}
	err := q.Order("evaluated_at DESC, id DESC").Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &row, err
}
