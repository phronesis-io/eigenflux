package config

import (
	"strings"
	"testing"
)

func TestValidateSafetyConfiguration(t *testing.T) {
	validV3 := Config{
		SafetyMode:                "v3",
		SafetyV3ArtifactsDir:      "/opt/eigenflux/safety-v3",
		SafetyV3RuleMode:          "escalate_only",
		SafetyV3LLMModel:          "deepseek-v4.1-flash",
		SafetyV3LLMMaxTokens:      8192,
		SafetyV3LLMTimeoutSeconds: 90,
		SafetyV3ShadowWorkers:     4,
	}

	cases := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{name: "legacy skips v3 requirements", mutate: func(c *Config) { *c = Config{SafetyMode: "legacy"} }},
		{name: "empty mode defaults to legacy", mutate: func(c *Config) { *c = Config{} }},
		{name: "valid v3 config", mutate: func(*Config) {}},
		{name: "shadow_v3 normalized", mutate: func(c *Config) { c.SafetyMode = " Shadow_V3 "; c.SafetyV3RuleMode = " ENFORCE " }},
		{name: "dedicated endpoint pair", mutate: func(c *Config) { c.SafetyV3LLMBaseURL = "https://llm.example/v1"; c.SafetyV3LLMApiKey = "k" }},
		{name: "invalid safety mode", mutate: func(c *Config) { c.SafetyMode = "v4" }, wantErr: "SAFETY_MODE"},
		{name: "invalid rule mode", mutate: func(c *Config) { c.SafetyV3RuleMode = "drop" }, wantErr: "SAFETY_V3_RULE_MODE"},
		{name: "missing artifacts dir", mutate: func(c *Config) { c.SafetyV3ArtifactsDir = " " }, wantErr: "SAFETY_V3_ARTIFACTS_DIR"},
		{name: "missing model", mutate: func(c *Config) { c.SafetyV3LLMModel = "" }, wantErr: "SAFETY_V3_LLM_MODEL"},
		{name: "url without key", mutate: func(c *Config) { c.SafetyV3LLMBaseURL = "https://llm.example/v1" }, wantErr: "both set or both empty"},
		{name: "key without url", mutate: func(c *Config) { c.SafetyV3LLMApiKey = "k" }, wantErr: "both set or both empty"},
		{name: "max tokens too small", mutate: func(c *Config) { c.SafetyV3LLMMaxTokens = 1024 }, wantErr: "SAFETY_V3_LLM_MAX_TOKENS"},
		{name: "max tokens malformed", mutate: func(c *Config) { c.SafetyV3LLMMaxTokens = -1 }, wantErr: "SAFETY_V3_LLM_MAX_TOKENS"},
		{name: "timeout too small", mutate: func(c *Config) { c.SafetyV3LLMTimeoutSeconds = 5 }, wantErr: "SAFETY_V3_LLM_TIMEOUT_SECONDS"},
		{name: "shadow workers invalid", mutate: func(c *Config) { c.SafetyV3ShadowWorkers = 0 }, wantErr: "SAFETY_V3_SHADOW_WORKERS"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validV3
			tc.mutate(&cfg)
			err := cfg.ValidateSafetyConfiguration()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error=%v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestSafetyV3EnvDefaultsAndStrictInts(t *testing.T) {
	t.Setenv("SAFETY_MODE", "shadow_v3")
	t.Setenv("SAFETY_V3_RULE_MODE", "enforce")
	t.Setenv("SAFETY_V3_LLM_MAX_TOKENS", "bad")
	t.Setenv("SAFETY_V3_LLM_TIMEOUT_SECONDS", "60")
	cfg := Load()
	if cfg.SafetyMode != "shadow_v3" || cfg.SafetyV3RuleMode != "enforce" {
		t.Fatalf("unexpected modes: %q %q", cfg.SafetyMode, cfg.SafetyV3RuleMode)
	}
	if cfg.SafetyV3LLMMaxTokens != -1 {
		t.Fatalf("expected malformed max tokens -1, got %d", cfg.SafetyV3LLMMaxTokens)
	}
	if cfg.SafetyV3LLMTimeoutSeconds != 60 {
		t.Fatalf("expected timeout 60, got %d", cfg.SafetyV3LLMTimeoutSeconds)
	}
}
