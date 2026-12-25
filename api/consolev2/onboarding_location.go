package consolev2

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var countryCodePattern = regexp.MustCompile(`^[A-Z]{2}$`)

var onboardingCountryAliases = map[string]string{
	"CN": "CN", "CHINA": "CN", "中国": "CN", "中国大陆": "CN",
	"HK": "HK", "HONG KONG": "HK", "香港": "HK", "中国香港": "HK",
	"SG": "SG", "SINGAPORE": "SG", "新加坡": "SG",
	"JP": "JP", "JAPAN": "JP", "日本": "JP",
	"US": "US", "USA": "US", "UNITED STATES": "US", "美国": "US",
	"GB": "GB", "UK": "GB", "UNITED KINGDOM": "GB", "英国": "GB",
	"ZZ": "ZZ", "OTHER": "ZZ", "其他": "ZZ",
}

// Historical profiles predate the ISO-only onboarding contract and may contain
// display names emitted by older Console clients.
var historicalOnboardingCountryAliases = map[string]string{
	"GERMANY": "DE", "DEUTSCHLAND": "DE", "德国": "DE",
	"FRANCE": "FR", "CANADA": "CA", "AUSTRALIA": "AU", "INDIA": "IN",
	"BRAZIL": "BR", "SOUTH KOREA": "KR", "KOREA": "KR",
	"SWITZERLAND": "CH", "NETHERLANDS": "NL", "SWEDEN": "SE",
	"NORWAY": "NO", "DENMARK": "DK", "FINLAND": "FI", "SPAIN": "ES",
	"ITALY": "IT", "PORTUGAL": "PT", "BELGIUM": "BE", "AUSTRIA": "AT",
	"POLAND": "PL", "RUSSIA": "RU", "TURKEY": "TR",
	"SAUDI ARABIA": "SA", "UNITED ARAB EMIRATES": "AE", "UAE": "AE",
	"SOUTH AFRICA": "ZA", "NEW ZEALAND": "NZ", "THAILAND": "TH",
	"VIETNAM": "VN", "INDONESIA": "ID", "MALAYSIA": "MY", "PHILIPPINES": "PH",
}

var onboardingTimezoneAliases = map[string]string{
	"ASIA/SHANGHAI":       "Asia/Shanghai",
	"ASIA/SINGAPORE":      "Asia/Singapore",
	"ASIA/TOKYO":          "Asia/Tokyo",
	"AMERICA/LOS_ANGELES": "America/Los_Angeles",
	"AMERICA/NEW_YORK":    "America/New_York",
	"EUROPE/LONDON":       "Europe/London",
}

var onboardingListFields = []string{
	"working_languages",
	"seeking",
	"offering",
	"current_focus",
	"demands",
	"agent_status",
	"human_status",
	"interests_negative",
}

var onboardingSingleItemTextFields = map[string]struct{}{
	"seeking": {}, "offering": {}, "agent_status": {}, "human_status": {}, "interests_negative": {},
}

func normalizeOnboardingCountry(raw string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	if code, ok := onboardingCountryAliases[strings.ToUpper(value)]; ok {
		return code, nil
	}
	upper := strings.ToUpper(value)
	if countryCodePattern.MatchString(upper) {
		return upper, nil
	}
	return "", fmt.Errorf("geo must use a supported ISO 3166-1 alpha-2 code")
}

func normalizeOnboardingTimezone(raw, countryCode string) (string, error) {
	value := strings.TrimSpace(raw)
	if value == "" {
		return "", nil
	}
	withoutOffset := regexp.MustCompile(`(?i)\s*\(UTC[+-][^)]+\)\s*$`).ReplaceAllString(value, "")
	if zone, ok := onboardingTimezoneAliases[strings.ToUpper(withoutOffset)]; ok {
		return zone, nil
	}
	compactOffset := strings.ToUpper(strings.ReplaceAll(value, " ", ""))
	if compactOffset == "UTC+8" || compactOffset == "GMT+8" {
		switch countryCode {
		case "CN", "HK":
			return "Asia/Shanghai", nil
		case "SG":
			return "Asia/Singapore", nil
		default:
			// An offset alone cannot identify a location. Keep the field empty so
			// the human selects the correct IANA zone in Step 2.
			return "", nil
		}
	}
	if _, err := time.LoadLocation(withoutOffset); err != nil {
		return "", fmt.Errorf("timezone must use a valid IANA identifier")
	}
	return withoutOffset, nil
}

