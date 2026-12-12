package state

import (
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
