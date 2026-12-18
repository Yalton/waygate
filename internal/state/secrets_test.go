package state

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

const testStateKey = "test-state-key"

func secretsSeed() *config.Config {
	seed := &config.Config{
		Providers: map[string]config.ProviderConfig{"local": {Type: "openai", BaseURL: "http://127.0.0.1:8000", Keyless: true}},
		Roles:     map[string]config.RoleConfig{"fast": {Provider: "local", Model: "m"}},
	}
	seed.ApplyDefaults()
	return seed
}

func bearerServer(token string) config.MCPServerConfig {
	return config.MCPServerConfig{
		Transport: "http",
		URL:       "http://127.0.0.1:9300/mcp",
		Headers:   map[string]string{"Authorization": "Bearer " + token, "X-MCP-Toolsets": "repos"},
	}
}

func readState(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	return raw
}

// Adding an MCP server with a bearer header writes the token to the state
// file encrypted, and Waygate still sends the real token upstream, also after
// a restart.
func TestStateFileEncryptsRuntimeBearerToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := NewStoreWithKey(secretsSeed(), path, testStateKey)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := st.PutMCPServer("ops", bearerServer("tok-plain-123"))
	if err != nil {
		t.Fatalf("PutMCPServer: %v", err)
	}
	if got := eff.MCP.Servers["ops"].Headers["Authorization"]; got != "Bearer tok-plain-123" {
		t.Fatalf("effective header = %q, want the real token", got)
	}
	raw := readState(t, path)
	if bytes.Contains(raw, []byte("tok-plain-123")) {
		t.Fatal("state file holds the bearer token in plain text")
	}
	if !bytes.Contains(raw, []byte(sealedPrefix)) {
		t.Fatal("state file holds no encrypted value")
	}
	if !bytes.Contains(raw, []byte(`"X-MCP-Toolsets": "repos"`)) {
		t.Fatal("non-secret header must stay readable")
	}
	if fields := st.PlainSecretFields(); len(fields) != 0 {
		t.Fatalf("PlainSecretFields = %v, want none", fields)
	}

	// A provider API key goes the same way.
	if _, err := st.PutProvider("cloud", config.ProviderConfig{Type: "openai", BaseURL: "https://api.example.com/v1", APIKey: "sk-provider-456"}); err != nil {
		t.Fatalf("PutProvider: %v", err)
	}
	if bytes.Contains(readState(t, path), []byte("sk-provider-456")) {
		t.Fatal("state file holds the provider API key in plain text")
	}

	// Restart with the same key: the real values come back.
	re, err := NewStoreWithKey(secretsSeed(), path, testStateKey)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	eff = re.EffectiveConfig()
	if got := eff.MCP.Servers["ops"].Headers["Authorization"]; got != "Bearer tok-plain-123" {
		t.Fatalf("reloaded header = %q", got)
	}
	if got := eff.Providers["cloud"].APIKey; got != "sk-provider-456" {
		t.Fatalf("reloaded api key = %q", got)
	}

	// Saving with the redaction placeholder keeps the saved token.
	masked := bearerServer("")
	masked.Headers["Authorization"] = config.RedactedSecret
	eff, err = re.PutMCPServer("ops", masked)
	if err != nil {
		t.Fatalf("masked PutMCPServer: %v", err)
	}
	if got := eff.MCP.Servers["ops"].Headers["Authorization"]; got != "Bearer tok-plain-123" {
		t.Fatalf("masked save lost the token: %q", got)
	}
}

