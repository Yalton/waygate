package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

const secretsYAML = `
auth:
  admin_token: "${WAYGATE_ADMIN_TOKEN}"
  virtual_keys:
    - name: plain
      key: wg-literal-key
      allowed_roles: ["*"]
    - name: ref
      key: "${REF_KEY}"
      allowed_roles: ["*"]
providers:
  up:
    type: openai
    base_url: http://127.0.0.1:1/v1
    api_key: sk-literal
mcp:
  servers:
    vik:
      transport: http
      url: http://127.0.0.1:2/mcp
      headers:
        Authorization: "Bearer ${VIK_TOKEN:-}"
        X-Trace: not-a-secret
    desk:
      transport: http
      url: http://127.0.0.1:3/mcp
      headers:
        Authorization: "Bearer literal-desk-token"
roles:
  fast: {provider: up, model: m}
`

func TestPlainSecretFieldsNamesOnlyLiteralSecrets(t *testing.T) {
	got, err := PlainSecretFields([]byte(secretsYAML))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"auth.virtual_keys[plain].key",
		"mcp.servers.desk.headers.Authorization",
		"providers.up.api_key",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("PlainSecretFields = %v, want %v", got, want)
	}
	for _, f := range got {
		for _, secret := range []string{"wg-literal-key", "sk-literal", "literal-desk-token"} {
			if f == secret {
				t.Fatalf("field list leaks a secret value: %q", f)
			}
		}
	}
}

func TestReadableConfigWithPlainSecretsChecksMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "waygate.yaml")
	if err := os.WriteFile(path, []byte(secretsYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadableConfigWithPlainSecrets(path); err != nil || got != nil {
		t.Fatalf("private file: got %v, %v; want nil", got, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ReadableConfigWithPlainSecrets(path)
	if err != nil || len(got) != 3 {
		t.Fatalf("readable file: got %v, %v; want 3 fields", got, err)
	}
}