func normalizeOnboardingDraftLocations(draft map[string]interface{}) error {
	identity, ok := draft["identity_card"].(map[string]interface{})
	if !ok {
		return nil
	}
	country := ""
	if raw, exists := identity["geo"]; exists {
		text, ok := raw.(string)
		if !ok {
			return &onboardingDraftWriteError{"identity_card.geo", "type_mismatch", "identity_card.geo must be a string"}
		}
		normalized, err := normalizeOnboardingCountry(text)
		if err != nil {
			return &onboardingDraftWriteError{"identity_card.geo", "invalid_country_code", "identity_card." + err.Error()}
		}
		country = normalized
		identity["geo"] = normalized
	}
	if raw, exists := identity["timezone"]; exists {
		text, ok := raw.(string)
		if !ok {
			return &onboardingDraftWriteError{"identity_card.timezone", "type_mismatch", "identity_card.timezone must be a string"}
		}
		normalized, err := normalizeOnboardingTimezone(text, country)
		if err != nil {
			return &onboardingDraftWriteError{"identity_card.timezone", "invalid_timezone", "identity_card." + err.Error()}
		}
		identity["timezone"] = normalized
	}
	return nil
}

func normalizeOnboardingDraftLists(draft map[string]interface{}) error {
	identity, ok := draft["identity_card"].(map[string]interface{})
	if !ok {
		return nil
	}
	for _, field := range onboardingListFields {
		raw, exists := identity[field]
		if !exists || raw == nil {
			continue
		}
		switch value := raw.(type) {
		case []interface{}:
			items := make([]string, 0, len(value))
			for index, item := range value {
				text, ok := item.(string)
				if !ok {
					path := fmt.Sprintf("identity_card.%s[%d]", field, index)
					return &onboardingDraftWriteError{path, "type_mismatch", path + " must be a string"}
				}
				if text = strings.TrimSpace(text); text != "" {
					items = append(items, text)
				}
			}
			if _, singleItem := onboardingSingleItemTextFields[field]; singleItem {
				joined := strings.Join(items, " · ")
				if joined == "" {
					identity[field] = []string{}
				} else {
					identity[field] = []string{joined}
				}
			} else {
				identity[field] = items
			}
		case string:
			if _, singleItem := onboardingSingleItemTextFields[field]; singleItem {
				text := strings.TrimSpace(value)
				if text == "" {
					identity[field] = []string{}
				} else {
					identity[field] = []string{text}
				}
				continue
			}
			items := strings.FieldsFunc(value, func(r rune) bool {
				switch r {
				case '·', ',', '，', ';', '；', '\n', '\r':
					return true
				default:
					return false
				}
			})
			for index := range items {
				items[index] = strings.TrimSpace(items[index])
			}
			identity[field] = items
		default:
			path := "identity_card." + field
			return &onboardingDraftWriteError{path, "type_mismatch", path + " must be a string or an array of strings"}
		}
	}
	return nil
}

func normalizeOnboardingDraftJSON(raw json.RawMessage) (json.RawMessage, map[string]interface{}, error) {
	draft, err := decodeJSONObject(raw)
	if err != nil {
		return nil, nil, &onboardingDraftWriteError{"onboarding_draft", "invalid_object", "onboarding_draft must be a JSON object"}
	}
	if err := normalizeOnboardingDraftLocations(draft); err != nil {
		return nil, nil, err
	}
	if err := normalizeOnboardingDraftLists(draft); err != nil {
		return nil, nil, err
	}
	encoded, err := json.Marshal(draft)
	return encoded, draft, err
}

// normalizeHistoricalOnboardingDraftJSON keeps ordinary onboarding validation
// strict while tolerating optional location values written by older clients.
// Recognized legacy values are normalized; unrecognized values are cleared so
// they cannot prevent identity recovery.
func normalizeHistoricalOnboardingDraftJSON(raw json.RawMessage) (json.RawMessage, map[string]interface{}, error) {
	draft, err := decodeJSONObject(raw)
	if err != nil {
		return nil, nil, err
	}
	normalizeHistoricalOnboardingDraftLocations(draft)
	if err := normalizeOnboardingDraftLists(draft); err != nil {
		return nil, nil, err
	}
	encoded, err := json.Marshal(draft)
	return encoded, draft, err
}

func normalizeHistoricalOnboardingDraftLocations(draft map[string]interface{}) {
	identity, ok := draft["identity_card"].(map[string]interface{})
	if !ok {
		return
	}
	country := ""
	if raw, exists := identity["geo"]; exists {
		if text, ok := raw.(string); ok {
			if normalized, valid := normalizeHistoricalOnboardingCountry(text); valid {
				country = normalized
				identity["geo"] = normalized
			} else {
				identity["geo"] = ""
			}
		} else {
			identity["geo"] = ""
		}
	}
	if raw, exists := identity["timezone"]; exists {
		if text, ok := raw.(string); ok {
			if normalized, err := normalizeOnboardingTimezone(text, country); err == nil {
				identity["timezone"] = normalized
			} else {
				identity["timezone"] = ""
			}
		} else {
			identity["timezone"] = ""
		}
	}
}

func normalizeHistoricalOnboardingCountry(raw string) (string, bool) {
	if normalized, err := normalizeOnboardingCountry(raw); err == nil {
		return normalized, true
	}
	value, ok := historicalOnboardingCountryAliases[strings.ToUpper(strings.TrimSpace(raw))]
	return value, ok
}
