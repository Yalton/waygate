package state

import (
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
)

const exportSeed = `
auth:
  admin_token: ${WAYGATE_ADMIN_TOKEN}
  virtual_keys:
    - name: paperclip
      key: ${PAPERCLIP_KEY}
      allowed_roles: [disabled]
      allowed_namespaces: [vapula]
providers: {up: {type: openai, base_url: "http://127.0.0.1:1/v1", api_key: "${UP_KEY}"}}
roles: {fast: {provider: up, model: m}}
mcp:
  servers:
    vapula: {transport: http, url: "http://127.0.0.1:9000/mcp", headers: {Authorization: "Bearer ${VAPULA_TOKEN}"}}
`

// waygate-4p5: the export holds runtime-added servers and key scopes, keeps
// ${VAR} references, turns plain secrets from the state file into new ${VAR}
// references, parses back as a valid waygate.yaml, and reports the drift.
func TestBuildExportMergesStateWithoutSecrets(t *testing.T) {
	stateJSON := `{
  "mcp_servers": {"agora": {"transport": "http", "url": "http://127.0.0.1:8930/mcp", "headers": {"Authorization": "Bearer plain-agora-secret"}}},
  "key_scopes": {"paperclip": {"allowed_namespaces": ["vapula", "agora"]}}
}`
	exp, err := BuildExport([]byte(exportSeed), []byte(stateJSON))
	if err != nil {
		t.Fatalf("BuildExport: %v", err)
	}
	y := string(exp.YAML)
	if strings.Contains(y, "plain-agora-secret") {
		t.Fatalf("export leaked a secret:\n%s", y)
	}
	for _, want := range []string{"${PAPERCLIP_KEY}", "${UP_KEY}", "Bearer ${VAPULA_TOKEN}", "${WAYGATE_MCP_AGORA_HEADER_AUTHORIZATION}", "agora", "127.0.0.1:8930"} {
		if !strings.Contains(y, want) {
			t.Fatalf("export missing %q:\n%s", want, y)
		}
	}
	if strings.Join(exp.NewEnvVars, ",") != "WAYGATE_MCP_AGORA_HEADER_AUTHORIZATION" {
		t.Fatalf("NewEnvVars = %v", exp.NewEnvVars)
	}
	if got := strings.Join(exp.Drift, ","); got != "auth.virtual_keys.paperclip: changed,mcp.servers.agora: added" {
		t.Fatalf("Drift = %q", got)
	}
	if fields, err := config.PlainSecretFields(exp.YAML); err != nil || len(fields) != 0 {
		t.Fatalf("PlainSecretFields = %v, %v", fields, err)
	}

	env := map[string]string{"PAPERCLIP_KEY": "k1", "UP_KEY": "u", "VAPULA_TOKEN": "v", "WAYGATE_MCP_AGORA_HEADER_AUTHORIZATION": "Bearer a", "WAYGATE_ADMIN_TOKEN": "adm"}
	cfg, err := config.Parse(exp.YAML, func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatalf("export does not parse as waygate.yaml: %v\n%s", err, y)
	}
	if ns := cfg.Auth.VirtualKeys[0].AllowedNamespaces; strings.Join(ns, ",") != "vapula,agora" {
		t.Fatalf("parsed namespaces = %v", ns)
	}
	if cfg.MCP.Servers["agora"].Headers["Authorization"] != "Bearer a" || cfg.Auth.VirtualKeys[0].Key != "k1" {
		t.Fatalf("parsed secrets wrong")
	}

	// With no state file there is no drift and nothing new.
	clean, err := BuildExport([]byte(exportSeed), nil)
	if err != nil || len(clean.Drift) != 0 || len(clean.NewEnvVars) != 0 {
		t.Fatalf("clean export = %+v, %v", clean, err)
	}
}
