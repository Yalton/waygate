package server

import (
	"bytes"
	"context"
	"encoding/json"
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

func fakeMCPUpstream(t *testing.T, tools ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req mcp.JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var res any
		switch req.Method {
		case "initialize":
			res = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}}
		case "tools/list":
			list := make([]map[string]any, 0, len(tools))
			for _, name := range tools {
				list = append(list, map[string]any{"name": name})
			}
			res = map[string]any{"tools": list}
		}
		raw, _ := json.Marshal(res)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(mcp.JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: raw})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// waygate-4p5: an admin grants a key a namespace at runtime; the key sees the
// new tools through /mcp and the catalog with no restart, the change survives
// a restart, and no response carries a key secret.
func TestAdminKeyScopeGrantThroughHTTP(t *testing.T) {
	vapula := fakeMCPUpstream(t, "submit_job")
	agora := fakeMCPUpstream(t, "post")

	seedYAML := `
auth:
  admin_token: admin-secret
  virtual_keys:
    - name: paperclip
      key: wg-paperclip-secret
      allowed_roles: [disabled]
      allowed_namespaces: [vapula]
providers: {up: {type: openai, base_url: "http://127.0.0.1:1/v1", keyless: true}}
roles: {fast: {provider: up, model: m}}
mcp:
  servers:
    vapula: {transport: http, url: "` + vapula.URL + `"}
    agora: {transport: http, url: "` + agora.URL + `"}
`
	seed, err := config.Parse([]byte(seedYAML), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	statePath := filepath.Join(t.TempDir(), "state.json")
	st, err := state.NewStore(seed, statePath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	eff := st.EffectiveConfig()
	r, err := router.New(context.Background(), eff)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()
	sb := mcp.NewSwitchboard(eff.MCP)
	defer sb.Close()
	srv := httptest.NewServer(New(r, WithSwitchboard(sb), WithStateStore(st)).Handler())
	defer srv.Close()

	do := func(method, path, token, body string) (int, string) {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = bytes.NewBufferString(body)
		}
		req, _ := http.NewRequest(method, srv.URL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if strings.Contains(string(raw), "wg-paperclip-secret") {
			t.Fatalf("%s %s leaked the key secret: %s", method, path, raw)
		}
		return resp.StatusCode, string(raw)
	}
	toolsList := func() string {
		_, out := do(http.MethodPost, "/mcp", "wg-paperclip-secret", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		return out
	}

	if out := toolsList(); !strings.Contains(out, "vapula__submit_job") || strings.Contains(out, "agora__post") {
		t.Fatalf("before grant tools/list = %s", out)
	}

	// A client key cannot change scopes.
	if code, _ := do(http.MethodPut, "/api/v1/admin/keys/paperclip", "wg-paperclip-secret", `{"allowed_namespaces":["*"]}`); code != http.StatusForbidden {
		t.Fatalf("client key PUT = %d, want 403", code)
	}
	// Bad requests are refused and change nothing.
	for _, tc := range []struct {
		path, body string
		want       int
	}{
		{"/api/v1/admin/keys/nobody", `{"allowed_namespaces":["agora"]}`, http.StatusNotFound},
		{"/api/v1/admin/keys/paperclip", `{"allowed_namespaces":[]}`, http.StatusBadRequest},
		{"/api/v1/admin/keys/paperclip", `{"allowed_namespaces":["agroa"]}`, http.StatusBadRequest},
		{"/api/v1/admin/keys/paperclip", `{"key":"stolen"}`, http.StatusBadRequest},
		{"/api/v1/admin/keys/paperclip", `{}`, http.StatusBadRequest},
		{"/api/v1/admin/keys/paperclip", `{"allowed_tools":["bad*"]}`, http.StatusBadRequest},
	} {
		if code, out := do(http.MethodPut, tc.path, "admin-secret", tc.body); code != tc.want {
			t.Fatalf("PUT %s %s = %d (%s), want %d", tc.path, tc.body, code, out, tc.want)
		}
	}

	code, out := do(http.MethodPut, "/api/v1/admin/keys/paperclip", "admin-secret", `{"allowed_namespaces":["vapula","agora"]}`)
	if code != http.StatusOK || !strings.Contains(out, `"overridden":["allowed_namespaces"]`) || !strings.Contains(out, `"allowed_roles":["disabled"]`) {
		t.Fatalf("grant = %d %s", code, out)
	}
	if out := toolsList(); !strings.Contains(out, "agora__post") || !strings.Contains(out, "vapula__submit_job") {
		t.Fatalf("after grant tools/list = %s", out)
	}
	if _, out := do(http.MethodGet, "/api/v1/catalog", "wg-paperclip-secret", ""); !strings.Contains(out, "agora__post") {
		t.Fatalf("after grant catalog = %s", out)
	}
	if code, out := do(http.MethodGet, "/api/v1/admin/keys", "admin-secret", ""); code != http.StatusOK || !strings.Contains(out, `"name":"paperclip"`) {
		t.Fatalf("list keys = %d %s", code, out)
	}

	// The grant survives a restart (a new store on the same state file).
	st2, err := state.NewStore(seed, statePath)
	if err != nil {
		t.Fatalf("NewStore after restart: %v", err)
	}
	if v, _ := st2.KeyView("paperclip"); strings.Join(v.AllowedNamespaces, ",") != "vapula,agora" {
		t.Fatalf("after restart namespaces = %v", v.AllowedNamespaces)
	}

	// Resetting returns the key to its waygate.yaml scope.
	if code, out := do(http.MethodDelete, "/api/v1/admin/keys/paperclip/override", "admin-secret", ""); code != http.StatusOK || !strings.Contains(out, `"overridden":[]`) {
		t.Fatalf("reset = %d %s", code, out)
	}
	if out := toolsList(); strings.Contains(out, "agora__post") {
		t.Fatalf("after reset tools/list = %s", out)
	}
}
