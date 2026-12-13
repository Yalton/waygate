package server

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/mcp"
	"github.com/waygate-ai/waygate/internal/router"
	"github.com/waygate-ai/waygate/internal/state"
)

// waygate-9ql: an admin limits a waygate.yaml key's add_label calls to one
// label at runtime; the limit applies at once through /mcp and survives a
// restart.
func TestAdminToolArgLimitThroughHTTP(t *testing.T) {
	vapula := fakeMCPUpstream(t, "add_label", "show_bead")
	seed, err := config.Parse([]byte(`
auth:
  admin_token: admin-secret
  virtual_keys:
    - name: supervisor
      key: wg-supervisor-secret
      allowed_roles: [disabled]
      allowed_namespaces: [vapula]
      allowed_tools: [vapula__show_bead]
providers: {up: {type: openai, base_url: "http://127.0.0.1:1/v1", keyless: true}}
roles: {fast: {provider: up, model: m}}
mcp:
  servers:
    vapula: {transport: http, url: "`+vapula.URL+`"}
`), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	statePath := filepath.Join(t.TempDir(), "state.json")
	st, err := state.NewStore(seed, statePath)
	if err != nil {
		t.Fatal(err)
	}
	eff := st.EffectiveConfig()
	r, err := router.New(context.Background(), eff)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Shutdown()
	sb := mcp.NewSwitchboard(eff.MCP)
	defer func() { _ = sb.Close() }()
	srv := httptest.NewServer(New(r, WithSwitchboard(sb), WithStateStore(st)).Handler())
	defer srv.Close()

	do := func(method, path, token, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	call := func(label string) string {
		_, out := do(http.MethodPost, "/mcp", "wg-supervisor-secret",
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"vapula__add_label","arguments":{"repo":"r","id":"r-1","label":"`+label+`"}}}`)
		return out
	}

	if code, out := do(http.MethodPut, "/api/v1/admin/keys/supervisor", "admin-secret",
		`{"allowed_tool_args":{"vapula__*":{"label":["x"]}}}`); code != http.StatusBadRequest {
		t.Fatalf("wildcard limit = %d %s, want 400", code, out)
	}
	code, out := do(http.MethodPut, "/api/v1/admin/keys/supervisor", "admin-secret",
		`{"allowed_tools":["vapula__show_bead","vapula__add_label"],"allowed_tool_args":{"vapula__add_label":{"label":["agent:hands-on"]}}}`)
	if code != http.StatusOK || !strings.Contains(out, `"allowed_tool_args":{"vapula__add_label":{"label":["agent:hands-on"]}}`) || !strings.Contains(out, `"allowed_tool_args"]`) {
		t.Fatalf("put = %d %s", code, out)
	}
	if out := call("needs:owner"); !strings.Contains(out, "-32003") || !strings.Contains(out, "agent:hands-on") {
		t.Fatalf("other label = %s", out)
	}
	if out := call("agent:hands-on"); strings.Contains(out, `"error"`) {
		t.Fatalf("allowed label = %s", out)
	}

	st2, err := state.NewStore(seed, statePath)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := st2.KeyView("supervisor"); strings.Join(v.AllowedToolArgs["vapula__add_label"]["label"], ",") != "agent:hands-on" {
		t.Fatalf("after restart limits = %v", v.AllowedToolArgs)
	}
}
