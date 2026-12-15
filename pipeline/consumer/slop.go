package consumer

import (
	"context"
	"eigenflux_server/pipeline/llm"
	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/metrics"
	itemDal "eigenflux_server/rpc/item/dal"
	"encoding/json"
	"fmt"
)

// enforceBlockedSlopCheckpoint short-circuits retries when a committed Slop
// block decision already exists, reapplying its discarded status without
// calling extraction or classification models again.
func (c *ItemConsumer) enforceBlockedSlopCheckpoint(ctx context.Context, raw *itemDal.RawItem) (bool, error) {
	itemDB := db.DB.WithContext(ctx)
	saved, err := itemDal.GetSlopEvaluation(itemDB, raw.ItemID)
	if err != nil || saved == nil {
		return false, err
	}
	if saved.ContentHash != llm.SlopHash(raw.RawContent+"\x00"+raw.RawNotes) {
		return false, fmt.Errorf("slop checkpoint content mismatch")
	}
	if !saved.Blocked {
		return false, nil
	}
	if _, err := itemDal.SaveSlopEvaluation(itemDB, saved); err != nil {
		return false, err
	}
	return true, nil
}

// classifyAndSaveUGCSlop runs the standalone V0.3 Slop classifier for a
// non-discarded UGC extraction result and persists the durable checkpoint.
func (c *ItemConsumer) classifyAndSaveUGCSlop(ctx context.Context, raw *itemDal.RawItem, extract *llm.ExtractResult) (bool, error) {
	itemDB := db.DB.WithContext(ctx)
	contentHash := llm.SlopHash(raw.RawContent + "\x00" + raw.RawNotes)
	saved, err := itemDal.GetSlopEvaluation(itemDB, raw.ItemID)
	if err != nil {
		return false, err
	}
	if saved == nil {
		if extract.Discard {
			discardBody, marshalErr := json.Marshal(map[string]any{
				"discard":        true,
				"discard_reason": extract.DiscardReason,
			})
			if marshalErr != nil {
				return false, marshalErr
			}
			row := &itemDal.ItemSlopEvaluation{
				ItemID:        raw.ItemID,
				PromptVersion: llm.SlopVersion,
				Model:         "",
				ContentHash:   contentHash,
				TemplateHash:  "",
				RequestHash:   "",
				Response:      string(discardBody),
				Discard:       true,
				Blocked:       false,
			}
			saved, err = itemDal.SaveSlopEvaluation(itemDB, row)
			if err != nil {
				return false, err
			}
			metrics.UGCSlopAttempts.WithLabelValues("validated").Inc()
		} else {
			evaluation, evalErr := c.ugcSlopClient.ClassifyUGCSlop(ctx, raw.RawContent, raw.RawNotes)
			if evalErr != nil {
				metrics.UGCSlopAttempts.WithLabelValues(llm.SlopFailureStage(evalErr)).Inc()
				return false, evalErr
			}
			r := evaluation.Result
			original, effective := extract.Quality, extract.Quality
			blocked := *r.IsSlop == 1
			if blocked {
				effective = 0
			}
			row := &itemDal.ItemSlopEvaluation{
				ItemID:           raw.ItemID,
				PromptVersion:    llm.SlopVersion,
				Model:            evaluation.Model,
				ContentHash:      evaluation.ContentHash,
				TemplateHash:     evaluation.TemplateHash,
				RequestHash:      evaluation.RequestHash,
				Response:         evaluation.Response,
				IsSlop:           r.IsSlop,
				SlopReason:       r.SlopReason,
				SlopScore:        r.SlopScore,
				ModelQuality:     &original,
				EffectiveQuality: &effective,
				Discard:          false,
				Blocked:          blocked,
			}
			saved, err = itemDal.SaveSlopEvaluation(itemDB, row)
			if err != nil {
				return false, err
			}
			metrics.UGCSlopAttempts.WithLabelValues("validated").Inc()
		}
	}
	if saved.ContentHash != contentHash {
		return false, fmt.Errorf("slop checkpoint identity mismatch")
	}
	if saved.Blocked {
		if _, err := itemDal.SaveSlopEvaluation(itemDB, saved); err != nil {
			return false, err
		}
		extract.Quality = 0
		return true, nil
	}
	return false, nil
}
