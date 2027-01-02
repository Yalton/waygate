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
	"sync/atomic"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/mcp"
	"github.com/waygate-ai/waygate/internal/router"
	"github.com/waygate-ai/waygate/internal/state"
)

func TestListOnlyKeyCanListToolsAndCallNothing(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req mcp.JSONRPCRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.ID) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"resources": map[string]any{}}}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{{"name": "ping", "description": "ping tool"}}}
		case "tools/call":
			upstreamCalls.Add(1)
			result = map[string]any{"content": []map[string]any{{"type": "text", "text": "pong"}}}
		case "resources/list":
			result = map[string]any{"resources": []map[string]any{}}
		}
		resBytes, _ := json.Marshal(result)
		_ = json.NewEncoder(w).Encode(mcp.JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: resBytes})
	}))
	defer upstream.Close()

	cfg := &config.Config{
		Auth: config.AuthConfig{
			AdminToken: "admin-secret",
			VirtualKeys: []config.VirtualKey{
				{Name: "normal", Key: "wg-normal", AllowedRoles: []string{"*"}, AllowedNamespaces: []string{"demo"}},
			},
		},
		Providers: map[string]config.ProviderConfig{
			"local": {Type: "openai", BaseURL: "http://127.0.0.1:1", APIKey: "k"},
		},
		Roles: map[string]config.RoleConfig{
			"local-fast": {Provider: "local", Model: "m"},
		},
		MCP: config.MCPConfig{
			Servers: map[string]config.MCPServerConfig{
				"demo": {Transport: "http", URL: upstream.URL, TimeoutSeconds: 5},
			},
		},
	}

	st, err := state.NewStore(cfg, filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("state.NewStore: %v", err)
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
		req, _ := http.NewRequest(method, srv.URL+path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	// Omitting allowed_roles is still rejected for list_only keys.
	if code, out := do(http.MethodPost, "/api/v1/admin/keys", "admin-secret",
		`{"name":"tool-checker","allowed_namespaces":["demo"],"allowed_tools":["demo__ping"],"list_only":true}`); code != http.StatusBadRequest {
		t.Fatalf("create list-only key without allowed_roles: status=%d body=%s, want 400", code, out)
	}

	// Create a list-only key through the admin API with one role (list_only still refuses it).
	code, out := do(http.MethodPost, "/api/v1/admin/keys", "admin-secret",
		`{"name":"tool-checker","allowed_roles":["local-fast"],"allowed_namespaces":["demo"],"allowed_tools":["demo__ping"],"list_only":true}`)
	if code != http.StatusCreated {
		t.Fatalf("create list-only key: status=%d body=%s", code, out)
	}
	var created struct {
		Secret string         `json:"secret"`
		Key    config.KeyView `json:"key"`
	}
	if err := json.Unmarshal([]byte(out), &created); err != nil || created.Secret == "" || !created.Key.ListOnly {
		t.Fatalf("unexpected create response: %s", out)
	}

	// Listing tools works.
	code, out = do(http.MethodPost, "/mcp", created.Secret, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if code != http.StatusOK || !strings.Contains(out, `"demo__ping"`) {
		t.Fatalf("tools/list = %d %s", code, out)
	}

	// Calling a listed tool is refused and never reaches the upstream.
	code, out = do(http.MethodPost, "/mcp", created.Secret, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"demo__ping"}}`)
	if code != http.StatusOK || !strings.Contains(out, "-32003") || upstreamCalls.Load() != 0 {
		t.Fatalf("tools/call = %d %s (upstreamCalls=%d)", code, out, upstreamCalls.Load())
	}

	// Other MCP methods and model endpoints are refused.
	code, out = do(http.MethodPost, "/mcp", created.Secret, `{"jsonrpc":"2.0","id":3,"method":"resources/list"}`)
	if code != http.StatusOK || !strings.Contains(out, "-32003") {
		t.Fatalf("resources/list = %d %s", code, out)
	}
	if code, out = do(http.MethodGet, "/v1/models", created.Secret, ""); code != http.StatusForbidden {
		t.Fatalf("GET /v1/models = %d %s, want 403", code, out)
	}
	if code, out = do(http.MethodPost, "/v1/chat/completions", created.Secret, `{"model":"local-fast","messages":[{"role":"user","content":"hi"}]}`); code != http.StatusForbidden {
		t.Fatalf("POST /v1/chat/completions = %d %s, want 403", code, out)
	}

	// Existing normal keys are unaffected.
	code, out = do(http.MethodPost, "/mcp", "wg-normal", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"demo__ping"}}`)
	if code != http.StatusOK || !strings.Contains(out, "pong") || upstreamCalls.Load() != 1 {
		t.Fatalf("normal key tools/call = %d %s (upstreamCalls=%d)", code, out, upstreamCalls.Load())
	}
}
