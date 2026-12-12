package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

// A scope saved for a key that was later removed from waygate.yaml must not
// stop Waygate from starting.
func TestKeyScopeForRemovedKeyIsIgnoredAtStartup(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(statePath, []byte(`{"key_scopes":{"gone":{"allowed_namespaces":["x"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	seed := &config.Config{
		Auth:      config.AuthConfig{VirtualKeys: []config.VirtualKey{{Name: "kept", Key: "k-secret"}}},
		Providers: map[string]config.ProviderConfig{"p": {Type: "openai", BaseURL: "http://127.0.0.1:1", Keyless: true}},
		Roles:     map[string]config.RoleConfig{"r": {Provider: "p", Model: "m"}},
	}
	seed.ApplyDefaults()
	st, err := NewStore(seed, statePath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if got := st.EffectiveConfig().Auth.VirtualKeys; len(got) != 1 || got[0].Name != "kept" || len(got[0].AllowedNamespaces) != 0 {
		t.Fatalf("keys = %+v", got)
	}
	// The state file never holds key secrets.
	if _, err := st.PutKeyScope("kept", config.KeyScope{AllowedTools: []string{"*"}}); err != nil {
		t.Fatalf("PutKeyScope: %v", err)
	}
	raw, _ := os.ReadFile(statePath)
	if strings.Contains(string(raw), "k-secret") {
		t.Fatalf("state file holds key secret: %s", raw)
	}
}

// waygate-snm: after an operator adopts `waygate config export` as the new
// waygate.yaml, a runtime key is defined in both places. Waygate must still
// start, with the waygate.yaml copy in charge.
func TestRuntimeKeyAdoptedIntoSeedStillStarts(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.json")
	mk := func(keys ...config.VirtualKey) *config.Config {
		c := &config.Config{
			Auth:      config.AuthConfig{VirtualKeys: keys},
			Providers: map[string]config.ProviderConfig{"p": {Type: "openai", BaseURL: "http://127.0.0.1:1", Keyless: true}},
			Roles:     map[string]config.RoleConfig{"r": {Provider: "p", Model: "m"}},
			MCP:       config.MCPConfig{Servers: map[string]config.MCPServerConfig{"x": {Transport: "http", URL: "http://127.0.0.1:1"}}},
		}
		c.ApplyDefaults()
		return c
	}
	st, err := NewStore(mk(config.VirtualKey{Name: "seed", Key: "seed-secret"}), statePath)
	if err != nil {
		t.Fatal(err)
	}
	_, secret, err := st.CreateKey(NewKey{Name: "picker", AllowedRoles: []string{"none"}, AllowedNamespaces: []string{"x"}})
	if err != nil {
		t.Fatal(err)
	}
	adopted := mk(config.VirtualKey{Name: "seed", Key: "seed-secret"},
		config.VirtualKey{Name: "picker", KeySHA256: config.HashKey(secret), AllowedRoles: []string{"none"}, AllowedNamespaces: []string{"x"}})
	st2, err := NewStore(adopted, statePath)
	if err != nil {
		t.Fatalf("restart with the adopted export: %v", err)
	}
	keys := st2.EffectiveConfig().Auth.VirtualKeys
	if len(keys) != 2 {
		t.Fatalf("keys = %+v", keys)
	}
	v, _ := st2.KeyView("picker")
	if v.Source != config.KeySourceConfig {
		t.Errorf("source = %q, want waygate.yaml", v.Source)
	}
	if _, err := st2.DeleteKey("picker"); !errors.Is(err, ErrSeedKey) {
		t.Errorf("DeleteKey on an adopted key = %v, want ErrSeedKey", err)
	}
}
