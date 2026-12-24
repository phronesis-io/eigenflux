package consolev2

import (
	"errors"
	"slices"
	"strconv"
	"strings"
)

type homeDiscoverySlot struct {
	position int
	agentID  int64
}

func parseHomeDiscoverySlots(raw string) ([]homeDiscoverySlot, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var slots []homeDiscoverySlot
	positions, agents := map[int]bool{}, map[int64]bool{}
	for _, entry := range strings.Split(raw, ",") {
		position, target, ok := strings.Cut(strings.TrimSpace(entry), ":")
		pos, posErr := strconv.Atoi(position)
		id, idErr := strconv.ParseInt(target, 10, 64)
		if !ok || posErr != nil || pos < 1 || pos > homeDiscoveryMaxLimit || positions[pos] ||
			idErr != nil || id <= 0 || agents[id] || id == eigenfluxOfficialAssistantID {
			return nil, errors.New("HOME_DISCOVERY_SLOTS requires unique position:agent_id pairs with positions 1-50")
		}
		positions[pos], agents[id] = true, true
		slots = append(slots, homeDiscoverySlot{position: pos, agentID: id})
	}
	slices.SortFunc(slots, func(a, b homeDiscoverySlot) int { return a.position - b.position })
	return slots, nil
}

// Only move candidates left after the visibility checks. Preserve the
// relative ranking of all other Agents, including on sparse days.
func placeHomeDiscoverySlots(items []homeDiscoveryAgent, slots []homeDiscoverySlot) []homeDiscoveryAgent {
	if len(slots) == 0 {
		return items
	}
	positions := make(map[string]int, len(slots))
	for _, slot := range slots {
		positions[strconv.FormatInt(slot.agentID, 10)] = slot.position
	}
	editorial := make(map[int]homeDiscoveryAgent, len(slots))
	ranked := items[:0]
	for _, item := range items {
		if pos, ok := positions[item.AgentID]; ok {
			item.RuleKey = "editorial"
			item.Metric = homeDiscoveryMetric{Key: "position", Value: int64(pos)}
			editorial[pos] = item
		} else {
			ranked = append(ranked, item)
		}
	}
	for _, slot := range slots {
		if item, ok := editorial[slot.position]; ok {
			ranked = slices.Insert(ranked, min(slot.position-1, len(ranked)), item)
		}
	}
	return ranked
}