// Without a state key a new plain-text secret is refused; a ${VAR}
// reference is stored as written.
func TestStateFileRefusesPlainSecretWithoutKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := NewStoreWithKey(secretsSeed(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.PutMCPServer("ops", bearerServer("tok-plain-123"))
	if !errors.Is(err, ErrPlainSecret) {
		t.Fatalf("PutMCPServer plain secret: err = %v, want ErrPlainSecret", err)
	}
	if strings.Contains(err.Error(), "tok-plain-123") {
		t.Fatal("error message echoes the secret")
	}
	if raw, _ := os.ReadFile(path); bytes.Contains(raw, []byte("tok-plain-123")) {
		t.Fatal("refused change reached the state file")
	}

	t.Setenv("OPS_MCP_TOKEN", "tok-from-env")
	ref := bearerServer("${OPS_MCP_TOKEN}")
	eff, err := st.PutMCPServer("ops", ref)
	if err != nil {
		t.Fatalf("PutMCPServer reference: %v", err)
	}
	if got := eff.MCP.Servers["ops"].Headers["Authorization"]; got != "Bearer tok-from-env" {
		t.Fatalf("effective header = %q", got)
	}
	if !bytes.Contains(readState(t, path), []byte("Bearer ${OPS_MCP_TOKEN}")) {
		t.Fatal("reference not stored as written")
	}
}

// A state file written before encryption keeps loading and editing without a
// key, and is encrypted at the first start with one.
func TestLegacyPlainSecretsMigrateWhenKeySet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	legacy := `{"mcp_servers":{"ops":{"transport":"http","url":"http://127.0.0.1:9300/mcp","headers":{"Authorization":"Bearer legacy-tok"}}}}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := NewStoreWithKey(secretsSeed(), path, "")
	if err != nil {
		t.Fatalf("legacy load without key: %v", err)
	}
	if got := st.PlainSecretFields(); len(got) != 1 || got[0] != "mcp.servers.ops.headers.Authorization" {
		t.Fatalf("PlainSecretFields = %v", got)
	}
	// Unrelated edits and a masked re-save of the legacy entry still work.
	if _, err := st.PutRole("deep", config.RoleConfig{Provider: "local", Model: "m2"}); err != nil {
		t.Fatalf("PutRole with legacy plain secret present: %v", err)
	}
	masked := config.MCPServerConfig{Transport: "http", URL: "http://127.0.0.1:9301/mcp", Headers: map[string]string{"Authorization": config.RedactedSecret}}
	if _, err := st.PutMCPServer("ops", masked); err != nil {
		t.Fatalf("masked re-save of legacy entry: %v", err)
	}

	migrated, err := NewStoreWithKey(secretsSeed(), path, testStateKey)
	if err != nil {
		t.Fatalf("load with key: %v", err)
	}
	if bytes.Contains(readState(t, path), []byte("legacy-tok")) {
		t.Fatal("plain-text token still in the state file after a start with the key")
	}
	if got := migrated.EffectiveConfig().MCP.Servers["ops"].Headers["Authorization"]; got != "Bearer legacy-tok" {
		t.Fatalf("migrated header = %q", got)
	}
	if got := migrated.EffectiveConfig().Roles["deep"].Model; got != "m2" {
		t.Fatalf("migration lost other state: role deep model %q", got)
	}
}

// A missing or wrong key never stops startup: the field is empty and
// reported.
func TestEncryptedSecretWithoutKeyStillStarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := NewStoreWithKey(secretsSeed(), path, testStateKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutMCPServer("ops", bearerServer("tok-plain-123")); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"", "wrong-key"} {
		re, err := NewStoreWithKey(secretsSeed(), path, key)
		if err != nil {
			t.Fatalf("load with key %q: %v", key, err)
		}
		if got := re.EffectiveConfig().MCP.Servers["ops"].Headers["Authorization"]; got != "" {
			t.Fatalf("key %q: header = %q, want empty", key, got)
		}
		bad := re.UnreadableSecretFields()
		if len(bad) != 1 || !strings.Contains(bad[0], "mcp.servers.ops.headers.Authorization") {
			t.Fatalf("key %q: UnreadableSecretFields = %v", key, bad)
		}
	}
}

// A sealed value is bound to its field: copied to another field it does not
// decrypt.
func TestSealedValueBoundToField(t *testing.T) {
	sl, err := newSealer(testStateKey)
	if err != nil {
		t.Fatal(err)
	}
	v, err := sl.seal("mcp.servers.a.headers.Authorization", "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sl.open("mcp.servers.b.headers.Authorization", v); err == nil {
		t.Fatal("sealed value opened under another field path")
	}
}

// The config export never carries ciphertext or the token: an encrypted
// secret becomes a new ${VAR} reference.
func TestExportOfEncryptedState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := NewStoreWithKey(secretsSeed(), path, testStateKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutMCPServer("ops", bearerServer("tok-plain-123")); err != nil {
		t.Fatal(err)
	}
	seedYAML := []byte("providers:\n  local:\n    type: openai\n    base_url: http://127.0.0.1:8000\n    keyless: true\nroles:\n  fast:\n    provider: local\n    model: m\n")
	exp, err := BuildExport(seedYAML, readState(t, path))
	if err != nil {
		t.Fatalf("BuildExport: %v", err)
	}
	if bytes.Contains(exp.YAML, []byte(sealedPrefix)) || bytes.Contains(exp.YAML, []byte("tok-plain-123")) {
		t.Fatal("export carries the encrypted value or the token")
	}
	if !bytes.Contains(exp.YAML, []byte("${WAYGATE_MCP_OPS_HEADER_AUTHORIZATION}")) {
		t.Fatalf("export lacks the new reference:\n%s", exp.YAML)
	}
}

// waygate-7gq: without a key, re-saving a waygate.yaml server with the
// redaction placeholder must not copy its (env-expanded) secret into the
// state file in plain text.
func TestKeylessSeedSecretNotCopiedToStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	seed := secretsSeed()
	seed.MCP.Servers = map[string]config.MCPServerConfig{"docs": bearerServer("seed-tok-789")}
	st, err := NewStoreWithKey(seed, path, "")
	if err != nil {
		t.Fatal(err)
	}
	masked := bearerServer("")
	masked.Headers["Authorization"] = config.RedactedSecret
	masked.TimeoutSeconds = 99
	if _, err := st.PutMCPServer("docs", masked); !errors.Is(err, ErrPlainSecret) {
		t.Fatalf("keyless placeholder re-save of a seed server: err = %v, want ErrPlainSecret", err)
	}
	if raw, _ := os.ReadFile(path); bytes.Contains(raw, []byte("seed-tok-789")) {
		t.Fatal("seed secret reached the state file in plain text")
	}

	// With a key the same save works and is encrypted.
	keyed, err := NewStoreWithKey(seed, path, testStateKey)
	if err != nil {
		t.Fatal(err)
	}
	eff, err := keyed.PutMCPServer("docs", masked)
	if err != nil {
		t.Fatalf("keyed re-save: %v", err)
	}
	if got := eff.MCP.Servers["docs"].Headers["Authorization"]; got != "Bearer seed-tok-789" {
		t.Fatalf("header = %q", got)
	}
	if bytes.Contains(readState(t, path), []byte("seed-tok-789")) {
		t.Fatal("seed secret in plain text with a key")
	}
}
