package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/waygate-ai/waygate/internal/config"
	"github.com/waygate-ai/waygate/internal/mcp"
	"github.com/waygate-ai/waygate/internal/router"
)

// waygate-dza: a key with allowed_tools in waygate.yaml sees and calls only
// those tools through POST /mcp and GET /api/v1/catalog.
func TestAllowedToolsFromYAMLThroughHTTP(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			res = map[string]any{"tools": []map[string]any{{"name": "submit_job"}, {"name": "stop_job"}}}
		case "tools/call":
			res = map[string]any{"content": []map[string]any{{"type": "text", "text": "upstream-called"}}}
		}
		raw, _ := json.Marshal(res)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(mcp.JSONRPCResponse{JSONRPC: "2.0", ID: req.ID, Result: raw})
	}))
	defer upstream.Close()

	yaml := `
auth:
  virtual_keys:
    - name: paperclip
      key: wg-paperclip
      allowed_roles: [disabled]
      allowed_namespaces: [vapula]
      allowed_tools: [vapula__submit_job]
providers: {up: {type: openai, base_url: "http://127.0.0.1:1/v1", keyless: true}}
roles: {fast: {provider: up, model: m}}
mcp:
  servers:
    vapula: {transport: http, url: "` + upstream.URL + `"}
`
	cfg, err := config.Parse([]byte(yaml), func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	r, err := router.New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	defer r.Shutdown()
	sb := mcp.NewSwitchboard(cfg.MCP)
	defer sb.Close()
	srv := httptest.NewServer(New(r, WithSwitchboard(sb)).Handler())
	defer srv.Close()

	post := func(body string) string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer wg-paperclip")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mcp: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return string(raw)
	}

	list := post(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if !strings.Contains(list, "vapula__submit_job") || strings.Contains(list, "stop_job") {
		t.Fatalf("tools/list = %s", list)
	}
	if out := post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"vapula__submit_job"}}`); !strings.Contains(out, "upstream-called") {
		t.Fatalf("allowed call = %s", out)
	}
	if out := post(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"vapula__stop_job"}}`); !strings.Contains(out, "-32003") || strings.Contains(out, "upstream-called") {
		t.Fatalf("refused call = %s", out)
	}

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/catalog", nil)
	req.Header.Set("Authorization", "Bearer wg-paperclip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/v1/catalog: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(raw), "vapula__submit_job") || strings.Contains(string(raw), "stop_job") {
		t.Fatalf("catalog = %s", raw)
	}
}
