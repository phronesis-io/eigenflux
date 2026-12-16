package consumer

import (
	"context"
	"eigenflux_server/pipeline/llm"
	"eigenflux_server/pkg/db"
	"eigenflux_server/pkg/metrics"
	itemDal "eigenflux_server/rpc/item/dal"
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
	if !saved.Blocked {
		// Non-blocked rows are never final here; classifyAndSaveUGCSlop decides
		// whether they are current or must be re-evaluated.
		return false, nil
	}
	if saved.ContentHash != llm.SlopHash(raw.RawContent+"\x00"+raw.RawNotes) {
		return false, fmt.Errorf("slop checkpoint content mismatch")
	}
	if _, err := itemDal.SaveSlopEvaluation(itemDB, saved); err != nil {
		return false, err
	}
	return true, nil
}

// classifyAndSaveUGCSlop runs the standalone V0.3 Slop classifier for a
// non-discarded UGC extraction result and persists the durable checkpoint.
// Discarded extractions write nothing: the ordinary discard path handles them,
// and a placeholder row must never stand in for a later classification.
// A blocked row is final. A non-blocked row is reused only when it is a current
// V0.3 classification of the same content; discard placeholders, older prompt
// versions and content mismatches are reclassified and replaced.
func (c *ItemConsumer) classifyAndSaveUGCSlop(ctx context.Context, raw *itemDal.RawItem, extract *llm.ExtractResult) (bool, error) {
	if extract.Discard {
		return false, nil
	}
	itemDB := db.DB.WithContext(ctx)
	contentHash := llm.SlopHash(raw.RawContent + "\x00" + raw.RawNotes)
	saved, err := itemDal.GetSlopEvaluation(itemDB, raw.ItemID)
	if err != nil {
		return false, err
	}
	stale := saved != nil && !saved.Blocked && (saved.Discard || saved.PromptVersion != llm.SlopVersion || saved.ContentHash != contentHash)
	if saved == nil || stale {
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
		if stale {
			saved, err = itemDal.ReplaceStaleSlopEvaluation(itemDB, row)
		} else {
			saved, err = itemDal.SaveSlopEvaluation(itemDB, row)
		}
		if err != nil {
			return false, err
		}
		metrics.UGCSlopAttempts.WithLabelValues("validated").Inc()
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
