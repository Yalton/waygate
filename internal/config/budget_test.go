package config

import (
	"strings"
	"testing"
)

const testBudgetYAML = `
server:
  state_file: /tmp/state.json
providers:
  deepseek:
    type: openai
    base_url: https://api.example.com/v1
roles:
  frontier:
    provider: deepseek
    model: deepseek-flash
    allow_fallback: false
budget:
  scopes:
    studio-paid:
      cap_usd: 5
      keys: [studio-paid]
      roles: [frontier]
      max_input_tokens: 1200000
      max_output_tokens: 200000
      prices:
        deepseek/deepseek-flash:
          input_usd_per_million_tokens: 0.30
          cached_input_usd_per_million_tokens: 0.006
          cache_write_usd_per_million_tokens: 0.30
          output_usd_per_million_tokens: 1.20
`

func TestBudgetConfigParseDefaultsCloneAndValidate(t *testing.T) {
	cfg, err := Parse([]byte(testBudgetYAML), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	scope, ok := cfg.Budget.Scopes["studio-paid"]
	if !ok {
		t.Fatal("studio-paid scope missing")
	}
	if scope.ImageTokens != DefaultBudgetImageTokens {
		t.Fatalf("default ImageTokens=%d, want %d", scope.ImageTokens, DefaultBudgetImageTokens)
	}
	if cfg.Budget.LedgerFile != "/tmp/state.json.budget.json" {
		t.Fatalf("derived LedgerFile=%q", cfg.Budget.LedgerFile)
	}
	if !scope.Matches("studio-paid", "frontier") || scope.Matches("normal", "frontier") || scope.Matches("studio-paid", "deep") {
		t.Fatalf("scope matching wrong")
	}
	price, ok := cfg.Budget.Scopes["studio-paid"].PriceFor("deepseek", "deepseek-flash")
	if !ok || price.CacheWriteRate() != 0.30 {
		t.Fatalf("PriceFor=%+v ok=%v", price, ok)
	}
	clone := cfg.Clone()
	clone.Budget.Scopes["studio-paid"].Keys[0] = "changed"
	if cfg.Budget.Scopes["studio-paid"].Keys[0] != "studio-paid" {
		t.Fatal("Config.Clone did not deep-copy budget scopes")
	}

	bad := strings.Replace(testBudgetYAML, "cached_input_usd_per_million_tokens: 0.006", "cached_input_usd_per_million_tokens: 9", 1)
	if _, err := Parse([]byte(bad), func(string) (string, bool) { return "", false }); err == nil {
		t.Fatal("expected validation error for cached input price above input price")
	}
	bad2 := strings.Replace(testBudgetYAML, "max_output_tokens: 200000", "max_output_tokens: 0", 1)
	if _, err := Parse([]byte(bad2), func(string) (string, bool) { return "", false }); err == nil {
		t.Fatal("expected validation error for missing output bound")
	}
	bad3 := strings.Replace(testBudgetYAML, "keys: [studio-paid]\n      roles: [frontier]", "keys: []\n      roles: []", 1)
	if _, err := Parse([]byte(bad3), func(string) (string, bool) { return "", false }); err == nil {
		t.Fatal("expected validation error for scope matching nothing")
	}
}
