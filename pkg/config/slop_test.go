package config

import (
	"strconv"
	"strings"
	"testing"
)

func TestSlopEmergencySwitch(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Setenv("UGC_SLOP_ENABLED", strconv.FormatBool(enabled))
		if Load().UGCSlopEnabled != enabled {
			t.Fatalf("expected Slop enabled=%t", enabled)
		}
	}
}

func TestValidateUGCSlopConfiguration(t *testing.T) {
	production := Config{UGCSlopEnabled: true, UGCSlopModel: "deepseek-v4.1-flash", UGCSlopAPIMode: "chat_completions", UGCSlopMaxTokens: 4096}
	for _, tc := range []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{name: "production reuses LLM endpoint", mutate: func(*Config) {}},
		{name: "disabled ignores everything", mutate: func(c *Config) { *c = Config{UGCSlopAPIMode: "bogus", UGCSlopMaxTokens: 1} }},
		{name: "default max tokens", mutate: func(c *Config) { c.UGCSlopMaxTokens = 0 }},
		{name: "minimum max tokens", mutate: func(c *Config) { c.UGCSlopMaxTokens = 2048 }},
		{name: "responses mode", mutate: func(c *Config) { c.UGCSlopAPIMode = "responses" }},
		{name: "mode normalized", mutate: func(c *Config) { c.UGCSlopAPIMode = " Chat_Completions " }},
		{name: "dedicated endpoint pair", mutate: func(c *Config) { c.UGCSlopBaseURL = "https://slop.example"; c.UGCSlopApiKey = "k" }},
		{name: "missing model", mutate: func(c *Config) { c.UGCSlopModel = " " }, wantErr: "UGC_SLOP_MODEL"},
		{name: "empty mode", mutate: func(c *Config) { c.UGCSlopAPIMode = "" }, wantErr: "UGC_SLOP_API_MODE"},
		{name: "unknown mode", mutate: func(c *Config) { c.UGCSlopAPIMode = "chat" }, wantErr: "UGC_SLOP_API_MODE"},
		{name: "base URL without key", mutate: func(c *Config) { c.UGCSlopBaseURL = "https://slop.example" }, wantErr: "both set or both empty"},
		{name: "key without base URL", mutate: func(c *Config) { c.UGCSlopApiKey = "k" }, wantErr: "both set or both empty"},
		{name: "max tokens too small", mutate: func(c *Config) { c.UGCSlopMaxTokens = 2047 }, wantErr: "UGC_SLOP_MAX_TOKENS"},
		{name: "max tokens malformed", mutate: func(c *Config) { c.UGCSlopMaxTokens = -1 }, wantErr: "UGC_SLOP_MAX_TOKENS"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := production
			tc.mutate(&cfg)
			err := cfg.ValidateUGCSlopConfiguration()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if cfg.UGCSlopEnabled && cfg.UGCSlopAPIMode != "responses" && cfg.UGCSlopAPIMode != "chat_completions" {
					t.Fatalf("mode not normalized: %q", cfg.UGCSlopAPIMode)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error=%v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestUGCSlopMaxTokensEnvParsing(t *testing.T) {
	for env, want := range map[string]int{"": 0, "4096": 4096, " 4096 ": 4096, "lots": -1} {
		t.Setenv("UGC_SLOP_MAX_TOKENS", env)
		if got := Load().UGCSlopMaxTokens; got != want {
			t.Fatalf("UGC_SLOP_MAX_TOKENS=%q loaded %d, want %d", env, got, want)
		}
	}
}
