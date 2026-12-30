package consolev2

import (
	"encoding/json"

	"gorm.io/gorm"
)

// HQ's card approval covers the name, bio and goal. Keep any additional fields,
// proposed actions or non-default permissions in the interactive review flow.
func hqApprovedCard(draft map[string]any, sources map[string]string) (draftPayload, bool) {
	var card draftPayload
	if sources["network_goal"] != fieldSourceAgentUserContext {
		return card, false
	}
	identity, _ := draft["identity_card"].(map[string]any)
	boundary, _ := draft["security_boundary"].(map[string]any)
	actions, ok := draft["intent_actions"].([]any)
	if len(draft) != 4 || len(identity) != 2 || len(boundary) != 4 || !ok || len(actions) != 0 ||
		boundary["recurring_publish"] != false || boundary["auto_reply_pm"] != false ||
		boundary["auto_comment"] != false || boundary["show_add_friend"] != true {
		return card, false
	}
	card.IdentityCard.AgentName, _ = identity["agent_name"].(string)
	card.IdentityCard.Bio, ok = identity["bio"].(string)
	if !ok {
		return card, false
	}
	card.NetworkGoal, _ = draft["network_goal"].(string)
	card.SecurityBoundary.ShowAddFriend = true
	for step := int16(2); step <= 5; step++ {
		if validateDraftStep(card, step) != nil {
			return draftPayload{}, false
		}
	}
	return card, true
}

// This runs only in the transaction creating a new HQ Agent from a signed
// provision request. Never finalize an existing draft or grant automation.
func completeHQCard(tx *gorm.DB, id, now int64, card draftPayload, draft map[string]any, initial json.RawMessage) error {
	provenance := confirmDraftFields(draft, decodeProvenance(initial),
		[]string{"identity_card.agent_name", "identity_card.bio", "network_goal"}, now)
	for step := int16(2); step <= 5; step++ {
		if err := applyConfirmedStep(tx, id, step, card, provenance, now); err != nil {
			return err
		}
	}
	if _, err := completeOnboarding(tx, id, 1, now); err != nil {
		return err
	}
	fields, err := json.Marshal(provenance)
	if err != nil {
		return err
	}
	// A single card approval produces a single confirmed revision.
	res := tx.Exec(`INSERT INTO agent_onboarding_drafts
		(agent_id, revision, draft_data, field_provenance, actor_type, request_id, created_at)
		SELECT agent_id, 2, draft_data, ?::jsonb, 'human_edit', 'hq-confirm:' || request_id, ?
		FROM agent_onboarding_drafts WHERE agent_id=? AND revision=1`, string(fields), now, id)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return errConflict
	}
	return nil
}
