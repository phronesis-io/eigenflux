package consolev2

import (
	"encoding/json"
	"errors"

	"eigenflux_server/pkg/eigenaccount"
	"gorm.io/gorm"
)

// A verified payment link does not require enrolling a Bot on this device.
// Use the same live authority for display and consent, never a client ID list.
func filterPaymentOrders(db *gorm.DB, owner string, data []byte) ([]byte, error) {
	var page struct {
		Orders []json.RawMessage `json:"orders"`
		Next   string            `json:"next,omitempty"`
	}
	if json.Unmarshal(data, &page) != nil || page.Orders == nil || len(page.Orders) > 50 {
		return nil, errors.New("invalid pending orders")
	}
	ids, err := eigenaccount.ActiveAgents(db, owner)
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, id := range ids {
		allowed[id] = true
	}
	filtered := page.Orders[:0]
	for _, row := range page.Orders {
		var order struct {
			Agent string `json:"agent_id"`
		}
		if err := json.Unmarshal(row, &order); err != nil {
			return nil, err
		}
		if allowed[order.Agent] {
			filtered = append(filtered, row)
		}
	}
	page.Orders = filtered
	return json.Marshal(page)
}
