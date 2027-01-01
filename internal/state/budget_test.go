package state

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

func testBudgetSeedScope() config.BudgetScopeConfig {
	return config.BudgetScopeConfig{
		CapUSD:          5,
		Keys:            []string{"studio-paid"},
		Roles:           []string{"frontier"},
		MaxInputTokens:  1200000,
		MaxOutputTokens: 200000,
		Prices: map[string]config.BudgetPriceConfig{
			"deepseek/deepseek-flash": {
				InputUSDPerMillionTokens:       0.30,
				CachedInputUSDPerMillionTokens: 0.006,
				OutputUSDPerMillionTokens:      1.20,
			},
		},
	}
}

func TestStoreBudgetScopeOverlayPersistsExportsAndTombstones(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")
	seed := &config.Config{
		Server: config.ServerConfig{StateFile: statePath},
		Providers: map[string]config.ProviderConfig{
			"deepseek": {Type: "openai", BaseURL: "https://api.example.com/v1", APIKey: "k"},
		},
		Roles: map[string]config.RoleConfig{
			"frontier": {Provider: "deepseek", Model: "deepseek-flash"},
		},
		Budget: config.BudgetConfig{
			Scopes: map[string]config.BudgetScopeConfig{"studio-paid": testBudgetSeedScope()},
		},
	}
	seed.ApplyDefaults()
	st, err := NewStoreWithKey(seed, statePath, testStateKey)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	updated := testBudgetSeedScope()
	updated.CapUSD = 2.5
	updated.MaxOutputTokens = 50000
	eff, err := st.PutBudgetScope("studio-paid", updated)
	if err != nil {
		t.Fatalf("PutBudgetScope: %v", err)
	}
	if eff.Budget.Scopes["studio-paid"].CapUSD != 2.5 || eff.Budget.Scopes["studio-paid"].MaxOutputTokens != 50000 {
		t.Fatalf("effective scope=%+v", eff.Budget.Scopes["studio-paid"])
	}
	runtimeScope := testBudgetSeedScope()
	runtimeScope.CapUSD = 1
	_, err = st.PutBudgetScope("runtime-scope", runtimeScope)
	if err != nil {
		t.Fatalf("PutBudgetScope runtime: %v", err)
	}
	// Reopen from disk: runtime budget scopes survive restart.
	reloaded, err := NewStoreWithKey(seed, statePath, testStateKey)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	reEff := reloaded.EffectiveConfig()
	if reEff.Budget.Scopes["studio-paid"].CapUSD != 2.5 || reEff.Budget.Scopes["runtime-scope"].CapUSD != 1 {
		t.Fatalf("reloaded scopes=%+v", reEff.Budget.Scopes)
	}
	// Seed YAML plus state export reports the budget scope drift.
	seedYAML, err := os.ReadFile("../../waygate.example.yaml")
	if err != nil {
		t.Fatalf("read example: %v", err)
	}
	stateJSON, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	exp, err := BuildExport(seedYAML, stateJSON)
	if err != nil {
		t.Fatalf("BuildExport: %v", err)
	}
	found := false
	for _, d := range exp.Drift {
		if strings.Contains(d, "budget.scopes") {
			found = true
		}
	}
	if !found {
		t.Fatalf("drift missing budget.scopes: %+v", exp.Drift)
	}
	// Deleting a seed scope tombstones it; deleting a runtime scope drops it.
	eff, err = reloaded.DeleteBudgetScope("studio-paid")
	if err != nil {
		t.Fatalf("delete seed scope: %v", err)
	}
	if _, ok := eff.Budget.Scopes["studio-paid"]; ok {
		t.Fatalf("seed budget scope not deleted: %+v", eff.Budget.Scopes)
	}
	eff, err = reloaded.DeleteBudgetScope("runtime-scope")
	if err != nil {
		t.Fatalf("delete runtime scope: %v", err)
	}
	if len(eff.Budget.Scopes) != 0 {
		t.Fatalf("remaining scopes=%+v", eff.Budget.Scopes)
	}
}
