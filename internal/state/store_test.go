package state

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

func TestStoreSeedOverlayPersistenceAndSecretPreservation(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "waygate-state.json")

	seed := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: "http://127.0.0.1:8000", APIKey: "seed-secret"},
		},
		Roles: map[string]config.RoleConfig{
			"fast": {Provider: "local", Model: "m-fast"},
		},
		MCP: config.MCPConfig{
			Servers: map[string]config.MCPServerConfig{
				"docs": {Transport: "http", URL: "http://127.0.0.1:9100/mcp", Headers: map[string]string{"Authorization": "Bearer docs-tok"}},
			},
		},
	}
	seed.ApplyDefaults()

	st, err := NewStoreWithKey(seed, stateFile, testStateKey)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	// Add a new provider and swap the role to it.
	_, err = st.PutProvider("cloud", config.ProviderConfig{
		Type:    "openai",
		BaseURL: "https://api.example.com/v1",
		APIKey:  "cloud-secret",
	})
	if err != nil {
		t.Fatalf("PutProvider: %v", err)
	}

	// Edit cloud provider passing RedactedSecret — must preserve "cloud-secret".
	eff, err := st.PutProvider("cloud", config.ProviderConfig{
		Type:    "openai",
		BaseURL: "https://api2.example.com/v1",
		APIKey:  config.RedactedSecret,
	})
	if err != nil {
		t.Fatalf("PutProvider redact-preserve: %v", err)
	}
	if eff.Providers["cloud"].APIKey != "cloud-secret" {
		t.Fatalf("expected preserved cloud-secret, got %q", eff.Providers["cloud"].APIKey)
	}

	// Add an MCP server and verify file mode is 0600.
	_, err = st.PutMCPServer("ops", config.MCPServerConfig{
		Transport: "http",
		URL:       "http://127.0.0.1:9200/mcp",
		Headers:   map[string]string{"Authorization": "Bearer ops-tok"},
	})
	if err != nil {
		t.Fatalf("PutMCPServer: %v", err)
	}

	info, err := os.Stat(stateFile)
	if err != nil {
		t.Fatalf("stat state file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", perm)
	}

	// Deleting a provider still referenced by a role must fail validation.
	if _, err := st.DeleteProvider("local"); err == nil {
		t.Fatal("expected error deleting provider referenced by role fast")
	}

	// Swap role fast to cloud, then delete seed MCP "docs".
	_, err = st.PutRole("fast", config.RoleConfig{Provider: "cloud", Model: "gpt-next"})
	if err != nil {
		t.Fatalf("PutRole: %v", err)
	}
	_, err = st.DeleteMCPServer("docs")
	if err != nil {
		t.Fatalf("DeleteMCPServer: %v", err)
	}

	// Reload from disk with a fresh Store instance (simulating container restart).
	reloaded, err := NewStoreWithKey(seed, stateFile, testStateKey)
	if err != nil {
		t.Fatalf("reload NewStore: %v", err)
	}
	eff2 := reloaded.EffectiveConfig()
	if eff2.Roles["fast"].Provider != "cloud" || eff2.Roles["fast"].Model != "gpt-next" {
		t.Fatalf("unexpected reloaded role: %+v", eff2.Roles["fast"])
	}
	if _, exists := eff2.MCP.Servers["docs"]; exists {
		t.Fatal("expected deleted seed MCP docs to stay deleted after reload")
	}
	if _, exists := eff2.MCP.Servers["ops"]; !exists {
		t.Fatal("expected added MCP ops to persist after reload")
	}
}

// State files written before waygate-8ht carry timeout_seconds on roles and
// providers. They must still load.
func TestLegacyStateFileWithTimeoutsLoads(t *testing.T) {
	dir := t.TempDir()
	stateFile := filepath.Join(dir, "waygate-state.json")
	legacy := `{"providers":{"cloud":{"type":"openai","base_url":"https://api.example.com/v1","api_key":"k","timeout_seconds":120}},` +
		`"roles":{"deep":{"provider":"cloud","model":"m","timeout_seconds":600}}}`
	if err := os.WriteFile(stateFile, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	seed := &config.Config{
		Providers: map[string]config.ProviderConfig{"local": {Type: "openai", BaseURL: "http://127.0.0.1:8000", Keyless: true}},
		Roles:     map[string]config.RoleConfig{"fast": {Provider: "local", Model: "m"}},
	}
	seed.ApplyDefaults()
	st, err := NewStore(seed, stateFile)
	if err != nil {
		t.Fatalf("NewStore with legacy state file: %v", err)
	}
	if _, ok := st.EffectiveConfig().Roles["deep"]; !ok {
		t.Fatalf("legacy role not loaded from state file")
	}
}
